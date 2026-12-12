package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func dagFenceForFixture(fixture s03AgentTaskFixture, current task.Task, planRevision int64) app.DAGFence {
	return app.DAGFence{
		TaskID:               current.ID,
		OwnerID:              current.OwnerID,
		InitiatorID:          current.InitiatorID,
		TaskRevision:         *current.CurrentRevision,
		PlanRevision:         planRevision,
		AgentSessionID:       fixture.fence.AgentSessionID,
		AgentInstanceID:      fixture.fence.AgentInstanceID,
		AgentGeneration:      fixture.fence.AgentGeneration,
		LeaseOwner:           current.Lease.Owner,
		LeaseVersion:         current.Lease.Version,
		AuthorizationVersion: current.Authorization.Version,
	}
}

func dagReadPrincipal(userID string) identity.Principal {
	return identity.Principal{
		UserID:  userID,
		Role:    identity.RoleUser,
		Kind:    identity.KindSession,
		TokenID: testSessionTokenID(userID),
	}
}

func TestPostgresDAGServicePublishReadyClaimSettleFailedRetryAndGraphAuth(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-service-lifecycle", true)
	enableTaskPlanAttemptContract(t, fixture)
	current := refreshPlanAttemptTask(t, fixture, fixture.task)

	svc, err := app.NewTaskPlanDAGService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	fence := dagFenceForFixture(fixture, current, 0)
	fence.CallID = "dag-publish-1"

	plan := task.Plan{
		TaskRevision:       *current.CurrentRevision,
		Revision:           1,
		Goal:               "Execute parallel branches and join",
		Scope:              "Authorized task workspace",
		VerificationMethod: "Verify each step outcome",
		CostEstimateState:  "unknown",
		Steps: []task.PlanStep{
			{ID: "a", Title: "Branch A", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "b", Title: "Branch B", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "c", Title: "Cancellable step", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "join", Title: "Join A and B", Status: task.PlanStepPending, DependsOn: []string{"a", "b"}, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
		},
	}
	ref, err := svc.PublishPlan(ctx, fence, 0, plan)
	if err != nil || ref.PlanRevision != 1 || ref.Replayed {
		t.Fatalf("PublishPlan = %+v err=%v", ref, err)
	}
	// Idempotent replay with same CallID returns same ref.
	replayRef, err := svc.PublishPlan(ctx, fence, 0, plan)
	if err != nil || !replayRef.Replayed || replayRef.EventSeq != ref.EventSeq {
		t.Fatalf("PublishPlan replay = %+v err=%v", replayRef, err)
	}
	// Stale expected revision with a new CallID is rejected.
	staleFence := fence
	staleFence.CallID = "dag-publish-stale"
	if _, err := svc.PublishPlan(ctx, staleFence, 0, plan); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale PublishPlan error = %v, want conflict", err)
	}

	// Batch GetReadySteps returns a, b, c (not join).
	fence.PlanRevision = 1
	fence.CallID = ""
	ready, err := svc.GetReadySteps(ctx, fence)
	if err != nil || len(ready) != 3 {
		t.Fatalf("initial GetReadySteps = %+v err=%v; want 3 ready steps", ready, err)
	}

	// Concurrent ClaimStep on step "c" allows only one winner.
	start := make(chan struct{})
	var wg sync.WaitGroup
	claimErrs := make([]error, 4)
	wg.Add(4)
	for i := range 4 {
		go func(idx int) {
			defer wg.Done()
			<-start
			_, claimErrs[idx] = svc.ClaimStep(ctx, app.DAGClaimRequest{
				Fence: fence, PlanStepID: "c",
				CallID:        fmt.Sprintf("race-claim-c-%d", idx),
				RequestDigest: taskPlanStepTestDigest(fmt.Sprintf("race-claim-c-%d", idx)),
			})
		}(i)
	}
	close(start)
	wg.Wait()
	winners, conflicts := 0, 0
	for _, err := range claimErrs {
		if err == nil {
			winners++
		} else if domain.CodeOf(err) == domain.CodeConflict {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent claim error: %v", err)
		}
	}
	if winners != 1 || conflicts != 3 {
		t.Fatalf("concurrent ClaimStep winners=%d conflicts=%d errs=%v", winners, conflicts, claimErrs)
	}

	// Cancel prepared step "c" explicitly via SettleAttempt(cancelled).
	cancelled, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "c", OutcomeState: app.TaskPlanAttemptCancelled,
		ReceiptID: "rcpt-cancel-c", ReceiptDigest: taskPlanStepTestDigest("cancel-c"),
	})
	if err != nil || cancelled.State != app.TaskPlanAttemptCancelled || cancelled.SettledAt == nil {
		t.Fatalf("SettleAttempt(cancelled) = %+v err=%v", cancelled, err)
	}
	// Replay of cancelled settlement returns Replayed=true.
	cancelledReplay, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "c", OutcomeState: app.TaskPlanAttemptCancelled,
		ReceiptID: "rcpt-cancel-c", ReceiptDigest: taskPlanStepTestDigest("cancel-c"),
	})
	if err != nil || !cancelledReplay.Replayed || cancelledReplay.AttemptID != cancelled.AttemptID {
		t.Fatalf("cancelled settlement replay = %+v err=%v", cancelledReplay, err)
	}

	// Step "a": Claim attempt 1, settle as explicit failed, verify safe-retry rules.
	attemptA1, err := svc.ClaimStep(ctx, app.DAGClaimRequest{
		Fence: fence, PlanStepID: "a", CallID: "claim-a-1", RequestDigest: taskPlanStepTestDigest("claim-a-1"),
		Dispatched: true,
	})
	if err != nil || attemptA1.AttemptNo != 1 || attemptA1.State != app.TaskPlanAttemptRunning {
		t.Fatalf("ClaimStep a#1 = %+v err=%v", attemptA1, err)
	}
	failedA1, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "a", AttemptID: attemptA1.AttemptID, OutcomeState: app.TaskPlanAttemptFailed,
		ReceiptID: "rcpt-fail-a1", ReceiptDigest: taskPlanStepTestDigest("fail-a1"), FailureReason: "transient exit 1",
	})
	if err != nil || failedA1.State != app.TaskPlanAttemptFailed {
		t.Fatalf("SettleAttempt(failed) a#1 = %+v err=%v", failedA1, err)
	}
	// Without SafeRetry, ClaimStep must NOT open attempt_no=2.
	if _, err := svc.ClaimStep(ctx, app.DAGClaimRequest{
		Fence: fence, PlanStepID: "a", CallID: "claim-a-no-safe-retry",
		RequestDigest: taskPlanStepTestDigest("no-safe-retry"),
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unmarked retry after failed attempt error = %v, want conflict", err)
	}
	// With explicit SafeRetry + evidence, ClaimStep creates attempt_no=2.
	attemptA2, err := svc.ClaimStep(ctx, app.DAGClaimRequest{
		Fence: fence, PlanStepID: "a", CallID: "claim-a-2", RequestDigest: taskPlanStepTestDigest("claim-a-2"),
		SafeRetry: true, SafeRetryEvidence: "attempt 1 failed cleanly before mutating outputs", PriorAttemptID: attemptA1.AttemptID,
	})
	if err != nil || attemptA2.AttemptNo != 2 || attemptA2.AttemptID == attemptA1.AttemptID {
		t.Fatalf("safe-retry ClaimStep a#2 = %+v err=%v", attemptA2, err)
	}

	// Simulate attemptA2 turning unknown: NEVER allows safe-retry or un-reconciled failed settlement.
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_plan_node_attempts SET state='unknown' WHERE attempt_id=$1`, attemptA2.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClaimStep(ctx, app.DAGClaimRequest{
		Fence: fence, PlanStepID: "a", CallID: "claim-a-3-unknown", RequestDigest: taskPlanStepTestDigest("claim-a-3"),
		SafeRetry: true, SafeRetryEvidence: "should not bypass unknown",
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("ClaimStep while unknown error = %v, want conflict", err)
	}
	if _, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "a", AttemptID: attemptA2.AttemptID, OutcomeState: app.TaskPlanAttemptFailed,
		ReceiptID: "rcpt-fail-unknown", ReceiptDigest: taskPlanStepTestDigest("fail-unknown"),
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("SettleAttempt(failed) on unreconciled unknown error = %v, want conflict", err)
	}

	// Restore attemptA2 to running, bind an operation, settle a#2 and b#1 as succeeded -> join becomes ready!
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_plan_node_attempts SET state='running' WHERE attempt_id=$1`, attemptA2.AttemptID); err != nil {
		t.Fatal(err)
	}
	current = refreshPlanAttemptTask(t, fixture, current)
	settlePlanNodeOperation(t, fixture, current, "a")
	succeededA2, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "a", AttemptID: attemptA2.AttemptID, OutcomeState: app.TaskPlanAttemptSucceeded,
		ReceiptID: "rcpt-ok-a2", ReceiptDigest: taskPlanStepTestDigest("ok-a2"),
	})
	if err != nil || succeededA2.State != app.TaskPlanAttemptSucceeded || succeededA2.AttemptNo != 2 {
		t.Fatalf("SettleAttempt(succeeded) a#2 = %+v err=%v", succeededA2, err)
	}
	current = refreshPlanAttemptTask(t, fixture, current)
	settlePlanNodeOperation(t, fixture, current, "b")
	succeededB, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "b", OutcomeState: app.TaskPlanAttemptSucceeded,
		ReceiptID: "rcpt-ok-b1", ReceiptDigest: taskPlanStepTestDigest("ok-b1"),
	})
	if err != nil || succeededB.State != app.TaskPlanAttemptSucceeded || len(succeededB.ReadySteps) != 1 || succeededB.ReadySteps[0] != "join" {
		t.Fatalf("SettleAttempt(succeeded) b#1 = %+v err=%v", succeededB, err)
	}

	// GetReadySteps now returns ONLY ["join"].
	readyAfter, err := svc.GetReadySteps(ctx, fence)
	if err != nil || len(readyAfter) != 1 || readyAfter[0].StepID != "join" {
		t.Fatalf("GetReadySteps after a+b = %+v err=%v; want [join]", readyAfter, err)
	}

	// Authorized GetGraph returns full step history (a has 2 attempts: failed + succeeded) and rejects unauthorized users.
	graph, err := svc.GetGraph(ctx, dagReadPrincipal(current.OwnerID), current.ID, *current.CurrentRevision)
	if err != nil || graph.Plan == nil || len(graph.Steps) != 4 || len(graph.ReadySteps) != 1 || graph.ReadySteps[0] != "join" {
		t.Fatalf("GetGraph = %+v err=%v", graph, err)
	}
	if len(graph.Steps[0].Attempts) != 2 || graph.Steps[0].Attempts[0].State != app.TaskPlanAttemptFailed ||
		graph.Steps[0].Attempts[1].State != app.TaskPlanAttemptSucceeded {
		t.Fatalf("step a attempt history = %+v; want [failed, succeeded]", graph.Steps[0].Attempts)
	}
	otherUser := createPreRetirementTestUser(t, fixture.route.store, 1, 1000, 2048)
	if _, err := svc.GetGraph(ctx, dagReadPrincipal(otherUser.ID), current.ID, *current.CurrentRevision); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("foreign user GetGraph error = %v; want not_found", err)
	}
}

