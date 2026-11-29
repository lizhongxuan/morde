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
	"morde/server/internal/domain/task"
)

type taskActivityRecordsStore struct {
	*taskStoreStub
	checkpoint              *StoredAgentCheckpoint
	createdAt               time.Time
	checkpointPageReadCalls int
	taskEventPageReadCalls  int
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
			{"type": "reasoning", "text": "private reasoning remains a separate record"},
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
	if got["assistant_message"] == "" || got["reasoning"] == "" || got["reasoning_summary"] == "" {
		t.Fatalf("committed assistant content was not projected: %#v", page.Items)
	}
	if len(page.Items) != 3 || bytes.Contains(encoded, []byte("DO_NOT_EXPOSE_TOOL_ARGUMENT")) ||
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
