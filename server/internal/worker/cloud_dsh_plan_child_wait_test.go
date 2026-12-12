package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestPlanChildWaitConsumptionRequiresExactCheckpointedCallAndWake(t *testing.T) {
	const session = "child_1"
	const callID = "wait_call"
	const arguments = `{"blocked_requirement_ids":["req"],"wake_event_types":["resource_changed"],"expires_after_seconds":60,"expiry_action":"pause"}`
	const output = "A matching event arrived. Re-check the condition before reporting."
	history := newCloudDSHCheckpointHistory(session)
	initial := cloudDSHCheckpointPayload(session, 0,
		checkpointTurnStart(0, "turn/start", map[string]any{"turn": 1}),
		checkpointTurnStart(1, "step/start", map[string]any{"turn": 1, "step": 1}),
		checkpointAssistantTextAndTool(2, "Waiting", callID, app.CloudDSHTaskWaitToolName, arguments),
		checkpointNamedToolCall(3, callID, app.CloudDSHTaskWaitToolName, arguments))
	if err := history.append(initial, 0, 3); err != nil {
		t.Fatal(err)
	}
	if err := history.noteToolResult(callID, app.CloudDSHTaskWaitToolName, []byte(arguments), app.AgentToolSucceeded, output, nil); err != nil {
		t.Fatal(err)
	}
	result := cloudDSHCheckpointPayload(session, 4, checkpointNamedToolResult(4, callID, output, 3))
	if err := history.append(result, 4, 4); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(result)
	fence := app.AgentInstanceFence{TaskID: "task_1", OwnerID: "owner_1", AgentSessionID: "root_1"}
	state := &cloudDSHSessionState{identity: cloudDSHIdentity{TaskID: fence.TaskID, OwnerID: fence.OwnerID, SessionID: session},
		parentSessionID: fence.AgentSessionID, through: 4, checkpointDigest: digest[:], history: history}
	wake := cloudDSHChildWaitWake{wait: app.TaskPlanStepWait{TaskID: fence.TaskID, OwnerID: fence.OwnerID,
		TaskRevision: 1, AttemptID: "attempt_1", WaitSequence: 2, ChildSessionID: session,
		CallID: cloudDSHNamespacedToolCallID(fence.TaskID, session, callID), CheckpointThroughSequence: 3}, eventID: "event_1", callID: callID, arguments: []byte(arguments), output: output}
	receipt, err := verifiedCloudDSHChildWaitConsumption(fence, state, wake)
	expected := sha256.Sum256([]byte(output))
	if err != nil || receipt.EventID != wake.eventID || receipt.CheckpointThrough != 4 ||
		!bytes.Equal(receipt.CheckpointDigest, digest[:]) || !bytes.Equal(receipt.ResultDigest, expected[:]) {
		t.Fatalf("checkpointed wake receipt was not derived: %+v err=%v", receipt, err)
	}
	for _, tc := range []struct {
		name  string
		alter func(*cloudDSHSessionState, *cloudDSHChildWaitWake)
	}{
		{"other child", func(s *cloudDSHSessionState, _ *cloudDSHChildWaitWake) { s.identity.SessionID = "child_2" }},
		{"other parent", func(s *cloudDSHSessionState, _ *cloudDSHChildWaitWake) { s.parentSessionID = "root_2" }},
		{"different call", func(_ *cloudDSHSessionState, w *cloudDSHChildWaitWake) { w.wait.CallID = "other_call" }},
		{"different request", func(_ *cloudDSHSessionState, w *cloudDSHChildWaitWake) { w.arguments = []byte(`{"changed":true}`) }},
		{"different result", func(_ *cloudDSHSessionState, w *cloudDSHChildWaitWake) { w.output = "The condition is true." }},
		{"result predates wait", func(_ *cloudDSHSessionState, w *cloudDSHChildWaitWake) { w.wait.CheckpointThroughSequence = 4 }},
		{"result not reconciled", func(s *cloudDSHSessionState, _ *cloudDSHChildWaitWake) { s.history.calls[callID].reconciled = false }},
		{"result unknown", func(s *cloudDSHSessionState, _ *cloudDSHChildWaitWake) { s.history.calls[callID].resultUnknown = true }},
		{"missing checkpoint digest", func(s *cloudDSHSessionState, _ *cloudDSHChildWaitWake) { s.checkpointDigest = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := &cloudDSHSessionState{
				identity:         state.identity,
				parentSessionID:  state.parentSessionID,
				through:          state.through,
				checkpointDigest: append([]byte(nil), state.checkpointDigest...),
				history:          history.clone(),
			}
			candidateWake := wake
			tc.alter(candidate, &candidateWake)
			if _, err := verifiedCloudDSHChildWaitConsumption(fence, candidate, candidateWake); err == nil {
				t.Fatal("invalid wake was accepted")
			}
		})
	}
}

