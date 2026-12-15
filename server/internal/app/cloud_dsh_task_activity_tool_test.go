package app

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type cloudDSHTaskActivityReaderFake struct {
	details            map[string]TaskDetails
	deniedOnGet        map[string]int
	getCalls           map[string]int
	listPage           TaskPage
	activityPage       TaskActivityPage
	activityPages      map[cloudDSHTaskActivityPageKey]TaskActivityPage
	contentPage        TaskActivityContentPage
	activityCalls      int
	contentCalls       int
	listCalls          int
	lastActivityTaskID string
	lastActivityReq    TaskActivityRequest
}

type cloudDSHTaskActivityPageKey struct {
	taskID  string
	scope   string
	agentID string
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

func (f *cloudDSHTaskActivityReaderFake) GetTaskActivityPage(_ context.Context, _ identity.Principal, taskID string,
	request TaskActivityRequest) (TaskActivityPage, error) {
	f.activityCalls++
	f.lastActivityTaskID = taskID
	f.lastActivityReq = request
	if page, ok := f.activityPages[cloudDSHTaskActivityPageKey{taskID: taskID, scope: request.Scope, agentID: request.AgentID}]; ok {
		return page, nil
	}
	return f.activityPage, nil
}

func (f *cloudDSHTaskActivityReaderFake) GetTaskActivityContentPage(_ context.Context, _ identity.Principal, _, _, _ string) (TaskActivityContentPage, error) {
	f.contentCalls++
	return f.contentPage, nil
}

func newCloudDSHTaskActivityToolTestFixture(t *testing.T) (*CloudDSHToolBroker, *cloudDSHTaskActivityReaderFake, identity.Principal, task.Task) {
	t.Helper()
	revision := int64(4)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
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

func cloudDSHTaskActivityAgent(id, parentID, role, displayName, status string, revision int64) TaskAgentExecution {
	return TaskAgentExecution{ID: id, ParentID: parentID, Role: role, DisplayName: displayName, Status: status, TaskRevision: revision}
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
	prior := cloudDSHTaskActivityTask("q7654321", current.OwnerID, current.ConversationID, "Prior Task", 2)
	otherConversation := cloudDSHTaskActivityTask("q2468135", current.OwnerID, "c7654321", "Different conversation", 1)
	mainAgent := cloudDSHTaskActivityAgent("agent_prior_main", "", "main", "Main Agent", "completed", 2)
	childAgent := cloudDSHTaskActivityAgent("agent_prior_worker", mainAgent.ID, "subagent", "Worker", "completed", 2)
	currentAgent := cloudDSHTaskActivityAgent("agent_current_main", "", "main", "Current Agent", "running", 4)
	reader.details[current.ID] = TaskDetails{Task: current, Agents: []TaskAgentExecution{currentAgent}}
	reader.details[prior.ID] = TaskDetails{Task: prior, Agents: []TaskAgentExecution{mainAgent, childAgent}}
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
	if len(response.Candidates[0].AgentLocators) != 1 || response.Candidates[0].AgentLocators[0].AgentID != currentAgent.ID ||
		response.Candidates[0].AgentLocators[0].Role != "main" || response.Candidates[0].AgentLocators[0].DisplayName != "Current Agent" ||
		response.Candidates[0].AgentLocators[0].Status != "running" {
		t.Fatalf("current Task main Agent locator missing or malformed: %+v", response.Candidates[0].AgentLocators)
	}
	priorLocators := response.Candidates[1].AgentLocators
	if len(priorLocators) != 2 || priorLocators[0].AgentID != mainAgent.ID || priorLocators[0].Role != "main" ||
		priorLocators[0].DisplayName != "Main Agent" || priorLocators[0].Status != "completed" ||
		priorLocators[1].AgentID != childAgent.ID || priorLocators[1].Role != "subagent" ||
		priorLocators[1].DisplayName != "Worker" || priorLocators[1].Status != "completed" {
		t.Fatalf("prior Task main/subagent locators missing or malformed: %+v", priorLocators)
	}
	if reader.listCalls != 1 {
		t.Fatalf("candidate listing calls=%d, want one", reader.listCalls)
	}
}

func TestCloudDSHTaskActivityCandidateLocatorsExcludeOldRevisionAgents(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	prior := cloudDSHTaskActivityTask("q7654321", current.OwnerID, current.ConversationID, "Prior Task", 2)
	mainAgent := cloudDSHTaskActivityAgent("agent_prior_main", "", "main", "Main Agent", "completed", 2)
	oldChildAgent := cloudDSHTaskActivityAgent("agent_old_worker", mainAgent.ID, "subagent", "Old Worker", "completed", 1)
	reader.details[prior.ID] = TaskDetails{Task: prior, Agents: []TaskAgentExecution{mainAgent, oldChildAgent}}
	reader.listPage = TaskPage{Items: []task.Task{prior}}

	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current,
		cloudDSHTaskActivityToolRequest{Action: "candidates"})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Candidates) != 2 || len(response.Candidates[1].AgentLocators) != 1 ||
		response.Candidates[1].AgentLocators[0].AgentID != mainAgent.ID ||
		!response.Incomplete || !strings.Contains(strings.Join(response.Gaps, ","), "candidate_agent_locator_unavailable") {
		t.Fatalf("old-revision Agent locator was exposed or missing activity gap: candidates=%+v incomplete=%t gaps=%v",
			response.Candidates, response.Incomplete, response.Gaps)
	}
	for _, locator := range response.Candidates[1].AgentLocators {
		if locator.AgentID == oldChildAgent.ID {
			t.Fatal("old-revision subagent locator was exposed")
		}
	}
}

