package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/hub"
	"morde/server/internal/domain/task"
)

func TestPostgresPlanAttemptBindingConcurrentReplayAndDispatch(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-attempt-concurrent", true)
	ctx := context.Background()
	enableTaskPlanAttemptContract(t, fixture)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete the work",
		Scope: "Authorized work", VerificationMethod: "Review output", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Do the work", Status: task.PlanStepPending,
			CompletionCriteria: []string{"Output available"}}}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "attempt-plan")
	child := createPlanAttemptTestChild(t, fixture, current, "terminal_exec")
	call, op := makePlanAttemptChildOperation(t, fixture, current, child, "attempt-call", "terminal_exec")
	modelCall := planAttemptChildModelCall(t, fixture, current, child, "attempt-call", "terminal_exec")
	created, replayed, err := fixture.route.store.CreateOperation(ctx, op, current.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create operation: replayed=%v err=%v", replayed, err)
	}
	stepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "attempt-call-step", task.StepRunning, "")

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- fixture.route.store.BindCloudDSHTaskPlanStepOperation(ctx, current, 1, "work", call, created)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("same call replay failed: %v", err)
		}
	}
	var count, bound int
	var state string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*),min(state) FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).
		Scan(&count, &state); err != nil || count != 1 || state != "running" {
		t.Fatalf("child attempt count=%d state=%q err=%v", count, state, err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_step_execution_bindings b
JOIN task_plan_node_attempts a ON a.attempt_id=b.attempt_id WHERE b.task_id=$1 AND b.plan_step_id='work' AND b.execution_kind='operation'`, current.ID).
		Scan(&bound); err != nil || bound != 1 {
		t.Fatalf("attempt bindings=%d err=%v", bound, err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, 1, "work", task.OperationDispatched)); err != nil {
		t.Fatalf("dispatch operation: %v", err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, modelCall, app.AgentToolCallUsageDispatched, app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatalf("record dispatched usage: %v", err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT state FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).Scan(&state); err != nil || state != "running" {
		t.Fatalf("dispatched attempt state=%q err=%v", state, err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, 0, "", task.OperationUnknown)); err != nil {
		t.Fatalf("record actual unknown operation: %v", err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, modelCall, app.AgentToolCallUsageUnknown, app.AgentToolUsageEvidenceOutcomeUnknown); err != nil {
		t.Fatalf("record unknown usage: %v", err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT state FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).Scan(&state); err != nil || state != "unknown" {
		t.Fatalf("unknown operation did not mark its attempt: state=%q err=%v", state, err)
	}
	if err := fixture.route.store.BindCloudDSHTaskPlanStepOperation(ctx, current, 1, "work", call, created); err != nil {
		t.Fatalf("replay of original unknown call failed: %v", err)
	}
	secondCall, secondOp := makePlanAttemptChildOperation(t, fixture, current, child, "attempt-next-call", "terminal_exec")
	second, _, err := fixture.route.store.CreateOperation(ctx, secondOp, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBinding(t, fixture, current, secondCall, "attempt-next-step")
	if err := fixture.route.store.BindCloudDSHTaskPlanStepOperation(ctx, current, 1, "work", secondCall, second); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unknown attempt accepted a new binding: %v", err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, 0, "", task.OperationSucceeded)); err != nil {
		t.Fatalf("reconcile original operation: %v", err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "reconciled-call-step", task.StepSucceeded, stepID)
	if err := fixture.route.store.BindCloudDSHTaskPlanStepOperation(ctx, current, 1, "work", secondCall, second); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unsettled call receipt was accepted: %v", err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, modelCall, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceWorkerResult); err != nil {
		t.Fatalf("settle original usage: %v", err)
	}
	if err := fixture.route.store.BindCloudDSHTaskPlanStepOperation(ctx, current, 1, "work", secondCall, second); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("uncheckpointed result was accepted: %v", err)
	}
	savePlanAttemptChildResultCheckpoint(t, fixture, child)
	thirdCall, thirdOp := makePlanAttemptChildOperation(t, fixture, current, child, "attempt-after-checkpoint", "terminal_exec")
	third, _, err := fixture.route.store.CreateOperation(ctx, thirdOp, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBinding(t, fixture, current, thirdCall, "attempt-after-checkpoint-step")
	if err := fixture.route.store.BindCloudDSHTaskPlanStepOperation(ctx, current, 1, "work", thirdCall, third); err != nil {
		t.Fatalf("reconciled attempt could not continue: %v", err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*),min(state) FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).
		Scan(&count, &state); err != nil || count != 1 || state != "running" {
		t.Fatalf("reconciled attempt count=%d state=%q err=%v", count, state, err)
	}
}

func TestPostgresPlanAttemptRollsBackWithBinding(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-attempt-rollback", true)
	ctx := context.Background()
	enableTaskPlanAttemptContract(t, fixture)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete the work",
		Scope: "Authorized work", VerificationMethod: "Review output", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Do the work", Status: task.PlanStepPending,
			CompletionCriteria: []string{"Output available"}}}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "rollback-plan")
	child := createPlanAttemptTestChild(t, fixture, current, "terminal_exec")
	call, op := makePlanAttemptChildOperation(t, fixture, current, child, "rollback-call", "terminal_exec")
	created, _, err := fixture.route.store.CreateOperation(ctx, op, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBinding(t, fixture, current, call, "rollback-call-step")
	forced := errors.New("simulate transaction interruption")
	err = fixture.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := bindCloudDSHTaskPlanStepOperationInTx(ctx, tx, current, 1, "work", call, created); err != nil {
			return err
		}
		return forced
	})
	if !errors.Is(err, forced) {
		t.Fatalf("transaction returned %v", err)
	}
	var attempts, bindings int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM task_plan_node_attempts WHERE task_id=$1),
(SELECT count(*) FROM task_plan_step_execution_bindings WHERE task_id=$1 AND execution_kind='operation')`, current.ID).Scan(&attempts, &bindings); err != nil || attempts != 1 || bindings != 0 {
		t.Fatalf("rolled back attempts=%d bindings=%d err=%v", attempts, bindings, err)
	}
}

