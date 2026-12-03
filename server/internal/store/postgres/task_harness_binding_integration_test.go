package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresHarnessBindingCreatedWithRouteAndResolvesCoverage(t *testing.T) {
	fixture := createS03RunningAgentTaskForRequest(t, newRouteActionsTestFixture(t), "harness-binding-route", false,
		"Prepare the requested work", "Draft acceptance: the list restores after clearing the filter.")
	ctx := context.Background()
	taskID := fixture.task.ID
	revision := *fixture.task.CurrentRevision
	resolution, err := fixture.route.store.ResolveHarnessBinding(ctx, taskID, revision)
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Binding.TaskID != taskID || resolution.Binding.TaskRevision != revision ||
		resolution.Binding.State != app.HarnessBindingStatePending || len(resolution.Binding.Sources) == 0 ||
		resolution.Binding.Sources[0].Kind != app.HarnessBindingSourceUserMessage {
		t.Fatalf("route did not seed a pending Harness binding: %+v", resolution.Binding)
	}
	if len(resolution.UnresolvedGoals) == 0 {
		t.Fatalf("binding without a plan must report its required outputs as unresolved goals: %+v", resolution)
	}
	if resolution.BlockingReason != "" {
		t.Fatalf("binding without a plan must be pending, not blocked: %+v", resolution)
	}
	commitRequirementManifestPlan(t, fixture, 1, "harness-binding-plan-1")
	resolved, err := fixture.route.store.ResolveHarnessBinding(ctx, taskID, revision)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Binding.State != app.HarnessBindingStateBound || resolved.BlockingReason != "" ||
		len(resolved.UnresolvedGoals) != 0 || len(resolved.Requirements) != 1 ||
		resolved.Requirements[0].CoverageState != app.HarnessBindingRequirementCovered ||
		resolved.Requirements[0].AcceptanceCheckID != "verify" || resolved.EvidenceState != app.HarnessBindingEvidenceCurrent {
		t.Fatalf("verified requirement manifest did not resolve to a bound binding: %+v", resolved)
	}
}

func TestPostgresHarnessBindingReportsUncoveredRequirementAsBlocking(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "harness-binding-uncovered", false)
	ctx := context.Background()
	taskID := fixture.task.ID
	revision := *fixture.task.CurrentRevision
	commitHarnessTamperedRequirementPlan(t, fixture, 1, "harness-binding-tampered-plan-1")
	resolved, err := fixture.route.store.ResolveHarnessBinding(ctx, taskID, revision)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Binding.State != app.HarnessBindingStateBlocked || resolved.BlockingReason == "" ||
		len(resolved.Requirements) != 1 || resolved.Requirements[0].CoverageState != app.HarnessBindingRequirementUncovered {
		t.Fatalf("unverifiable requirement source must block the binding: %+v", resolved)
	}
	if len(resolved.UnresolvedGoals) != 1 || resolved.UnresolvedGoals[0] != resolved.Requirements[0].RequirementID {
		t.Fatalf("uncovered requirement must be reported as an unresolved goal: %+v", resolved)
	}
	var storedState, storedCoverage string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT state FROM task_harness_bindings WHERE task_id=$1 AND task_revision=$2`,
		taskID, revision).Scan(&storedState); err != nil || storedState != string(app.HarnessBindingStateBlocked) {
		t.Fatalf("blocked binding state was not persisted: state=%q err=%v", storedState, err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT coverage_state FROM task_harness_binding_requirements
WHERE task_id=$1 AND task_revision=$2`, taskID, revision).Scan(&storedCoverage); err != nil ||
		storedCoverage != string(app.HarnessBindingRequirementUncovered) {
		t.Fatalf("uncovered requirement was not persisted: coverage=%q err=%v", storedCoverage, err)
	}
}

