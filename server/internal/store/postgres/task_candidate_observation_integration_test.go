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
