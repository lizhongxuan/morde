package postgres

import (
	"context"
	"crypto/sha256"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresPlanChildResultRequiresRecordedCurrentCheckpoint(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-child-text-result", false)
	enableTaskPlanAttemptContract(t, fixture)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Review the request",
		Scope: "Authorized request", VerificationMethod: "Review the result", CostEstimateState: "unknown",
		Steps: []task.PlanStep{
			{ID: "review", Title: "Review", Status: task.PlanStepPending, Outputs: []string{"review result"},
				VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "next", Title: "Continue", Status: task.PlanStepPending, DependsOn: []string{"review"}},
		}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "child-result-plan")
	children, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: fixture.fence.AgentSessionID, SpawnKey: "dag-child-text", PlanStepID: "review", PlanRevision: 1,
		RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, fixture.route.store, current.ID, current.OwnerID, fixture.fence.AgentSessionID),
		Arguments:                     []byte(`{"objective":"review"}`), Title: "Review", AllowedTools: []string{"workspace_read"}})
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(fixture.route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	checkpointDigest := saveStep5AgentChildCheckpoint(t, ctx, checkpoints, fixture, child)
	result := "Review complete."
	resultDigest := sha256.Sum256([]byte(result))
	child, _, err = children.Settle(ctx, app.AgentChildSessionSettleCommand{Fence: fixture.fence,
		ActorSessionID: fixture.fence.AgentSessionID, SessionID: child.SessionID, Status: task.StepSucceeded,
		CheckpointThrough: 0, CheckpointDigest: checkpointDigest, Summary: result,
		ResultBytes: int64(len(result)), ResultSHA256: resultDigest[:]})
	if err != nil {
		t.Fatal(err)
	}
	needed, err := children.NeedsVerifiedTaskPlanChildResult(ctx, fixture.fence, child)
	if err != nil || !needed {
		t.Fatalf("bound result not recognized: needed=%v err=%v", needed, err)
	}
	request := app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1, PlanStepID: "review",
		ReceiptID: "missing-child-result", ReceiptDigest: taskPlanStepTestDigest("finish without proof"),
		OutputReferences: []app.TaskPlanOutputReference{{Kind: "child_result", ID: child.SessionID}}}
	first, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || first.State != "rejected" {
		t.Fatalf("missing proof was not rejected: %+v err=%v", first, err)
	}
	if _, err := children.RecordVerifiedTaskPlanChildResult(ctx, fixture.fence, child, "different result"); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("changed result accepted: %v", err)
	}
	if ok, err := children.RecordVerifiedTaskPlanChildResult(ctx, fixture.fence, child, result); err != nil || !ok {
		t.Fatalf("record verified result: recorded=%v err=%v", ok, err)
	}
	if ok, err := children.RecordVerifiedTaskPlanChildResult(ctx, fixture.fence, child, result); err != nil || !ok {
		t.Fatalf("repeat verified result: recorded=%v err=%v", ok, err)
	}
	replay, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || replay.State != "rejected" || !replay.Replayed {
		t.Fatalf("rejection not replayed: %+v err=%v", replay, err)
	}
	request.ReceiptID = "verified-child-result"
	request.ReceiptDigest = taskPlanStepTestDigest("finish with proof")
	finished, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || finished.State != "succeeded" {
		t.Fatalf("verified child result not accepted: %+v err=%v", finished, err)
	}
	replay, err = fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || replay.State != "succeeded" || !replay.Replayed || replay.AttemptID != finished.AttemptID {
		t.Fatalf("verified result replay: %+v err=%v", replay, err)
	}
	changed := request
	changed.OutputReferences = []app.TaskPlanOutputReference{{Kind: "child_result", ID: "other-child"}}
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("same completion receipt accepted a different child: %v", err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", true, "")
	if _, err := fixture.route.store.pool.Exec(ctx, `DELETE FROM task_agent_checkpoints
WHERE task_id=$1 AND owner_id=$2 AND agent_session_id=$3`, current.ID, current.OwnerID, child.SessionID); err != nil {
		t.Fatal(err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", false, planStepReadinessEvidenceMissing)
}
