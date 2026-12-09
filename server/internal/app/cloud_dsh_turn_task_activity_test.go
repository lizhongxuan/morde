package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type mainConversationTaskGuardFake struct {
	calls  int
	denyAt int
}

type mainConversationTaskSnapshotsFake struct {
	snapshot        ConversationTaskCandidateSnapshot
	page            ConversationTaskCandidateSnapshot
	readCalls       int
	readSnapshotID  string
	readAfterTaskID string
	readPreviousID  string
	readCursor      string
	validations     int
	validationError error
}

func (f *mainConversationTaskSnapshotsFake) CaptureConversationTaskCandidateSnapshot(context.Context, ConversationRouteClaim) (ConversationTaskCandidateSnapshot, error) {
	return f.snapshot, nil
}

func (f *mainConversationTaskSnapshotsFake) ReadConversationTaskCandidatePage(_ context.Context, _ ConversationRouteClaim,
	snapshotID, afterTaskID, previousCallID, cursor string) (ConversationTaskCandidateSnapshot, error) {
	f.readCalls++
	f.readSnapshotID, f.readAfterTaskID, f.readPreviousID, f.readCursor = snapshotID, afterTaskID, previousCallID, cursor
	return f.page, nil
}

func (f *mainConversationTaskSnapshotsFake) ValidateConversationTaskCandidateSnapshot(context.Context, ConversationRouteClaim, string) error {
	f.validations++
	return f.validationError
}

type mainConversationTaskReaderSpy struct {
	*cloudDSHTaskActivityReaderFake
	principal      identity.Principal
	projectID      string
	conversationID string
}

type mainConversationChangingTaskReader struct {
	*cloudDSHTaskActivityReaderFake
	changed task.Task
}

func (f *mainConversationChangingTaskReader) Get(ctx context.Context, principal identity.Principal, taskID string) (TaskDetails, error) {
	value, err := f.cloudDSHTaskActivityReaderFake.Get(ctx, principal, taskID)
	if err == nil && f.getCalls[taskID] == 2 {
		value.Task = f.changed
	}
	return value, err
}

func (f *mainConversationTaskReaderSpy) ListConversationTasks(ctx context.Context, principal identity.Principal,
	projectID, conversationID string, view ConversationTaskView, page PageRequest) (TaskPage, error) {
	f.principal, f.projectID, f.conversationID = principal, projectID, conversationID
	return f.cloudDSHTaskActivityReaderFake.ListConversationTasks(ctx, principal, projectID, conversationID, view, page)
}

func (f *mainConversationTaskReaderSpy) Get(ctx context.Context, principal identity.Principal, taskID string) (TaskDetails, error) {
	f.principal = principal
	return f.cloudDSHTaskActivityReaderFake.Get(ctx, principal, taskID)
}

func (f *mainConversationTaskGuardFake) AuthorizeMainConversationTaskRead(context.Context, ConversationRouteClaim) error {
	f.calls++
	if f.denyAt > 0 && f.calls >= f.denyAt {
		return domain.NewError(domain.CodeForbidden, "authorization revoked")
	}
	return nil
}

func mainConversationTasksTestFixture(t *testing.T) (*CloudDSHMainConversationTasks, *cloudDSHTaskActivityReaderFake,
	*mainConversationTaskGuardFake, ConversationRouteClaim) {
	t.Helper()
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	reader := &cloudDSHTaskActivityReaderFake{details: map[string]TaskDetails{}}
	guard := &mainConversationTaskGuardFake{}
	snapshots := &mainConversationTaskSnapshotsFake{snapshot: ConversationTaskCandidateSnapshot{SnapshotID: "cands_01234567890123456789012345678901"}}
	service, err := NewCloudDSHMainConversationTasks(reader, guard, snapshots, sealer)
	if err != nil {
		t.Fatal(err)
	}
	claim := ConversationRouteClaim{Message: conversation.Message{ID: "m1234567", ConversationID: "c1234567",
		OwnerID: "u1234567", ActorID: "u1234567"}, ServiceInstanceID: "11111111-1111-4111-8111-111111111111",
		Authorization:    task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567", Version: 1},
		ExecutionVersion: ConversationRouteExecutionVersionMainAgent, LeaseOwner: "fixture-worker", LeaseVersion: 1,
		MainAgentSessionLeaseVersion: 1}
	return service, reader, guard, claim
}