func TestPlanChildWaitRequiresPinnedDelegateSchema(t *testing.T) {
	wait := app.CloudDSHTaskWaitDefinition()
	catalog := []app.AgentToolDefinition{wait, {ModelTool: app.ModelTool{Name: "morde_task_plan_step_complete",
		Description: "Settle a step.", Parameters: []byte(`{"type":"object","properties":{},"additionalProperties":false}`)}}}
	old := cloudDSHDelegateTool(catalog)
	allowed := cloudDSHDelegateToolWithChildWait(catalog)
	if cloudDSHPinnedDelegateAllowsChildWait([]app.AgentToolDefinition{old}) {
		t.Fatal("an older delegate schema allowed a child wait")
	}
	defaults, _, err := cloudDSHRootToolDefinitions(catalog, true, false)
	if err != nil || cloudDSHPinnedDelegateAllowsChildWait(defaults) {
		t.Fatalf("default production root exposed unfinished child waits: %v", err)
	}
	if !cloudDSHPinnedDelegateAllowsChildWait([]app.AgentToolDefinition{allowed}) {
		t.Fatal("the pinned child-wait schema did not allow the authorized tool")
	}
	allowed.Parameters = []byte(`{"properties":{"tool_names":{"items":{}}}}`)
	if cloudDSHPinnedDelegateAllowsChildWait([]app.AgentToolDefinition{allowed}) {
		t.Fatal("a schema without an explicit allowlist allowed a child wait")
	}
}

func TestPlanChildWaitWakeDescribesTrustedSignalAccurately(t *testing.T) {
	for _, test := range []struct {
		source     task.TaskWaitEventSourceKind
		kind, want string
	}{
		{task.TaskWaitEventSourceWebhook, "resource_changed", "authorized external event"},
		{"timer", "recheck_due", "scheduled recheck time"},
		{"timer", "source_changed", "authorization or configuration changed"},
	} {
		output, err := cloudDSHChildWaitWakeOutputFor(&task.TaskWaitEvent{SourceKind: test.source, EventType: test.kind, EventID: "o1234567"})
		if err != nil || !strings.Contains(output, test.want) || !strings.Contains(output, "not") {
			t.Fatalf("misstated %s event: %q %v", test.kind, output, err)
		}
	}
	if _, err := cloudDSHChildWaitWakeOutputFor(&task.TaskWaitEvent{SourceKind: "timer", EventType: "unknown", EventID: "o1234567"}); err == nil {
		t.Fatal("unknown timer event was accepted")
	}
}

func TestPlanChildWaitIdleRejectsOtherInFlightRequests(t *testing.T) {
	wait := cloudDSHAgentRequest{phase: "tool", kind: "tool_call", activityID: "wait", digest: "wait-digest"}
	sibling := cloudDSHAgentRequest{phase: "tool", kind: "tool_call", activityID: "other", digest: "other-digest"}
	root := &cloudDSHSessionState{identity: cloudDSHIdentity{SessionID: "root"}, agentRequests: map[string]cloudDSHAgentRequest{}}
	child := &cloudDSHSessionState{identity: cloudDSHIdentity{SessionID: "child"}, agentRequests: map[string]cloudDSHAgentRequest{wait.key(): wait}}
	states := map[string]*cloudDSHSessionState{"root": root, "child": child}
	waits := map[string]cloudDSHChildWaitPending{"id": {state: child, request: wait}}
	if !cloudDSHOnlyPendingChildWaitRequests(states, waits) {
		t.Fatal("the sole tracked child wait was not idle")
	}
	root.agentRequests[sibling.key()] = sibling
	if cloudDSHOnlyPendingChildWaitRequests(states, waits) {
		t.Fatal("unsettled root work was treated as idle")
	}
	delete(root.agentRequests, sibling.key())
	states["sibling"] = &cloudDSHSessionState{identity: cloudDSHIdentity{SessionID: "sibling"},
		agentRequests: map[string]cloudDSHAgentRequest{sibling.key(): sibling}}
	if cloudDSHOnlyPendingChildWaitRequests(states, waits) {
		t.Fatal("unsettled sibling work was treated as idle")
	}
	delete(states, "sibling")
	delete(child.agentRequests, wait.key())
	if cloudDSHOnlyPendingChildWaitRequests(states, waits) {
		t.Fatal("a missing wait request was treated as idle")
	}
}

