package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestPostgresTaskCandidateObservationBindsCurrentCandidateAndInstallation(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "candidate-observation", true)
	ctx := context.Background()
	store := fixture.route.store
	var workspaceID string
	var bindingVersion int64
	if err := store.pool.QueryRow(ctx, `SELECT workspace_id,binding_version FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).Scan(&workspaceID, &bindingVersion); err != nil {
		t.Fatalf("read Task Host Workspace: %v", err)
	}
	workspaceValue, err := store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatalf("read Task Workspace: %v", err)
	}
	binding, err := store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatalf("read Task Host Workspace binding: %v", err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatalf("activate Task Host Workspace binding: %v", err)
		}
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET applied_revision=desired_revision,
sync_state='healthy',sync_conflicts=ARRAY[]::text[] WHERE host_id=$1 AND workspace_id=$2`, fixture.host.ID, workspaceID); err != nil {
		t.Fatalf("mark Task Host Workspace checkpoint applied for result fixture: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO host_runtime_heartbeats(host_id,runtime_generation,last_seen_at)
SELECT id,runtime_generation,clock_timestamp() FROM hosts WHERE id=$1
ON CONFLICT (host_id) DO UPDATE SET runtime_generation=EXCLUDED.runtime_generation,last_seen_at=EXCLUDED.last_seen_at`,
		fixture.host.ID); err != nil {
		t.Fatalf("refresh Task Host runtime heartbeat for result fixture: %v", err)
	}
	bindingVersion = binding.BindingVersion
	if _, err := store.pool.Exec(ctx, `UPDATE tasks
SET workspace_id=$2,workspace_owner_id=$3,input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5
WHERE id=$1`, fixture.task.ID, workspaceID, fixture.task.OwnerID, workspaceValue.Revision, testCandidateObservationHash("candidate input")); err != nil {
		t.Fatalf("bind Task candidate Workspace checkpoint: %v", err)
	}
	current, err := store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
	if err != nil || current.Task.CurrentRevision == nil {
		t.Fatalf("reload Task candidate identity: task=%+v err=%v", current.Task, err)
	}
	var messageID, messageContent string
	if err := store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, fixture.task.ID).Scan(&messageID, &messageContent); err != nil {
		t.Fatalf("read Task input for canonical requirement source: %v", err)
	}
	plan, requirementID := taskCandidateObservationPlan(t, current.Task, messageID, messageContent)
	current.Task = commitTaskPlanForStepBinding(t, fixture, plan, "call_candidate_observation_plan")
	callID := "call_candidate_observation_check"
	requestDigest := taskPlanStepTestDigest("shell_exec:{\"command\":\"go test candidate outcome\"}")
	toolCall, operation := taskPlanStepOperationFixture(t, fixture, current.Task, callID, "shell_exec", requestDigest)
	operation.WorkspaceID, operation.BindingVersion = workspaceID, bindingVersion
	operation.InputRevision, operation.WorkspaceCheckpointRevision = current.Task.InputRevision, current.Task.WorkspaceCheckpointRevision
	createdOperation, replayed, err := store.CreateOperation(ctx, operation, current.Task.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create current candidate verification operation: operation=%+v replayed=%t err=%v", createdOperation, replayed, err)
	}
	stepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current.Task, toolCall,
		"candidate-observation-check", task.StepSucceeded, "")
	if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, createdOperation,
		plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("dispatch current candidate verification operation: %v", err)
	}
	if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, createdOperation,
		0, "", task.OperationSucceeded)); err != nil {
		t.Fatalf("settle current candidate verification operation: %v", err)
	}
	installationID, tokenID := createTaskCandidateObservationInstallation(t, store, fixture.task.OwnerID, "candidate observation PC")
	request := app.TaskCandidateObservationRequest{TaskID: fixture.task.ID, TaskRevision: *current.Task.CurrentRevision,
		PlanRevision: plan.Revision, RequirementID: requirementID, ClientEventID: "candidate-ui-event-001",
		ClientBuildIdentity: "commit:0123456789abcdef0123456789abcdef01234567",
		Surface:             "morde-pc/task-outcome", InputAction: "Open the saved candidate result",
		ExpectedPostcondition: "The candidate result appears in the task outcome",
		ObservedResult:        app.TaskCandidateObservationPass,
		EvidenceRef:           app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceStep, ID: stepID}}
	command := app.TaskCandidateObservationCommand{Request: request, ObserverID: fixture.task.OwnerID,
		ClientInstallationID: installationID, SessionTokenID: tokenID}
	created, wasCreated, err := store.RecordCandidateObservation(ctx, command)
	if err != nil || !wasCreated {
		t.Fatalf("append current candidate observation: result=%+v created=%t err=%v", created, wasCreated, err)
	}
	manifestTx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin current candidate manifest read: %v", err)
	}
	files, emptyDirectories, directoryMetadata, err := loadWorkspaceRestoreSnapshot(ctx, manifestTx, workspaceID, workspaceValue.Revision)
	if err != nil {
		_ = manifestTx.Rollback(ctx)
		t.Fatalf("load current candidate manifest: %v", err)
	}
	wantWorkspaceManifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directoryMetadata)
	_ = manifestTx.Rollback(ctx)
	if err != nil || created.WorkspaceManifestSHA256 != wantWorkspaceManifestSHA ||
		created.RequirementManifestSHA256 != plan.RequirementManifest.Digest || created.Source != app.TaskCandidateObservationSourceClient ||
		created.ClientPlatform != "desktop" || created.ClientBuildIdentity != request.ClientBuildIdentity ||
		created.ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified || created.WorkspaceID != workspaceID ||
		created.WorkspaceRevision != workspaceValue.Revision || created.TaskRevision != request.TaskRevision ||
		created.PlanRevision != request.PlanRevision || created.RequirementID != requirementID || created.ID < 1 {
		t.Fatalf("stored observation candidate identity = %+v, err=%v", created, err)
	}
	replayedObservation, wasCreated, err := store.RecordCandidateObservation(ctx, command)
	if err != nil || wasCreated || replayedObservation.ID != created.ID {
		t.Fatalf("replay exact client event: result=%+v created=%t err=%v; want same row", replayedObservation, wasCreated, err)
	}
	changed := command
	changed.Request.InputAction = "Open a different result"
	if _, _, err := store.RecordCandidateObservation(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("reuse client event for different statement error=%v; want idempotency conflict", err)
	}
	wrongEvidence := command
	wrongEvidence.Request.ClientEventID = "candidate-ui-event-002"
	wrongEvidence.Request.EvidenceRef.ID = "s7654321"
	if _, _, err := store.RecordCandidateObservation(ctx, wrongEvidence); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("reference missing successful step error=%v; want not found", err)
	}

	observations, err := store.ReadCurrentCandidateObservations(ctx, fixture.task.OwnerID, installationID, tokenID,
		fixture.task.ID, request.TaskRevision, request.PlanRevision)
	if err != nil || len(observations) != 1 || observations[0].ID != created.ID ||
		observations[0].EvidenceRef != request.EvidenceRef || observations[0].ObservedResult != app.TaskCandidateObservationPass ||
		observations[0].ClientBuildIdentity != request.ClientBuildIdentity ||
		observations[0].ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified {
		t.Fatalf("read observations for current candidate = %+v, err=%v", observations, err)
	}
	claim := app.TaskValidationReviewClaim{TaskID: fixture.task.ID, OwnerID: fixture.task.OwnerID,
		InitiatorID: current.Task.InitiatorID, ConversationID: current.Task.ConversationID,
		TaskRevision: request.TaskRevision}
	reviewTx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin client observation review replay: %v", err)
	}
	replayTask, err := readTaskValidationReplayTask(ctx, reviewTx, claim)
	if err != nil {
		_ = reviewTx.Rollback(ctx)
		t.Fatalf("read current Task for client observation review: %v", err)
	}
	replay := &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPending, PlanRevision: plan.Revision}
	if err := appendTaskValidationClientObservations(ctx, reviewTx, claim, replayTask, plan, replay); err != nil {
		_ = reviewTx.Rollback(ctx)
		t.Fatalf("append current client observations to validation replay: %v", err)
	}
	if err := reviewTx.Commit(ctx); err != nil {
		t.Fatalf("commit client observation review replay: %v", err)
	}
	if len(replay.ClientObservations) != 1 || replay.ClientObservations[0].RequirementID != requirementID ||
		replay.ClientObservations[0].Source != app.TaskCandidateObservationSourceClient ||
		replay.ClientObservations[0].ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified ||
		replay.ClientObservations[0].ObservedResult != app.TaskCandidateObservationPass ||
		replay.ClientObservations[0].EvidenceRef != request.EvidenceRef || replay.State != app.TaskValidationReplayPending {
		t.Fatalf("review replay client observations = %+v, state=%s; want current, untrusted observation and pending replay",
			replay.ClientObservations, replay.State)
	}

	resultStepID := mustID(t, domain.NewStepID)
	var resultStepSequence int64
	if err := store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, fixture.task.ID).
		Scan(&resultStepSequence); err != nil {
		t.Fatalf("allocate final result step sequence: %v", err)
	}
	resultText := "The saved candidate result is visible."
	resultEvent, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.Task.ID, LeaseOwner: current.Task.Lease.Owner, LeaseVersion: current.Task.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: resultStepID, Result: resultText, Usage: current.Task.Usage,
		Steps: []task.Step{{ID: resultStepID, TaskID: current.Task.ID, Sequence: resultStepSequence,
			Kind: "result", Status: task.StepSucceeded, Title: "Complete candidate outcome", Summary: resultText}},
		Event: task.Event{TaskID: current.Task.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	})
	if err != nil {
		t.Fatalf("complete current candidate Task and enqueue validation review: %v", err)
	}
	var reviewState string
	var reviewGeneration int64
	if err := store.pool.QueryRow(ctx, `SELECT state,claim_generation FROM task_validation_reviews
WHERE task_id=$1 AND task_revision=$2`, fixture.task.ID, request.TaskRevision).Scan(&reviewState, &reviewGeneration); err != nil ||
		reviewState != "pending" || reviewGeneration != 0 {
		var taskStatus, executionLocation, result, eventType string
		var currentRevision, desiredRevision int64
		var internalTool bool
		_ = store.pool.QueryRow(ctx, `SELECT status,execution_location,result,current_revision,desired_revision FROM tasks WHERE id=$1`,
			fixture.task.ID).Scan(&taskStatus, &executionLocation, &result, &currentRevision, &desiredRevision)
		_ = store.pool.QueryRow(ctx, `SELECT event_type FROM task_events WHERE task_id=$1 AND sequence=$2`,
			fixture.task.ID, resultEvent.Sequence).Scan(&eventType)
		_ = store.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls WHERE task_id=$1)`,
			fixture.task.ID).Scan(&internalTool)
		t.Fatalf("initial validation review = state:%q generation:%d err=%v; result_event=%d/%q task=%q/%q rev=%d/%d internal_tool=%t result=%q; want pending generation 0",
			reviewState, reviewGeneration, err, resultEvent.Sequence, eventType, taskStatus, executionLocation,
			currentRevision, desiredRevision, internalTool, result)
	}

	// Race a new observation against the pending Review claim. Locking the
	// pending row must serialize the POST with the queue's SKIP LOCKED claim:
	// either the claim follows the observation, or the POST sees processing and
	// invalidates that claim before it can persist a stale replay.
	pendingReviewLock, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin pending-review claim race: %v", err)
	}
	defer func() { _ = pendingReviewLock.Rollback(ctx) }()
	if err := pendingReviewLock.QueryRow(ctx, `SELECT state FROM task_validation_reviews
WHERE task_id=$1 AND task_revision=$2 FOR UPDATE`, fixture.task.ID, request.TaskRevision).Scan(&reviewState); err != nil ||
		reviewState != "pending" {
		t.Fatalf("lock pending validation review: state=%q err=%v", reviewState, err)
	}
	secondCommand := command
	secondCommand.Request.ClientEventID = "candidate-ui-event-002"
	secondCommand.Request.ObservedResult = app.TaskCandidateObservationInconclusive
	postCtx, cancelPost := context.WithCancel(ctx)
	defer cancelPost()
	type candidateObservationWriteResult struct {
		created bool
		err     error
	}
	postDone := make(chan candidateObservationWriteResult, 1)
	go func() {
		_, created, err := store.RecordCandidateObservation(postCtx, secondCommand)
		postDone <- candidateObservationWriteResult{created: created, err: err}
	}()
	// Wait until PostgreSQL confirms the POST is blocked on this row. The claim
	// query uses SKIP LOCKED, so it should finish without claiming the locked row.
	waitForCandidateObservationReviewLockWaiters(t, store, 1)
	claimsWhilePOSTBlocked, err := store.ClaimTaskValidationReviews(ctx, "candidate-observation-review-race", time.Minute, 1)
	if err != nil || len(claimsWhilePOSTBlocked) != 0 {
		t.Fatalf("claim validation review while candidate observation holds pending row: claims=%d err=%v; want skipped row",
			len(claimsWhilePOSTBlocked), err)
	}
	if err := pendingReviewLock.Commit(ctx); err != nil {
		t.Fatalf("release pending-review race lock: %v", err)
	}
	select {
	case outcome := <-postDone:
		if outcome.err != nil || !outcome.created {
			t.Fatalf("record candidate observation during pending claim race: created=%t err=%v", outcome.created, outcome.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("candidate observation POST did not finish after pending-review lock release")
	}
	claimsAfterPOST, err := store.ClaimTaskValidationReviews(ctx, "candidate-observation-review-after-race", time.Minute, 1)
	if err != nil || len(claimsAfterPOST) != 1 {
		t.Fatalf("claim review after pending observation race: claims=%d err=%v; want one current claim",
			len(claimsAfterPOST), err)
	}
	activeClaim := claimsAfterPOST[0]
	assertCandidateObservationReviewReplay(t, store, activeClaim, plan,
		[]app.TaskCandidateObservationResult{app.TaskCandidateObservationPass, app.TaskCandidateObservationInconclusive})
	var attemptsBeforeInvalidation int64
	if err := store.pool.QueryRow(ctx, `SELECT attempts FROM task_validation_reviews
WHERE task_id=$1 AND task_revision=$2 AND state='processing'`, fixture.task.ID, request.TaskRevision).Scan(&attemptsBeforeInvalidation); err != nil {
		t.Fatalf("read processing review attempts before invalidation: %v", err)
	}

	thirdCommand := command
	thirdCommand.Request.ClientEventID = "candidate-ui-event-003"
	thirdCommand.Request.ObservedResult = app.TaskCandidateObservationFail
	thirdObservation, wasCreated, err := store.RecordCandidateObservation(ctx, thirdCommand)
	if err != nil || !wasCreated {
		t.Fatalf("record candidate observation during processing Review: created=%t err=%v", wasCreated, err)
	}
	var attempts, invalidatedGeneration int64
	var invalidatedLease bool
	if err := store.pool.QueryRow(ctx, `SELECT state,attempts,claim_generation,lease_owner IS NOT NULL
FROM task_validation_reviews WHERE task_id=$1 AND task_revision=$2`, fixture.task.ID, request.TaskRevision).
		Scan(&reviewState, &attempts, &invalidatedGeneration, &invalidatedLease); err != nil ||
		reviewState != "pending" || attempts != attemptsBeforeInvalidation ||
		invalidatedGeneration <= activeClaim.ClaimGeneration || invalidatedLease {
		t.Fatalf("Review after new observation = state:%q attempts:%d generation:%d lease:%t err=%v; want pending with attempts=%d, newer generation, and cleared lease",
			reviewState, attempts, invalidatedGeneration, invalidatedLease, err, attemptsBeforeInvalidation)
	}
	currentClaim, err := store.IsCurrentTaskValidationReviewClaim(ctx, activeClaim)
	if err != nil || currentClaim {
		t.Fatalf("processing claim remained current after candidate observation: current=%t err=%v", currentClaim, err)
	}
	staleCompletion, err := store.CompleteTaskValidationReview(ctx, app.TaskValidationReviewCompletion{Claim: activeClaim})
	if err != nil || staleCompletion {
		t.Fatalf("stale validation Review completion = completed:%t err=%v; want fenced out", staleCompletion, err)
	}
	reviewGenerationBeforeReplay := invalidatedGeneration
	thirdReplay, wasCreated, err := store.RecordCandidateObservation(ctx, thirdCommand)
	if err != nil || wasCreated || thirdReplay.ID != thirdObservation.ID {
		t.Fatalf("idempotent replay of observation during Review: id=%d created=%t err=%v; want same event",
			thirdReplay.ID, wasCreated, err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT claim_generation FROM task_validation_reviews
WHERE task_id=$1 AND task_revision=$2`, fixture.task.ID, request.TaskRevision).Scan(&reviewGeneration); err != nil ||
		reviewGeneration != reviewGenerationBeforeReplay {
		t.Fatalf("idempotent observation replay changed Review generation to %d from %d: err=%v",
			reviewGeneration, reviewGenerationBeforeReplay, err)
	}
	newClaims, err := store.ClaimTaskValidationReviews(ctx, "candidate-observation-review-refreshed", time.Minute, 1)
	if err != nil || len(newClaims) != 1 || newClaims[0].ClaimGeneration <= activeClaim.ClaimGeneration {
		t.Fatalf("claim refreshed validation Review: claims=%d err=%v; want one new generation",
			len(newClaims), err)
	}
	assertCandidateObservationReviewReplay(t, store, newClaims[0], plan,
		[]app.TaskCandidateObservationResult{app.TaskCandidateObservationPass, app.TaskCandidateObservationInconclusive,
			app.TaskCandidateObservationFail})
	if _, err := store.pool.Exec(ctx, `UPDATE task_validation_reviews SET state='reviewed',lease_owner=NULL,lease_expires_at=NULL,
reviewer_session_id='fixture_reviewed_candidate_001',execution_model_call_id='fixture_execution_call_001',
execution_model_id='p1234567',execution_connection_version=clock_timestamp(),
execution_endpoint='https://example.test/v1',execution_configured_model='execution-fixture',execution_reported_model='execution-fixture',
execution_model_family='fixture-execution',execution_catalog_version='fixture-v1',reviewer_model_id='p2234567',
reviewer_connection_version=clock_timestamp(),reviewer_endpoint='https://example.test/v1',reviewer_configured_model='reviewer-fixture',
reviewer_reported_model='reviewer-fixture',reviewer_model_family='fixture-reviewer',reviewer_catalog_version='fixture-v1',
review_report='{"summary":"Formal review was already published."}'::jsonb,reviewed_at=clock_timestamp(),validation_state='PASS'
WHERE task_id=$1 AND task_revision=$2`, fixture.task.ID, request.TaskRevision); err != nil {
		t.Fatalf("seed terminal published validation review: %v", err)
	}
	var reviewedGeneration int64
	if err := store.pool.QueryRow(ctx, `SELECT claim_generation FROM task_validation_reviews
WHERE task_id=$1 AND task_revision=$2 AND state='reviewed'`, fixture.task.ID, request.TaskRevision).Scan(&reviewedGeneration); err != nil {
		t.Fatalf("read terminal published validation review generation: %v", err)
	}
	fourthCommand := command
	fourthCommand.Request.ClientEventID = "candidate-ui-event-004"
	fourthCommand.Request.ObservedResult = app.TaskCandidateObservationPass
	fourthObservation, wasCreated, err := store.RecordCandidateObservation(ctx, fourthCommand)
	if err != nil || !wasCreated || fourthObservation.Source != app.TaskCandidateObservationSourceClient ||
		fourthObservation.ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified {
		t.Fatalf("record independent observation after published review: observation=%+v created=%t err=%v",
			fourthObservation, wasCreated, err)
	}
	var reviewedState string
	var generationAfterReviewedObservation int64
	if err := store.pool.QueryRow(ctx, `SELECT state,claim_generation FROM task_validation_reviews
WHERE task_id=$1 AND task_revision=$2`, fixture.task.ID, request.TaskRevision).
		Scan(&reviewedState, &generationAfterReviewedObservation); err != nil ||
		reviewedState != "reviewed" || generationAfterReviewedObservation != reviewedGeneration {
		t.Fatalf("published Review after new observation = state:%q generation:%d err=%v; want unchanged reviewed generation %d",
			reviewedState, generationAfterReviewedObservation, err, reviewedGeneration)
	}
	observationsAfterReviewed, err := store.ReadCurrentCandidateObservations(ctx, fixture.task.OwnerID, installationID, tokenID,
		fixture.task.ID, request.TaskRevision, request.PlanRevision)
	if err != nil || len(observationsAfterReviewed) != 4 || observationsAfterReviewed[0].ID != fourthObservation.ID ||
		observationsAfterReviewed[0].ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified {
		t.Fatalf("independent observation after published Review = %+v err=%v; want retained unverified observation",
			observationsAfterReviewed, err)
	}

	otherUser := createTestUser(t, store, 1, 2000, 4096)
	otherInstallationID, otherTokenID := createTaskCandidateObservationInstallation(t, store, otherUser.ID, "other user PC")
	if _, _, err := store.RecordCandidateObservation(ctx, app.TaskCandidateObservationCommand{Request: request,
		ObserverID: otherUser.ID, ClientInstallationID: otherInstallationID, SessionTokenID: otherTokenID}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("observation by unrelated user error=%v; want not found", err)
	}

	newRevision := workspaceValue.Revision + 1
	if _, err := store.pool.Exec(ctx, `INSERT INTO workspace_revisions(workspace_id,revision,file_count,total_bytes,directory_count)
VALUES($1,$2,0,0,0)`, workspaceID, newRevision); err != nil {
		t.Fatalf("append later immutable Workspace candidate revision: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspaces SET revision=$2 WHERE id=$1`, workspaceID, newRevision); err != nil {
		t.Fatalf("advance Workspace current revision: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_current_materializations
SET desired_revision=$2,applied_revision=$2 WHERE workspace_id=$1`, workspaceID, newRevision); err != nil {
		t.Fatalf("advance Workspace materialization revision: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1`,
		fixture.task.ID, newRevision); err != nil {
		t.Fatalf("advance Task candidate checkpoint fence: %v", err)
	}
	staleObservations, err := store.ReadCurrentCandidateObservations(ctx, fixture.task.OwnerID, installationID, tokenID,
		fixture.task.ID, request.TaskRevision, request.PlanRevision)
	if err != nil || len(staleObservations) != 0 {
		t.Fatalf("old candidate observations after checkpoint change = %+v, err=%v; want empty", staleObservations, err)
	}
	if _, _, err := store.RecordCandidateObservation(ctx, command); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("reuse client event against a later candidate error=%v; want idempotency conflict", err)
	}
	oldStepEvidence := command
	oldStepEvidence.Request.ClientEventID = "candidate-ui-old-step-001"
	oldStepEvidence.Request.ClientBuildIdentity = "commit:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, _, err := store.RecordCandidateObservation(ctx, oldStepEvidence); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("old candidate successful step evidence error=%v; want not found", err)
	}
}

func assertCandidateObservationReviewReplay(t *testing.T, store *Store, claim app.TaskValidationReviewClaim,
	plan task.Plan, wantResults []app.TaskCandidateObservationResult) {
	t.Helper()
	ctx := context.Background()
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin current candidate Review replay read: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := readTaskValidationReplayTask(ctx, tx, claim)
	if err != nil {
		t.Fatalf("read current Task for candidate Review replay: %v", err)
	}
	replay := &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPending, PlanRevision: plan.Revision}
	if err := appendTaskValidationClientObservations(ctx, tx, claim, current, plan, replay); err != nil {
		t.Fatalf("append candidate observations to Review replay: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit current candidate Review replay read: %v", err)
	}
	if replay.State != app.TaskValidationReplayPending || len(replay.ClientObservations) != len(wantResults) {
		t.Fatalf("candidate Review replay = state:%q observations:%+v; want pending and %d unverified observations",
			replay.State, replay.ClientObservations, len(wantResults))
	}
	seen := make(map[app.TaskCandidateObservationResult]bool, len(replay.ClientObservations))
	for _, observation := range replay.ClientObservations {
		seen[observation.ObservedResult] = observation.Source == app.TaskCandidateObservationSourceClient &&
			observation.ClientBuildIdentityStatus == app.TaskCandidateObservationBuildUnverified &&
			observation.ObservedResult != ""
	}
	for _, result := range wantResults {
		if !seen[result] {
			t.Fatalf("candidate Review replay is missing unverified observation result %q: %+v", result, replay.ClientObservations)
		}
	}
}