func TestMainConversationTasksSnapshotRequiresCompleteAuthorizedCandidates(t *testing.T) {
	service, reader, _, claim := mainConversationTasksTestFixture(t)
	first := mainConversationTasksTestTask("q1234567", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusRunning, 3)
	second := mainConversationTasksTestTask("q2345678", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusPaused, 2)
	reader.details[first.ID], reader.details[second.ID] = TaskDetails{Task: first}, TaskDetails{Task: second}
	snapshots := service.snapshots.(*mainConversationTaskSnapshotsFake)
	snapshots.snapshot = ConversationTaskCandidateSnapshot{SnapshotID: "cands_01234567890123456789012345678901",
		Candidates: []ConversationRouteCandidate{{TaskID: first.ID, InitiatorID: claim.Message.ActorID, Status: first.Status, Revision: 3},
			{TaskID: second.ID, InitiatorID: claim.Message.ActorID, Status: second.Status, Revision: 2}}}
	result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`))
	if err != nil {
		t.Fatal(err)
	}
	var response mainConversationTasksResponse
	if err := json.Unmarshal([]byte(result.Output), &response); err != nil {
		t.Fatal(err)
	}
	if response.Incomplete || response.SnapshotID != snapshots.snapshot.SnapshotID || len(response.Candidates) != 2 || snapshots.validations != 1 {
		t.Fatalf("complete authorized snapshot = %+v validations=%d", response, snapshots.validations)
	}
	if !MainConversationTaskToolResultSnapshot(result, snapshots.snapshot.SnapshotID, "task-query-001") ||
		MainConversationTaskToolResultSnapshot(result, "cands_99999999999999999999999999999999", "task-query-001") ||
		MainConversationTaskToolResultSnapshot(result, snapshots.snapshot.SnapshotID, "another-call") {
		t.Fatal("complete snapshot did not bind its exact handle")
	}
	reader.details[second.ID] = TaskDetails{Task: second, ReadRestricted: true}
	result, err = service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`))
	if err != nil {
		t.Fatal(err)
	}
	response = mainConversationTasksResponse{}
	if err := json.Unmarshal([]byte(result.Output), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Incomplete || response.SnapshotID != "" || len(response.Candidates) != 1 {
		t.Fatalf("restricted candidate released snapshot: %+v", response)
	}
	if MainConversationTaskToolResultSnapshot(result, snapshots.snapshot.SnapshotID, "task-query-001") {
		t.Fatal("incomplete candidate result proved a full snapshot")
	}
	reader.details[second.ID] = TaskDetails{Task: second}
	snapshots.validationError = domain.NewError(domain.CodeConflict, "Task candidates changed")
	if result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`)); domain.CodeOf(err) != domain.CodeConflict || result.Output != "" {
		t.Fatalf("changed snapshot returned as complete: output=%q err=%v", result.Output, err)
	}
}

func TestMainConversationDecisionRequiresExplicitToolEvidence(t *testing.T) {
	value := ConversationRouteContext{ActorID: "u1234567", Content: "请继续指定任务"}
	output := `{"action":"resume","task_id":"q1234567","expected_revision":7,"tool_evidence_call_id":"call_task_1"}`
	decision := ParseMainConversationRouteDecisionForContext(output, value)
	if decision.InvalidOutput || decision.Action != ConversationRouteResume || decision.TaskID != "q1234567" ||
		decision.ExpectedRevision != 7 || decision.ToolEvidenceCallID != "call_task_1" {
		t.Fatalf("valid provisional tool evidence was not preserved: %+v", decision)
	}
	for _, invalid := range []string{
		`{"action":"resume","task_id":"q1234567","tool_evidence_call_id":"call_task_1"}`,
		`{"action":"resume","task_id":"q1234567","expected_revision":7}`,
		`{"action":"resume","task_id":"q1234567","expected_revision":7,"tool_evidence_call_id":"../../bad"}`,
		`{"action":"new","task_id":"q1234567","expected_revision":7,"tool_evidence_call_id":"call_task_1"}`,
		`{"action":"resume","task_id":"q1234567","expected_revision":7,"tool_evidence_call_id":"call_task_1","reply":"done"}`,
		`{"action":"resume","action":"reply","task_id":"q1234567","expected_revision":7,"tool_evidence_call_id":"call_task_1"}`,
	} {
		if got := ParseMainConversationRouteDecisionForContext(invalid, value); !got.InvalidOutput {
			t.Errorf("accepted malformed evidence %s: %+v", invalid, got)
		}
	}
	toolMarker := `{"action":"tool","tool_name":"morde_web_search","tool_arguments":{"query":"test"}}`
	if got := ParseMainConversationRouteDecisionForContext(toolMarker, value); !got.InvalidOutput || got.Action == ConversationRouteNew {
		t.Fatalf("legacy tool marker could create Task: %+v", got)
	}
	value.ReferenceTaskID = "q7654321"
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("tool evidence overrode selected Task: %+v", got)
	}
}

func TestMainConversationToolPolicyCreatesTaskOnlyThroughCheckedHandoff(t *testing.T) {
	for name, value := range map[string]ConversationRouteContext{
		"ordinary":            {ActorID: "u1234567", Content: "需要整理一份报告"},
		"incomplete history":  {ActorID: "u1234567", Content: "继续整理", HistoryIncomplete: true},
		"attachments":         {ActorID: "u1234567", Content: "总结附件", CurrentMessageHasAttachments: true, CurrentMessageAttachmentCount: 1},
		"previous unresolved": {ActorID: "u1234567", Content: "处理这个问题", PreviousUnresolved: true},
	} {
		t.Run(name, func(t *testing.T) {
			request, err := ConversationRouteMainAgentToolModelRequest(value)
			if err != nil {
				t.Fatal(err)
			}
			for _, required := range []string{"morde_conversation_tasks", "action=candidates", "next_cursor", "final complete page", "snapshot_id", "candidate_call_id", "create_task",
				"successful create_task", "action=reply", "not yet complete", "tool-capable model is unavailable", "Never use action=new"} {
				if !strings.Contains(request.Instructions, required) {
					t.Errorf("tool policy omits %q", required)
				}
			}
			for _, forbidden := range []string{"choose action \"new\"", "choose new even", "web_research_parallel", "Only new may aggregate"} {
				if strings.Contains(request.Instructions, forbidden) {
					t.Errorf("tool policy includes legacy directive %q", forbidden)
				}
			}
		})
	}
	value := ConversationRouteContext{ActorID: "u1234567", Content: "需要整理一份报告"}
	legacy, err := ConversationRouteMainAgentModelRequest(value)
	if err != nil || !strings.Contains(legacy.Instructions, "new (independent work)") {
		t.Fatalf("legacy contract changed: %v", err)
	}
	for _, output := range []string{`{"action":"new"}`, `{"action":"new","explicit_new":true}`} {
		if decision := ParseMainConversationRouteDecisionForContext(output, value); !decision.InvalidOutput {
			t.Fatalf("tools-enabled parser accepted direct Task creation: %+v", decision)
		}
	}
}

func TestMainConversationEvidenceActionsRequireClearUserControlIntent(t *testing.T) {
	tests := []struct {
		content string
		action  ConversationRouteAction
		want    bool
	}{
		{"能不能帮我停一下 q1234567？", ConversationRouteStop, true},
		{"请取消这个任务", ConversationRouteStop, true},
		{"这件事先到这里吧", ConversationRouteStop, true},
		{"看看进度后停止任务", ConversationRouteStop, true},
		{"看看进度后暂停任务", ConversationRouteStop, false},
		{"Please pause q1234567", ConversationRouteStop, false},
		{"别继续了", ConversationRouteStop, true},
		{"Could you stop q1234567?", ConversationRouteStop, true},
		{"q1234567 任务状态怎么样？", ConversationRouteStop, false},
		{"不要停止任务 q1234567", ConversationRouteStop, false},
		{"看看 q1234567 是否要停止", ConversationRouteStop, false},
		{"任务 q1234567 停止了吗？", ConversationRouteStop, false},
		{"继续这个任务吗？", ConversationRouteResume, false},
		{"Stop q1234567 if it fails", ConversationRouteStop, false},
		{"Did not cancel q1234567", ConversationRouteStop, false},
		{"这句话中的“停止”是什么意思？", ConversationRouteStop, false},
		{"请解释这句话：“请停止这个任务”", ConversationRouteStop, false},
		{"The message says \"please stop the task\"", ConversationRouteStop, false},
		{"把所有任务全部取消", ConversationRouteStopAll, true},
		{"请取消 q1234567", ConversationRouteStopAll, false},
		{"Cancel all tasks", ConversationRouteStopAll, true},
		{"请继续 q1234567", ConversationRouteResume, true},
		{"Can you resume q1234567?", ConversationRouteResume, true},
		{"不要继续 q1234567", ConversationRouteResume, false},
		{"q1234567 进度怎么样", ConversationRouteResume, false},
		{"把 q1234567 的报告修改为 PDF", ConversationRouteUpdate, true},
		{"Please update q1234567 to use PDF", ConversationRouteUpdate, true},
		{"q1234567 的修改进度怎么样", ConversationRouteUpdate, false},
		{"q1234567 的状态是什么？", ConversationRouteStatus, true},
	}
	for _, test := range tests {
		if got := ValidMainConversationEvidenceActionIntent(test.content, test.action); got != test.want {
			t.Errorf("intent(%q, %q)=%t, want %t", test.content, test.action, got, test.want)
		}
	}
}

func TestMainConversationToolFailureDoesNotInventNoPriorAction(t *testing.T) {
	value := ConversationRouteContext{ActorID: "u1234567", Content: "处理我的请求",
		FailureDiagnosis: &ConversationRouteFailureDiagnosis{Code: "invalid_model_output", OutputCategory: "action_fields_invalid"}}
	request, err := ConversationRouteMainAgentToolModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(request.Input[0].Text, `"task_created":false`) || strings.Contains(request.Input[0].Text, `"tool_dispatched":false`) ||
		!strings.Contains(request.Input[0].Text, `"task_or_tool_status_unknown":true`) ||
		!strings.Contains(request.Instructions, "do not assume a Task or tool did or did not run") ||
		!strings.Contains(request.Instructions, "Do not call tools") {
		t.Fatalf("unsafe tool failure facts or instructions: %+v", request)
	}
}

func TestMainConversationResumeRequiresUnambiguousPausedTask(t *testing.T) {
	value := ConversationRouteContext{ActorID: "u1234567", Content: "继续",
		Candidates: []ConversationRouteCandidate{
			{TaskID: "q1234567", InitiatorID: "u1234567", Objective: "准备发布报告", Status: task.StatusPaused, Revision: 2},
			{TaskID: "q7654321", InitiatorID: "u1234567", Objective: "整理产品测试", Status: task.StatusPaused, Revision: 3},
		}}
	output := `{"action":"resume","task_id":"q1234567"}`
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("ambiguous resume was accepted: %+v", got)
	}
	value.Content = "继续准备发布报告"
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteResume || got.ExpectedRevision != 2 {
		t.Fatalf("explicit objective was not accepted: %+v", got)
	}
	value.ReferenceTaskID = "q7654321"
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("resume overrode selected Task: %+v", got)
	}
	value.ReferenceTaskID = "q1234567"
	value.Candidates[0].Status = task.StatusRunning
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("running Task was accepted as paused: %+v", got)
	}
}

func TestMainConversationTaskToolResultBindsExactRevision(t *testing.T) {
	service, reader, _, claim := mainConversationTasksTestFixture(t)
	value := mainConversationTasksTestTask("q1234567", claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, "", task.StatusPaused, 7)
	reader.details[value.ID] = TaskDetails{Task: value}
	result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"get","task_id":"q1234567"}`))
	if err != nil {
		t.Fatal(err)
	}
	if candidate, ok := MainConversationTaskToolResultTarget(result, value.ID, 7, "task-query-001"); !ok || candidate.TaskID != value.ID || candidate.Revision != 7 {
		t.Fatalf("exact result target not recognized: %+v ok=%t", candidate, ok)
	}
	if _, ok := MainConversationTaskToolResultTarget(result, value.ID, 8, "task-query-001"); ok {
		t.Fatal("different revision was accepted")
	}
	if _, ok := MainConversationTaskToolResultTarget(result, "q7654321", 7, "task-query-001"); ok {
		t.Fatal("different Task was accepted")
	}
	result.Status = AgentToolFailed
	if _, ok := MainConversationTaskToolResultTarget(result, value.ID, 7, "task-query-001"); ok {
		t.Fatal("failed tool result was accepted")
	}
}