func TestCloudDSHTaskActivityCandidateAgentLocatorsHaveExplicitLimit(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	prior := cloudDSHTaskActivityTask("q7654321", current.OwnerID, current.ConversationID, "Prior Task", 2)
	agents := make([]TaskAgentExecution, cloudDSHTaskActivityAgentLimit+3)
	for index := range agents {
		role := "subagent"
		parentID := "agent_main"
		if index == 0 {
			role, parentID = "main", ""
		}
		agents[index] = cloudDSHTaskActivityAgent(fmt.Sprintf("agent_%02d", index), parentID, role,
			fmt.Sprintf("Agent %02d", index), "completed", 2)
	}
	reader.details[prior.ID] = TaskDetails{Task: prior, Agents: agents}
	reader.listPage = TaskPage{Items: []task.Task{prior}}

	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current,
		cloudDSHTaskActivityToolRequest{Action: "candidates"})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Candidates) != 2 {
		t.Fatalf("candidate Task count=%d, want current and prior Task", len(response.Candidates))
	}
	locators := response.Candidates[1].AgentLocators
	if len(locators) != cloudDSHTaskActivityAgentLimit ||
		locators[0].Role != "main" || !response.Incomplete ||
		!strings.Contains(strings.Join(response.Gaps, ","), "candidate_agent_locator_limit") {
		t.Fatalf("candidate Agent locator bound/gap mismatch: candidates=%d locators=%d incomplete=%t gaps=%v",
			len(response.Candidates), len(locators), response.Incomplete, response.Gaps)
	}
}

func TestCloudDSHTaskActivitySchemaMatchesDomainTaskIDs(t *testing.T) {
	var parameters struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Pattern string   `json:"pattern"`
			Enum    []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(cloudDSHTaskActivityToolParameters), &parameters); err != nil {
		t.Fatalf("decode Task activity schema: %v", err)
	}
	pattern, err := regexp.Compile(parameters.Properties["task_id"].Pattern)
	if err != nil {
		t.Fatalf("compile Task ID schema pattern: %v", err)
	}
	if !domain.ValidTaskID("q1234567") || !pattern.MatchString("q1234567") ||
		domain.ValidTaskID("t1234567") || pattern.MatchString("t1234567") ||
		!validCloudDSHTaskActivityRequest(cloudDSHTaskActivityToolRequest{Action: "activities", TaskID: "q1234567", Scope: "unassigned"}) ||
		validCloudDSHTaskActivityRequest(cloudDSHTaskActivityToolRequest{Action: "activities", TaskID: "q1234567"}) ||
		validCloudDSHTaskActivityRequest(cloudDSHTaskActivityToolRequest{Action: "activities", TaskID: "t1234567", Scope: "unassigned"}) ||
		!validCloudDSHTaskActivityRequest(cloudDSHTaskActivityToolRequest{Action: "candidates", Scope: "not_applicable"}) ||
		!validCloudDSHTaskActivityRequest(cloudDSHTaskActivityToolRequest{Action: "candidates"}) ||
		!containsString(parameters.Required, "scope") || !containsString(parameters.Properties["scope"].Enum, "not_applicable") {
		t.Fatalf("Task ID/schema scope does not match the domain tool contract: task_id_pattern=%q required=%v scope_enum=%v",
			parameters.Properties["task_id"].Pattern, parameters.Required, parameters.Properties["scope"].Enum)
	}
}

