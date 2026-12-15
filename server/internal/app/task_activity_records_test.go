package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type taskActivityRecordsStore struct {
	*taskStoreStub
	checkpoint              *StoredAgentCheckpoint
	stepDetails             map[string]TaskStepDetailRecord
	outputCaptureStatus     *TaskStepOutputCaptureStatusRecord
	createdAt               time.Time
	checkpointPageReadCalls int
	taskEventPageReadCalls  int
	stepDetailReadCalls     int
	stepDetailConfirmCalls  int
}

func (s *taskActivityRecordsStore) SaveAgentCheckpoint(_ context.Context, checkpoint StoredAgentCheckpoint) (bool, error) {
	copy := checkpoint
	s.checkpoint = &copy
	return false, nil
}

func (s *taskActivityRecordsStore) ReadAgentCheckpointPage(context.Context, AgentCheckpointPageRequest) (StoredAgentCheckpoint, error) {
	if s.checkpoint == nil {
		return StoredAgentCheckpoint{}, domain.NewError(domain.CodeNotFound, "checkpoint not found")
	}
	return *s.checkpoint, nil
}

func (s *taskActivityRecordsStore) PendingMessages(context.Context, AgentCheckpointFence) ([]AgentConversationMessage, error) {
	return nil, nil
}

func (s *taskActivityRecordsStore) ReadTaskAgentCheckpointPage(_ context.Context, actorID, taskID, sessionID string,
	from int64) (StoredAgentCheckpointAdminPage, error) {
	s.checkpointPageReadCalls++
	page := StoredAgentCheckpointAdminPage{TaskID: taskID, OwnerID: s.details.Task.OwnerID, SessionID: sessionID,
		RootSessionID: sessionID, Watermark: -1}
	if s.checkpoint == nil {
		return page, nil
	}
	checkpoint := *s.checkpoint
	page.RootSessionID = checkpoint.Fence.AgentRootSessionID
	page.Watermark = checkpoint.Through
	if from > checkpoint.Through+1 {
		return StoredAgentCheckpointAdminPage{}, domain.InvalidArgument("from_seq", "checkpoint cursor is out of range")
	}
	if from <= checkpoint.Through && from >= checkpoint.From {
		page.Checkpoint = &checkpoint
		created := s.createdAt.UTC()
		page.CreatedAt = &created
	}
	return page, nil
}

func (s *taskActivityRecordsStore) GetTaskEventPage(_ context.Context, _ string, _ string, after int64,
	limit int32) (TaskEventPage, error) {
	s.taskEventPageReadCalls++
	page := TaskEventPage{HostID: s.details.Task.HostID, Status: s.details.Task.Status,
		CurrentSequence: s.details.Task.EventSequence}
	for _, event := range s.events {
		if event.Sequence <= after || len(page.Items) >= int(limit) {
			continue
		}
		page.Items = append(page.Items, event)
	}
	return page, s.storeErr
}

func (s *taskActivityRecordsStore) GetTaskStepDetail(_ context.Context, actorID, taskID, stepID string) (TaskStepDetailRecord, error) {
	s.stepDetailReadCalls++
	if actorID != s.details.Task.OwnerID || taskID != s.details.Task.ID {
		return TaskStepDetailRecord{}, domain.NewError(domain.CodeNotFound, "task step detail not found")
	}
	record, ok := s.stepDetails[stepID]
	if !ok {
		return TaskStepDetailRecord{}, domain.NewError(domain.CodeNotFound, "task step detail not found")
	}
	return record, nil
}

func (s *taskActivityRecordsStore) ConfirmTaskStepDetailRead(context.Context, identity.Principal, string, string, []byte, string) (bool, error) {
	s.stepDetailConfirmCalls++
	return true, nil
}

func (s *taskActivityRecordsStore) GetTaskStepOutputCaptureStatus(_ context.Context, actorID, taskID, stepID string) (TaskStepOutputCaptureStatusRecord, error) {
	if actorID != s.details.Task.OwnerID || taskID != s.details.Task.ID {
		return TaskStepOutputCaptureStatusRecord{}, domain.NewError(domain.CodeNotFound, "supplemental output status not found")
	}
	if s.outputCaptureStatus == nil {
		return TaskStepOutputCaptureStatusRecord{State: TaskStepOutputCaptureStateNotRecorded}, nil
	}
	return *s.outputCaptureStatus, nil
}