func mainConversationTasksTestTask(id, owner, actor, conversationID, projectID string, status task.Status, revision int64) task.Task {
	return task.Task{ID: id, OwnerID: owner, InitiatorID: actor, ConversationID: conversationID, ProjectID: projectID,
		Objective: "task " + id, Status: status, DesiredRevision: &revision, CurrentRevision: &revision,
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567", Version: 1}}
}

func mainConversationTasksTestCall(arguments string) ModelToolCall {
	return ModelToolCall{CallID: "task-query-001", Name: CloudDSHMainConversationTasksToolName, Arguments: arguments}
}

func TestMainConversationTasksCandidatesAreScopedAndDoNotChoose(t *testing.T) {
	service, reader, guard, claim := mainConversationTasksTestFixture(t)
	first := mainConversationTasksTestTask("q1234567", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusRunning, 3)
	second := mainConversationTasksTestTask("q2345678", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusPaused, 2)
	third := mainConversationTasksTestTask("q2345679", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusQueued, 1)
	foreignActor := mainConversationTasksTestTask("q3456789", claim.Message.OwnerID, "u7654321", claim.Message.ConversationID, "", task.StatusRunning, 1)
	foreignOwner := mainConversationTasksTestTask("q4567890", "u7654321", claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusRunning, 1)
	foreignConversation := mainConversationTasksTestTask("q5678901", claim.Message.OwnerID, claim.Message.ActorID, "c7654321", "", task.StatusRunning, 1)
	foreignProject := mainConversationTasksTestTask("q6789012", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "j1234567", task.StatusRunning, 1)
	for _, value := range []task.Task{first, second, third, foreignActor, foreignOwner, foreignConversation, foreignProject} {
		reader.details[value.ID] = TaskDetails{Task: value}
	}
	snapshots := service.snapshots.(*mainConversationTaskSnapshotsFake)
	snapshots.snapshot = ConversationTaskCandidateSnapshot{SnapshotID: "cands_01234567890123456789012345678901", Incomplete: true, NextAfterTaskID: second.ID,
		Candidates: []ConversationRouteCandidate{{TaskID: first.ID, InitiatorID: claim.Message.ActorID, Status: first.Status, Revision: 3},
			{TaskID: second.ID, InitiatorID: claim.Message.ActorID, Status: second.Status, Revision: 2}}}
	snapshots.page = ConversationTaskCandidateSnapshot{SnapshotID: snapshots.snapshot.SnapshotID, Candidates: []ConversationRouteCandidate{
		{TaskID: third.ID, InitiatorID: claim.Message.ActorID, Status: third.Status, Revision: 1}}}
	result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`))
	if err != nil || result.Status != AgentToolSucceeded || guard.calls != 2 {
		t.Fatalf("read candidates: status=%s guard calls=%d err=%v", result.Status, guard.calls, err)
	}
	var response mainConversationTasksResponse
	if err := json.Unmarshal([]byte(result.Output), &response); err != nil {
		t.Fatal(err)
	}
	if !response.SelectionRequired || !response.Incomplete || len(response.Candidates) != 2 ||
		response.Candidates[0].TaskID != first.ID || response.Candidates[1].TaskID != second.ID || response.NextCursor == "" ||
		strings.Contains(result.Output, foreignActor.ID) || strings.Contains(result.Output, foreignProject.ID) {
		t.Fatalf("incorrect scoped candidate list: %+v", response)
	}
	if !MainConversationTaskToolResultNextCursor(result, "task-query-001", response.NextCursor, second.ID) ||
		MainConversationTaskToolResultNextCursor(result, "other-call", response.NextCursor, second.ID) ||
		MainConversationTaskToolResultNextCursor(result, "task-query-001", response.NextCursor, first.ID) ||
		MainConversationTaskToolResultNextCursor(result, "task-query-001", response.NextCursor+"x", second.ID) {
		t.Fatal("previous-page proof failed to bind call, cursor and final Task")
	}
	args, _ := json.Marshal(mainConversationTasksRequest{Action: "candidates", Cursor: response.NextCursor})
	nextCall := mainConversationTasksTestCall(string(args))
	nextCall.CallID = "task-query-002"
	last, err := service.Execute(context.Background(), claim, nextCall)
	if err != nil || !MainConversationTaskToolResultSnapshot(last, snapshots.snapshot.SnapshotID, nextCall.CallID) ||
		snapshots.readCalls != 1 || snapshots.readSnapshotID != snapshots.snapshot.SnapshotID ||
		snapshots.readAfterTaskID != second.ID || snapshots.readPreviousID != "task-query-001" || snapshots.readCursor != response.NextCursor {
		t.Fatalf("continue same-message page: %v", err)
	}
	claim.Message.ID = "m7654321"
	if _, err := service.Execute(context.Background(), claim, nextCall); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("cursor crossed messages: %v", err)
	}
	claim.Message.ID = "m1234567"
	snapshots.snapshot = ConversationTaskCandidateSnapshot{SnapshotID: snapshots.snapshot.SnapshotID, Incomplete: true, NextAfterTaskID: foreignActor.ID,
		Candidates: []ConversationRouteCandidate{{TaskID: foreignActor.ID, InitiatorID: claim.Message.ActorID, Status: foreignActor.Status, Revision: 1}}}
	blocked, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`))
	var blockedPage mainConversationTasksResponse
	if err != nil || json.Unmarshal([]byte(blocked.Output), &blockedPage) != nil || !blockedPage.Incomplete ||
		blockedPage.NextCursor != "" || blockedPage.SnapshotID != "" || strings.Contains(blocked.Output, foreignActor.ID) {
		t.Fatalf("unauthorized candidate provided a complete continuation: %s, err=%v", blocked.Output, err)
	}
}