func cloudDSHTaskActivityToolOperationRecord(t *testing.T, target task.Task, agentID, stepID, callID string,
	sequence int64) TaskActivityRecord {
	t.Helper()
	if target.CurrentRevision == nil {
		t.Fatal("test Task has no current revision")
	}
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: target.ID, Source: "task-step", AgentID: agentID,
		Sequence: sequence, Type: "tool_operation", StepID: stepID, CallID: callID, TaskRevision: target.CurrentRevision}
	return TaskActivityRecord{ID: cloudDSHActivityRecordID(t, identityValue), AgentID: stringPointer(agentID),
		TaskVersion: target.CurrentRevision, Type: "tool_operation", Title: "Review fixture", Status: "completed", ContentState: "available"}
}

func TestCloudDSHTaskActivityBrokerReadsExactAgentAndKeepsUnassignedSeparate(t *testing.T) {
	broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
	prior := cloudDSHTaskActivityTask("q7654321", current.OwnerID, current.ConversationID, "Prior Task", 2)
	mainAgent := cloudDSHTaskActivityAgent("agent_prior_main", "", "main", "Main Agent", "completed", 2)
	childAgent := cloudDSHTaskActivityAgent("agent_prior_worker", mainAgent.ID, "subagent", "Worker", "completed", 2)
	reader.details[prior.ID] = TaskDetails{Task: prior, Agents: []TaskAgentExecution{mainAgent, childAgent}}
	mainRecord := cloudDSHTaskActivityToolOperationRecord(t, prior, mainAgent.ID, "s1234567", "call_main_1", 1)
	childRecord := cloudDSHTaskActivityToolOperationRecord(t, prior, childAgent.ID, "s2345678", "call_child_1", 2)
	metadataMismatchRecord := childRecord
	metadataMismatchRecord.AgentID = stringPointer(mainAgent.ID)
	typeMismatchRecord := childRecord
	typeMismatchRecord.Type = "assistant_message"
	unassignedRecordID := cloudDSHActivityRecordID(t, taskActivityRecordIdentity{Version: 1, TaskID: prior.ID,
		Source: "task-plan", Sequence: 1, Type: "plan", TaskRevision: prior.CurrentRevision})
	unassignedRecord := TaskActivityRecord{ID: unassignedRecordID, TaskVersion: prior.CurrentRevision,
		Type: "plan", Title: "Task plan", Status: "completed", ContentState: "available"}
	reader.activityPages = map[cloudDSHTaskActivityPageKey]TaskActivityPage{
		{taskID: prior.ID, scope: "agent", agentID: childAgent.ID}: {TaskID: prior.ID, Scope: "agent",
			AgentID: stringPointer(childAgent.ID), Items: []TaskActivityRecord{mainRecord, childRecord, metadataMismatchRecord, typeMismatchRecord}},
		{taskID: prior.ID, scope: "unassigned"}: {TaskID: prior.ID, Scope: "unassigned",
			Items: []TaskActivityRecord{childRecord, unassignedRecord}},
	}

	selected, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "activities", TaskID: prior.ID, TaskRevision: prior.CurrentRevision, Scope: "agent", AgentID: childAgent.ID})
	if err != nil {
		t.Fatal(err)
	}
	if reader.lastActivityTaskID != prior.ID || reader.lastActivityReq.Scope != "agent" || reader.lastActivityReq.AgentID != childAgent.ID ||
		len(selected.Activities) != 1 || selected.Activities[0].ID != childRecord.ID ||
		!selected.Incomplete || !strings.Contains(strings.Join(selected.Gaps, ","), "activity_record_identity_mismatch") {
		t.Fatalf("Agent activity selection escaped the exact task/Agent scope: task_match=%t scope=%q activity_agent_match=%t records=%d incomplete=%t gaps=%v",
			reader.lastActivityTaskID == prior.ID, reader.lastActivityReq.Scope, reader.lastActivityReq.AgentID == childAgent.ID,
			len(selected.Activities), selected.Incomplete, selected.Gaps)
	}

	unassigned, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "activities", TaskID: prior.ID, TaskRevision: prior.CurrentRevision, Scope: "unassigned"})
	if err != nil {
		t.Fatal(err)
	}
	if reader.lastActivityTaskID != prior.ID || reader.lastActivityReq.Scope != "unassigned" || reader.lastActivityReq.AgentID != "" ||
		len(unassigned.Activities) != 1 || unassigned.Activities[0].ID != unassignedRecord.ID || unassigned.Activities[0].AgentID != nil ||
		!unassigned.Incomplete || !strings.Contains(strings.Join(unassigned.Gaps, ","), "activity_record_identity_mismatch") {
		t.Fatalf("unassigned activity included Agent-owned records: task_match=%t scope=%q agent_id_empty=%t records=%d incomplete=%t gaps=%v",
			reader.lastActivityTaskID == prior.ID, reader.lastActivityReq.Scope, reader.lastActivityReq.AgentID == "",
			len(unassigned.Activities), unassigned.Incomplete, unassigned.Gaps)
	}
}