func TestPostgresLateReceiptBackfillDoesNotAdvanceRevisionOrEnqueueWakeup(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-late-receipt", true)
	enableTaskPlanAttemptContract(t, fixture)
	current := refreshPlanAttemptTask(t, fixture, fixture.task)

	svc, err := app.NewTaskPlanDAGService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	fence := dagFenceForFixture(fixture, current, 0)
	plan := task.Plan{
		TaskRevision: 0, Revision: 1, Goal: "Initial work", Scope: "Authorized scope",
		VerificationMethod: "Verify", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Work", Status: task.PlanStepPending,
			VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable}},
	}
	if _, err := svc.PublishPlan(ctx, fence, 0, plan); err != nil {
		t.Fatal(err)
	}
	fence.PlanRevision = 1
	attempt, err := svc.ClaimStep(ctx, app.DAGClaimRequest{
		Fence: fence, PlanStepID: "work", CallID: "orig-claim-call",
		RequestDigest: taskPlanStepTestDigest("orig-claim"), Dispatched: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Advance Task to revision 1 so attempt (task_revision=0, plan_revision=1) is stale.
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}

	lateReq := app.TaskPlanLateAttemptReceipt{
		OwnerID: current.OwnerID, TaskID: current.ID, AttemptID: attempt.AttemptID,
		TaskRevision: 0, PlanRevision: 1, PlanStepID: "work",
		AgentSessionID: fence.AgentSessionID, ClaimCallID: "orig-claim-call",
		ReceiptID: "late-rcpt-1", ReceiptDigest: taskPlanStepTestDigest("late-rcpt-body"),
		OutcomeState: app.TaskPlanAttemptFailed,
	}
	res, err := svc.RecordLateReceipt(ctx, lateReq)
	if err != nil || !res.Stale || res.Replayed || res.WakeupQueued || res.State != app.TaskPlanAttemptFailed {
		t.Fatalf("RecordLateReceipt = %+v err=%v", res, err)
	}
	// Exact replay succeeds idempotently.
	replay, err := svc.RecordLateReceipt(ctx, lateReq)
	if err != nil || !replay.Replayed || replay.WakeupQueued {
		t.Fatalf("RecordLateReceipt replay = %+v err=%v", replay, err)
	}
	// Conflicting digest is rejected.
	conflictReq := lateReq
	conflictReq.ReceiptDigest = taskPlanStepTestDigest("conflicting-late-body")
	if _, err := svc.RecordLateReceipt(ctx, conflictReq); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("conflicting late receipt error = %v; want idempotency_conflict", err)
	}
	// Verify Task current_revision was NOT touched and ZERO wakeups were inserted.
	var taskRev int64
	var wakeupCount int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT current_revision,
