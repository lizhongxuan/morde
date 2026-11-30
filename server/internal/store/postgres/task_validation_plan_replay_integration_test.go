package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "h07-plan-check-replay", true)
	ctx := context.Background()
	var workspaceID string
	var bindingVersion int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT workspace_id,binding_version FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).
		Scan(&workspaceID, &bindingVersion); err != nil {
		t.Fatalf("read existing Host Workspace binding: %v", err)
	}
	workspaceValue, err := fixture.route.store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatalf("read existing Host Workspace: %v", err)
	}
	binding, err := fixture.route.store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatalf("read existing Host Workspace binding: %v", err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = fixture.route.store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatalf("activate existing Host Workspace binding: %v", err)
		}
	}
	bindingVersion = binding.BindingVersion
	inputRevision := workspaceValue.Revision
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks
SET workspace_id=$2,workspace_owner_id=$3,input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5
WHERE id=$1`, fixture.task.ID, workspaceValue.ID, fixture.task.OwnerID, inputRevision, hashBytes("H07 input manifest")); err != nil {
		t.Fatalf("bind Task Workspace checkpoint: %v", err)
	}
	current, err := fixture.route.store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
	if err != nil || current.Task.WorkspaceID != workspaceValue.ID || current.Task.InputRevision == nil ||
		current.Task.WorkspaceCheckpointRevision == nil {
		t.Fatalf("load bound Task Workspace: task=%+v err=%v", current.Task, err)
	}
	var sourceMessageID, sourceContent string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, current.Task.ID).Scan(&sourceMessageID, &sourceContent); err != nil {
		t.Fatalf("read exact user requirement source: %v", err)
	}
	sourceDigest := sha256.Sum256([]byte(sourceContent))
	obligation := task.PlanVerificationObligation{Statement: "Run the full test suite",
		Kind: task.PlanVerificationCheckTest, ScopeMode: task.PlanVerificationScopeFullSuite,
		CoveragePaths: []string{"server"}, Source: task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: sourceMessageID, ContentSHA256: hex.EncodeToString(sourceDigest[:])}}
	obligationID, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize required user test obligation: %v", err)
	}
	obligation.ID = task.PlanVerificationRequirementID(obligationID)
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: "go test ./...", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"},
		RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}
	plan := task.Plan{TaskRevision: *current.Task.CurrentRevision, Revision: 1, Goal: "Fix the requested issue",
		Scope: "server implementation", VerificationMethod: "run the declared test check", CostEstimateState: "unknown",
		FixPlan:             &task.FixPlan{ChangedFiles: []string{"server/internal/app/task.go"}, Risks: []string{"regression"}, Alternatives: []string{"revert"}},
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{obligation}},
		Steps: []task.PlanStep{{ID: "verify", Title: "Run the required tests", Status: task.PlanStepPending,
			CompletionCriteria:        []string{"the required test check passes"},
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("digest required test manifest: %v", err)
	}
	current.Task = commitTaskPlanForStepBinding(t, fixture, plan, "call_h07_plan")
	before, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task)
	if err != nil || before == nil || before.TaskRevision != plan.TaskRevision || before.PlanRevision != plan.Revision ||
		before.PlanEventSequence < 1 || before.WorkspaceCheckpointRevision == nil || *before.WorkspaceCheckpointRevision != inputRevision ||
		before.RequirementSetConfirmed || len(before.Checks) != 1 || before.Checks[0].CheckID != "verify" ||
		before.Checks[0].Observation != app.TaskValidationReplayPending || before.Checks[0].RunnerScopeProven ||
		len(before.Checks[0].RequirementIDs) != 1 || before.Checks[0].RequirementIDs[0] != obligation.ID {
		t.Fatalf("read live plan evidence before execution: evidence=%+v err=%v", before, err)
	}

	callID := "call_h07_shell_check"
	requestDigest := taskPlanStepTestDigest("shell_exec:{\"command\":\"go test ./...\"}")
	toolCall, operation := taskPlanStepOperationFixture(t, fixture, current.Task, callID, "shell_exec", requestDigest)
	operation.WorkspaceID, operation.BindingVersion = workspaceValue.ID, bindingVersion
	operation.InputRevision, operation.WorkspaceCheckpointRevision = current.Task.InputRevision, current.Task.WorkspaceCheckpointRevision
	created, replayed, err := fixture.route.store.CreateOperation(ctx, operation, current.Task.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create typed test operation: operation=%+v replayed=%t err=%v", created, replayed, err)
	}
	commitToolCallStepForPlanBinding(t, fixture, current.Task, toolCall, "h07-check-result")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, created,
		plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("bind typed test operation to plan step: %v", err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, created,
		0, "", task.OperationSucceeded)); err != nil {
		t.Fatalf("settle typed test operation: %v", err)
	}
	commandSHA := sha256.Sum256([]byte(check.Command))
	checkBytes, err := json.Marshal(check)
	if err != nil {
		t.Fatal(err)
	}
	checkSHA := sha256.Sum256(checkBytes)
	coverageBytes, err := json.Marshal(check.CoveragePaths)
	if err != nil {
		t.Fatal(err)
	}
	coverageSHA := sha256.Sum256(coverageBytes)
	checkpointRevision := *current.Task.WorkspaceCheckpointRevision
	manifestDigest := hex.EncodeToString(make([]byte, sha256.Size))
	viewDigest := hex.EncodeToString(make([]byte, sha256.Size))
	viewID := "v" + viewDigest
	receipt := app.TaskValidationCheckExecutionReceipt{Version: 2, TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision,
		CheckID: "verify", Kind: string(check.Kind), Basis: string(check.Basis),
		CommandSHA256: hex.EncodeToString(commandSHA[:]), CheckSHA256: hex.EncodeToString(checkSHA[:]),
		CoverageSHA256: hex.EncodeToString(coverageSHA[:]), RequestSHA256: hex.EncodeToString(requestDigest)}
	runtimeResult, err := json.Marshal(map[string]any{
		"exit_code": 0, "timed_out": false, "stdout": "", "stderr": "", "stdout_truncated": false, "stderr_truncated": false,
		"task_id": current.Task.ID, "workspace_id": workspaceValue.ID, "binding_version": bindingVersion,
		"workspace_view_id": viewID, "workspace_checkpoint_revision": checkpointRevision,
		"workspace_snapshot_sha256_before": manifestDigest, "workspace_snapshot_sha256_after": manifestDigest,
		"verification_check": receipt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET result=$2 WHERE id=$1`, created.ID, string(runtimeResult)); err != nil {
		t.Fatalf("store typed test operation result: %v", err)
	}
	after, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task)
	if err != nil || after == nil || after.RequirementSetConfirmed || len(after.Checks) != 1 ||
		after.Checks[0].Observation != app.TaskValidationReplayPass || after.Checks[0].RunnerScopeProven {
		t.Fatalf("live historical PASS must not claim full scope or final candidate verification: evidence=%+v err=%v", after, err)
	}
	staleAgent := current.Task
	staleAgent.AgentSessionID = "unrelated-session"
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, staleAgent); err == nil || got != nil {
		t.Fatalf("unexpected observations for another Agent session: evidence=%+v err=%v", got, err)
	}
	stale := current.Task
	next := plan.TaskRevision + 1
	stale.CurrentRevision, stale.DesiredRevision = &next, &next
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, stale); err == nil || got != nil {
		t.Fatalf("unexpected observation for a stale Task revision: evidence=%+v err=%v", got, err)
	}
	claim := app.TaskValidationReviewClaim{TaskID: current.Task.ID, OwnerID: current.Task.OwnerID,
		InitiatorID: current.Task.InitiatorID, ConversationID: current.Task.ConversationID,
		TaskRevision: plan.TaskRevision, ResultEventSequence: 1, ResultSHA256: hashBytes("review result"),
		ClaimGeneration: 1, LeaseOwner: "h07-review-worker"}
	loadReplay := func(proofs ...*app.TaskValidationFinalWorkspaceSnapshotProof) *app.TaskValidationReplayEvidence {
		t.Helper()
		tx, err := fixture.route.store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		storedPlan, err := latestTaskPlan(ctx, tx, claim.TaskID, claim.TaskRevision)
		if err != nil || storedPlan == nil {
			t.Fatalf("read current typed verification plan: plan=%+v err=%v", storedPlan, err)
		}
		taskFacts, err := readTaskValidationReplayTask(ctx, tx, claim)
		if err != nil {
			t.Fatalf("read current Task Workspace facts: %v", err)
		}
		evidence, err := loadTaskValidationPlanCheckReplay(ctx, tx, claim, *storedPlan, taskFacts, proofs...)
		if err != nil {
			t.Fatalf("read typed verification replay: %v", err)
		}
		return evidence
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || got.RequirementSetVerified ||
		got.FinalWorkspaceSnapshotVerified || len(got.Checks) != 1 ||
		got.Checks[0].Status != app.TaskValidationReplayPass || !got.Checks[0].RequirementSourceVerified ||
		got.Checks[0].OperationID != created.ID || got.Checks[0].RunSequence < 1 {
		t.Fatalf("typed plan check replay = %+v; want a receipt bound to the exact message, operation, and step, with H07 pending until a current Workspace snapshot is independently verified", got)
	}
	legacyReceipt := receipt
	legacyReceipt.Version = 1
	legacyResult, err := json.Marshal(map[string]any{
		"exit_code": 0, "timed_out": false, "stdout": "", "stderr": "", "stdout_truncated": false, "stderr_truncated": false,
		"task_id": current.Task.ID, "workspace_id": workspaceValue.ID, "binding_version": bindingVersion,
		"workspace_view_id": viewID, "workspace_checkpoint_revision": checkpointRevision,
		"verification_check": legacyReceipt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET result=$2 WHERE id=$1`, created.ID, string(legacyResult)); err != nil {
		t.Fatalf("store legacy typed test operation result: %v", err)
	}
	if got := loadReplay(); len(got.Checks) != 1 || got.Checks[0].Status != app.TaskValidationReplayPending || got.State != app.TaskValidationReplayPending {
		t.Fatalf("legacy check receipt without the shared snapshot digest = %+v; want pending", got)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET result=$2 WHERE id=$1`, created.ID, string(runtimeResult)); err != nil {
		t.Fatalf("restore shared-digest typed test operation result: %v", err)
	}
	for _, deliveryStatus := range []string{"pending", "unknown"} {
		if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET delivery_status=$2 WHERE id=$1`, sourceMessageID, deliveryStatus); err != nil {
			t.Fatalf("set required user message delivery state %q: %v", deliveryStatus, err)
		}
		got := loadReplay()
		if got.RequirementSetVerified || len(got.Checks) != 1 || got.Checks[0].RequirementSourceVerified ||
			got.State != app.TaskValidationReplayPending {
			t.Fatalf("required message with delivery status %q verified a plan requirement: %+v; want source unverified and H07 pending",
				deliveryStatus, got)
		}
		if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET delivery_status='applied' WHERE id=$1`, sourceMessageID); err != nil {
			t.Fatalf("restore applied required user message: %v", err)
		}
		if got := loadReplay(); len(got.Checks) != 1 || !got.Checks[0].RequirementSourceVerified {
			t.Fatalf("restored applied user message did not restore source identity proof: %+v", got)
		}
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET source_kind='conversation_variant_input' WHERE id=$1`, sourceMessageID); err != nil {
		t.Fatalf("mark exact Task source as a synthetic variant input: %v", err)
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || len(got.Checks) != 1 ||
		got.Checks[0].Status != app.TaskValidationReplayPass || got.Checks[0].RequirementSourceVerified {
		t.Fatalf("applied same-Task conversation_variant_input replay = %+v; the check run may remain PASS, but its non-user source must be unverified and H07 pending", got)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET source_kind='task' WHERE id=$1`, sourceMessageID); err != nil {
		t.Fatalf("restore direct Task input source kind: %v", err)
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || len(got.Checks) != 1 || !got.Checks[0].RequirementSourceVerified {
		t.Fatalf("restored direct Task input source replay = %+v; want source identity verified", got)
	}
	checkFact := loadReplay().Checks[0]
	finalProof := &app.TaskValidationFinalWorkspaceSnapshotProof{Claim: claim,
		TaskID: claim.TaskID, TaskRevision: claim.TaskRevision,
		HostID: checkFact.HostID, RuntimeGeneration: checkFact.HostRuntimeGeneration,
		RuntimeInstanceID: checkFact.HostRuntimeInstanceID, ControlVersion: checkFact.HostControlVersion,
		WorkspaceID: checkFact.WorkspaceID, BindingVersion: checkFact.WorkspaceBindingVersion,
		InputRevision: checkFact.InputRevision, WorkspaceCheckpointRevision: checkFact.WorkspaceCheckpointRevision,
		InputManifestSHA256: checkFact.InputManifestSHA256, ViewID: checkFact.WorkspaceViewID,
		SnapshotSHA256: checkFact.WorkspaceSnapshotSHA256After}
	var planEventSequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.plan' ORDER BY sequence DESC LIMIT 1`, current.Task.ID).Scan(&planEventSequence); err != nil {
		t.Fatalf("read plan event sequence for explicit requirement confirmation: %v", err)
	}
	if _, err := fixture.route.store.ConfirmTaskRequirementManifest(ctx, app.TaskRequirementManifestConfirmationCommand{
		TaskID: current.Task.ID, ActorUserID: current.Task.OwnerID, ActorPrincipalKind: "session",
		TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision, PlanEventSequence: planEventSequence,
		ManifestDigest: plan.RequirementManifest.Digest, IdempotencyKey: "confirm-h07-plan-requirements",
		RequirementsCompleteAttested: true,
	}); err != nil {
		t.Fatalf("persist explicit requirement manifest confirmation: %v", err)
	}
	confirmed := loadReplay(finalProof)
	if confirmed.State != app.TaskValidationReplayPending || !confirmed.RequirementSetVerified ||
		!confirmed.FinalWorkspaceSnapshotVerified || confirmed.FinalWorkspaceSnapshotProof == nil || len(confirmed.Checks) != 1 ||
		confirmed.Checks[0].ScopeMode != task.PlanVerificationScopeFullSuite || len(confirmed.Checks[0].RequirementIDs) != 1 ||
		confirmed.Checks[0].RequirementIDs[0] != obligation.ID || confirmed.Checks[0].ActualCoverageVerified {
		t.Fatalf("explicit requirement completeness attestation must verify the requirement set without proving runner coverage = %+v", confirmed)
	}
	coverageInventoryDigest := func(label string) string {
		return hex.EncodeToString(hashBytes(label))
	}
	coverageReceipt := app.TaskValidationRunnerCoverageReceipt{
		Version: 1, OperationID: created.ID, Runner: "go", RunnerVersion: "go version go1.25.3 linux/amd64",
		TestDefinitionSHA256: coverageInventoryDigest("go source inventory"),
		EnvironmentSHA256:    coverageInventoryDigest("fixed trusted Go runner environment"),
		ToolchainSHA256:      taskValidationGoToolchainSHA256("go version go1.25.3 linux/amd64"),
		ScopeMode:            string(task.PlanVerificationScopeFullSuite), ScopeContract: taskValidationRunnerCoverageScopeContract,
		PackageSelector: "./...", ExactCommandSHA256: hex.EncodeToString(commandSHA[:]),
		TaskID: current.Task.ID, WorkspaceID: workspaceValue.ID,
		WorkspaceDirectory: current.Task.ID + "/" + viewID, BindingVersion: bindingVersion,
		WorkspaceViewID: viewID, WorkspaceCheckpointRevision: &checkpointRevision, WorkspaceCWD: ".",
		WorkspaceSnapshotSHA256Before: manifestDigest, WorkspaceSnapshotSHA256After: manifestDigest,
		DiscoveredSourceInventorySHA256:  coverageInventoryDigest("go source inventory"),
		DiscoveredSourceInventoryCount:   1,
		DiscoveredPackageInventorySHA256: coverageInventoryDigest("discovered Go test packages"),
		DiscoveredPackageInventoryCount:  2,
		ExecutedPackageInventorySHA256:   coverageInventoryDigest("discovered Go test packages"),
		ExecutedPackageInventoryCount:    2,
		DiscoveredTestInventorySHA256:    coverageInventoryDigest("discovered Go test roots"),
		DiscoveredTestInventoryCount:     2,
		ExecutedTestInventorySHA256:      coverageInventoryDigest("discovered Go test roots"),
		ExecutedTestInventoryCount:       2, PassedTestCount: 3, PassedTestRootCount: 2, ParserComplete: true,
	}
	var coverageResultFields map[string]json.RawMessage
	if err := json.Unmarshal(runtimeResult, &coverageResultFields); err != nil {
		t.Fatalf("decode passing operation result for coverage receipt: %v", err)
	}
	coverageReceiptJSON, err := json.Marshal(coverageReceipt)
	if err != nil {
		t.Fatalf("marshal runner coverage receipt: %v", err)
	}
	coverageResultFields["coverage_receipt"] = coverageReceiptJSON
	coverageResult, err := json.Marshal(coverageResultFields)
	if err != nil {
		t.Fatalf("marshal operation result with runner coverage: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET result=$2 WHERE id=$1`, created.ID, string(coverageResult)); err != nil {
		t.Fatalf("store independently verifiable Go runner coverage receipt: %v", err)
	}
	verifiedCoverage := loadReplay(finalProof)
	if verifiedCoverage.State != app.TaskValidationReplayPass || !verifiedCoverage.RequirementSetVerified ||
		!verifiedCoverage.FinalWorkspaceSnapshotVerified || len(verifiedCoverage.Checks) != 1 ||
		!verifiedCoverage.Checks[0].ActualCoverageVerified || verifiedCoverage.Checks[0].RegressionRunnerEvidence == nil ||
		!verifiedCoverage.Checks[0].RegressionRunnerEvidence.FinalCandidateSnapshotVerified ||
		verifiedCoverage.Checks[0].RegressionRunnerEvidence.TestDefinitionSHA256 != coverageReceipt.TestDefinitionSHA256 ||
		verifiedCoverage.Checks[0].RegressionRunnerEvidence.PassedTestEventCount != coverageReceipt.PassedTestCount ||
		verifiedCoverage.Checks[0].RegressionRunnerEvidence.PassedTestRootCount != coverageReceipt.PassedTestRootCount {
		t.Fatalf("explicit completeness attestation, valid runner receipt, and final snapshot should pass replay: %+v", verifiedCoverage)
	}
	for name, mutate := range map[string]func(*app.TaskValidationRunnerCoverageReceipt){
		"package inventory differs": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.ExecutedPackageInventorySHA256 = coverageInventoryDigest("different executed packages")
		},
		"test inventory differs": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.ExecutedTestInventoryCount++
		},
		"snapshot changed": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.WorkspaceSnapshotSHA256After = coverageInventoryDigest("changed workspace")
		},
		"parser incomplete": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.ParserComplete = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			changedReceipt := coverageReceipt
			changedCheckpoint := checkpointRevision
			changedReceipt.WorkspaceCheckpointRevision = &changedCheckpoint
			mutate(&changedReceipt)
			changedJSON, err := json.Marshal(changedReceipt)
			if err != nil {
				t.Fatal(err)
			}
			changedFields := make(map[string]json.RawMessage, len(coverageResultFields))
			for key, value := range coverageResultFields {
				changedFields[key] = append(json.RawMessage(nil), value...)
			}
			changedFields["coverage_receipt"] = changedJSON
			changedResult, err := json.Marshal(changedFields)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET result=$2 WHERE id=$1`, created.ID, string(changedResult)); err != nil {
				t.Fatalf("store changed coverage receipt: %v", err)
			}
			got := loadReplay(finalProof)
			if got.State != app.TaskValidationReplayPending || len(got.Checks) != 1 || got.Checks[0].ActualCoverageVerified {
				t.Fatalf("tampered %s receipt = %+v; want actual coverage unverified and H07 pending", name, got)
			}
		})
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET result=$2 WHERE id=$1`, created.ID, string(coverageResult)); err != nil {
		t.Fatalf("restore trusted-shape runner coverage receipt after mismatch cases: %v", err)
	}
	changedManifest := *finalProof
	changedManifest.SnapshotSHA256 = hex.EncodeToString(hashBytes("changed final Workspace"))
	if got := loadReplay(&changedManifest); got.FinalWorkspaceSnapshotVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("mismatched final manifest proof = %+v; want unverified and pending", got)
	}
	changedFence := *finalProof
	changedFence.RuntimeInstanceID = "runtime-replaced"
	if got := loadReplay(&changedFence); got.FinalWorkspaceSnapshotVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("mismatched Host Runtime proof = %+v; want unverified and pending", got)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE hosts SET runtime_instance_id='runtime-replaced' WHERE id=$1`, fixture.host.ID); err != nil {
		t.Fatalf("change current Host Runtime fence: %v", err)
	}
	if got := loadReplay(finalProof); got.FinalWorkspaceSnapshotVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("proof from prior Host Runtime instance = %+v; want unverified and pending", got)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE hosts SET runtime_instance_id=$2 WHERE id=$1`,
		fixture.host.ID, checkFact.HostRuntimeInstanceID); err != nil {
		t.Fatalf("restore Host Runtime fence: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET content=content||' changed'
WHERE id=$1`, sourceMessageID); err != nil {
		t.Fatal(err)
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || got.Checks[0].RequirementSourceVerified {
		t.Fatalf("changed required-message source replay = %+v; want pending", got)
	}
}

// Provenance authenticates the user message, not the model's interpretation of
// it. A newer candidate must not reuse an earlier candidate's attestation.
func TestPostgresTaskValidationRequirementSetUsesLatestPlanAttestation(t *testing.T) {
	ctx := context.Background()
	const genuineA = "Verify the list restores after clearing filters."
	const genuineB = "Verify the existing sort order is preserved."
	const advisory = "Verify the table loads in under one second."
	const request = genuineA + "\n" + genuineB
	fixture := createS03RunningAgentTaskForRequest(t, newRouteActionsTestFixture(t),
		"h07-acceptance-supersession", false, request, advisory)
	store := fixture.route.store
	locator := task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		Locator: task.PlanVerificationRequirementCurrentTaskInputLocator}
	source, err := store.ResolveCloudDSHTaskPlanRequirementSource(ctx, fixture.task, locator)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(request))
	if source.ContentSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("requirement source did not resolve to the accepted user input: %+v", source)
	}
	build := func(revision int64, second string) task.Plan {
		t.Helper()
		plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: revision, Goal: "Fix the filter reset",
			CostEstimateState: "unknown", FixPlan: &task.FixPlan{ChangedFiles: []string{"project/table.go"}},
			RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1}}
		for i, statement := range []string{genuineA, second} {
			stepID := []string{"restore", "adjacent"}[i]
			obligation := task.PlanVerificationObligation{Statement: statement, Kind: task.PlanVerificationCheckTest,
				ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{"project"},
				Selectors: []string{stepID}, Source: source}
			id, err := obligation.CanonicalID()
			if err != nil {
				t.Fatal(err)
			}
			obligation.ID = task.PlanVerificationRequirementID(id)
			plan.RequirementManifest.Obligations = append(plan.RequirementManifest.Obligations, obligation)
			plan.Steps = append(plan.Steps, task.PlanStep{ID: stepID, Title: statement, Status: task.PlanStepPending,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck,
				VerificationCheck: &task.PlanVerificationCheck{Kind: obligation.Kind, Basis: task.PlanVerificationCheckRequired,
					Command: "go test ./project", ScopeMode: obligation.ScopeMode, CoveragePaths: obligation.CoveragePaths,
					Selectors: obligation.Selectors, RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}})
		}
		plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
		if err != nil || plan.Validate() != nil {
			t.Fatalf("test requires a canonical plan: digest error=%v validation error=%v", err, plan.Validate())
		}
		return plan
	}
	good := build(1, genuineB)
	current := commitTaskPlanForStepBinding(t, fixture, good, "call_h07_confirmed_plan")
	claim := app.TaskValidationReviewClaim{TaskID: current.ID, OwnerID: current.OwnerID,
		InitiatorID: current.InitiatorID, ConversationID: current.ConversationID, TaskRevision: good.TaskRevision}
	read := func(plan task.Plan) *app.TaskValidationReplayEvidence {
		t.Helper()
		tx, err := store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		taskFacts, err := readTaskValidationReplayTask(ctx, tx, claim)
		if err != nil {
			t.Fatal(err)
		}
		evidence, err := loadTaskValidationPlanCheckReplay(ctx, tx, claim, plan, taskFacts)
		if err != nil || evidence == nil {
			t.Fatalf("load requirement replay: evidence=%+v err=%v", evidence, err)
		}
		return evidence
	}
	if read(good).RequirementSetVerified {
		t.Fatal("source identity alone verified the requirement set")
	}
	var sequence int64
	if err := store.pool.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.plan' ORDER BY sequence DESC LIMIT 1`, current.ID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	command := taskRequirementConfirmationCommand(current.ID, current.OwnerID, good.TaskRevision,
		good.Revision, sequence, good.RequirementManifest.Digest, "confirm-h07-correct-requirements")
	if _, err := store.ConfirmTaskRequirementManifest(ctx, command); err != nil {
		t.Fatal(err)
	}
	if got := read(good); !got.RequirementSetVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("current user confirmation must cover requirements only, not passing tests: %+v", got)
	}
	bad := build(2, advisory)
	commitTaskPlanForStepBinding(t, fixture, bad, "call_h07_incomplete_plan")
	if got := read(bad); got.RequirementSetVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("the new candidate omitted a real requirement and promoted a suggestion: %+v", got)
	}
	if got := read(good); got.RequirementSetVerified {
		t.Fatalf("a stale reviewer can still verify the superseded plan's requirement set: %+v", got)
	}
}