func TestPostgresHarnessBindingSupersededOnRevision(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	claim := f.receive(t, "harness-binding-revision-001", "Prepare the requested work", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteNew, TaskTitle: "Harness binding revision"}); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, claim.Message.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.store.ClaimNextTask(ctx, "harness-binding-revision-worker", time.Minute); err != nil || !found {
		t.Fatalf("claim routed Task for revision: found=%t err=%v", found, err)
	}
	second := f.receive(t, "harness-binding-revision-002", "Also change the date", app.ConversationRoutingInput{ReferenceTaskID: taskID})
	secondSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, second)
	if err != nil || len(secondSnapshot.Context.Candidates) != 1 || secondSnapshot.Context.Candidates[0].TaskID != taskID {
		t.Fatalf("revision candidate snapshot = %+v err=%v", secondSnapshot, err)
	}
	secondSnapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, second, secondSnapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteUpdate, TaskID: taskID, ExpectedRevision: secondSnapshot.Context.Candidates[0].Revision}); err != nil {
		t.Fatal(err)
	}
	superseded, err := f.store.ResolveHarnessBinding(ctx, taskID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if superseded.Binding.State != app.HarnessBindingStateSuperseded ||
		superseded.EvidenceState != app.HarnessBindingEvidenceSuperseded || superseded.BlockingReason == "" {
		t.Fatalf("accepted revision must supersede the old binding and its evidence: %+v", superseded)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_stop_requests SET safe_after=clock_timestamp()-interval '1 second' WHERE task_id=$1 AND status='pending'`, taskID); err != nil {
		t.Fatal(err)
	}
	stop, found, err := f.store.ClaimNextTaskStop(ctx, "harness-binding-revision-stop", time.Minute)
	if err != nil || !found || stop.Task.ID != taskID {
		t.Fatalf("claim revision stop: found=%t err=%v", found, err)
	}
	if _, err := f.store.CompleteTaskStop(ctx, taskID, stop.Request.ID, stop.Request.LeaseOwner, stop.Request.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_revision_intents SET available_after=clock_timestamp() WHERE task_id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	if applied, err := f.store.ApplyNextConversationTaskRevision(ctx); err != nil || !applied {
		t.Fatalf("confirmed revision was not applied: applied=%t err=%v", applied, err)
	}
	next, err := f.store.ResolveHarnessBinding(ctx, taskID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if next.Binding.State != app.HarnessBindingStatePending || next.EvidenceState != app.HarnessBindingEvidencePending ||
		len(next.Requirements) != 0 || next.BlockingReason != "" {
		t.Fatalf("new revision must start with a fresh pending binding and no carried-over requirements: %+v", next)
	}
	again, err := f.store.ResolveHarnessBinding(ctx, taskID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if again.Binding.State != app.HarnessBindingStateSuperseded ||
		again.EvidenceState != app.HarnessBindingEvidenceSuperseded {
		t.Fatalf("old binding must stay superseded after the new revision applies: %+v", again)
	}
}

func TestPostgresHarnessBindingRejectsChangedProjectWorkspaceResource(t *testing.T) {
	ctx := context.Background()
	fixture := newProjectRouteWorkspaceFixture(t)
	claim := fixture.receive(t, "harness-binding-resource-001", fixture.digest)
	snapshot, err := fixture.attachment.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if err := fixture.attachment.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteNew, FileDeliveryIntent: task.FileDeliveryRequired,
		ModelOutput: `{"action":"new","task_id":"","file_delivery_intent":"required"}`,
	}); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := fixture.attachment.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, claim.Message.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	before, err := fixture.attachment.store.ResolveHarnessBinding(ctx, taskID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if before.BlockingReason != "" || len(before.Resources) != 1 ||
		before.Resources[0].Kind != app.HarnessBindingResourceProjectWorkspace ||
		before.Resources[0].ResourceVersion == nil || *before.Resources[0].ResourceVersion != 1 {
		t.Fatalf("project Workspace route must bind its resource at version 1: %+v", before)
	}
	if _, err := fixture.attachment.store.pool.Exec(ctx, `UPDATE project_resources SET version=version+1
WHERE project_id=$1 AND kind='workspace' AND resource_id=$2`, fixture.attachment.projectID, fixture.workspace.ID); err != nil {
		t.Fatal(err)
	}
	after, err := fixture.attachment.store.ResolveHarnessBinding(ctx, taskID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if after.Binding.State != app.HarnessBindingStateBlocked || after.BlockingReason == "" ||
		!strings.Contains(after.BlockingReason, "resource") {
		t.Fatalf("changed project Workspace resource must block the binding: %+v", after)
	}
	if len(after.Resources) != 1 || after.Resources[0].ResourceVersion == nil ||
		*after.Resources[0].ResourceVersion != 1 {
		t.Fatalf("resource change must be rejected, never silently adopted: %+v", after)
	}
}

func TestPostgresTaskValidationVerdictFactsIgnoreSupersededRevisionSteps(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "harness-binding-verdict-revision", false)
	store := fixture.route.store
	digest := make([]byte, 32)
	for index := range digest {
		digest[index] = 0xab
	}
	seedVerdictStep := func(t *testing.T, sequence int64, revision int64, status string) {
		t.Helper()
		callID := "harness-verdict-call-" + string(rune('a'+byte(sequence)))
		if _, err := store.pool.Exec(ctx, `INSERT INTO task_steps
(id,task_id,sequence,kind,status,title,summary,agent_session_id,task_revision,tool_call_key,tool_name,request_digest,phase,retryable)
VALUES ($1,$2,$3,'tool',$4,'Run check','step',$5,$6,$7,'shell_exec',$8,'execute',false)`,
			mustID(t, domain.NewStepID), fixture.task.ID, sequence, status, "s03-agent-session", revision, callID, digest); err != nil {
			t.Fatalf("seed verdict step sequence=%d revision=%d: %v", sequence, revision, err)
		}
	}
	seedVerdictStep(t, 1, 0, string(task.StepFailed))
	seedVerdictStep(t, 2, 0, string(task.StepFailed))
	seedVerdictStep(t, 3, 1, string(task.StepSucceeded))
	claim := app.TaskValidationReviewClaim{OwnerID: fixture.route.ownerID, InitiatorID: fixture.task.InitiatorID,
		ConversationID: fixture.task.ConversationID, TaskID: fixture.task.ID, TaskRevision: 1}
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	facts, err := store.loadTaskValidationVerdictFacts(ctx, tx, claim, "", nil, app.TaskValidationReviewReport{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if facts.RepeatedError != app.TaskValidationFactAbsent || facts.CorrectionRecordVerified {
		t.Fatalf("old-revision failures must not count as corrected by a new-revision step: facts=%+v", facts)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_steps SET task_revision=1 WHERE task_id=$1 AND sequence IN (1,2)`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	tx2, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback(ctx) }()
	sameRevision, err := store.loadTaskValidationVerdictFacts(ctx, tx2, claim, "", nil, app.TaskValidationReviewReport{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sameRevision.RepeatedError != app.TaskValidationFactPresent || !sameRevision.CorrectionRecordVerified {
		t.Fatalf("same-revision failures corrected by a later step must stay verifiable: facts=%+v", sameRevision)
	}
}

func commitHarnessTamperedRequirementPlan(t *testing.T, fixture s03AgentTaskFixture, planRevision int64, callID string) {
	t.Helper()
	ctx := context.Background()
	current, err := fixture.route.store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
	if err != nil || current.Task.CurrentRevision == nil {
		t.Fatalf("load current Task before tampered manifest plan commit: task=%+v err=%v", current.Task, err)
	}
	var messageID, content string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE task_id=$1 AND owner_id=$2 AND conversation_id=$3 AND role='user' AND source_kind IN ('task','conversation') AND delivery_status='applied'
ORDER BY sequence ASC,id ASC LIMIT 1`, current.Task.ID, current.Task.OwnerID, current.Task.ConversationID).Scan(&messageID, &content); err != nil {
		t.Fatalf("read applied requirement source for tampered test manifest: %v", err)
	}
	sourceDigest := sha256.Sum256([]byte(content))
	_ = sourceDigest
	obligation := task.PlanVerificationObligation{Ref: "required-tests", Statement: "Run the full test suite",
		Kind: task.PlanVerificationCheckTest, ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"."},
		Source: task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: messageID, ContentSHA256: hex.EncodeToString(make([]byte, 32))}}
	canonicalID, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize tampered requirement obligation: %v", err)
	}
	obligation.ID, obligation.Ref = task.PlanVerificationRequirementID(canonicalID), ""
	plan := task.Plan{TaskRevision: *current.Task.CurrentRevision, Revision: planRevision, Goal: "Prepare verified result",
		Scope: "Run requested checks", VerificationMethod: "Run the user-requested full test suite", CostEstimateState: "unknown",
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{obligation}},
		Steps: []task.PlanStep{{ID: "verify", Title: "Run full test suite", Status: task.PlanStepPending,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &task.PlanVerificationCheck{
				Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired, Command: "go test ./...",
				ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"."},
				RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID},
			}}},
	}
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("compute tampered requirement digest: %v", err)
	}
	plan.RequirementManifest.Digest = digest
	if err := plan.Validate(); err != nil {
		t.Fatalf("validate tampered requirement plan: %v", err)
	}
	var stepSequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, current.Task.ID).Scan(&stepSequence); err != nil {
		t.Fatal(err)
	}
	progress := postgresCloudDSHTaskPlanProgress(t, current.Task, fixture.fence, plan, callID, mustID(t, domain.NewStepID), stepSequence)
	event, err := fixture.route.store.CommitTaskProgress(ctx, progress)
	if err != nil || event.Type != "task.plan" {
		t.Fatalf("commit tampered requirement plan: event=%+v err=%v", event, err)
	}
}
