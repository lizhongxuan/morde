package app

import (
	"context"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type cloudDSHTaskActivityReaderFake struct {
	details         map[string]TaskDetails
	deniedOnGet     map[string]int
	getCalls        map[string]int
	listPage        TaskPage
	activityPage    TaskActivityPage
	contentPage     TaskActivityContentPage
	activityCalls   int
	contentCalls    int
	listCalls       int
	lastActivityReq TaskActivityRequest
}

func (f *cloudDSHTaskActivityReaderFake) Get(_ context.Context, _ identity.Principal, taskID string) (TaskDetails, error) {
	if f.getCalls == nil {
		f.getCalls = make(map[string]int)
	}
	f.getCalls[taskID]++
	if deniedAt := f.deniedOnGet[taskID]; deniedAt > 0 && f.getCalls[taskID] >= deniedAt {
		return TaskDetails{}, domain.NewError(domain.CodeForbidden, "access revoked")
	}
	value, ok := f.details[taskID]
	if !ok {
		return TaskDetails{}, domain.NewError(domain.CodeNotFound, "task not found")
	}
	return value, nil
}

func (f *cloudDSHTaskActivityReaderFake) ListConversationTasks(_ context.Context, _ identity.Principal, _, _ string,
	_ ConversationTaskView, _ PageRequest) (TaskPage, error) {
	f.listCalls++
	return f.listPage, nil
}

func (f *cloudDSHTaskActivityReaderFake) GetTaskActivityPage(_ context.Context, _ identity.Principal, _ string,
	request TaskActivityRequest) (TaskActivityPage, error) {
	f.activityCalls++
	f.lastActivityReq = request
	return f.activityPage, nil
}

func (f *cloudDSHTaskActivityReaderFake) GetTaskActivityContentPage(_ context.Context, _ identity.Principal, _, _, _ string) (TaskActivityContentPage, error) {
	f.contentCalls++
	return f.contentPage, nil
}

func newCloudDSHTaskActivityToolTestFixture(t *testing.T) (*CloudDSHToolBroker, *cloudDSHTaskActivityReaderFake, identity.Principal, task.Task) {
	t.Helper()
	revision := int64(4)
	current := task.Task{ID: "t1234567", OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		ExecutionLocation: "server", Status: task.StatusRunning, Objective: "Current Task", CurrentRevision: &revision,
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t7654321", Version: 3}}
	principal, ok := cloudDSHTaskActivityPrincipal(current)
	if !ok {
		t.Fatal("test Task did not produce a Task activity principal")
	}
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	reader := &cloudDSHTaskActivityReaderFake{details: map[string]TaskDetails{
		current.ID: {Task: current},
	}, deniedOnGet: make(map[string]int)}
	broker := &CloudDSHToolBroker{taskActivityReader: reader, stepDetailSealer: sealer}
	return broker, reader, principal, current
}

func cloudDSHTaskActivityTask(id, ownerID, conversationID, objective string, revision int64) task.Task {
	return task.Task{ID: id, OwnerID: ownerID, InitiatorID: ownerID, ConversationID: conversationID,
		ExecutionLocation: "server", Status: task.StatusCompleted, Objective: objective, CurrentRevision: &revision,
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t7654321", Version: 1}}
}

func cloudDSHActivityRecordID(t *testing.T, value taskActivityRecordIdentity) string {
	t.Helper()
	id, ok := encodeTaskActivityRecordID(value)
	if !ok {
		t.Fatal("could not encode test activity record ID")
	}
	return id
}

func TestCloudDSHTaskActivityToolIsNotExposedWithoutReaderOrWithRestrictedTask(t *testing.T) {
	broker, reader, _, current := newCloudDSHTaskActivityToolTestFixture(t)
	withoutReader := *broker
	withoutReader.taskActivityReader = nil
	if _, ok := withoutReader.taskActivityToolDefinition(context.Background(), current); ok {
		t.Fatal("Task activity tool was exposed without an activity reader")
	}
	reader.details[current.ID] = TaskDetails{Task: current, ReadRestricted: true}
	if _, ok := broker.taskActivityToolDefinition(context.Background(), current); ok {
		t.Fatal("Task activity tool was exposed for a ReadRestricted Task")
	}
}

func TestCloudDSHTaskActivityCandidatesDoNotChoosePriorTask(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	prior := cloudDSHTaskActivityTask("t7654321", current.OwnerID, current.ConversationID, "Prior Task", 2)
	otherConversation := cloudDSHTaskActivityTask("t2468135", current.OwnerID, "c7654321", "Different conversation", 1)
	reader.details[prior.ID] = TaskDetails{Task: prior}
	reader.details[otherConversation.ID] = TaskDetails{Task: otherConversation}
	reader.listPage = TaskPage{Items: []task.Task{prior, otherConversation}}
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{Action: "candidates"})
	if err != nil {
		t.Fatal(err)
	}
	if !response.SelectionRequired || len(response.Candidates) != 2 || response.Candidates[0].TaskID != current.ID ||
		response.Candidates[1].TaskID != prior.ID || reader.activityCalls != 0 || len(response.Activities) != 0 {
		t.Fatalf("candidate response selected activity or escaped its conversation: %+v", response)
	}
	if reader.listCalls != 1 {
		t.Fatalf("candidate listing calls=%d, want one", reader.listCalls)
	}
}

func TestCloudDSHTaskActivityTargetIsolationAndRevocation(t *testing.T) {
	t.Run("cross conversation rejected", func(t *testing.T) {
		broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
		other := cloudDSHTaskActivityTask("t7654321", current.OwnerID, "c7654321", "Other Task", 1)
		reader.details[other.ID] = TaskDetails{Task: other}
		_, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
			Action: "activities", TaskID: other.ID, Scope: "unassigned"})
		if domain.CodeOf(err) != domain.CodeForbidden || reader.activityCalls != 0 {
			t.Fatalf("cross-conversation Task read error=%v activity_calls=%d", err, reader.activityCalls)
		}
	})
	t.Run("revocation after page read fails closed", func(t *testing.T) {
		broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
		prior := cloudDSHTaskActivityTask("t7654321", current.OwnerID, current.ConversationID, "Prior Task", 2)
		reader.details[prior.ID] = TaskDetails{Task: prior}
		reader.deniedOnGet[prior.ID] = 2
		reader.activityPage = TaskActivityPage{TaskID: prior.ID, Scope: "unassigned", Items: []TaskActivityRecord{}}
		_, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
			Action: "activities", TaskID: prior.ID, Scope: "unassigned"})
		if domain.CodeOf(err) != domain.CodeForbidden || reader.activityCalls != 1 {
			t.Fatalf("revoked Task read error=%v activity_calls=%d", err, reader.activityCalls)
		}
	})
}