func newTaskActivityRecordsService(t *testing.T, details TaskDetails, events []task.Event,
	authorizer *taskAuthorizerStub) (*TaskService, *taskActivityRecordsStore, *Sealer) {
	t.Helper()
	base := &taskStoreStub{details: details, events: events}
	store := &taskActivityRecordsStore{taskStoreStub: base, createdAt: time.Date(2026, 11, 27, 1, 2, 3, 0, time.UTC)}
	if authorizer == nil {
		authorizer = &taskAuthorizerStub{}
	}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := NewSealer(bytes.Repeat([]byte{0x5d}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetTaskAgentActivitySealer(sealer); err != nil {
		t.Fatal(err)
	}
	return service, store, sealer
}

func taskActivityDetails(agentID string) TaskDetails {
	return TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567",
		HostID: "h1234567", Status: task.StatusRunning}, Agents: []TaskAgentExecution{{ID: agentID,
		DisplayName: "Main Agent", Status: "running", TaskRevision: 3}}}
}

func saveTaskActivityCheckpoint(t *testing.T, store *taskActivityRecordsStore, sealer *Sealer, sessionID string, payload []byte) {
	t.Helper()
	var envelope struct {
		FromSeq int64 `json:"from_seq"`
		Events  []struct {
			Sequence int64 `json:"seq"`
		} `json:"events"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil || len(envelope.Events) == 0 {
		t.Fatalf("invalid synthetic checkpoint fixture: %v", err)
	}
	digest := sha256.Sum256(payload)
	command := AgentCheckpointCommand{Fence: AgentCheckpointFence{TaskID: "q1234567", OwnerID: "u1234567",
		InitiatorID: "u1234567", AgentInstanceID: "instance_1", AgentGeneration: 1, AgentSessionID: sessionID,
		AgentRootSessionID: sessionID, AuthorizationVersion: 1, LeaseOwner: "worker_1", LeaseVersion: 1,
		EngineVersion: "0.2.0", ProfileVersion: "v1"}, From: envelope.FromSeq,
		Through: envelope.Events[len(envelope.Events)-1].Sequence, Digest: digest[:], Payload: payload}
	checkpointService, err := NewAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkpointService.Save(context.Background(), command); err != nil {
		t.Fatalf("save encrypted synthetic checkpoint: %v", err)
	}
}

func taskActivityCheckpointPayload(t *testing.T, sessionID string, events []map[string]any) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"header": map[string]any{"id": sessionID}, "from_seq": int64(0), "events": events})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func taskActivityMessageEvent(sequence int64, turn int64, content []map[string]string) map[string]any {
	return map[string]any{"seq": sequence, "type": "assistant/message", "data": map[string]any{"turn": turn,
		"message": map[string]any{"role": "assistant", "content": content}}}
}

func TestTaskActivityProjectsOnlyCommittedAssistantContent(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	service, store, sealer := newTaskActivityRecordsService(t, details, nil, nil)
	events := []map[string]any{
		taskActivityMessageEvent(0, 1, []map[string]string{
			{"type": "text", "text": "public assistant answer"},
			{"type": "reasoning", "text": "DO_NOT_EXPOSE_PRIVATE_REASONING"},
			{"type": "reasoning", "text": TaskAgentActivityReasoningSummaryMarker + "visible reasoning summary"},
			{"type": "tool_call", "text": "DO_NOT_EXPOSE_TOOL_ARGUMENT"},
			{"type": "tool_result", "text": "DO_NOT_EXPOSE_TOOL_RESULT"},
		}),
		{"seq": 1, "type": "turn/end", "data": map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}},
	}
	payload := taskActivityCheckpointPayload(t, sessionID, events)
	saveTaskActivityCheckpoint(t, store, sealer, sessionID, payload)

	page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil {
		t.Fatalf("read task activity: %v", err)
	}
	got := make(map[string]string)
	encoded, _ := json.Marshal(page)
	for _, item := range page.Items {
		got[item.Type] = item.ID
	}
	if got["assistant_message"] == "" || got["reasoning"] != "" || got["reasoning_summary"] == "" {
		t.Fatalf("committed assistant content was not projected: %#v", page.Items)
	}
	if len(page.Items) != 2 || bytes.Contains(encoded, []byte("DO_NOT_EXPOSE_PRIVATE_REASONING")) ||
		bytes.Contains(encoded, []byte("DO_NOT_EXPOSE_TOOL_ARGUMENT")) ||
		bytes.Contains(encoded, []byte("DO_NOT_EXPOSE_TOOL_RESULT")) || bytes.Contains(encoded, []byte(TaskAgentActivityReasoningSummaryMarker)) {
		t.Fatalf("private tool data or summary marker leaked: %s", encoded)
	}
	if page.Items[0].Status != "completed" || page.Items[0].ContentState != "available" {
		t.Fatalf("unexpected projected state: %+v", page.Items[0])
	}
	detail, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		got["reasoning_summary"], "")
	if err != nil || detail.Content == nil || *detail.Content != "visible reasoning summary" || detail.Source != "agent_checkpoint" {
		t.Fatalf("reasoning summary detail: page=%+v err=%v", detail, err)
	}
	privateID, ok := encodeTaskActivityRecordID(taskActivityRecordIdentity{Version: 1, TaskID: details.Task.ID,
		Source: "checkpoint", AgentID: sessionID, Sequence: 0, Index: 1, Type: "reasoning"})
	if !ok {
		t.Fatal("could not encode legacy private reasoning record identity")
	}
	privateDetail, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, privateID, "")
	if err != nil || privateDetail.Completeness != "unavailable" || privateDetail.Content != nil {
		t.Fatalf("legacy private reasoning content was available: page=%+v err=%v", privateDetail, err)
	}
}

func TestTaskActivityProjectsBoundedToolStepAndRechecksSavedDetail(t *testing.T) {
	const sessionID, stepID, callID = "session_root", "s1234567", "call_123456"
	details, step, event := taskActivityStepFixture(t, sessionID, stepID, callID, runtimeToolShellExec, task.StepSucceeded, "available")
	service, store, sealer := newTaskActivityRecordsService(t, details, []task.Event{event}, nil)
	if err := service.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	store.stepDetails = map[string]TaskStepDetailRecord{stepID: taskActivityStepDetailRecord(t, sealer, details, step, event.Sequence, false)}

	page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(page.Items) != 1 || len(page.Watermarks) != 2 ||
		page.Watermarks[0].Source != "agent_checkpoint" || page.Watermarks[0].Sequence != -1 ||
		page.Watermarks[1].Source != "task_events" || page.Watermarks[1].Sequence != event.Sequence {
		t.Fatalf("read tool activity: page=%+v err=%v", page, err)
	}
	item := page.Items[0]
	if item.Type != "tool_operation" || item.TaskVersion == nil || *item.TaskVersion != *step.TaskRevision ||
		item.AgentID == nil || *item.AgentID != sessionID || item.StepID == nil || *item.StepID != stepID ||
		item.CallID == nil || *item.CallID != callID || item.Status != string(task.StepSucceeded) ||
		item.EvidenceState != "available" || item.OutputCaptureState != string(TaskStepOutputCaptureStateNotRecorded) ||
		item.EventSequence == nil || *item.EventSequence != event.Sequence || item.Title != "Run a Workspace command" {
		t.Fatalf("tool activity lost its identity, status, or evidence state: %+v", item)
	}
	encodedPage, err := json.Marshal(page)
	if err != nil || bytes.Contains(encodedPage, []byte("DO_NOT_EXPOSE_RAW_TOOL_ARGUMENT")) ||
		bytes.Contains(encodedPage, []byte("DO_NOT_EXPOSE_RAW_TOOL_OUTPUT")) ||
		bytes.Contains(encodedPage, []byte("DO_NOT_EXPOSE_PRIVATE_STEP_SUMMARY")) ||
		bytes.Contains(encodedPage, []byte("DO_NOT_EXPOSE_PRIVATE_REASONING")) {
		t.Fatalf("tool event leaked raw or private content: %s err=%v", encodedPage, err)
	}

	beforeDetailRead := store.stepDetailReadCalls
	content, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, item.ID, "")
	if err != nil || content.Completeness != "complete" || content.Content == nil || store.stepDetailReadCalls != beforeDetailRead+1 ||
		store.stepDetailConfirmCalls != 1 {
		t.Fatalf("read authorized tool detail: page=%+v detail_reads=%d confirmations=%d err=%v",
			content, store.stepDetailReadCalls, store.stepDetailConfirmCalls, err)
	}
	if !strings.Contains(*content.Content, `"output_capture_state":"not_recorded"`) ||
		!strings.Contains(*content.Content, "The command completed successfully.") ||
		strings.Contains(*content.Content, "DO_NOT_EXPOSE_RAW_TOOL_ARGUMENT") ||
		strings.Contains(*content.Content, "DO_NOT_EXPOSE_RAW_TOOL_OUTPUT") ||
		strings.Contains(*content.Content, "DO_NOT_EXPOSE_PRIVATE_REASONING") {
		t.Fatalf("saved detail did not remain bounded or capture absence was hidden: %s", *content.Content)
	}
}

func TestTaskActivityMarksToolFailureUnknownMissingExpiredAndTruncatedEvidence(t *testing.T) {
	t.Run("failed operation without saved detail", func(t *testing.T) {
		const sessionID, stepID, callID = "session_root", "s1234567", "call_123456"
		details, _, event := taskActivityStepFixture(t, sessionID, stepID, callID, cloudDSHWebSearchToolName, task.StepFailed, "not_recorded")
		service, _, _ := newTaskActivityRecordsService(t, details, []task.Event{event}, nil)
		page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			TaskActivityRequest{AgentID: sessionID})
		if err != nil || len(page.Items) != 1 || page.Items[0].Status != string(task.StepFailed) ||
			page.Items[0].EvidenceState != "not_recorded" || page.Items[0].ContentState != "not_recorded" ||
			page.Items[0].Preview == nil || !strings.Contains(*page.Items[0].Preview, "failed") {
			t.Fatalf("failed operation was misreported: page=%+v err=%v", page, err)
		}
		content, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, page.Items[0].ID, "")
		if err != nil || content.Completeness != "not_recorded" || content.Content != nil {
			t.Fatalf("missing detail was not marked unavailable: page=%+v err=%v", content, err)
		}
	})

	t.Run("unknown operation never exposes its result", func(t *testing.T) {
		const sessionID, stepID, callID = "session_root", "s1234567", "call_123456"
		details, step, event := taskActivityStepFixture(t, sessionID, stepID, callID, cloudDSHWebSearchToolName, task.StepUnknown, "available")
		service, store, sealer := newTaskActivityRecordsService(t, details, []task.Event{event}, nil)
		if err := service.SetTaskStepDetailSealer(sealer); err != nil {
			t.Fatal(err)
		}
		store.stepDetails = map[string]TaskStepDetailRecord{stepID: taskActivityStepDetailRecord(t, sealer, details, step, event.Sequence, false)}
		page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			TaskActivityRequest{AgentID: sessionID})
		if err != nil || len(page.Items) != 1 || page.Items[0].Status != string(task.StepUnknown) || page.Items[0].EvidenceState != "unknown" {
			t.Fatalf("unknown operation status was lost: page=%+v err=%v", page, err)
		}
		content, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, page.Items[0].ID, "")
		if err != nil || content.Completeness != "unavailable" || content.Content != nil || store.stepDetailReadCalls != 0 {
			t.Fatalf("unknown operation detail was read or exposed: page=%+v detail_reads=%d err=%v", content, store.stepDetailReadCalls, err)
		}
	})

	t.Run("expired detail", func(t *testing.T) {
		const sessionID, stepID, callID = "session_root", "s1234567", "call_123456"
		details, _, event := taskActivityStepFixture(t, sessionID, stepID, callID, cloudDSHWebSearchToolName, task.StepSucceeded, "expired")
		service, _, _ := newTaskActivityRecordsService(t, details, []task.Event{event}, nil)
		page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			TaskActivityRequest{AgentID: sessionID})
		if err != nil || len(page.Items) != 1 || page.Items[0].EvidenceState != "expired" {
			t.Fatalf("expired detail state was lost: page=%+v err=%v", page, err)
		}
		content, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, page.Items[0].ID, "")
		if err != nil || content.Completeness != "expired" || content.Content != nil {
			t.Fatalf("expired detail was not explicitly unavailable: page=%+v err=%v", content, err)
		}
	})

	t.Run("truncated saved detail", func(t *testing.T) {
		const sessionID, stepID, callID = "session_root", "s1234567", "call_123456"
		details, step, event := taskActivityStepFixture(t, sessionID, stepID, callID, cloudDSHWebSearchToolName, task.StepSucceeded, "available")
		service, store, sealer := newTaskActivityRecordsService(t, details, []task.Event{event}, nil)
		if err := service.SetTaskStepDetailSealer(sealer); err != nil {
			t.Fatal(err)
		}
		store.stepDetails = map[string]TaskStepDetailRecord{stepID: taskActivityStepDetailRecord(t, sealer, details, step, event.Sequence, true)}
		page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			TaskActivityRequest{AgentID: sessionID})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("read truncated tool activity: page=%+v err=%v", page, err)
		}
		content, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, page.Items[0].ID, "")
		if err != nil || content.Completeness != "truncated" || content.Content == nil || !strings.Contains(*content.Content, `"truncated":true`) {
			t.Fatalf("truncated saved detail was not identified: page=%+v err=%v", content, err)
		}
	})
}

func TestTaskActivityToolDetailIsNotReadAfterTaskPermissionRevocation(t *testing.T) {
	const sessionID, stepID, callID = "session_root", "s1234567", "call_123456"
	details, step, event := taskActivityStepFixture(t, sessionID, stepID, callID, cloudDSHWebSearchToolName, task.StepSucceeded, "available")
	authorizer := &taskAuthorizerStub{}
	service, store, sealer := newTaskActivityRecordsService(t, details, []task.Event{event}, authorizer)
	if err := service.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	store.stepDetails = map[string]TaskStepDetailRecord{stepID: taskActivityStepDetailRecord(t, sealer, details, step, event.Sequence, false)}
	page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("read authorized tool activity: page=%+v err=%v", page, err)
	}
	authorizer.err = domain.NewError(domain.CodeForbidden, "task access revoked")
	content, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, page.Items[0].ID, "")
	code := domain.CodeOf(err)
	if (code != domain.CodeForbidden && code != domain.CodeNotFound) || content.Content != nil || store.stepDetailReadCalls != 0 {
		t.Fatalf("revoked activity content reached saved detail: page=%+v detail_reads=%d err=%v", content, store.stepDetailReadCalls, err)
	}
}

func taskActivityStepFixture(t *testing.T, agentID, stepID, callID, toolName string, status task.StepStatus,
	detailState string) (TaskDetails, task.Step, task.Event) {
	t.Helper()
	revision := int64(3)
	details := taskActivityDetails(agentID)
	details.Task.EventSequence = 1
	details.Task.CurrentRevision = &revision
	details.Task.Authorization.Version = 1
	step := task.Step{ID: stepID, TaskID: details.Task.ID, Sequence: 4, Attempt: 1, Kind: "tool", Status: status,
		Title: "DO_NOT_EXPOSE_PRIVATE_STEP_TITLE", Summary: "DO_NOT_EXPOSE_PRIVATE_STEP_SUMMARY", AgentSessionID: agentID,
		TaskRevision: &revision, ToolCallKey: callID, ToolName: toolName, RequestDigest: bytes.Repeat([]byte{0x3a}, sha256.Size),
		Phase: "execute", DetailState: detailState}
	details.Steps = []task.Step{step}
	payload, err := agentStepEvent(step, task.Usage{}, map[string]any{"tool": toolName, "call_id": callID,
		"arguments": "DO_NOT_EXPOSE_RAW_TOOL_ARGUMENT", "output": "DO_NOT_EXPOSE_RAW_TOOL_OUTPUT",
		"reasoning": "DO_NOT_EXPOSE_PRIVATE_REASONING"})
	if err != nil {
		t.Fatal(err)
	}
	event := task.Event{TaskID: details.Task.ID, Sequence: 1, Type: "task.step", Payload: payload,
		CreatedAt: time.Date(2026, 11, 27, 1, 2, 3, 0, time.UTC)}
	return details, step, event
}

func taskActivityStepDetailRecord(t *testing.T, sealer *Sealer, details TaskDetails, step task.Step,
	eventSequence int64, truncated bool) TaskStepDetailRecord {
	t.Helper()
	const input = "Search query: public source."
	document := TaskStepDetailDocument{Object: "Search public sources", Input: input, Result: "The command completed successfully."}
	ciphertext, digest, size, err := sealTaskStepDetail(sealer, details.Task.OwnerID, details.Task.ID, step.ID,
		*step.TaskRevision, document)
	if err != nil {
		t.Fatal(err)
	}
	return TaskStepDetailRecord{TaskID: details.Task.ID, OwnerID: details.Task.OwnerID, StepID: step.ID,
		TaskRevision: *step.TaskRevision, EventSequence: eventSequence, Ciphertext: ciphertext, SHA256: digest,
		SizeBytes: size, Truncated: truncated, ToolStatus: step.Status, ToolName: step.ToolName, ToolCallKey: step.ToolCallKey}
}

func TestTaskActivityHistoryAndAfterCursorsAreBoundAndStable(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	service, store, sealer := newTaskActivityRecordsService(t, details, nil, nil)
	content := make([]map[string]string, 10)
	for index := range content {
		content[index] = map[string]string{"type": "text", "text": fmt.Sprintf("message-%02d", index)}
	}
	payload := taskActivityCheckpointPayload(t, sessionID, []map[string]any{taskActivityMessageEvent(0, 1, content)})
	saveTaskActivityCheckpoint(t, store, sealer, sessionID, payload)

	first, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID, TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(first.Items) != 8 || first.NextCursor == nil {
		t.Fatalf("first activity page: count=%d next=%v err=%v", len(first.Items), first.NextCursor != nil, err)
	}
	second, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID, Cursor: *first.NextCursor})
	if err != nil || len(second.Items) != 2 {
		t.Fatalf("history continuation: count=%d err=%v", len(second.Items), err)
	}
	seen := map[string]bool{}
	for _, item := range append(first.Items, second.Items...) {
		seen[item.ID] = true
	}
	if len(seen) != 10 {
		t.Fatalf("history pagination duplicated or omitted records: unique=%d", len(seen))
	}
	if _, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{Scope: "unassigned", AfterCursor: first.WatermarkCursor}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("cursor accepted under another scope: %v", err)
	}
	otherActor := taskTestPrincipal()
	otherActor.UserID = "u7654321"
	if _, err := service.GetTaskActivityPage(context.Background(), otherActor, details.Task.ID,
		TaskActivityRequest{AgentID: sessionID, AfterCursor: first.WatermarkCursor}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("cursor accepted under another actor: %v", err)
	}

	updated := []map[string]any{taskActivityMessageEvent(0, 1, content),
		taskActivityMessageEvent(1, 2, []map[string]string{{"type": "text", "text": "new after watermark"}})}
	saveTaskActivityCheckpoint(t, store, sealer, sessionID, taskActivityCheckpointPayload(t, sessionID, updated))
	store.details.Task.EventSequence = 0
	after, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID, AfterCursor: first.WatermarkCursor})
	if err != nil || len(after.Items) != 1 || after.Items[0].Preview == nil || *after.Items[0].Preview != "new after watermark" || after.HasMoreAfter {
		t.Fatalf("incremental activity page: page=%+v err=%v", after, err)
	}
}

func TestTaskActivityContentPagingIsUTF8SafeAndBounded(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	service, store, sealer := newTaskActivityRecordsService(t, details, nil, nil)
	long := strings.Repeat("界", 13_000)
	payload := taskActivityCheckpointPayload(t, sessionID, []map[string]any{
		taskActivityMessageEvent(0, 1, []map[string]string{{"type": "text", "text": long}}),
	})
	saveTaskActivityCheckpoint(t, store, sealer, sessionID, payload)
	page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("read initial activity: count=%d err=%v", len(page.Items), err)
	}
	var cursor string
	var rebuilt strings.Builder
	for index := 0; index < 4; index++ {
		chunk, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, page.Items[0].ID, cursor)
		if err != nil || chunk.Content == nil {
			t.Fatalf("read UTF-8 content segment %d: page=%+v err=%v", index, chunk, err)
		}
		encoded, _ := json.Marshal(chunk)
		if len(encoded) > taskActivityPageBytes || !utf8.ValidString(*chunk.Content) {
			t.Fatalf("content response is invalid or too large: bytes=%d", len(encoded))
		}
		rebuilt.WriteString(*chunk.Content)
		if chunk.NextCursor == nil {
			break
		}
		cursor = *chunk.NextCursor
	}
	if rebuilt.String() != long {
		t.Fatalf("UTF-8 pagination changed or truncated content: got %d bytes want %d", rebuilt.Len(), len(long))
	}
}

func taskActivityPlanPayload(t *testing.T, plan task.Plan, sessionID, callID string) []byte {
	t.Helper()
	commit := CloudDSHTaskPlanCommit{TaskID: "q1234567", OwnerID: "u1234567", AgentSessionID: sessionID,
		AuthorizationVersion: 3, CallID: callID, Plan: plan}
	commit.FingerprintSHA256 = cloudDSHTaskPlanFingerprint(commit)
	event := cloudDSHTaskPlanEvent{StepID: "step_plan", Sequence: 42, TaskRevision: plan.TaskRevision,
		PlanRevision: plan.Revision, Plan: plan}
	event.Detail.Tool = cloudDSHTaskPlanToolName
	event.Detail.CallID = commit.CallID
	event.Detail.AgentSessionID = commit.AgentSessionID
	event.Detail.AuthorizationVersion = commit.AuthorizationVersion
	event.Detail.FingerprintSHA256 = commit.FingerprintSHA256
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestTaskActivityProjectsOnlyReceiptValidatedPlanVersions(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	firstPlan := task.Plan{TaskRevision: 2, Revision: 1, Goal: "collect sources", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "sources", Title: "Collect sources", Status: task.PlanStepPending}}}
	secondPlan := firstPlan
	secondPlan.TaskRevision, secondPlan.Revision, secondPlan.Goal = 3, 2, "verify sources"
	created := time.Date(2026, 11, 27, 1, 2, 3, 0, time.UTC)
	validOne := task.Event{TaskID: details.Task.ID, Sequence: 1, Type: "task.plan",
		Payload: taskActivityPlanPayload(t, firstPlan, sessionID, "call-plan-1"), CreatedAt: created}
	validTwo := task.Event{TaskID: details.Task.ID, Sequence: 2, Type: "task.plan",
		Payload: taskActivityPlanPayload(t, secondPlan, sessionID, "call-plan-2"), CreatedAt: created.Add(time.Second)}
	invalidPayload := append([]byte(nil), validTwo.Payload...)
	invalidPayload = bytes.Replace(invalidPayload, []byte("verify sources"), []byte("DO_NOT_EXPOSE_PLAN_PAYLOAD"), 1)
	invalid := task.Event{TaskID: details.Task.ID, Sequence: 3, Type: "task.plan", Payload: invalidPayload, CreatedAt: created.Add(2 * time.Second)}
	details.Task.EventSequence = 3
	service, _, _ := newTaskActivityRecordsService(t, details, []task.Event{validOne, validTwo, invalid}, nil)
	page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil {
		t.Fatalf("read plan activity: %v", err)
	}
	planCount, unavailableCount := 0, 0
	var secondID string
	for _, item := range page.Items {
		switch item.Type {
		case "plan":
			planCount++
			if item.TaskVersion != nil && *item.TaskVersion == 3 {
				secondID = item.ID
			}
		case "unavailable":
			unavailableCount++
		}
	}
	encoded, _ := json.Marshal(page)
	if planCount != 2 || unavailableCount != 1 || secondID == "" || bytes.Contains(encoded, []byte("DO_NOT_EXPOSE_PLAN_PAYLOAD")) {
		t.Fatalf("unexpected plan projection or payload leak: page=%s", encoded)
	}
	content, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, secondID, "")
	if err != nil || content.Content == nil || !strings.Contains(*content.Content, "verify sources") || content.Source != "task_events" {
		t.Fatalf("read validated historical plan detail: page=%+v err=%v", content, err)
	}
}

func TestTaskActivityPlanHistoryStartsAtNewestAndPagesOlderVersions(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	details.Task.EventSequence = 10
	created := time.Date(2026, 11, 27, 1, 2, 3, 0, time.UTC)
	events := make([]task.Event, 0, 10)
	for index := 1; index <= 10; index++ {
		plan := task.Plan{TaskRevision: int64(index), Revision: int64(index), Goal: fmt.Sprintf("goal version %02d", index),
			CostEstimateState: "unknown", Steps: []task.PlanStep{{ID: "sources", Title: "Collect sources", Status: task.PlanStepPending}}}
		events = append(events, task.Event{TaskID: details.Task.ID, Sequence: int64(index), Type: "task.plan",
			Payload: taskActivityPlanPayload(t, plan, sessionID, fmt.Sprintf("call-plan-%02d", index)), CreatedAt: created.Add(time.Duration(index) * time.Second)})
	}
	service, _, _ := newTaskActivityRecordsService(t, details, events, nil)
	first, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(first.Items) != 8 || first.NextCursor == nil {
		t.Fatalf("latest plan activity page: count=%d next=%v err=%v", len(first.Items), first.NextCursor != nil, err)
	}
	if first.Items[0].TaskVersion == nil || *first.Items[0].TaskVersion != 3 ||
		first.Items[len(first.Items)-1].TaskVersion == nil || *first.Items[len(first.Items)-1].TaskVersion != 10 {
		t.Fatalf("initial plan page did not contain the newest versions: %+v", first.Items)
	}
	second, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID, Cursor: *first.NextCursor})
	if err != nil || len(second.Items) != 2 || second.NextCursor != nil ||
		second.Items[0].TaskVersion == nil || *second.Items[0].TaskVersion != 1 ||
		second.Items[1].TaskVersion == nil || *second.Items[1].TaskVersion != 2 {
		t.Fatalf("older plan history page: page=%+v err=%v", second, err)
	}
}

func TestTaskActivityRejectsReadRestrictedTasks(t *testing.T) {
	t.Run("initially restricted", func(t *testing.T) {
		const sessionID = "session_root"
		details := taskActivityDetails(sessionID)
		details.Task.Status = task.StatusCancelled
		authorizer := &taskAuthorizerStub{err: domain.NewError(domain.CodeForbidden, "permission revoked")}
		service, store, sealer := newTaskActivityRecordsService(t, details, nil, authorizer)
		saveTaskActivityCheckpoint(t, store, sealer, sessionID,
			taskActivityCheckpointPayload(t, sessionID, []map[string]any{taskActivityMessageEvent(0, 1,
				[]map[string]string{{"type": "text", "text": "must not be read"}})}))
		if _, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			TaskActivityRequest{AgentID: sessionID}); domain.CodeOf(err) != domain.CodeForbidden {
			t.Fatalf("read-restricted activity was not denied: %v", err)
		}
		if store.checkpointPageReadCalls != 0 || store.taskEventPageReadCalls != 0 {
			t.Fatalf("read-restricted activity reached protected stores: checkpoint_reads=%d event_reads=%d",
				store.checkpointPageReadCalls, store.taskEventPageReadCalls)
		}
	})

	t.Run("permission revoked between pages", func(t *testing.T) {
		const sessionID = "session_root"
		details := taskActivityDetails(sessionID)
		details.Task.Status = task.StatusCancelled
		authorizer := &taskAuthorizerStub{}
		service, store, sealer := newTaskActivityRecordsService(t, details, nil, authorizer)
		content := make([]map[string]string, 10)
		largeContent := strings.Repeat("界", 13_000) + "DO_NOT_READ_AFTER_REVOKE"
		content[0] = map[string]string{"type": "text", "text": largeContent}
		for index := 1; index < len(content); index++ {
			text := fmt.Sprintf("message-%02d", index)
			if index == len(content)-1 {
				text = largeContent
			}
			content[index] = map[string]string{"type": "text", "text": text}
		}
		saveTaskActivityCheckpoint(t, store, sealer, sessionID,
			taskActivityCheckpointPayload(t, sessionID, []map[string]any{taskActivityMessageEvent(0, 1, content)}))

		first, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			TaskActivityRequest{AgentID: sessionID})
		if err != nil || len(first.Items) != 8 || first.NextCursor == nil {
			t.Fatalf("authorized first activity page: count=%d has_next=%t err=%v",
				len(first.Items), first.NextCursor != nil, err)
		}
		var contentRecordID, contentCursor string
		for _, item := range first.Items {
			firstContent, contentErr := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID,
				item.ID, "")
			if contentErr != nil {
				t.Fatalf("authorized first content page for %s: %v", item.ID, contentErr)
			}
			if firstContent.NextCursor == nil {
				continue
			}
			if firstContent.Content == nil || strings.Contains(*firstContent.Content, "DO_NOT_READ_AFTER_REVOKE") {
				t.Fatalf("first content page exposed invalid or later-page content: %+v", firstContent)
			}
			contentRecordID, contentCursor = item.ID, *firstContent.NextCursor
			break
		}
		if contentRecordID == "" {
			t.Fatal("authorized content read did not return a continuation cursor")
		}

		checkpointReadsBeforeRevoke := store.checkpointPageReadCalls
		eventReadsBeforeRevoke := store.taskEventPageReadCalls
		authorizerCallsBeforeRevoke := authorizer.calls
		authorizer.err = domain.NewError(domain.CodeForbidden, "permission revoked")

		activityPage, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			TaskActivityRequest{AgentID: sessionID, Cursor: *first.NextCursor})
		if domain.CodeOf(err) != domain.CodeForbidden || len(activityPage.Items) != 0 {
			t.Fatalf("activity continuation after revocation was not denied before returning records: page=%+v err=%v",
				activityPage, err)
		}
		contentPage, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID,
			contentRecordID, contentCursor)
		if domain.CodeOf(err) != domain.CodeForbidden || contentPage.Content != nil {
			t.Fatalf("content continuation after revocation was not denied before returning content: page=%+v err=%v",
				contentPage, err)
		}
		if authorizer.calls != authorizerCallsBeforeRevoke+2 {
			t.Fatalf("each continuation must reauthorize the Task: calls_before=%d calls_after=%d",
				authorizerCallsBeforeRevoke, authorizer.calls)
		}
		if store.checkpointPageReadCalls != checkpointReadsBeforeRevoke || store.taskEventPageReadCalls != eventReadsBeforeRevoke {
			t.Fatalf("revoked continuation reached checkpoint/event content stores: checkpoint_reads=%d/%d event_reads=%d/%d",
				checkpointReadsBeforeRevoke, store.checkpointPageReadCalls,
				eventReadsBeforeRevoke, store.taskEventPageReadCalls)
		}
	})
}

func TestTaskActivityDistinguishesEmptyCheckpointFromSequenceZero(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	service, store, sealer := newTaskActivityRecordsService(t, details, nil, nil)
	empty, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(empty.Watermarks) != 2 || empty.Watermarks[0].Source != "agent_checkpoint" ||
		empty.Watermarks[0].Sequence != -1 || empty.Watermarks[1].Source != "task_events" || empty.Watermarks[1].Sequence != 0 {
		t.Fatalf("empty-source watermarks: page=%+v err=%v", empty, err)
	}

	payload := taskActivityCheckpointPayload(t, sessionID, []map[string]any{
		taskActivityMessageEvent(0, 1, []map[string]string{{"type": "text", "text": "sequence zero is a real event"}}),
	})
	saveTaskActivityCheckpoint(t, store, sealer, sessionID, payload)
	withSequenceZero, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(withSequenceZero.Items) != 1 || withSequenceZero.Items[0].EventSequence == nil ||
		*withSequenceZero.Items[0].EventSequence != 0 || withSequenceZero.Watermarks[0].Sequence != 0 {
		t.Fatalf("sequence zero was mistaken for an empty checkpoint: page=%+v err=%v", withSequenceZero, err)
	}
}

func TestTaskActivityUnknownRecordIsUnavailable(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	service, _, _ := newTaskActivityRecordsService(t, details, nil, nil)
	page, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, "invalid", "")
	if err != nil || page.Completeness != "unavailable" || page.Content != nil {
		t.Fatalf("unknown record identity should not disclose content: page=%+v err=%v", page, err)
	}
}