func TestMainConversationTasksRequiresAllPagesBeforeCreationSnapshot(t *testing.T) {
	service, reader, _, claim := mainConversationTasksTestFixture(t)
	snapshots := service.snapshots.(*mainConversationTaskSnapshotsFake)
	const snapshotID = "cands_01234567890123456789012345678901"
	refs := make([]ConversationRouteCandidate, 130)
	for i := range refs {
		id := fmt.Sprintf("q%07d", i)
		value := mainConversationTasksTestTask(id, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusRunning, int64(i))
		reader.details[id] = TaskDetails{Task: value}
		refs[i] = ConversationRouteCandidate{TaskID: id, InitiatorID: claim.Message.ActorID, Status: value.Status, Revision: int64(i)}
	}
	snapshots.snapshot = ConversationTaskCandidateSnapshot{SnapshotID: snapshotID, Candidates: refs[:64], Incomplete: true, NextAfterTaskID: refs[63].TaskID}
	page1, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`))
	if err != nil {
		t.Fatal(err)
	}
	var first mainConversationTasksResponse
	if err := json.Unmarshal([]byte(page1.Output), &first); err != nil {
		t.Fatal(err)
	}
	if first.SnapshotID != "" || !first.Incomplete || len(first.Candidates) != 64 || first.NextCursor == "" ||
		!MainConversationTaskToolResultNextCursor(page1, "task-query-001", first.NextCursor, refs[63].TaskID) {
		t.Fatalf("first page could authorize creation or lost its proof: %+v", first)
	}
	snapshots.page = ConversationTaskCandidateSnapshot{SnapshotID: snapshotID, Candidates: refs[64:128], Incomplete: true, NextAfterTaskID: refs[127].TaskID}
	args, _ := json.Marshal(mainConversationTasksRequest{Action: "candidates", Cursor: first.NextCursor})
	call2 := mainConversationTasksTestCall(string(args))
	call2.CallID = "task-query-002"
	page2, err := service.Execute(context.Background(), claim, call2)
	if err != nil {
		t.Fatal(err)
	}
	var second mainConversationTasksResponse
	if err := json.Unmarshal([]byte(page2.Output), &second); err != nil {
		t.Fatal(err)
	}
	if second.SnapshotID != "" || !second.Incomplete || len(second.Candidates) != 64 || second.NextCursor == "" ||
		!MainConversationTaskToolResultNextCursor(page2, call2.CallID, second.NextCursor, refs[127].TaskID) {
		t.Fatalf("second page could authorize creation or lost its proof: %+v", second)
	}
	snapshots.page = ConversationTaskCandidateSnapshot{SnapshotID: snapshotID, Candidates: refs[128:]}
	args, _ = json.Marshal(mainConversationTasksRequest{Action: "candidates", Cursor: second.NextCursor})
	call3 := mainConversationTasksTestCall(string(args))
	call3.CallID = "task-query-003"
	page3, err := service.Execute(context.Background(), claim, call3)
	if err != nil || !MainConversationTaskToolResultSnapshot(page3, snapshotID, call3.CallID) {
		t.Fatalf("verified final page did not authorize snapshot: %s, %v", page3.Output, err)
	}
	// A revoked or changed Task on any page must prevent its cursor from
	// authorizing a continuation, even when other entries remain readable.
	reader.details[refs[64].TaskID] = TaskDetails{Task: reader.details[refs[64].TaskID].Task, ReadRestricted: true}
	snapshots.page = ConversationTaskCandidateSnapshot{SnapshotID: snapshotID, Candidates: refs[64:128], Incomplete: true, NextAfterTaskID: refs[127].TaskID}
	blocked, err := service.Execute(context.Background(), claim, call2)
	var restricted mainConversationTasksResponse
	if err != nil || json.Unmarshal([]byte(blocked.Output), &restricted) != nil || !restricted.Incomplete ||
		restricted.NextCursor != "" || restricted.SnapshotID != "" {
		t.Fatalf("restricted page allowed a skip: %s, %v", blocked.Output, err)
	}
}

func TestMainConversationTasksGetChecksScopeAndRevocation(t *testing.T) {
	service, reader, guard, claim := mainConversationTasksTestFixture(t)
	allowed := mainConversationTasksTestTask("q1234567", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusWaitingUser, 4)
	other := mainConversationTasksTestTask("q2345678", claim.Message.OwnerID, "u7654321", claim.Message.ConversationID, "", task.StatusRunning, 4)
	reader.details[allowed.ID], reader.details[other.ID] = TaskDetails{Task: allowed}, TaskDetails{Task: other}
	result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"get","task_id":"q1234567"}`))
	if err != nil || !strings.Contains(result.Output, `"desired_revision":4`) || guard.calls != 2 {
		t.Fatalf("read authorized Task: %q calls=%d err=%v", result.Output, guard.calls, err)
	}
	if _, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"get","task_id":"q2345678"}`)); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-actor Task was visible: %v", err)
	}
	reader.getCalls = make(map[string]int)
	reader.deniedOnGet = map[string]int{allowed.ID: 2}
	if _, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"get","task_id":"q1234567"}`)); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("Task access revoked during read: %v", err)
	}
	reader.deniedOnGet = nil
	guard.calls, guard.denyAt = 0, 2
	if result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"get","task_id":"q1234567"}`)); domain.CodeOf(err) != domain.CodeForbidden || result.Output != "" {
		t.Fatalf("turn authorization revoked during read: output=%q err=%v", result.Output, err)
	}
}

func TestMainConversationTasksRejectsRevisionChangeDuringRead(t *testing.T) {
	service, reader, _, claim := mainConversationTasksTestFixture(t)
	old := mainConversationTasksTestTask("q1234567", claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, "", task.StatusRunning, 4)
	changed := old
	newRevision := int64(5)
	changed.DesiredRevision = &newRevision
	reader.details[old.ID] = TaskDetails{Task: old}
	service.reader = &mainConversationChangingTaskReader{cloudDSHTaskActivityReaderFake: reader, changed: changed}
	result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"get","task_id":"q1234567"}`))
	if domain.CodeOf(err) != domain.CodeConflict || result.Output != "" {
		t.Fatalf("revision changed during Task read: output=%q err=%v", result.Output, err)
	}
}

