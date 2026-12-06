package worker

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
)

func TestCloudDSHToolModelEvidenceReachesBroker(t *testing.T) {
	executor, _, _, _, models, value := cloudDSHFixture(t)
	tool := cloudDSHReadTool()
	broker := &cloudDSHTestTools{definitions: []app.AgentToolDefinition{tool}, result: app.AgentToolResult{
		Status: app.AgentToolSucceeded, Output: `{"path":"README.md","text":"found"}`,
	}}
	executor.options.Tools = broker
	ref := app.TaskToolModelReference{ResponseSHA256: strings.Repeat("a", 64), TaskRevision: cloudDSHTaskRevision(value)}
	models.complete = func(_ context.Context, call app.ModelCall) (app.ModelResponse, error) {
		if ref.LedgerCallID == "" {
			ref.LedgerCallID = cmp.Or(call.LedgerCallID, call.CallID)
			return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: "call_read_evidence", Name: tool.Name,
				Arguments: `{ "workspace_id": "w1234567", "path": "README.md" }`}},
				StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 7, OutputTokens: 3}, TaskModelEvidence: &ref}, nil
		}
		return app.ModelResponse{Text: "finished", StopReason: "stop", Usage: app.ModelUsage{Known: true, InputTokens: 9, OutputTokens: 1}}, nil
	}
	if err := executor.ExecuteTask(context.Background(), value); !errors.Is(err, ErrCloudDSHCompletionPending) {
		t.Fatalf("tool run = %v", err)
	}
	if len(broker.admissionCalls) != 2 || len(broker.calls) != 1 {
		t.Fatalf("admitted %d, executed %d", len(broker.admissionCalls), len(broker.calls))
	}
	for _, call := range append(broker.admissionCalls, broker.calls...) {
		if call.CallID != "call_read_evidence" || call.TaskModelEvidence == nil || *call.TaskModelEvidence != ref {
			t.Fatalf("tool %q received model evidence %+v, want %+v", call.CallID, call.TaskModelEvidence, ref)
		}
	}
}

func TestCloudDSHToolModelEvidenceSeparatesParentAndChildAndSharesOneResponse(t *testing.T) {
	executor, supervisor, _, _, models, value := cloudDSHFixture(t)
	tool := cloudDSHReadTool()
	broker := &cloudDSHTestTools{definitions: []app.AgentToolDefinition{tool}, result: app.AgentToolResult{
		Status: app.AgentToolSucceeded, Output: `{"text":"found"}`,
	}}
	executor.options.Tools, executor.options.Children = broker, &cloudDSHTestChildSessions{}
	refs := make(map[string]app.TaskToolModelReference)
	models.complete = func(_ context.Context, model app.ModelCall) (app.ModelResponse, error) {
		session := model.Task.AgentSessionID
		if _, issued := refs[session]; issued {
			return app.ModelResponse{Text: "finished", StopReason: "stop", Usage: app.ModelUsage{Known: true}}, nil
		}
		hash := strings.Repeat("a", 64)
		calls := []app.ModelToolCall{{CallID: "same_id", Name: cloudDSHDelegateToolName,
			Arguments: `{"title":"Read files","objective":"Read both files.","tool_names":["file_read"]}`}}
		if session != model.Task.AgentRootSessionID {
			hash = strings.Repeat("b", 64)
			calls = []app.ModelToolCall{
				{CallID: "same_id", Name: tool.Name, Arguments: `{"workspace_id":"w1234567","path":"README.md"}`},
				{CallID: "second_read", Name: tool.Name, Arguments: `{"workspace_id":"w1234567","path":"CHANGELOG.md"}`},
			}
		}
		ref := app.TaskToolModelReference{LedgerCallID: cmp.Or(model.LedgerCallID, model.CallID), ResponseSHA256: hash,
			TaskRevision: model.Task.TaskRevision}
		refs[session] = ref
		return app.ModelResponse{ToolCalls: calls, StopReason: "tool_calls",
			Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}, TaskModelEvidence: &ref}, nil
	}
	if err := executor.ExecuteTask(context.Background(), value); !errors.Is(err, ErrCloudDSHCompletionPending) {
		t.Fatalf("delegated run = %v", err)
	}
	root := supervisor.launch.Fence.AgentSessionID
	child := "child_test"
	expected := map[string]string{
		"same_id": root,
		cloudDSHNamespacedToolCallID(value.ID, child, "same_id"):     child,
		cloudDSHNamespacedToolCallID(value.ID, child, "second_read"): child,
	}
	if len(refs) != 2 || refs[root].LedgerCallID == refs[child].LedgerCallID || len(broker.calls) != 2 {
		t.Fatalf("distinct model responses = %d, executed file reads = %d", len(refs), len(broker.calls))
	}
	seen := make(map[string]bool)
	for _, call := range append(broker.admissionCalls, broker.calls...) {
		session, exists := expected[call.CallID]
		if !exists || call.TaskFence == nil || call.TaskFence.AgentSessionID != session || call.TaskModelEvidence == nil ||
			*call.TaskModelEvidence != refs[session] {
			t.Fatalf("tool %q received evidence %+v, expected session %q", call.CallID, call.TaskModelEvidence, session)
		}
		seen[call.CallID] = true
	}
	if len(seen) != len(expected) {
		t.Fatalf("saw %d of %d tool calls", len(seen), len(expected))
	}
}