func TestPostgresPlanAttemptReclaimMarksDispatchedHostUnknown(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-attempt-expired-host", true)
	enableTaskPlanAttemptContract(t, fixture)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete work",
		Scope: "Authorized work", VerificationMethod: "Review result", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Execute work", Status: task.PlanStepPending}}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "reclaim-host-plan")
	child := createPlanAttemptTestChild(t, fixture, current, "terminal_exec")
	call, operation := makePlanAttemptChildOperation(t, fixture, current, child, "reclaim-host-call", "terminal_exec")
	if _, _, err := fixture.route.store.CreateOperation(ctx, operation, current.Lease.Owner); err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "reclaim-host-call-step", task.StepRunning, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, operation, 1, "work", task.OperationDispatched)); err != nil {
		t.Fatal(err)
	}
	var originalAttempt string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT attempt_id FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).Scan(&originalAttempt); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}
	reclaimed, found, err := fixture.route.store.ClaimNextTask(ctx, "replacement-plan-worker", time.Minute)
	if err != nil || !found || reclaimed.ID != current.ID || reclaimed.Lease.Version <= current.Lease.Version {
		t.Fatalf("reclaim Task: found=%t task=%q lease=%d err=%v", found, reclaimed.ID, reclaimed.Lease.Version, err)
	}
	var attemptID, attemptState, operationState string
	var count int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT min(attempt_id),min(state),count(*) FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).
		Scan(&attemptID, &attemptState, &count); err != nil {
		t.Fatal(err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT status FROM task_operations WHERE id=$1`, operation.ID).Scan(&operationState); err != nil {
		t.Fatal(err)
	}
	if count != 1 || attemptID != originalAttempt || attemptState != "unknown" || operationState != "unknown" {
		t.Fatalf("reclaim changed source/attempt identity: count=%d attempt=%q state=%q operation=%q", count, attemptID, attemptState, operationState)
	}
}

func TestPostgresPlanAttemptTracksUnknownMCPHubAndChildSources(t *testing.T) {
	for _, kind := range []string{"mcp", "hub", "child"} {
		t.Run(kind, func(t *testing.T) {
			fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-attempt-unknown-"+kind, kind == "hub")
			ctx := context.Background()
			enableTaskPlanAttemptContract(t, fixture)
			plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete work",
				Scope: "Authorized work", VerificationMethod: "Review result", CostEstimateState: "unknown",
				Steps: []task.PlanStep{{ID: "work", Title: "Execute work", Status: task.PlanStepPending}}}
			current := commitTaskPlanForStepBinding(t, fixture, plan, "unknown-"+kind+"-plan")
			if kind == "mcp" {
				call, operation := taskPlanMCPConnectorOperationFixture(t, fixture, current, "unknown-mcp-call",
					"morde_web_search", taskPlanStepTestDigest("search"))
				prepared, _, err := fixture.route.store.PrepareMCPConnectorOperation(ctx, operation, current.Lease.Owner)
				if err != nil {
					t.Fatal(err)
				}
				commitToolCallStepForPlanBinding(t, fixture, current, call, "unknown-mcp-step")
				prepared.PlanRevision, prepared.PlanStepID = 1, "work"
				dispatched, err := fixture.route.store.MarkMCPConnectorOperationDispatched(ctx, prepared, current.Lease.Owner)
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := fixture.route.store.MarkMCPConnectorOperationUnknown(ctx, dispatched, current.Lease.Owner, "unconfirmed result"); err != nil {
						t.Fatalf("mark/replay unknown MCP outcome: %v", err)
					}
				}
			} else if kind == "hub" {
				targetID := mustID(t, domain.NewClientInstallationID)
				if _, err := fixture.route.store.pool.Exec(ctx, `INSERT INTO client_installations (id,owner_id,display_name,platform,expires_at)
VALUES ($1,$2,'Task target','desktop',clock_timestamp()+interval '1 day')`, targetID, current.OwnerID); err != nil {
					t.Fatal(err)
				}
				callID := "unknown-hub-call"
				toolName := "morde_hub_command_" + targetID + "_v1"
				child := createPlanAttemptTestChild(t, fixture, current, toolName)
				call := makePlanAttemptChildCall(t, fixture, current, child, callID, toolName)
				digest := call.RequestDigest
				operation := app.TaskHubOperation{OwnerID: current.OwnerID, TaskID: current.ID,
					Key: app.AgentOperationKey(callID), ToolName: toolName, TargetInstallationID: targetID,
					Action: hub.ActionCommand, TaskAuthorizationVersion: current.Authorization.Version, TargetGrantVersion: 1,
					LeaseVersion: current.Lease.Version, RequestHash: taskPlanStepTestDigest("hub target request"),
					Status: task.OperationPrepared, AgentSessionID: call.AgentSessionID, CallID: callID,
					ToolCallDigest: digest, PlanTaskRevision: *current.CurrentRevision, PlanRevision: 1, PlanStepID: "work"}
				prepared, _, err := fixture.route.store.PrepareTaskHubOperation(ctx, operation, current.Lease.Owner)
				if err != nil {
					t.Fatal(err)
				}
				commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "unknown-hub-step", task.StepRunning, "")
				if err := fixture.route.store.MarkTaskHubOperationDispatched(ctx, prepared, current.Lease.Owner); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := fixture.route.store.MarkTaskHubOperationUnknown(ctx, prepared, current.Lease.Owner); err != nil {
						t.Fatalf("mark/replay unknown Hub outcome: %v", err)
					}
				}
			} else {
				children, err := app.NewAgentChildSessionService(fixture.route.store)
				if err != nil {
					t.Fatal(err)
				}
				child, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
					ParentSessionID: fixture.fence.AgentSessionID, SpawnKey: "unknown-child-call", PlanStepID: "work", PlanRevision: 1,
					RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, fixture.route.store, current.ID, current.OwnerID, fixture.fence.AgentSessionID),
					Arguments:                     []byte(`{"objective":"perform work"}`), Title: "Work", AllowedTools: []string{"workspace_read"}})
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if _, _, err := children.Settle(ctx, app.AgentChildSessionSettleCommand{Fence: fixture.fence,
						ActorSessionID: fixture.fence.AgentSessionID, SessionID: child.SessionID, Status: task.StepUnknown,
						CheckpointThrough: -1, Summary: "Result could not be confirmed."}); err != nil {
						t.Fatalf("mark/replay unknown child outcome: %v", err)
					}
				}
			}
			var count int
			var state string
			if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*),min(state) FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).
				Scan(&count, &state); err != nil || count != 1 || state != "unknown" {
				t.Fatalf("unknown attempt state count=%d state=%q err=%v", count, state, err)
			}
		})
	}
}

func enableTaskPlanAttemptContract(t *testing.T, fixture s03AgentTaskFixture) {
	t.Helper()
	if _, err := fixture.route.store.pool.Exec(context.Background(), `INSERT INTO task_plan_dag_contracts(task_id,owner_id,version)
VALUES($1,$2,1)`, fixture.task.ID, fixture.task.OwnerID); err != nil {
		t.Fatalf("select test DAG contract: %v", err)
	}
}

func createPlanAttemptTestChild(t *testing.T, fixture s03AgentTaskFixture, current task.Task, toolName string) app.AgentChildSession {
	t.Helper()
	ctx := context.Background()
	children, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: fixture.fence.AgentSessionID, SpawnKey: "delegate-plan-work", PlanStepID: "work", PlanRevision: 1,
		RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, fixture.route.store, current.ID, current.OwnerID, fixture.fence.AgentSessionID),
		Arguments:                     []byte(`{"objective":"perform authorized work"}`), Title: "Work", AllowedTools: []string{toolName}})
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(fixture.route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	saveStep5AgentChildCheckpoint(t, ctx, checkpoints, fixture, child)
	return child
}

func makePlanAttemptChildCall(t *testing.T, fixture s03AgentTaskFixture, current task.Task, child app.AgentChildSession,
	callID, toolName string) app.TaskToolCallProgress {
	t.Helper()
	call := planAttemptChildModelCall(t, fixture, current, child, callID, toolName)
	admission, err := fixture.route.store.AdmitAgentToolCall(context.Background(), call, false)
	if err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit child call: status=%q err=%v", admission.Status, err)
	}
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	progress := taskPlanBindingToolCall(fixture, current, callID, toolName, digest[:])
	progress.AgentSessionID = child.SessionID
	return progress
}

func planAttemptChildModelCall(t *testing.T, fixture s03AgentTaskFixture, current task.Task, child app.AgentChildSession,
	callID, toolName string) app.ModelToolCall {
	t.Helper()
	call := fixture.call(callID, toolName, `{"morde_plan_step_id":"work","morde_plan_revision":1}`)
	call.TaskFence.AgentSessionID, call.TaskFence.AgentRootSessionID = child.SessionID, fixture.fence.AgentSessionID
	call.TaskFence.TaskRevision = *current.CurrentRevision
	if err := fixture.route.store.pool.QueryRow(context.Background(), `SELECT checkpoint_through_seq FROM task_agent_sessions
WHERE task_id=$1 AND session_id=$2`, current.ID, child.SessionID).Scan(&call.TaskFence.ThroughSequence); err != nil {
		t.Fatal(err)
	}
	return call
}

func savePlanAttemptChildResultCheckpoint(t *testing.T, fixture s03AgentTaskFixture, child app.AgentChildSession) {
	t.Helper()
	checkpoints, err := app.NewAgentCheckpointService(fixture.route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(fmt.Sprintf(`{"header":{"id":%q},"from_seq":1,"events":[{"seq":1,"text":"confirmed operation result"}]}`, child.SessionID))
	digest := sha256.Sum256(payload)
	if _, err := checkpoints.Save(context.Background(), app.AgentCheckpointCommand{Fence: app.AgentCheckpointFence{
		TaskID: fixture.task.ID, OwnerID: fixture.task.OwnerID, InitiatorID: fixture.fence.InitiatorID,
		AgentInstanceID: fixture.fence.AgentInstanceID, AgentGeneration: fixture.fence.AgentGeneration,
		AgentSessionID: child.SessionID, AgentRootSessionID: fixture.fence.AgentSessionID,
		AuthorizationVersion: fixture.fence.AuthorizationVersion, LeaseOwner: fixture.fence.LeaseOwner,
		LeaseVersion: fixture.fence.LeaseVersion, EngineVersion: fixture.fence.EngineVersion,
		ProfileVersion: fixture.fence.ProfileVersion}, From: 1, Through: 1, Digest: digest[:], Payload: payload}); err != nil {
		t.Fatalf("save child operation-result checkpoint: %v", err)
	}
}

func makePlanAttemptChildOperation(t *testing.T, fixture s03AgentTaskFixture, current task.Task, child app.AgentChildSession,
	callID, toolName string) (app.TaskToolCallProgress, task.Operation) {
	t.Helper()
	call := makePlanAttemptChildCall(t, fixture, current, child, callID, toolName)
	_, operation := taskPlanStepOperationFixture(t, fixture, current, callID, toolName, call.RequestDigest)
	return call, operation
}