func TestMainConversationTasksProjectUsesActorIdentity(t *testing.T) {
	service, reader, _, claim := mainConversationTasksTestFixture(t)
	claim.Message.OwnerID = "u7654321"
	claim.Input.ProjectID = "j1234567"
	value := mainConversationTasksTestTask("q1234567", claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, claim.Input.ProjectID, task.StatusQueued, 2)
	reader.details[value.ID] = TaskDetails{Task: value}
	snapshots := service.snapshots.(*mainConversationTaskSnapshotsFake)
	snapshots.snapshot.Candidates = []ConversationRouteCandidate{{TaskID: value.ID, InitiatorID: claim.Message.ActorID, Status: value.Status, Revision: 2}}
	spy := &mainConversationTaskReaderSpy{cloudDSHTaskActivityReaderFake: reader}
	service.reader = spy
	result, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`))
	if err != nil || !strings.Contains(result.Output, value.ID) || spy.principal.UserID != claim.Message.ActorID ||
		spy.principal.UserID == claim.Message.OwnerID {
		t.Fatalf("project read used wrong scope or principal: user=%q project=%q conversation=%q err=%v",
			spy.principal.UserID, spy.projectID, spy.conversationID, err)
	}
}

func TestMainConversationTasksRejectInvalidAndRestrictedInput(t *testing.T) {
	service, reader, _, claim := mainConversationTasksTestFixture(t)
	value := mainConversationTasksTestTask("q1234567", claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, "", task.StatusRunning, 1)
	reader.details[value.ID] = TaskDetails{Task: value, ReadRestricted: true}
	for _, args := range []string{`{"action":"get","task_id":"bad"}`, `{"action":"candidates","task_id":"q1234567"}`,
		`{"action":"stop","task_id":"q1234567"}`, `{"action":"candidates","unknown":true}`} {
		if _, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(args)); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Errorf("arguments %s: %v", args, err)
		}
	}
	if _, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"get","task_id":"q1234567"}`)); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("restricted Task was visible: %v", err)
	}
	claim.ExecutionVersion = 1
	if _, err := service.Execute(context.Background(), claim, mainConversationTasksTestCall(`{"action":"candidates"}`)); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("legacy claim accessed main Agent tool: %v", err)
	}
}