func TestCloudDSHToolModelEvidenceSurvivesAsyncJobCancellation(t *testing.T) {
	executor, _, _, _, models, value := cloudDSHFixture(t)
	revision := int64(0)
	value.CurrentRevision = &revision
	broker := &cloudDSHTestTools{definitions: []app.AgentToolDefinition{cloudDSHReadTool()}}
	children := &cloudDSHTestChildSessions{}
	executor.options.Tools, executor.options.Children = broker, children
	actions := []app.ModelToolCall{
		{CallID: "start_job", Name: cloudDSHDelegateToolName, Arguments: `{"title":"Inspect","objective":"Read files.","tool_names":["file_read"],"run_in_background":true}`},
		{CallID: "stop_job", Name: cloudDSHJobCancelToolName, Arguments: `{"job_id":"child_test"}`},
		{CallID: "get_job", Name: cloudDSHJobGetToolName, Arguments: `{"job_id":"child_test"}`},
		{CallID: "read_job", Name: cloudDSHJobOutputToolName, Arguments: `{"job_id":"child_test","after_seq":-1}`},
	}
	var cancelRef app.TaskToolModelReference
	models.complete = func(ctx context.Context, model app.ModelCall) (app.ModelResponse, error) {
		if model.Task.AgentSessionID != model.Task.AgentRootSessionID {
			<-ctx.Done()
			return app.ModelResponse{}, context.Cause(ctx)
		}
		if len(actions) == 0 {
			return app.ModelResponse{Text: "Job cancelled.", StopReason: "stop", Usage: app.ModelUsage{Known: true}}, nil
		}
		call := actions[0]
		actions = actions[1:]
		response := app.ModelResponse{ToolCalls: []app.ModelToolCall{call}, StopReason: "tool_calls", Usage: app.ModelUsage{Known: true}}
		if call.Name == cloudDSHJobCancelToolName {
			cancelRef = app.TaskToolModelReference{LedgerCallID: cmp.Or(model.LedgerCallID, model.CallID),
				ResponseSHA256: strings.Repeat("c", 64), TaskRevision: model.Task.TaskRevision}
			response.TaskModelEvidence = &cancelRef
		}
		return response, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := executor.ExecuteTask(ctx, value)
	if !errors.Is(err, ErrCloudDSHCompletionPending) {
		var failure cloudDSHToolExecutionFailure
		diagnostic := cloudDSHToolExecutionDiagnostic{}
		if errors.As(err, &failure) {
			diagnostic = failure.diagnostic
		}
		t.Fatalf("cancelled background run = %v (models=%d created=%d cancelled=%t settled=%d admissions=%d tools=%d diagnostic=%+v cause=%v)",
			err, len(models.calls), children.creates, children.child.CancelRequested, children.settles, len(broker.admissionCalls), len(broker.calls), diagnostic, failure.cause)
	}
	var cancelAdmissions int
	for _, call := range broker.admissionCalls {
		if call.Name == cloudDSHJobCancelToolName {
			cancelAdmissions++
			if call.CallID != "stop_job" || call.TaskModelEvidence == nil || *call.TaskModelEvidence != cancelRef {
				t.Fatalf("job cancellation evidence = %+v, want %+v", call.TaskModelEvidence, cancelRef)
			}
		}
	}
	if !children.child.CancelRequested || children.settles != 1 || cancelAdmissions != 2 {
		t.Fatalf("cancelled = %t, settled = %d, cancellation admissions = %d", children.child.CancelRequested, children.settles, cancelAdmissions)
	}
}

func TestCloudDSHToolModelEvidenceRequiresExactCheckpointAndOrigin(t *testing.T) {
	const rawID = "file_tool_1"
	const revision = 4
	const args = `{"path":"README.md","workspace_id":"ws"}`
	type fixture struct {
		state    cloudDSHSessionState
		model    app.ModelCall
		response app.ModelResponse
	}
	tests := []struct {
		name   string
		change func(*fixture)
		known  bool
	}{
		{"canonical JSON", func(*fixture) {}, true},
		{"missing gateway receipt", func(f *fixture) { f.response.TaskModelEvidence = nil }, false},
		{"original DSH ledger ID", func(f *fixture) {
			f.model.LedgerCallID = ""
			f.response.TaskModelEvidence.LedgerCallID = f.model.CallID
		}, true},
		{"different ledger", func(f *fixture) { f.response.TaskModelEvidence.LedgerCallID = f.model.CallID }, false},
		{"recovery ledger", func(f *fixture) {
			f.model.Task.RecoveryCallID = "recovery_2"
			f.model.Task.RecoveryDSHCallID = f.model.CallID
			f.model.LedgerCallID = f.model.Task.RecoveryCallID
			f.response.TaskModelEvidence.LedgerCallID = f.model.Task.RecoveryCallID
		}, true},
		{"old recovery attempt", func(f *fixture) { f.model.Task.RecoveryCallID = "recovery_2" }, false},
		{"different session", func(f *fixture) { f.model.Task.AgentSessionID = "other_session" }, false},
		{"different owner", func(f *fixture) { f.model.Task.OwnerID = "other_user" }, false},
		{"different task", func(f *fixture) { f.model.Task.TaskID = "other_task" }, false},
		{"different model revision", func(f *fixture) { f.model.Task.TaskRevision++ }, false},
		{"tool revision advanced", func(f *fixture) {
			f.model.Task.TaskRevision--
			f.response.TaskModelEvidence.TaskRevision--
		}, false},
		{"different tool name", func(f *fixture) { f.state.history.calls[rawID].name = "file_write" }, false},
		{"changed arguments", func(f *fixture) { f.state.history.calls[rawID].arguments = []byte(`{"path":"other"}`) }, false},
		{"changed numeric encoding", func(f *fixture) {
			f.response.ToolCalls[0].Arguments = `{"size":1.0}`
			f.state.history.calls[rawID].arguments = []byte(`{"size":1}`)
		}, false},
		{"ambiguous duplicate JSON key", func(f *fixture) { f.response.ToolCalls[0].Arguments = `{"key":1,"key":2}` }, false},
		{"duplicate tool ID", func(f *fixture) { f.response.ToolCalls = append(f.response.ToolCalls, f.response.ToolCalls[0]) }, false},
		{"too many tools", func(f *fixture) { f.response.ToolCalls = make([]app.ModelToolCall, app.MaxDSHModelResponseToolCalls+1) }, false},
		{"no tool checkpoint", func(f *fixture) { f.state.history.calls[rawID].callSeen = false }, false},
		{"historical checkpoint", func(f *fixture) { f.state.history.calls[rawID].historical = true }, false},
		{"earlier assistant", func(f *fixture) { f.state.history.calls[rawID].assistantSeq = 8 }, false},
		{"later assistant on the same page", func(f *fixture) { f.state.history.calls[rawID].assistantSeq = 13 }, false},
		{"explicit step retry without a new assistant", func(f *fixture) { delete(f.state.history.calls, rawID) }, false},
		{"tool checkpoint before assistant", func(f *fixture) { f.state.history.calls[rawID].callSeq = 10 }, false},
		{"already completed", func(f *fixture) { f.state.history.calls[rawID].resultSeen = true }, false},
		{"tools split across two assistants", func(f *fixture) {
			f.response.ToolCalls = append(f.response.ToolCalls, app.ModelToolCall{CallID: "second_id", Name: "file_read", Arguments: args})
			f.state.history.calls["second_id"] = &cloudDSHToolCall{assistantSeq: 13}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			identity := cloudDSHIdentity{TaskID: "task_id_1", OwnerID: "user_id_1", SessionID: "session_1"}
			ref := app.TaskToolModelReference{LedgerCallID: "adaptive_ledger", ResponseSHA256: strings.Repeat("a", 64), TaskRevision: revision}
			f := fixture{
				state: cloudDSHSessionState{identity: identity, through: 16, history: newCloudDSHCheckpointHistory(identity.SessionID)},
				model: app.ModelCall{Source: app.ModelCallTask, CallID: "dsh_call_1", LedgerCallID: ref.LedgerCallID,
					Task: &app.ModelTaskFence{TaskID: identity.TaskID, OwnerID: identity.OwnerID, AgentSessionID: identity.SessionID,
						TaskRevision: revision}},
				response: app.ModelResponse{TaskModelEvidence: &ref, ToolCalls: []app.ModelToolCall{
					{CallID: rawID, Name: "file_read", Arguments: `{ "workspace_id": "ws", "path": "README.md" }`}}},
			}
			f.state.history.calls[rawID] = &cloudDSHToolCall{name: "file_read", arguments: []byte(args),
				assistantSeq: 12, callSeq: 15, callSeen: true}
			tt.change(&f)
			f.state.rememberToolModelEvidence(f.model, f.response)
			f.state.bindToolModelCheckpoint(`{"events":[{"seq":11,"type":"step/start"},{"seq":12,"type":"assistant/message"},{"seq":13,"type":"assistant/message"}]}`)
			got := f.state.takeToolModelEvidence(rawID, revision)
			if (got != nil) != tt.known || got != nil && *got != ref {
				t.Fatalf("model evidence = %+v, expected known = %t", got, tt.known)
			}
			if f.state.takeToolModelEvidence(rawID, revision) != nil || f.state.toolModelEvidence != nil {
				t.Fatal("consumed or invalid evidence was retained")
			}
		})
	}
}