(SELECT count(*) FROM task_plan_node_attempt_wakeups WHERE attempt_id=$2) FROM tasks WHERE id=$1`,
		current.ID, attempt.AttemptID).Scan(&taskRev, &wakeupCount); err != nil || taskRev != 1 || wakeupCount != 0 {
		t.Fatalf("late receipt side effects: taskRev=%d wakeups=%d err=%v", taskRev, wakeupCount, err)
	}
}

func TestPostgresWakeupQueueRequeuesParkedParentTask(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-wakeup-requeue", true)
	enableTaskPlanAttemptContract(t, fixture)
	current := refreshPlanAttemptTask(t, fixture, fixture.task)

	svc, err := app.NewTaskPlanDAGService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	fence := dagFenceForFixture(fixture, current, 0)
	plan := task.Plan{
		TaskRevision: *current.CurrentRevision, Revision: 1, Goal: "Wakeup flow", Scope: "Authorized scope",
		VerificationMethod: "Verify", CostEstimateState: "unknown",
		Steps: []task.PlanStep{
			{ID: "first", Title: "First", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "second", Title: "Second", Status: task.PlanStepPending, DependsOn: []string{"first"}, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
		},
	}
	if _, err := svc.PublishPlan(ctx, fence, 0, plan); err != nil {
		t.Fatal(err)
	}
	current = refreshPlanAttemptTask(t, fixture, current)
	settlePlanNodeOperation(t, fixture, current, "first")
	fence.PlanRevision = 1
	settled, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "first", OutcomeState: app.TaskPlanAttemptSucceeded,
		ReceiptID: "wake-rcpt-1", ReceiptDigest: taskPlanStepTestDigest("wake-1"),
	})
	if err != nil || settled.State != app.TaskPlanAttemptSucceeded {
		t.Fatalf("settle first: %+v err=%v", settled, err)
	}

	// Simulate parent Task parked in plan_step_waits when Worker restarts.
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET status='queued',waiting_reason=$2,lease_owner='',lease_expires_at=NULL
WHERE id=$1`, current.ID, task.WaitingReasonPlanStepWaits); err != nil {
		t.Fatal(err)
	}

	pending, err := fixture.route.store.ClaimPendingTaskPlanWakeups(ctx, 16)
	if err != nil || len(pending) != 1 || pending[0].AttemptID != settled.AttemptID || pending[0].Stale ||
		len(pending[0].ReadySteps) != 1 || pending[0].ReadySteps[0] != "second" {
		t.Fatalf("ClaimPendingTaskPlanWakeups = %+v err=%v", pending, err)
	}

	// Delivering the wakeup clears waiting_reason so parent Task is immediately claimable.
	if err := fixture.route.store.MarkTaskPlanWakeupDelivered(ctx, settled.AttemptID); err != nil {
		t.Fatalf("MarkTaskPlanWakeupDelivered: %v", err)
	}
	// Idempotent second call.
	if err := fixture.route.store.MarkTaskPlanWakeupDelivered(ctx, settled.AttemptID); err != nil {
		t.Fatalf("MarkTaskPlanWakeupDelivered replay: %v", err)
	}

	var status, waitingReason, wakeupState string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT t.status,t.waiting_reason,w.state
