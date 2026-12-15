package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestPostgresDAGContractCompletesSimpleTaskWithoutPlan(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "dag-v1"}[strict], func(t *testing.T) {
			completeSimpleTaskWithoutPlan(t, strict)
		})
	}
}

func completeSimpleTaskWithoutPlan(t *testing.T, strict bool) {
	t.Helper()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-simple-no-plan", false)
	ctx := context.Background()
	if strict {
		enableTaskPlanAttemptContract(t, fixture)
	}
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	current := refreshPlanAttemptTask(t, fixture, fixture.task)
	if current.CurrentRevision == nil || len(current.CheckpointDigest) != 32 {
		t.Fatal("current task checkpoint is unavailable")
	}
	stepID := mustID(t, domain.NewStepID)
	var sequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, current.ID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"status": "completed", "source": "simple-task"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixture.route.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: current.ID,
		LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version, Status: task.StatusCompleted,
		CurrentStep: stepID, Result: "The requested simple work is complete.", Usage: current.Usage,
		Steps: []task.Step{{ID: stepID, TaskID: current.ID, Sequence: sequence, Kind: "result", Status: task.StepSucceeded,
			Title: "Complete Task", Summary: "Delivered the result."}},
		AgentCompletionFence: &app.TaskAgentCompletionFence{AgentSessionID: fixture.fence.AgentSessionID,
			AgentInstanceID: fixture.fence.AgentInstanceID, AgentGeneration: fixture.fence.AgentGeneration,
			AuthorizationVersion: fixture.fence.AuthorizationVersion, CheckpointThroughSequence: 0,
			CheckpointDigest: current.CheckpointDigest},
		Event: task.Event{TaskID: current.ID, Type: "task.result", Payload: payload}})
	if err != nil {
		t.Fatalf("complete simple Task with no plan: %v", err)
	}
	details, err := fixture.route.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || details.Task.Status != task.StatusCompleted || details.Plan != nil {
		t.Fatalf("simple Task result status=%q plan=%v err=%v", details.Task.Status, details.Plan, err)
	}
	var attempts int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).
		Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("simple Task unexpectedly created attempts=%d err=%v", attempts, err)
	}
}

func TestPostgresDAGContractCompletionGatesCurrentRevision(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-completion-current-revision", true)
	ctx := context.Background()
	enableTaskPlanAttemptContract(t, fixture)
	// This fixture represents a task whose revised instructions were already
	// accepted. Prior revisions must not make the current work complete.
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	plan := task.Plan{TaskRevision: 1, Revision: 1, Goal: "Complete the revised work",
		Scope: "Authorized work", VerificationMethod: "Review outcome", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Perform revised work", Status: task.PlanStepPending,
			VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable}}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "dag-revision-one-plan")
	settlePlanNodeOperation(t, fixture, current, "work")
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	current = refreshPlanAttemptTask(t, fixture, current)
	if current.CurrentRevision == nil || *current.CurrentRevision != 1 || len(current.CheckpointDigest) != 32 {
		t.Fatalf("revision or checkpoint unavailable: revision=%v", current.CurrentRevision)
	}
	stepID := mustID(t, domain.NewStepID)
	var sequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, current.ID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"status": "completed", "source": "revision-test"})
	if err != nil {
		t.Fatal(err)
	}
	progress := app.TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: stepID, Result: "Revised work is complete.", Usage: current.Usage,
		Steps: []task.Step{{ID: stepID, TaskID: current.ID, Sequence: sequence, Kind: "result", Status: task.StepSucceeded,
			Title: "Complete task", Summary: "Delivered the revised result."}},
		AgentCompletionFence: &app.TaskAgentCompletionFence{AgentSessionID: fixture.fence.AgentSessionID,
			AgentInstanceID: fixture.fence.AgentInstanceID, AgentGeneration: fixture.fence.AgentGeneration,
			AuthorizationVersion: fixture.fence.AuthorizationVersion, CheckpointThroughSequence: 0,
			CheckpointDigest: current.CheckpointDigest},
		Event: task.Event{TaskID: current.ID, Type: "task.result", Payload: payload}}
	if _, err := fixture.route.store.CommitTaskProgress(ctx, progress); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("completion without a settled node = %v, want conflict", err)
	}
	var status string
	var resultEvents int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT status,
(SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='task.result') FROM tasks WHERE id=$1`, current.ID).
		Scan(&status, &resultEvents); err != nil || status != string(task.StatusRunning) || resultEvents != 0 {
		t.Fatalf("rejected completion changed Task: status=%q results=%d err=%v", status, resultEvents, err)
	}
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1,
		PlanStepID: "work", ReceiptID: "complete-revision-one", ReceiptDigest: taskPlanStepTestDigest("revised work")}); err != nil {
		t.Fatalf("settle revised node: %v", err)
	}
	if _, err := fixture.route.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("complete Task after its current node is verified: %v", err)
	}
	details, err := fixture.route.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || details.Task.Status != task.StatusCompleted || details.Task.CurrentRevision == nil || *details.Task.CurrentRevision != 1 {
		t.Fatalf("completed revised Task status=%q revision=%v err=%v", details.Task.Status, details.Task.CurrentRevision, err)
	}
}

func TestPostgresDAGContractAllowsToolWhenNoPlanExists(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-tool-no-plan", true)
	ctx := context.Background()
	enableTaskPlanAttemptContract(t, fixture)
	current := refreshPlanAttemptTask(t, fixture, fixture.task)
	call, operation := taskPlanStepOperationFixture(t, fixture, current, "no-plan-call", "terminal_exec",
		taskPlanStepTestDigest("simple tool call"))
	if _, _, err := fixture.route.store.CreateOperation(ctx, operation, current.Lease.Owner); err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBinding(t, fixture, current, call, "simple-tool-step")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, operation, 0, "", task.OperationDispatched)); err != nil {
		t.Fatalf("dispatch simple Task tool without a plan: %v", err)
	}
	var attempts int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_node_attempts WHERE task_id=$1`, current.ID).
		Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("no-plan tool unexpectedly created attempts=%d err=%v", attempts, err)
	}
}

