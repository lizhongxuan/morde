package postgres

import (
	"context"
	"fmt"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresPlanChildToolIsBoundToDelegatedAttempt(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-child-tool-actor", true)
	enableTaskPlanAttemptContract(t, fixture)
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=100 WHERE id=$1`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fixture.task = refreshPlanAttemptTask(t, fixture, fixture.task)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete independent work",
		Scope: "Authorized workspace", VerificationMethod: "Review each result", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "a", Title: "First task", Status: task.PlanStepPending},
			{ID: "b", Title: "Second task", Status: task.PlanStepPending}}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "child-actor-plan")
	children, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(fixture.route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	childFor := func(stepID string) app.AgentChildSession {
		t.Helper()
		child, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
			ParentSessionID: fixture.fence.AgentSessionID, SpawnKey: "delegate-" + stepID, PlanStepID: stepID, PlanRevision: 1,
			RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, fixture.route.store, current.ID, current.OwnerID, fixture.fence.AgentSessionID),
			Arguments:                     []byte(fmt.Sprintf(`{"objective":"work on %s"}`, stepID)), Title: "Work " + stepID,
			AllowedTools: []string{"morde_web_search", "morde_workspace_read", "terminal_exec"}})
		if err != nil {
			t.Fatalf("create child %s: %v", stepID, err)
		}
		saveStep5AgentChildCheckpoint(t, ctx, checkpoints, fixture, child)
		return child
	}
	childA, childB := childFor("a"), childFor("b")
	makeOperation := func(child app.AgentChildSession, stepID, callID, toolName string) task.Operation {
		t.Helper()
		arguments := fmt.Sprintf(`{"command":"true","morde_plan_step_id":%q,"morde_plan_revision":1}`, stepID)
		call := fixture.call(callID, toolName, arguments)
		call.TaskFence.AgentSessionID = child.SessionID
		call.TaskFence.AgentRootSessionID = fixture.fence.AgentSessionID
		call.TaskFence.TaskRevision = *current.CurrentRevision
		admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false)
		if err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("admit child call %s: status=%q err=%v", callID, admission.Status, err)
		}
		digest, err := app.AgentToolCallRequestDigest(call)
		if err != nil {
			t.Fatal(err)
		}
		toolCall, operation := taskPlanStepOperationFixture(t, fixture, current, callID, toolName, digest[:])
		toolCall.AgentSessionID = child.SessionID
		if _, _, err := fixture.route.store.CreateOperation(ctx, operation, current.Lease.Owner); err != nil {
			t.Fatal(err)
		}
		commitToolCallStepForPlanBindingWithStatus(t, fixture, current, toolCall, "child-tool-"+callID, task.StepRunning, "")
		return operation
	}
	a := makeOperation(childA, "a", "child-a-allowed", "terminal_exec")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, a, 1, "a", task.OperationDispatched)); err != nil {
		t.Fatalf("child could not dispatch its delegated step: %v", err)
	}
	var attemptID string
	var count int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(DISTINCT b.attempt_id),min(b.attempt_id)
FROM task_plan_step_execution_bindings b WHERE b.task_id=$1 AND b.plan_step_id='a'
 AND ((b.execution_kind='child_session' AND b.execution_id=$2) OR (b.execution_kind='operation' AND b.execution_id=$3))`,
		current.ID, childA.SessionID, a.ID).Scan(&count, &attemptID); err != nil || count != 1 || attemptID == "" {
		t.Fatalf("child and tool were not bound to one attempt: count=%d attempt=%q err=%v", count, attemptID, err)
	}
	wrongStep := makeOperation(childA, "b", "child-a-wrong-step", "terminal_exec")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, wrongStep, 1, "b", task.OperationDispatched)); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("child used a different plan node: %v", err)
	}
	wrongTool := makeOperation(childB, "b", "child-b-wrong-tool", "shell_exec")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, wrongTool, 1, "b", task.OperationDispatched)); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("child used a tool outside its delegated allowlist: %v", err)
	}
	b := makeOperation(childB, "b", "child-b-allowed", "terminal_exec")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, b, 1, "b", task.OperationDispatched)); err != nil {
		t.Fatalf("independent child could not dispatch its own node: %v", err)
	}
	var different bool
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(DISTINCT attempt_id)=2 FROM task_plan_node_attempts
WHERE task_id=$1 AND plan_step_id IN ('a','b')`, current.ID).Scan(&different); err != nil || !different {
		t.Fatalf("independent children did not keep distinct attempts: distinct=%v err=%v", different, err)
	}
	admitChildCall := func(child app.AgentChildSession, callID, toolName string) app.TaskToolCallProgress {
		t.Helper()
		call := fixture.call(callID, toolName, `{"morde_plan_step_id":"a","morde_plan_revision":1}`)
		call.TaskFence.AgentSessionID, call.TaskFence.AgentRootSessionID = child.SessionID, fixture.fence.AgentSessionID
		call.TaskFence.TaskRevision = *current.CurrentRevision
		admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false)
		if err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("admit child %s call: status=%q err=%v", toolName, admission.Status, err)
		}
		digest, err := app.AgentToolCallRequestDigest(call)
		if err != nil {
			t.Fatal(err)
		}
		progress := taskPlanBindingToolCall(fixture, current, callID, toolName, digest[:])
		progress.AgentSessionID = child.SessionID
		return progress
	}
	readCall := admitChildCall(childA, "child-a-read", "morde_workspace_read")
	if err := fixture.route.store.AdmitCloudDSHTaskPlanStepRead(ctx, current, 1, "a", readCall); err != nil {
		t.Fatalf("admit delegated direct read: %v", err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, readCall, "child-a-read-complete", task.StepSucceeded, "")
	if err := fixture.route.store.SettleCloudDSHTaskPlanStepRead(ctx, current, 1, "a", readCall, taskPlanStepTestDigest("read result")); err != nil {
		t.Fatalf("settle delegated direct read: %v", err)
	}
	mcpCall := admitChildCall(childA, "child-a-search", "morde_web_search")
	_, mcpOperation := taskPlanMCPConnectorOperationFixture(t, fixture, current, mcpCall.CallKey, mcpCall.ToolName, mcpCall.RequestDigest)
	mcpOperation.HostID = current.HostID
	prepared, _, err := fixture.route.store.PrepareMCPConnectorOperation(ctx, mcpOperation, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, mcpCall, "child-a-search-dispatched", task.StepRunning, "")
	prepared.PlanRevision, prepared.PlanStepID = 1, "a"
	if _, err := fixture.route.store.MarkMCPConnectorOperationDispatched(ctx, prepared, current.Lease.Owner); err != nil {
		t.Fatalf("dispatch delegated MCP search: %v", err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(DISTINCT attempt_id) FROM task_plan_step_execution_bindings
WHERE task_id=$1 AND plan_step_id='a' AND agent_session_id=$2`, current.ID, childA.SessionID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("child tools did not share their delegated attempt: count=%d err=%v", count, err)
	}
}