FROM tasks t JOIN task_plan_node_attempt_wakeups w ON w.attempt_id=$2 WHERE t.id=$1`,
		current.ID, settled.AttemptID).Scan(&status, &waitingReason, &wakeupState); err != nil {
		t.Fatal(err)
	}
	if status != string(task.StatusQueued) || waitingReason != "" || wakeupState != "delivered" {
		t.Fatalf("after wakeup delivery: status=%q waiting_reason=%q wakeup=%q", status, waitingReason, wakeupState)
	}
	remaining, err := fixture.route.store.ClaimPendingTaskPlanWakeups(ctx, 16)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("remaining pending wakeups = %+v err=%v; want 0", remaining, err)
	}
}

func TestPostgresStagedPlanContinuationCarriesOverSettledEvidence(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-staged-70-steps", true)
	enableTaskPlanAttemptContract(t, fixture)
	current := refreshPlanAttemptTask(t, fixture, fixture.task)

	svc, err := app.NewTaskPlanDAGService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	fence := dagFenceForFixture(fixture, current, 0)

	// Stage 1: 64 steps (s1_00..s1_63), with s1_63 independent so we can settle it directly in this test.
	stage1 := task.Plan{
		TaskRevision: *current.CurrentRevision, Revision: 1, Goal: "Run 70-step staged rollout",
		Scope: "Authorized scope", VerificationMethod: "Verify all stages", CostEstimateState: "unknown",
		StageIndex: 1, StageTotal: 2,
	}
	for i := 0; i < task.MaxPlanSteps; i++ {
		stage1.Steps = append(stage1.Steps, task.PlanStep{
			ID: fmt.Sprintf("s1_%02d", i), Title: "Stage 1 step", Status: task.PlanStepPending,
			VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable,
		})
	}
	if _, err := svc.PublishPlan(ctx, fence, 0, stage1); err != nil {
		t.Fatalf("publish stage 1: %v", err)
	}

	// Publishing Stage 2 carrying unsettled s1_63 must fail.
	stage2 := task.Plan{
		TaskRevision: *current.CurrentRevision, Revision: 2, Goal: "Run 70-step staged rollout",
		Scope: "Authorized scope", VerificationMethod: "Verify all stages", CostEstimateState: "unknown",
		StageIndex: 2, StageTotal: 2, ContinuesPlanRevision: 1, CarriedStepIDs: []string{"s1_63"},
	}
	for i := 0; i < 6; i++ {
		step := task.PlanStep{
			ID: fmt.Sprintf("s2_%02d", i), Title: "Stage 2 step", Status: task.PlanStepPending,
			VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable,
		}
		if i == 0 {
			step.DependsOn = []string{"s1_63"}
		} else {
			step.DependsOn = []string{fmt.Sprintf("s2_%02d", i-1)}
		}
		stage2.Steps = append(stage2.Steps, step)
	}
	if _, err := svc.PublishPlan(ctx, fence, 1, stage2); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stage 2 carrying unsettled step error = %v; want conflict", err)
	}

	// Settle s1_63 in Stage 1, then Stage 2 publishes cleanly and s2_00 is immediately ready!
	current = refreshPlanAttemptTask(t, fixture, current)
	settlePlanNodeOperation(t, fixture, current, "s1_63")
	fence.PlanRevision = 1
	if settled, err := svc.SettleAttempt(ctx, app.DAGSettlementRequest{
		Fence: fence, PlanStepID: "s1_63", OutcomeState: app.TaskPlanAttemptSucceeded,
		ReceiptID: "rcpt-s1-63", ReceiptDigest: taskPlanStepTestDigest("s1_63"),
	}); err != nil || settled.State != app.TaskPlanAttemptSucceeded {
		t.Fatalf("settle s1_63: %+v err=%v", settled, err)
	}

	fence.PlanRevision = 0
	ref2, err := svc.PublishPlan(ctx, fence, 1, stage2)
	if err != nil || ref2.PlanRevision != 2 {
		t.Fatalf("publish stage 2 after carryover settled: %+v err=%v", ref2, err)
	}
	fence.PlanRevision = 2
	readyStage2, err := svc.GetReadySteps(ctx, fence)
	if err != nil || len(readyStage2) != 1 || readyStage2[0].StepID != "s2_00" {
		t.Fatalf("stage 2 ready steps = %+v err=%v; want [s2_00]", readyStage2, err)
	}
}

func TestPostgresChildDelegatedFileWritePassesInternalFileEvidenceRead(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "dag-child-file-evidence", true)
	enableTaskPlanAttemptContract(t, fixture)

	binding := fixture.host.Workspaces[0]
	workspaceValue := binding.Workspace
	binding, err := fixture.route.store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceValue.ID,
		binding.BindingVersion, workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, workspaceValue.Revision)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA, err := workspace.ManifestSHA256([]workspace.File{})
	if err != nil {
		t.Fatal(err)
	}
	contextDigest, err := hex.DecodeString(manifestSHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,
input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`,
		fixture.task.ID, workspaceValue.ID, fixture.task.OwnerID, workspaceValue.Revision, contextDigest); err != nil {
		t.Fatal(err)
	}
	current := refreshPlanAttemptTask(t, fixture, fixture.task)
	plan := task.Plan{
		TaskRevision: *current.CurrentRevision, Revision: 1, Goal: "Child writes report",
		Scope: "Authorized workspace", VerificationMethod: "Verify file bytes", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Write file", Status: task.PlanStepPending,
			CompletionCriteria: []string{"File written"}}},
	}
	current = commitTaskPlanForStepBinding(t, fixture, plan, "child-file-evidence-plan")
	child := createPlanAttemptTestChild(t, fixture, current, "file_write")

	content := "child written evidence"
	contentDigest := sha256.Sum256([]byte(content))
	call, sourceOp := makePlanAttemptChildOperation(t, fixture, current, child, "child-file-write-1", "file_write")
	sourceOp.WorkspaceID = workspaceValue.ID
	sourceOp.BindingVersion = binding.BindingVersion
	sourceOp.InputRevision = current.InputRevision
	sourceOp.WorkspaceCheckpointRevision = current.WorkspaceCheckpointRevision
	preparedSource, _, err := fixture.route.store.CreateOperation(ctx, sourceOp, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	stepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "child-write-start", task.StepRunning, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, preparedSource, 1, "work", task.OperationDispatched)); err != nil {
		t.Fatalf("dispatch child file_write: %v", err)
	}
	writeResult, err := json.Marshal(map[string]any{"path": "notes/child.txt", "bytes_written": len(content), "sha256": fmt.Sprintf("%x", contentDigest[:])})
	if err != nil {
		t.Fatal(err)
	}
	settleSource := taskPlanOperationUpdate(current, fixture.host, preparedSource, 0, "", task.OperationSucceeded)
	settleSource.Result = string(writeResult)
	if _, err := fixture.route.store.UpdateOperation(ctx, settleSource); err != nil {
		t.Fatalf("settle child file_write: %v", err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "child-write-end", task.StepSucceeded, stepID)
	settledSource, err := fixture.route.store.GetOperation(ctx, current.OwnerID, current.ID, sourceOp.Key)
	if err != nil {
		t.Fatal(err)
	}

	sources := []app.OperationEvidenceSource{{
		OperationKey: settledSource.Key, CallID: call.CallKey,
		WorkspaceID: workspaceValue.ID, BindingVersion: binding.BindingVersion,
		RequestHash: append([]byte(nil), settledSource.RequestHash...), Result: settledSource.Result,
		Path: "notes/child.txt", Size: int64(len(content)), SHA256: fmt.Sprintf("%x", contentDigest[:]),
	}}
	verifyKey := fmt.Sprintf("agent:verify:v2:%s:%s:%d", "s1234599", workspaceValue.ID, binding.BindingVersion)
	reqHash, err := app.FileEvidenceReadRequestHash(verifyKey, sources)
	if err != nil {
		t.Fatal(err)
	}
	readOp, _, err := fixture.route.store.CreateOperation(ctx, task.Operation{
		ID: mustID(t, domain.NewOperationID), TaskID: current.ID, Key: verifyKey, RequestHash: reqHash[:],
		HostID: current.HostID, WorkspaceID: workspaceValue.ID, BindingVersion: binding.BindingVersion,
		InputRevision: current.InputRevision, WorkspaceCheckpointRevision: current.WorkspaceCheckpointRevision,
		RuntimeGeneration: fixture.host.RuntimeGeneration, RuntimeInstanceID: fixture.host.RuntimeInstanceID,
		ControlVersion: fixture.host.ControlVersion, LeaseVersion: current.Lease.Version,
		RuntimeLeaseVersion: current.Lease.Version, Status: task.OperationPrepared,
	}, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, app.OperationUpdate{
		TaskID: current.ID, OperationKey: readOp.Key, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		RuntimeGeneration: fixture.host.RuntimeGeneration, RuntimeInstanceID: fixture.host.RuntimeInstanceID,
		ControlVersion: fixture.host.ControlVersion, RuntimeLeaseVersion: current.Lease.Version,
		Status: task.OperationDispatched, InternalPurpose: app.InternalOperationDispatchPurposeFileEvidenceRead,
		EvidenceSources: sources,
	}); err != nil {
		t.Fatalf("child delegated file_write internal file evidence read rejected: %v", err)
	}
}