func TestPostgresDAGChildSettlementRequiresAvailableCheckpoint(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-child-checkpoint", false)
	enableTaskPlanAttemptContract(t, fixture)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Review the request",
		Scope: "The authorized request", VerificationMethod: "Review child result", CostEstimateState: "unknown",
		Steps: []task.PlanStep{
			{ID: "review", Title: "Review", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "next", Title: "Continue", Status: task.PlanStepPending, DependsOn: []string{"review"}},
		}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "dag-child-checkpoint-plan")
	children, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	baseline := rootAgentCheckpointBaselineForTest(t, fixture.route.store, current.ID, current.OwnerID, fixture.fence.AgentSessionID)
	child, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: fixture.fence.AgentSessionID, SpawnKey: "dag-review-child", PlanStepID: "review", PlanRevision: 1,
		RootCheckpointThroughSequence: baseline, Arguments: []byte(`{"objective":"review"}`), Title: "Review",
		Summary: "Review the task", AllowedTools: []string{"workspace_read"}})
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(fixture.route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	digest := saveStep5AgentChildCheckpoint(t, ctx, checkpoints, fixture, child)
	result := "Review complete."
	resultDigest := sha256.Sum256([]byte(result))
	if _, _, err := children.Settle(ctx, app.AgentChildSessionSettleCommand{Fence: fixture.fence,
		ActorSessionID: fixture.fence.AgentSessionID, SessionID: child.SessionID, Status: task.StepSucceeded,
		CheckpointThrough: 0, CheckpointDigest: digest, Summary: result,
		ResultBytes: int64(len(result)), ResultSHA256: resultDigest[:]}); err != nil {
		t.Fatal(err)
	}
	request := app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1, PlanStepID: "review",
		ReceiptID: "complete-child", ReceiptDigest: taskPlanStepTestDigest("complete child")}
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, request); err != nil {
		t.Fatalf("settle child with persisted checkpoint: %v", err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", true, "")
	if _, err := fixture.route.store.pool.Exec(ctx, `DELETE FROM task_agent_checkpoints
WHERE task_id=$1 AND owner_id=$2 AND agent_session_id=$3`, current.ID, current.OwnerID, child.SessionID); err != nil {
		t.Fatal(err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", false, planStepReadinessEvidenceMissing)
}

func TestPostgresPlanNodeSettlementGatesFanInAndReplays(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-attempt-fan-in", true)
	ctx := context.Background()
	enableTaskPlanAttemptContract(t, fixture)
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete independent work",
		Scope: "Authorized work", VerificationMethod: "Review outcomes", CostEstimateState: "unknown",
		Steps: []task.PlanStep{
			{ID: "a", Title: "First input", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "b", Title: "Second input", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "join", Title: "Join inputs", Status: task.PlanStepPending, DependsOn: []string{"a", "b"}},
			{ID: "independent", Title: "Independent work", Status: task.PlanStepPending},
		}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "attempt-fan-in-plan")
	settlePlanNodeOperation(t, fixture, current, "a")
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "join", false, "attempt_not_settled")
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "independent", true, "")

	request := app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1, PlanStepID: "a",
		ReceiptID: "complete-a", ReceiptDigest: taskPlanStepTestDigest("complete a")}
	first, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || first.State != "succeeded" || first.Replayed {
		t.Fatalf("settle first node: %+v err=%v", first, err)
	}
	replay, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || !replay.Replayed || replay.AttemptID != first.AttemptID {
		t.Fatalf("same receipt replay: %+v err=%v", replay, err)
	}
	changed := request
	changed.ReceiptDigest = taskPlanStepTestDigest("changed completion")
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed receipt accepted: %v", err)
	}
	changed = request
	changed.PlanStepID = "b"
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("completion receipt was rebound to another node: %v", err)
	}
	var wakeups int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_node_attempt_wakeups WHERE attempt_id=$1`, first.AttemptID).
		Scan(&wakeups); err != nil || wakeups != 1 {
		t.Fatalf("settlement wakeups=%d err=%v", wakeups, err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "join", false, planStepReadinessMissingBinding)
	current = refreshPlanAttemptTask(t, fixture, current)
	settlePlanNodeOperation(t, fixture, current, "b")
	_, err = fixture.route.store.SettleTaskPlanNode(ctx, app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1, PlanStepID: "b",
		ReceiptID: "complete-b", ReceiptDigest: taskPlanStepTestDigest("complete b")})
	if err != nil {
		t.Fatalf("settle second node: %v", err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "join", true, "")
}

func TestPostgresPlanNodeSettlementRejectsMissingVerificationAndOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		step task.PlanStep
	}{
		{"verification absent", task.PlanStep{ID: "work", Title: "Work", Status: task.PlanStepPending}},
		{"required output absent", task.PlanStep{ID: "work", Title: "Work", Status: task.PlanStepPending,
			VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable, Outputs: []string{"report.pdf"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-attempt-missing", true)
			enableTaskPlanAttemptContract(t, fixture)
			plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete work",
				Scope: "Authorized work", VerificationMethod: "Review results", CostEstimateState: "unknown",
				Steps: []task.PlanStep{tc.step, {ID: "next", Title: "Next", Status: task.PlanStepPending, DependsOn: []string{"work"}}}}
			current := commitTaskPlanForStepBinding(t, fixture, plan, "missing-evidence-plan")
			settlePlanNodeOperation(t, fixture, current, "work")
			rejected, err := fixture.route.store.SettleTaskPlanNode(context.Background(), app.TaskPlanNodeSettlement{
				Task: current, PlanRevision: 1, PlanStepID: "work", ReceiptID: "complete-work", ReceiptDigest: taskPlanStepTestDigest("complete work")})
			if err != nil || rejected.State != "rejected" {
				t.Fatalf("unproved node was completed: result=%+v err=%v", rejected, err)
			}
			assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", false, "attempt_not_settled")
		})
	}
}

func TestPostgresPlanNodeSettlementRequiresCurrentArtifact(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-node-current-artifact", true)
	enableTaskPlanAttemptContract(t, fixture)
	var workspaceID string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT workspace_id FROM workspace_bindings WHERE host_id=$1 AND owner_id=$2
ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	workspaceValue, err := fixture.route.store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := fixture.route.store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = fixture.route.store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	proofs := seedTaskArtifactManifest(t, fixture.route.store, workspaceID, workspaceValue.Revision,
		map[string][]byte{"output/report.txt": []byte("first report")})
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,
input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`, fixture.task.ID,
		workspaceID, fixture.task.OwnerID, workspaceValue.Revision, hashBytes("artifact workspace input")); err != nil {
		t.Fatal(err)
	}
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Prepare a report",
		Scope: "Authorized workspace", VerificationMethod: "Review the report", CostEstimateState: "unknown",
		Steps: []task.PlanStep{
			{ID: "write", Title: "Write report", Status: task.PlanStepPending,
				Outputs: []string{"output/report.txt"}, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "next", Title: "Use report", Status: task.PlanStepPending, DependsOn: []string{"write"}},
		}}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "artifact-evidence-plan")
	call, operation := taskPlanStepOperationFixture(t, fixture, current, "artifact-write", "terminal_exec",
		taskPlanStepTestDigest("write report"))
	operation.WorkspaceID, operation.BindingVersion = workspaceID, binding.BindingVersion
	operation.InputRevision, operation.WorkspaceCheckpointRevision = current.InputRevision, current.WorkspaceCheckpointRevision
	if _, _, err := fixture.route.store.CreateOperation(ctx, operation, current.Lease.Owner); err != nil {
		t.Fatal(err)
	}
	stepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "artifact-write-start", task.StepRunning, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, operation, 1, "write", task.OperationDispatched)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, operation, 0, "", task.OperationSucceeded)); err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "artifact-write-end", task.StepSucceeded, stepID)
	artifact := addArtifactProof(task.Artifact{ID: mustID(t, domain.NewArtifactID), TaskID: current.ID,
		StepID: stepID, Label: "Report", Path: "output/report.txt", MediaType: "text/plain"}, proofs["output/report.txt"])
	if _, err := fixture.route.store.RecordValidatedArtifact(ctx, current.OwnerID, artifact, current.Lease.Owner, current.Lease.Version); err != nil {
		t.Fatalf("record current artifact: %v", err)
	}
	settled, err := fixture.route.store.SettleTaskPlanNode(ctx, app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1,
		PlanStepID: "write", ReceiptID: "complete-artifact", ReceiptDigest: taskPlanStepTestDigest("complete report"), ArtifactIDs: []string{artifact.ID}})
	if err != nil || settled.State != "succeeded" {
		t.Fatalf("current artifact was rejected: result=%+v err=%v", settled, err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", true, "")
	nextRevision := workspaceValue.Revision + 1
	if _, err := fixture.route.store.pool.Exec(ctx, `INSERT INTO workspace_revisions (workspace_id,revision,file_count,total_bytes)
VALUES ($1,$2,0,0)`, workspaceID, nextRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE workspace_revision_files SET valid_to_revision=$2
WHERE workspace_id=$1 AND file_path='output/report.txt' AND valid_to_revision IS NULL`, workspaceID, nextRevision); err != nil {
		t.Fatal(err)
	}
	seedTaskArtifactManifest(t, fixture.route.store, workspaceID, nextRevision, map[string][]byte{"output/report.txt": []byte("overwritten report")})
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE workspaces SET revision=$2 WHERE id=$1`, workspaceID, nextRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1`, current.ID, nextRevision); err != nil {
		t.Fatal(err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", false, "output_unavailable")
}

func TestPostgresPlanNodeSettlementRequiresCurrentRunnerEvidence(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-attempt-runner-evidence", true)
	ctx := context.Background()
	enableTaskPlanAttemptContract(t, fixture)
	var workspaceID string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT workspace_id FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	workspaceValue, err := fixture.route.store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := fixture.route.store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = fixture.route.store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,
input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`, fixture.task.ID,
		workspaceID, fixture.task.OwnerID, workspaceValue.Revision, hashBytes("workspace input")); err != nil {
		t.Fatal(err)
	}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"."}}
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete work",
		Scope: "Authorized workspace", VerificationMethod: "Run the test suite", CostEstimateState: "unknown",
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{}},
		Steps: []task.PlanStep{
			{ID: "verify", Title: "Run the test suite", Status: task.PlanStepPending,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
			{ID: "next", Title: "Use verified results", Status: task.PlanStepPending, DependsOn: []string{"verify"}},
		}}
	plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "plan-real-runner-check")
	viewID := "v" + strings.Repeat("0", 64)
	snapshot := taskValidationWorkspaceSnapshotDigest(t, ctx, fixture.route.store.pool, workspaceID, workspaceValue.Revision)
	failedDigest := taskPlanStepTestDigest("initial failing check")
	failedCall, failedOp := taskPlanStepOperationFixture(t, fixture, current, "call-failing-check", "shell_exec", failedDigest)
	failedOp.WorkspaceID, failedOp.BindingVersion = workspaceID, binding.BindingVersion
	failedOp.InputRevision, failedOp.WorkspaceCheckpointRevision = current.InputRevision, current.WorkspaceCheckpointRevision
	failedOp, _, err = fixture.route.store.CreateOperation(ctx, failedOp, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	failedStepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current, failedCall, "failing-check-start", task.StepRunning, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, failedOp, 1, "verify", task.OperationDispatched)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, failedOp, 0, "", task.OperationFailed)); err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, failedCall, "failing-check-end", task.StepFailed, failedStepID)
	failedResult := taskValidationPlanRunnerResult(t, check, plan, current, failedOp.ID, failedDigest, viewID,
		binding.BindingVersion, workspaceValue.Revision, snapshot, 1, strings.Repeat("b", 64))
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, failedOp.ID, string(failedResult)); err != nil {
		t.Fatal(err)
	}
	requestDigest := taskPlanStepTestDigest("shell execution for verification")
	call, operation := taskPlanStepOperationFixture(t, fixture, current, "call-real-runner-check", "shell_exec", requestDigest)
	operation.WorkspaceID, operation.BindingVersion = workspaceID, binding.BindingVersion
	operation.InputRevision, operation.WorkspaceCheckpointRevision = current.InputRevision, current.WorkspaceCheckpointRevision
	created, _, err := fixture.route.store.CreateOperation(ctx, operation, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBinding(t, fixture, current, call, "runner-check-result")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, 1, "verify", task.OperationDispatched)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, 0, "", task.OperationSucceeded)); err != nil {
		t.Fatal(err)
	}
	request := app.TaskPlanNodeSettlement{Task: current, PlanRevision: 1, PlanStepID: "verify",
		ReceiptID: "complete-runner-check", ReceiptDigest: taskPlanStepTestDigest("complete runner check")}
	if rejected, err := fixture.route.store.SettleTaskPlanNode(ctx, request); err != nil || rejected.State != "rejected" || rejected.Replayed {
		t.Fatalf("success without a runner receipt was accepted: result=%+v err=%v", rejected, err)
	}
	wrongSnapshot := strings.Repeat("a", 64)
	incorrect := taskValidationPlanRunnerResult(t, check, plan, current, created.ID, requestDigest, viewID,
		binding.BindingVersion, workspaceValue.Revision, wrongSnapshot, 0, "")
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(incorrect)); err != nil {
		t.Fatal(err)
	}
	if rejected, err := fixture.route.store.SettleTaskPlanNode(ctx, request); err != nil || rejected.State != "rejected" || !rejected.Replayed {
		t.Fatalf("rejected call changed after evidence arrived: result=%+v err=%v", rejected, err)
	}
	changed := request
	changed.ReceiptDigest = taskPlanStepTestDigest("different call request")
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("rejected receipt accepted a different digest: %v", err)
	}
	changed = request
	changed.PlanStepID = "next"
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("rejected receipt was rebound to another node: %v", err)
	}
	changed = request
	changed.ArtifactIDs = []string{"a1234567"}
	if _, err := fixture.route.store.SettleTaskPlanNode(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("rejected receipt accepted different output references: %v", err)
	}
	request.ReceiptID = "complete-wrong-snapshot"
	if rejected, err := fixture.route.store.SettleTaskPlanNode(ctx, request); err != nil || rejected.State != "rejected" {
		t.Fatalf("runner receipt for a different snapshot was accepted: result=%+v err=%v", rejected, err)
	}
	verified := taskValidationPlanRunnerResult(t, check, plan, current, created.ID, requestDigest, viewID,
		binding.BindingVersion, workspaceValue.Revision, snapshot, 0, "")
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(verified)); err != nil {
		t.Fatal(err)
	}
	var unrelated map[string]any
	if err := json.Unmarshal(failedResult, &unrelated); err != nil {
		t.Fatal(err)
	}
	unrelated["verification_check"].(map[string]any)["check_sha256"] = strings.Repeat("c", 64)
	unrelatedResult, err := json.Marshal(unrelated)
	if err != nil {
		t.Fatal(err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, failedOp.ID, string(unrelatedResult)); err != nil {
		t.Fatal(err)
	}
	request.ReceiptID = "complete-unrelated-failure"
	if rejected, err := fixture.route.store.SettleTaskPlanNode(ctx, request); err != nil || rejected.State != "rejected" {
		t.Fatalf("an unrelated failed operation was ignored: result=%+v err=%v", rejected, err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, failedOp.ID, string(failedResult)); err != nil {
		t.Fatal(err)
	}
	request.ReceiptID = "complete-verified-check"
	result, err := fixture.route.store.SettleTaskPlanNode(ctx, request)
	if err != nil || result.State != "succeeded" {
		t.Fatalf("verified runner receipt rejected: result=%+v err=%v", result, err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", true, "")
	var resolved int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_node_resolved_check_failures
WHERE attempt_id=$1 AND failed_operation_id=$2 AND passing_operation_id=$3`, result.AttemptID, failedOp.ID, created.ID).
		Scan(&resolved); err != nil || resolved != 1 {
		t.Fatalf("failed check was not tied to its later pass: count=%d err=%v", resolved, err)
	}
	// An unknown result must never be treated as the previously confirmed
	// failed result merely because a supersession record exists.
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET status='unknown' WHERE id=$1`, failedOp.ID); err != nil {
		t.Fatal(err)
	}
	assertTaskPlanReadiness(t, fixture.route.store, current, 1, "next", false, planStepReadinessFailed)
}

func settlePlanNodeOperation(t *testing.T, fixture s03AgentTaskFixture, current task.Task, stepID string) {
	t.Helper()
	ctx := context.Background()
	call, operation := taskPlanStepOperationFixture(t, fixture, current, "call-"+stepID, "terminal_exec",
		taskPlanStepTestDigest("operation-"+stepID))
	if _, _, err := fixture.route.store.CreateOperation(ctx, operation, current.Lease.Owner); err != nil {
		t.Fatal(err)
	}
	taskStepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "start-"+stepID, task.StepRunning, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, operation, 1, stepID, task.OperationDispatched)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, operation, 0, "", task.OperationSucceeded)); err != nil {
		t.Fatal(err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "done-"+stepID, task.StepSucceeded, taskStepID)
}

func refreshPlanAttemptTask(t *testing.T, fixture s03AgentTaskFixture, current task.Task) task.Task {
	t.Helper()
	details, err := fixture.route.store.GetTask(context.Background(), current.ID, current.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	return details.Task
}