func TestCloudDSHTaskActivityOldRevisionIsRejectedBeforeRead(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	oldRevision := *current.CurrentRevision - 1
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "activities", TaskID: current.ID, TaskRevision: &oldRevision, Scope: "unassigned"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status != "rejected" || response.Reason != "historical_revision_filter_unavailable" || !response.Incomplete || reader.activityCalls != 0 {
		t.Fatalf("old Task revision response=%+v activity_calls=%d", response, reader.activityCalls)
	}
}

func TestCloudDSHTaskActivityInvalidCursorIsExplicitlyIncomplete(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "activities", Scope: "unassigned", ActivityCursor: "not-a-sealed-cursor"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status != "incomplete" || !response.Incomplete || len(response.Gaps) != 1 || response.Gaps[0] != "invalid_activity_cursor" || reader.activityCalls != 0 {
		t.Fatalf("invalid cursor response=%+v activity_calls=%d", response, reader.activityCalls)
	}
}

func TestCloudDSHTaskActivityPageFiltersRevisionAndReportsContinuation(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	oldRevision := *current.CurrentRevision - 1
	reader.activityPage = TaskActivityPage{TaskID: current.ID, Scope: "unassigned", Items: []TaskActivityRecord{
		{ID: "current-record", TaskVersion: current.CurrentRevision, Type: "tool_operation", Title: "Search public sources", Preview: textPointer("search performed"), Status: "completed", ContentState: "available"},
		{ID: "old-record", TaskVersion: &oldRevision, Type: "tool_operation", Title: "Older search", ContentState: "available"},
		{ID: "filtered-record", TaskVersion: current.CurrentRevision, Type: "tool_operation", Title: "Write file", ContentState: "available"},
	}, NextCursor: stringPointer("sealed-history-next")}
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "activities", Scope: "unassigned", Keyword: "search"})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Activities) != 1 || response.Activities[0].ID != "current-record" || !response.Incomplete ||
		len(response.Gaps) == 0 || response.NextCursor == "" || reader.lastActivityReq.Scope != "unassigned" {
		t.Fatalf("filtered activity response=%+v request=%+v", response, reader.lastActivityReq)
	}
	if _, ok := broker.openTaskActivityToolCursor(response.NextCursor, current, current,
		[]string{"activity_history"}, "unassigned", "", "search", ""); !ok {
		t.Fatal("activity continuation cursor was not bound to the target Task query")
	}
}