func TestCloudDSHTaskActivityTargetIsolationAndRevocation(t *testing.T) {
	t.Run("cross conversation rejected", func(t *testing.T) {
		broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
		other := cloudDSHTaskActivityTask("q7654321", current.OwnerID, "c7654321", "Other Task", 1)
		reader.details[other.ID] = TaskDetails{Task: other}
		_, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
			Action: "activities", TaskID: other.ID, Scope: "unassigned"})
		if domain.CodeOf(err) != domain.CodeForbidden || reader.activityCalls != 0 {
			t.Fatalf("cross-conversation Task read error=%v activity_calls=%d", err, reader.activityCalls)
		}
	})
	t.Run("revocation after page read fails closed", func(t *testing.T) {
		broker, reader, principal, current := newCloudDSHTaskActivityToolTestFixture(t)
		prior := cloudDSHTaskActivityTask("q7654321", current.OwnerID, current.ConversationID, "Prior Task", 2)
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
	currentID := cloudDSHActivityRecordID(t, taskActivityRecordIdentity{Version: 1, TaskID: current.ID,
		Source: "task_events", Sequence: 1, Type: "tool_operation", TaskRevision: current.CurrentRevision})
	oldID := cloudDSHActivityRecordID(t, taskActivityRecordIdentity{Version: 1, TaskID: current.ID,
		Source: "task_events", Sequence: 2, Type: "tool_operation", TaskRevision: &oldRevision})
	filteredID := cloudDSHActivityRecordID(t, taskActivityRecordIdentity{Version: 1, TaskID: current.ID,
		Source: "task_events", Sequence: 3, Type: "tool_operation", TaskRevision: current.CurrentRevision})
	reader.activityPage = TaskActivityPage{TaskID: current.ID, Scope: "unassigned", Items: []TaskActivityRecord{
		{ID: currentID, TaskVersion: current.CurrentRevision, Type: "tool_operation", Title: "Search public sources", Preview: textPointer("search performed"), Status: "completed", ContentState: "available"},
		{ID: oldID, TaskVersion: &oldRevision, Type: "tool_operation", Title: "Older search", ContentState: "available"},
		{ID: filteredID, TaskVersion: current.CurrentRevision, Type: "tool_operation", Title: "Write file", ContentState: "available"},
	}, NextCursor: stringPointer("sealed-history-next")}
	response, err := broker.readCloudDSHTaskActivity(context.Background(), principal, current, cloudDSHTaskActivityToolRequest{
		Action: "activities", Scope: "unassigned", Keyword: "search"})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Activities) != 1 || response.Activities[0].ID != currentID || !response.Incomplete ||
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
		{ID: recordID, AgentID: stringPointer("agent-1"), TaskVersion: current.CurrentRevision, Type: "assistant_message", ContentState: "available"},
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
		{ID: recordID, AgentID: stringPointer("agent-1"), TaskVersion: current.CurrentRevision, Type: "assistant_message", ContentState: "available"},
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
		{ID: recordID, AgentID: stringPointer("agent-1"), TaskVersion: current.CurrentRevision, Type: "tool_operation", ContentState: "available"},
	}}
	safeProjection := `{"task_id":"q1234567","detail":{"input":"Read the requested source.","result":"The source was reviewed safely.","output_capture_state":"not_recorded"}}`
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
		{ID: recordID, AgentID: stringPointer("agent-1"), TaskVersion: current.CurrentRevision, Type: "reasoning_summary", ContentState: "expired"},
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