func waitForCandidateObservationReviewLockWaiters(t *testing.T, store *Store, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		var count int
		if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock'
  AND query ILIKE '%task_validation_reviews%'`).Scan(&count); err != nil {
			t.Fatalf("read PostgreSQL Review lock waiters: %v", err)
		}
		if count >= want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("Review row lock waiters = %d; want at least %d before releasing the race gate", count, want)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func taskCandidateObservationPlan(t *testing.T, current task.Task, messageID, messageContent string) (task.Plan,
	task.PlanVerificationRequirementID) {
	t.Helper()
	messageDigest := sha256.Sum256([]byte(messageContent))
	obligation := task.PlanVerificationObligation{Statement: "The saved task outcome displays the current candidate",
		Kind: task.PlanVerificationCheckTest, ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{"server"},
		Source: task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: messageID, ContentSHA256: hex.EncodeToString(messageDigest[:])}}
	requirementIDValue, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize candidate observation requirement: %v", err)
	}
	requirementID := task.PlanVerificationRequirementID(requirementIDValue)
	obligation.ID = requirementID
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: "go test ./server/internal/app", ScopeMode: task.PlanVerificationScopeTargeted,
		CoveragePaths: []string{"server"}, RequirementIDs: []task.PlanVerificationRequirementID{requirementID}}
	plan := task.Plan{TaskRevision: *current.CurrentRevision, Revision: 1, Goal: "Show the tested current candidate outcome",
		VerificationMethod: "Inspect the persisted task outcome", CostEstimateState: "unknown",
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{obligation}},
		Steps: []task.PlanStep{{ID: "verify", Title: "Verify the current task outcome", Status: task.PlanStepPending,
			CompletionCriteria:        []string{"The current candidate result is visible"},
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("digest candidate observation requirement manifest: %v", err)
	}
	return plan, requirementID
}

func createTaskCandidateObservationInstallation(t *testing.T, store *Store, ownerID, displayName string) (string, string) {
	t.Helper()
	ctx := context.Background()
	installationID := mustID(t, domain.NewClientInstallationID)
	tokenID := mustID(t, domain.NewTokenID)
	if _, err := store.pool.Exec(ctx, `INSERT INTO client_installations(id,owner_id,display_name,platform,expires_at)
VALUES($1,$2,$3,'desktop',clock_timestamp()+interval '1 day')`, installationID, ownerID, displayName); err != nil {
		t.Fatalf("create desktop client installation: %v", err)
	}
	secretHash := sha256.Sum256([]byte("task-candidate-observation-session-" + displayName + "-" + time.Now().UTC().String()))
	if _, err := store.CreateToken(ctx, identity.Token{ID: tokenID, OwnerID: ownerID, ClientInstallationID: installationID,
		Kind: identity.KindSession, SecretHash: secretHash[:], ExpiresAt: time.Now().UTC().Add(time.Hour)}); err != nil {
		t.Fatalf("create installation-bound session: %v", err)
	}
	return installationID, tokenID
}

func testCandidateObservationHash(value string) []byte {
	digest := sha256.Sum256([]byte(value))
	return digest[:]
}