func TestCloudDSHTaskActivityContentVerifiesTaskVersionAndBoundsTruncatedResult(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: current.ID, Source: "checkpoint", AgentID: "agent-1",
		Sequence: 5, Index: 0, Type: "assistant_message"}
	recordID := cloudDSHActivityRecordID(t, identityValue)
	reader.activityPage = TaskActivityPage{TaskID: current.ID, Scope: "agent", AgentID: stringPointer("agent-1"), Items: []TaskActivityRecord{
		{ID: recordID, TaskVersion: current.CurrentRevision, Type: "assistant_message", ContentState: "available"},
	}}
	content := strings.Repeat("x", maxAgentToolOutputBytes+1024)
	serviceCursor := "service-content-next"
	reader.contentPage = TaskActivityContentPage{ID: recordID, Source: "agent_checkpoint", Completeness: "partial", Content: &content, NextCursor: &serviceCursor}
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "content", RecordID: recordID})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := marshalBoundedCloudDSHTaskActivityResponse(&response)
	if err != nil {
		t.Fatal(err)
	}
	if !response.Incomplete || response.NextCursor == "" || len(encoded) > maxAgentToolOutputBytes ||
		!strings.Contains(strings.Join(response.Gaps, ","), "tool_result_truncated") || reader.contentCalls != 1 {
		t.Fatalf("truncated content response incomplete=%t next=%t size=%d gaps=%v calls=%d",
			response.Incomplete, response.NextCursor != "", len(encoded), response.Gaps, reader.contentCalls)
	}
	if response.Content == nil || response.Content.NextCursor != nil {
		t.Fatal("raw TaskService cursor escaped the tool's revision-bound cursor")
	}
	if _, ok := broker.openTaskActivityToolCursor(response.NextCursor, current, current,
		[]string{"content"}, "agent", "agent-1", "", recordID); !ok {
		t.Fatal("content continuation cursor was not bound to the record and Task revision")
	}
}

func TestCloudDSHTaskActivityInvalidContentCursorIsExplicitlyIncomplete(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: current.ID, Source: "checkpoint", AgentID: "agent-1",
		Sequence: 5, Index: 0, Type: "assistant_message"}
	recordID := cloudDSHActivityRecordID(t, identityValue)
	reader.activityPage = TaskActivityPage{TaskID: current.ID, Scope: "agent", AgentID: stringPointer("agent-1"), Items: []TaskActivityRecord{
		{ID: recordID, TaskVersion: current.CurrentRevision, Type: "assistant_message", ContentState: "available"},
	}}
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "content", RecordID: recordID, ContentCursor: "invalid-content-cursor"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status != "incomplete" || !response.Incomplete || len(response.Gaps) != 1 ||
		response.Gaps[0] != "invalid_content_cursor" || reader.contentCalls != 0 {
		t.Fatalf("invalid content cursor response=%+v content_calls=%d", response, reader.contentCalls)
	}
}

func TestCloudDSHTaskActivityToolOperationUsesSafeContentProjection(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: current.ID, Source: "task-step", AgentID: "agent-1",
		Sequence: 2, Type: "tool_operation", StepID: "s1234567", CallID: "call_read_1", TaskRevision: current.CurrentRevision}
	recordID := cloudDSHActivityRecordID(t, identityValue)
	reader.activityPage = TaskActivityPage{TaskID: current.ID, Scope: "agent", AgentID: stringPointer("agent-1"), Items: []TaskActivityRecord{
		{ID: recordID, TaskVersion: current.CurrentRevision, Type: "tool_operation", ContentState: "available"},
	}}
	safeProjection := `{"task_id":"t1234567","detail":{"input":"Read the requested source.","result":"The source was reviewed safely.","output_capture_state":"not_recorded"}}`
	reader.contentPage = TaskActivityContentPage{ID: recordID, Source: "task_events", Completeness: "complete", Content: &safeProjection}
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "content", RecordID: recordID})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status != "ok" || response.Content == nil || response.Content.Content == nil ||
		!strings.Contains(*response.Content.Content, "Read the requested source.") ||
		!strings.Contains(*response.Content.Content, "The source was reviewed safely.") ||
		!strings.Contains(*response.Content.Content, `"output_capture_state":"not_recorded"`) ||
		strings.Contains(*response.Content.Content, "DO_NOT_EXPOSE_RAW_TOOL_ARGUMENT") ||
		strings.Contains(*response.Content.Content, "DO_NOT_EXPOSE_RAW_TOOL_OUTPUT") ||
		strings.Contains(*response.Content.Content, "DO_NOT_EXPOSE_PRIVATE_REASONING") ||
		reader.contentCalls != 1 || reader.activityCalls != 1 {
		t.Fatalf("tool-operation safe detail response=%+v content_calls=%d activity_calls=%d", response, reader.contentCalls, reader.activityCalls)
	}
}

func TestCloudDSHTaskActivityMissingContentIsExplicitGap(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: current.ID, Source: "checkpoint", AgentID: "agent-1",
		Sequence: 6, Index: 0, Type: "reasoning_summary"}
	recordID := cloudDSHActivityRecordID(t, identityValue)
	reader.activityPage = TaskActivityPage{TaskID: current.ID, Scope: "agent", AgentID: stringPointer("agent-1"), Items: []TaskActivityRecord{
		{ID: recordID, TaskVersion: current.CurrentRevision, Type: "reasoning_summary", ContentState: "expired"},
	}}
	reader.contentPage = TaskActivityContentPage{ID: recordID, Source: "agent_checkpoint", Completeness: "expired"}
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "content", RecordID: recordID})
	if err != nil {
		t.Fatal(err)
	}
	if !response.Incomplete || response.Content == nil || response.Content.Completeness != "expired" ||
		len(response.Gaps) == 0 || !strings.Contains(strings.Join(response.Gaps, ","), "expired") {
		t.Fatalf("missing content response=%+v", response)
	}
}

func textPointer(value string) *string { return &value }
