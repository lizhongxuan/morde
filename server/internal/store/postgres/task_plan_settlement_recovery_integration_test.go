package postgres

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestTaskPlanSettlementAdoptsOnlyFinishedAttemptAfterStoppedAgent(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-settlement-recovery", false)
	enableTaskPlanAttemptContract(t, fixture)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Review the request",
		Scope: "Authorized scope", VerificationMethod: "Review the result", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "review", Title: "Review", Status: task.PlanStepPending,
			Outputs: []string{"review result"}, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable}}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "adoption-plan")
	children, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: fixture.fence.AgentSessionID, SpawnKey: "adoption-child", PlanStepID: "review", PlanRevision: 1,
		RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, fixture.route.store, current.ID, current.OwnerID, fixture.fence.AgentSessionID),
		Arguments:                     []byte(`{"objective":"review"}`), Title: "Review", AllowedTools: []string{"workspace_read"}})
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(fixture.route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := saveStep5AgentChildCheckpoint(t, ctx, checkpoints, fixture, child)
	result := "Completed review."
	resultDigest := sha256.Sum256([]byte(result))
	child, _, err = children.Settle(ctx, app.AgentChildSessionSettleCommand{Fence: fixture.fence,
		ActorSessionID: fixture.fence.AgentSessionID, SessionID: child.SessionID, Status: task.StepSucceeded,
		CheckpointThrough: 0, CheckpointDigest: checkpoint, Summary: result,
		ResultBytes: int64(len(result)), ResultSHA256: resultDigest[:]})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := children.RecordVerifiedTaskPlanChildResult(ctx, fixture.fence, child, result); err != nil || !ok {
		t.Fatalf("record child result: ok=%t err=%v", ok, err)
	}
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	key, nonce := make([]byte, 32), make([]byte, 32)
	key[0], nonce[0] = 0x53, 0x39
	authenticator, err := app.NewAgentStopAuthenticator(fixture.fence.SupervisorID, key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(fixture.route.store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instances.ConfirmStopped(ctx, signAgentLifecycleReceipt(t, key, fixture.fence, nonce)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}
	reclaimed, found, err := fixture.route.store.ClaimNextTask(ctx, "settlement-adoption-worker", time.Minute)
	if err != nil || !found || reclaimed.ID != current.ID {
		t.Fatalf("claim: found=%t err=%v", found, err)
	}
	newFence := fixture.fence
	newFence.AgentInstanceID, newFence.AgentGeneration = "settlement-adoption-instance", 0
	newFence.LeaseOwner, newFence.LeaseVersion = reclaimed.Lease.Owner, reclaimed.Lease.Version
	newNonce := make([]byte, 32)
	newNonce[0] = 0x61
	if _, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: newFence, SupervisorNonce: newNonce, LeaseDuration: app.MaxAgentLease}); err != nil {
		t.Fatal(err)
	}
	details, err := fixture.route.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	current = details.Task
	request := app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1, PlanStepID: "review",
		OutputReferences: []app.TaskPlanOutputReference{{Kind: "child_result", ID: child.SessionID}}}
	reject := func(label string) {
		t.Helper()
		request.ReceiptID, request.ReceiptDigest = label, taskPlanStepTestDigest(label)
		result, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
		if err != nil || result.State != "rejected" {
			t.Fatalf("%s was not rejected: %+v err=%v", label, result, err)
		}
		var generation int64
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT agent_generation FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).Scan(&generation); err != nil || generation != fixture.fence.AgentGeneration {
			t.Fatalf("rejected settlement changed attempt generation: %d %v", generation, err)
		}
	}
	var originalStop []byte
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT stop_receipt FROM task_agent_instances WHERE task_id=$1 AND agent_generation=$2`, current.ID, fixture.fence.AgentGeneration).Scan(&originalStop); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_agent_instances SET stop_receipt='tampered' WHERE task_id=$1 AND agent_generation=$2`, current.ID, fixture.fence.AgentGeneration); err != nil {
		t.Fatal(err)
	}
	reject("invalid-stop-proof")
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_agent_instances SET stop_receipt=$3 WHERE task_id=$1 AND agent_generation=$2`, current.ID, fixture.fence.AgentGeneration, originalStop); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_plan_node_attempts SET state='unknown' WHERE task_id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}
	reject("unknown-attempt")
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_plan_node_attempts SET state='running' WHERE task_id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}
	request.OutputReferences[0].ID = "other-child"
	reject("other-child-output")
	request.OutputReferences[0].ID = child.SessionID
	request.ReceiptID, request.ReceiptDigest = "valid-adoption", taskPlanStepTestDigest("valid-adoption")
	settled, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || settled.State != "succeeded" {
		t.Fatalf("stopped Agent's completed child was not adopted: %+v err=%v", settled, err)
	}
	var generation int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT agent_generation FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).Scan(&generation); err != nil || generation != current.AgentGeneration {
		t.Fatalf("settled attempt is not bound to the new Agent: generation=%d err=%v", generation, err)
	}
}