func TestPlanChildWaitCheckpointAndWakeReceiptSaveTogether(t *testing.T) {
	const session, callID, arguments = "child_1", "wait_call", `{"x":1}`
	const output = "Re-check the external condition."
	history := newCloudDSHCheckpointHistory(session)
	initial := cloudDSHCheckpointPayload(session, 0,
		checkpointTurnStart(0, "turn/start", map[string]any{"turn": 1}),
		checkpointTurnStart(1, "step/start", map[string]any{"turn": 1, "step": 1}),
		checkpointAssistantTextAndTool(2, "Waiting", callID, app.CloudDSHTaskWaitToolName, arguments),
		checkpointNamedToolCall(3, callID, app.CloudDSHTaskWaitToolName, arguments))
	if err := history.append(initial, 0, 3); err != nil {
		t.Fatal(err)
	}
	if err := history.noteToolResult(callID, app.CloudDSHTaskWaitToolName, []byte(arguments), app.AgentToolSucceeded, output, nil); err != nil {
		t.Fatal(err)
	}
	result := cloudDSHCheckpointPayload(session, 4, checkpointNamedToolResult(4, callID, output, 3))
	digest := sha256.Sum256(result)
	fence := app.AgentInstanceFence{TaskID: "task_1", OwnerID: "owner_1", AgentSessionID: "root_1"}
	state := &cloudDSHSessionState{identity: cloudDSHIdentity{TaskID: fence.TaskID, OwnerID: fence.OwnerID, SessionID: session},
		parentSessionID: fence.AgentSessionID, through: 3, checkpointDigest: make([]byte, 32), history: history}
	wake := cloudDSHChildWaitWake{wait: app.TaskPlanStepWait{TaskID: fence.TaskID, OwnerID: fence.OwnerID, TaskRevision: 1,
		AttemptID: "attempt_1", WaitSequence: 2, ChildSessionID: session, CallID: cloudDSHNamespacedToolCallID(fence.TaskID, session, callID), CheckpointThroughSequence: 3},
		eventID: "event_1", callID: callID, arguments: []byte(arguments), output: output}
	command := app.AgentCheckpointCommand{Fence: app.AgentCheckpointFence{AgentSessionID: session},
		From: 4, Through: 4, Digest: digest[:], Payload: result}
	checkpoints := &cloudDSHTestCheckpoints{}
	updated, consumed, err := saveCloudDSHCheckpointWithChildWait(context.Background(), checkpoints, state, command, fence, wake)
	if err != nil || !consumed || updated == nil || len(checkpoints.commands) != 1 || checkpoints.commands[0].PlanChildWait == nil {
		t.Fatalf("save did not include the exact wake receipt: consumed=%t err=%v", consumed, err)
	}
	if state.history.nextSeq != 4 || updated.nextSeq != 5 {
		t.Fatal("candidate checkpoint changed the original history before commit")
	}
	failed := &cloudDSHTestCheckpoints{err: errors.New("injected checkpoint failure")}
	if _, consumed, err := saveCloudDSHCheckpointWithChildWait(context.Background(), failed, state, command, fence, wake); err == nil || consumed || errors.Is(err, errCloudDSHBackgroundResultPending) {
		t.Fatal("failed checkpoint was reported consumed")
	}
	superseded := &cloudDSHTestCheckpoints{err: app.ErrTaskPlanStepWaitWakeSuperseded}
	if _, consumed, err := saveCloudDSHCheckpointWithChildWait(context.Background(), superseded, state, command, fence, wake); consumed ||
		!errors.Is(err, errCloudDSHBackgroundResultPending) || !errors.Is(err, app.ErrTaskPlanStepWaitWakeSuperseded) || state.history.nextSeq != 4 {
		t.Fatal("a superseded wake did not retain the original checkpoint for safe recovery")
	}
	changed := wake
	changed.output = "The condition has been met."
	if _, _, err := saveCloudDSHCheckpointWithChildWait(context.Background(), checkpoints, state, command, fence, changed); err == nil || len(checkpoints.commands) != 1 {
		t.Fatal("mismatched result reached checkpoint storage")
	}
}
