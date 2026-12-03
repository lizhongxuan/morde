package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"morde-runtime/contract"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

// The Workspace is published through the real PostgreSQL-backed service. The
// Task result event, Runtime runner receipts, and Host materialization ack are
// fixtures. This test is not a real DSH or Linux runner end-to-end execution.
func TestPostgresProjectGateReplayUsesPublishedCandidate(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "gate-project-postgres", true)
	store := fixture.route.store
	var workspaceID string
	var bindingVersion int64
	if err := store.pool.QueryRow(ctx, `SELECT workspace_id,binding_version FROM workspace_bindings WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).Scan(&workspaceID, &bindingVersion); err != nil {
		t.Fatal(err)
	}
	w, err := store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion, workspace.BindingPreparing, workspace.BindingActive, w.Revision, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	bindingVersion = binding.BindingVersion
	inputRevision := w.Revision
	if _, err = store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=100,workspace_id=$2,workspace_owner_id=$3,input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`, fixture.task.ID, workspaceID, fixture.task.OwnerID, inputRevision, hashBytes("project gate initial source")); err != nil {
		t.Fatal(err)
	}
	inputDigest := setTaskGitHubBaselineInputDigest(t, ctx, store.pool, fixture.task.ID, workspaceID)
	details, err := store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	current := details.Task

	var sourceID, sourceContent string
	if err := store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, current.ID).Scan(&sourceID, &sourceContent); err != nil {
		t.Fatal(err)
	}
	sourceSHA := sha256.Sum256([]byte(sourceContent))
	source := task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage, MessageID: sourceID, ContentSHA256: hex.EncodeToString(sourceSHA[:])}
	buildObligation := task.PlanVerificationObligation{Statement: "Run the project build", Kind: task.PlanVerificationCheckBuild, ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}, Source: source}
	tsObligation := task.PlanVerificationObligation{Statement: "Run the project typecheck", Kind: task.PlanVerificationCheckTypecheck, ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"web/portal"}, Source: source}
	lintObligation := task.PlanVerificationObligation{Statement: "Run the project lint", Kind: task.PlanVerificationCheckLint, ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}, Source: source}
	for _, obligation := range []*task.PlanVerificationObligation{&buildObligation, &tsObligation, &lintObligation} {
		id, err := obligation.CanonicalID()
		if err != nil {
			t.Fatal(err)
		}
		obligation.ID = task.PlanVerificationRequirementID(id)
	}
	build := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckBuild, Basis: task.PlanVerificationCheckRequired,
		Command: "go build ./...", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}, RequirementIDs: []task.PlanVerificationRequirementID{buildObligation.ID}}
	typecheck := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTypecheck, Basis: task.PlanVerificationCheckRequired,
		Command: "npm run typecheck", WorkingDirectory: "web/portal", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"web/portal"}, RequirementIDs: []task.PlanVerificationRequirementID{tsObligation.ID}}
	lint := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckLint, Basis: task.PlanVerificationCheckRequired,
		Command: "make lint", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}, RequirementIDs: []task.PlanVerificationRequirementID{lintObligation.ID}}
	plan := task.Plan{TaskRevision: *current.CurrentRevision, Revision: 1, Goal: "Fix requested work", Scope: "verify project candidate", VerificationMethod: "build and typecheck", CostEstimateState: "unknown",
		FixPlan:             &task.FixPlan{ChangedFiles: []string{"report.txt"}, Risks: []string{"regression"}, Alternatives: []string{"revert"}},
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{buildObligation, tsObligation, lintObligation}},
		Steps: []task.PlanStep{
			{ID: "build", Title: "build", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &build},
			{ID: "typecheck", Title: "typecheck", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &typecheck},
			{ID: "lint", Title: "lint", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &lint},
		}}
	plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Validate(); err != nil {
		t.Fatalf("invalid plan fixture: %v", err)
	}
	current = commitTaskPlanForStepBinding(t, fixture, plan, "call_project_gate_plan")
	var planSequence int64
	if err = store.pool.QueryRow(ctx, `SELECT sequence FROM task_events WHERE task_id=$1 AND event_type='task.plan' ORDER BY sequence DESC LIMIT 1`, current.ID).Scan(&planSequence); err != nil {
		t.Fatal(err)
	}
	if _, err = store.ConfirmTaskRequirementManifest(ctx, app.TaskRequirementManifestConfirmationCommand{TaskID: current.ID, ActorUserID: current.OwnerID, ActorPrincipalKind: "session", TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision, PlanEventSequence: planSequence, ManifestDigest: plan.RequirementManifest.Digest, IdempotencyKey: "project-gate-confirm", RequirementsCompleteAttested: true}); err != nil {
		t.Fatal(err)
	}

	contents := map[string][]byte{
		"report.txt":                   []byte("candidate A\n"),
		"server/Makefile":              []byte(".PHONY: build lint\nbuild:\n\tgo build ./...\nlint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations\n"),
		"server/go.mod":                []byte("module example.com/server\n\ngo 1.24\n"),
		"server/go.sum":                []byte("example.com/dependency v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n"),
		"server/.golangci.yml":         []byte("version: 2\nlinters:\n  default: standard\n"),
		"web/portal/package.json":      []byte(`{"scripts":{"typecheck":"tsc -b --pretty false"}}`),
		"web/portal/package-lock.json": []byte(`{"lockfileVersion":3,"packages":{"node_modules/typescript":{"version":"5.9.3","integrity":"sha512-jl1vZzPDinLr9eUt3J/t7V6FgNEw9QjvBPdysz9KfQDD41fQrC2Y4vKQdiaUpFT4bXlb1RHhLpp8wtm6M5TgSw=="}}}`),
	}
	var sourceFiles []workspace.File
	blocks := make(map[string][]byte)
	fileHashes := make(map[string]string)
	for _, filePath := range []string{"report.txt", "server/Makefile", "server/go.mod", "server/go.sum", "server/.golangci.yml", "web/portal/package-lock.json", "web/portal/package.json"} {
		body := contents[filePath]
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:])
		fileHashes[filePath] = digest
		blocks[digest] = body
		sourceFiles = append(sourceFiles, workspace.File{Path: filePath, SizeBytes: int64(len(body)), SHA256: digest, Mode: 420, Chunks: []workspace.Chunk{{SHA256: digest, SizeBytes: int64(len(body))}}})
	}
	files, directories, manifest := taskWorkspacePublishSnapshot(t, sourceFiles, nil)
	snapshot, err := taskValidationWorkspaceSnapshotSHA256(files, nil, directories)
	if err != nil {
		t.Fatal(err)
	}
	viewID := "v" + strings.Repeat("0", 64)
	requestDigest := taskPlanStepTestDigest("project-gate-fixture-operation")
	type gateRun struct {
		id  string
		raw []byte
	}
	createRun := func(label, checkID string, check task.PlanVerificationCheck, checkpoint int64, code int, trusted bool, runSnapshot string, persistResult bool) gateRun {
		details, err := store.GetTask(ctx, current.ID, current.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		current = details.Task
		call, op := taskPlanStepOperationFixture(t, fixture, current, "call_project_"+label, "shell_exec", requestDigest)
		op.WorkspaceID, op.BindingVersion, op.InputRevision, op.WorkspaceCheckpointRevision = workspaceID, bindingVersion, current.InputRevision, &checkpoint
		created, replayed, err := store.CreateOperation(ctx, op, current.Lease.Owner)
		if err != nil || replayed {
			t.Fatalf("create %s: replay=%v err=%v", label, replayed, err)
		}
		stepStatus, opStatus := task.StepSucceeded, task.OperationSucceeded
		if code != 0 {
			stepStatus, opStatus = task.StepFailed, task.OperationFailed
		}
		commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "project-"+label, stepStatus, "")
		if _, err = store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, plan.Revision, checkID, task.OperationDispatched)); err != nil {
			t.Fatal(err)
		}
		if _, err = store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, 0, "", opStatus)); err != nil {
			t.Fatal(err)
		}
		raw := taskValidationPlanRunnerResult(t, check, plan, current, created.ID, requestDigest, viewID, bindingVersion, checkpoint, runSnapshot, code, "")
		var shell map[string]json.RawMessage
		if err = json.Unmarshal(raw, &shell); err != nil {
			t.Fatal(err)
		}
		delete(shell, "coverage_receipt")
		var attestation app.TaskValidationCheckExecutionReceipt
		if err = json.Unmarshal(shell["verification_check"], &attestation); err != nil {
			t.Fatal(err)
		}
		attestation.CheckID = checkID
		if trusted {
			filePath, runner, env, execution := "server/Makefile", contract.ProjectGateGoBuildRunner, contract.ProjectGateGoBuildEnvironmentSHA256(), "go build -mod=readonly ./..."
			switch check.Kind {
			case task.PlanVerificationCheckTypecheck:
				filePath, runner, env, execution = "web/portal/package.json", contract.ProjectGateTypeScriptRunner, contract.ProjectGateTypeScriptEnvironmentSHA256(), contract.ProjectGateTypeScriptExecution
			case task.PlanVerificationCheckLint:
				filePath, runner, env, execution = "server/Makefile", contract.ProjectGateGoLintRunner, contract.ProjectGateGoLintEnvironmentSHA256(), "golangci-lint run ./cmd/... ./internal/... ./migrations"
			}
			dependencyLockSHA256 := ""
			if check.Kind == task.PlanVerificationCheckTypecheck {
				dependencyLockSHA256 = fileHashes["web/portal/package-lock.json"]
			}
			receipt := contract.ProjectGateReceipt{Version: 1, Kind: string(check.Kind), RunnerContract: runner, ExecutionCommand: execution,
				OperationID: created.ID, TaskID: current.ID, WorkspaceID: workspaceID, WorkspaceDirectory: current.ID + "/" + viewID,
				BindingVersion: bindingVersion, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: checkpoint, WorkingDirectory: check.WorkingDirectory,
				CommandSHA256: hashTextDigest(check.Command), DefinitionPath: filePath, DefinitionSHA256: fileHashes[filePath],
				WorkspaceSnapshotSHA256Before: runSnapshot, WorkspaceSnapshotSHA256After: runSnapshot,
				EnvironmentSHA256: env, ToolchainSHA256: hashTextDigest("fixture toolchain"), DependencyLockSHA256: dependencyLockSHA256,
				DependencyInventorySHA256: hashTextDigest("fixture dependencies"), DependencyCount: 1, TargetInventorySHA256: hashTextDigest("fixture targets"), TargetCount: 1, ExitCode: code}
			if check.Kind == task.PlanVerificationCheckTypecheck {
				receipt.DependencyInputInventorySHA256, receipt.DependencyInputCount = hashTextDigest("fixture dependency input evidence"), 1
			}
			if check.Kind == task.PlanVerificationCheckBuild || check.Kind == task.PlanVerificationCheckLint {
				receipt.ModuleDefinitionSHA256, receipt.ModuleLockSHA256 = fileHashes["server/go.mod"], fileHashes["server/go.sum"]
			}
			if check.Kind == task.PlanVerificationCheckBuild {
				receipt.CGOToolchainSHA256 = hashTextDigest("fixture cgo toolchain")
			}
			if check.Kind == task.PlanVerificationCheckLint {
				receipt.ConfigurationPath, receipt.ConfigurationSHA256 = "server/.golangci.yml", fileHashes["server/.golangci.yml"]
			}
			receipt.Preflight = testProjectGatePreflightReceipt(t, receipt)
			attestation.ProjectGate = &receipt
			shell["project_gate_receipt"], err = json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
		}
		shell["verification_check"], err = json.Marshal(attestation)
		if err != nil {
			t.Fatal(err)
		}
		raw, err = json.Marshal(shell)
		if err != nil {
			t.Fatal(err)
		}
		if persistResult {
			if err = storeTaskValidationReplayTestHostResult(ctx, store, created.ID, string(raw)); err != nil {
				t.Fatal(err)
			}
		}
		return gateRun{id: created.ID, raw: raw}
	}
	failed := createRun("failed_preflight", "build", build, inputRevision, 125, false, snapshot, true)
	_ = failed
	tsRun := createRun("typecheck_a", "typecheck", typecheck, inputRevision, 0, true, snapshot, true)
	lintRun := createRun("lint_a", "lint", lint, inputRevision, 0, true, snapshot, true)
	service, _ := taskWorkspacePublishTestService(t, store)
	cmd := app.TaskWorkspacePublishCommand{OwnerID: current.OwnerID, TaskID: current.ID, WorkspaceID: workspaceID, HostID: fixture.host.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version, BindingVersion: bindingVersion, InputRevision: inputRevision, BaseRevision: inputRevision, InputManifestSHA256: hex.EncodeToString(inputDigest), ViewID: viewID, HostFence: app.AgentHostFence{RuntimeGeneration: fixture.host.RuntimeGeneration, RuntimeInstanceID: fixture.host.RuntimeInstanceID, ControlVersion: fixture.host.ControlVersion, AIAllowed: true}, OperationKey: "task-workspace-publish:s1234567:" + workspaceID, RequestHash: hashBytes("publish-project-gate-a")}
	if _, err := service.ReserveTaskWorkspacePublish(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	published, err := service.CommitTaskWorkspacePublish(ctx, cmd, files, nil, directories, manifest, func(_ context.Context, digest string) ([]byte, error) {
		body, ok := blocks[digest]
		if !ok {
			return nil, errors.New("unexpected fixture block")
		}
		return append([]byte(nil), body...), nil
	})
	if err != nil || published.State != app.TaskWorkspacePublishSucceeded {
		t.Fatalf("publish candidate: %+v, %v", published, err)
	}
	// Model the persisted Host acknowledgment before attributing any runtime
	// check operation to the newly published candidate.
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET applied_revision=$3 WHERE host_id=$1 AND workspace_id=$2 AND desired_revision=$3`, fixture.host.ID, workspaceID, published.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1`, current.ID, published.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	claim := app.TaskValidationReviewClaim{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID, ConversationID: current.ConversationID, TaskRevision: plan.TaskRevision, ResultSHA256: hashBytes("project gate review"), ClaimGeneration: 1, LeaseOwner: "project-gate-test"}
	seedCandidateResult := func(candidate app.TaskWorkspacePublishReceipt, candidateManifest, publishStepID string) {
		t.Helper()
		if err := store.pool.QueryRow(ctx, `UPDATE tasks SET current_step=$2,event_seq=event_seq+1 WHERE id=$1 RETURNING event_seq`, claim.TaskID, publishStepID).Scan(&claim.ResultEventSequence); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(map[string]any{"detail": map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": map[string]any{"task_revision": claim.TaskRevision, "agent_generation": current.AgentGeneration, "workspace_id": workspaceID, "input_revision": inputRevision, "input_manifest_sha256": hex.EncodeToString(inputDigest), "base_revision": candidate.BaseRevision, "workspace_revision": candidate.PublishedRevision, "manifest_sha256": candidateManifest}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload,task_revision,result_content_sha256) VALUES ($1,$2,'task.result',$3::jsonb,$4,$5)`, claim.TaskID, claim.ResultEventSequence, payload, claim.TaskRevision, claim.ResultSHA256); err != nil {
			t.Fatal(err)
		}
	}
	seedCandidateResult(published, manifest, "s1234567")
	makeProof := func(candidate app.TaskWorkspacePublishReceipt, candidateSnapshot string) *app.TaskValidationFinalWorkspaceSnapshotProof {
		return &app.TaskValidationFinalWorkspaceSnapshotProof{Claim: claim, TaskID: claim.TaskID, TaskRevision: claim.TaskRevision, HostID: fixture.host.ID, RuntimeGeneration: fixture.host.RuntimeGeneration, RuntimeInstanceID: fixture.host.RuntimeInstanceID, ControlVersion: fixture.host.ControlVersion, WorkspaceID: workspaceID, BindingVersion: bindingVersion, InputRevision: inputRevision, WorkspaceCheckpointRevision: candidate.PublishedRevision, InputManifestSHA256: hex.EncodeToString(inputDigest), ViewID: viewID, SnapshotSHA256: candidateSnapshot}
	}
	proof := makeProof(published, snapshot)
	replay := func(finalProof *app.TaskValidationFinalWorkspaceSnapshotProof) *app.TaskValidationReplayEvidence {
		tx, err := store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		facts, err := readTaskValidationReplayTask(ctx, tx, claim)
		if err != nil {
			t.Fatal(err)
		}
		result, err := store.loadTaskValidationPlanCheckReplay(ctx, tx, claim, plan, facts, finalProof)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	pending := replay(proof)
	if pending.State != app.TaskValidationReplayPending || len(pending.Checks) != 3 || pending.Checks[0].Status != app.TaskValidationReplayPending || pending.Checks[1].Status != app.TaskValidationReplayPass || pending.Checks[2].Status != app.TaskValidationReplayPass {
		t.Fatalf("untrusted nonzero preflight should remain pending while other checks pass: %+v", pending)
	}
	t.Log("Host applied-revision and Runtime receipts are test fixtures; Workspace publication used the real service")
	buildRun := createRun("build_after_publication", "build", build, published.PublishedRevision, 0, true, snapshot, true)
	seedCandidateResult(published, manifest, "s1234567")
	proof = makeProof(published, snapshot)
	if got := replay(proof); got.State != app.TaskValidationReplayPass || got.Checks[0].OperationID != buildRun.id || got.Checks[1].OperationID != tsRun.id || got.Checks[2].OperationID != lintRun.id {
		t.Fatalf("matching build and typecheck did not pass: %+v", got)
	}

	for _, test := range []struct {
		name   string
		run    gateRun
		mutate func(*contract.ProjectGateReceipt)
	}{
		{"build cwd", buildRun, func(r *contract.ProjectGateReceipt) { r.WorkingDirectory = "other" }},
		{"build definition path", buildRun, func(r *contract.ProjectGateReceipt) { r.DefinitionPath = "other/Makefile" }},
		{"build definition digest", buildRun, func(r *contract.ProjectGateReceipt) { r.DefinitionSHA256 = hashTextDigest("different definition") }},
		{"build candidate snapshot", buildRun, func(r *contract.ProjectGateReceipt) {
			r.WorkspaceSnapshotSHA256After = hashTextDigest("different snapshot")
		}},
		{"build empty target scope", buildRun, func(r *contract.ProjectGateReceipt) { r.TargetCount = 0 }},
		{"typecheck definition digest", tsRun, func(r *contract.ProjectGateReceipt) { r.DefinitionSHA256 = hashTextDigest("different package") }},
		{"typecheck lock digest", tsRun, func(r *contract.ProjectGateReceipt) { r.DependencyLockSHA256 = hashTextDigest("different lock") }},
		{"lint config path", lintRun, func(r *contract.ProjectGateReceipt) { r.ConfigurationPath = "server/other.yml" }},
		{"lint config digest", lintRun, func(r *contract.ProjectGateReceipt) { r.ConfigurationSHA256 = hashTextDigest("different lint config") }},
		{"lint module lock", lintRun, func(r *contract.ProjectGateReceipt) { r.ModuleLockSHA256 = hashTextDigest("different go.sum") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var shell map[string]json.RawMessage
			if err := json.Unmarshal(test.run.raw, &shell); err != nil {
				t.Fatal(err)
			}
			var attestation app.TaskValidationCheckExecutionReceipt
			if err := json.Unmarshal(shell["verification_check"], &attestation); err != nil || attestation.ProjectGate == nil {
				t.Fatalf("fixture attestation missing: %v", err)
			}
			changed := *attestation.ProjectGate
			test.mutate(&changed)
			attestation.ProjectGate = &changed
			shell["verification_check"], err = json.Marshal(attestation)
			if err != nil {
				t.Fatal(err)
			}
			shell["project_gate_receipt"], err = json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(shell)
			if err != nil {
				t.Fatal(err)
			}
			if err := storeTaskValidationReplayTestHostResult(ctx, store, test.run.id, string(raw)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := storeTaskValidationReplayTestHostResult(ctx, store, test.run.id, string(test.run.raw)); err != nil {
					t.Error(err)
				}
			})
			if got := replay(proof); got.State != app.TaskValidationReplayPending {
				t.Fatalf("tampered %s unexpectedly passed: %s", test.name, fmt.Sprint(got.State))
			}
		})
	}

	// Keep an A build result undelivered, publish B, and then deliver A late.
	// The current ProjectGate replay must remain pending until B's own required
	// build, typecheck, and lint receipts have all arrived.
	lateA := createRun("late_build_a", "build", build, published.PublishedRevision, 0, true, snapshot, false)
	candidateBSourceFiles := append([]workspace.File(nil), sourceFiles...)
	replacement := []byte("candidate B\n")
	replacementSum := sha256.Sum256(replacement)
	replacementDigest := hex.EncodeToString(replacementSum[:])
	blocks[replacementDigest] = replacement
	updated := false
	for i := range candidateBSourceFiles {
		if candidateBSourceFiles[i].Path != "report.txt" {
			continue
		}
		candidateBSourceFiles[i] = workspace.File{Path: "report.txt", SizeBytes: int64(len(replacement)), SHA256: replacementDigest, Mode: 420,
			Chunks: []workspace.Chunk{{SHA256: replacementDigest, SizeBytes: int64(len(replacement))}}}
		updated = true
		break
	}
	if !updated {
		t.Fatal("candidate B fixture did not contain report.txt")
	}
	bFiles, bDirectories, bManifest := taskWorkspacePublishSnapshot(t, candidateBSourceFiles, nil)
	bSnapshot, err := taskValidationWorkspaceSnapshotSHA256(bFiles, nil, bDirectories)
	if err != nil {
		t.Fatal(err)
	}
	bCommand := cmd
	bCommand.BaseRevision = published.PublishedRevision
	bCommand.OperationKey = "task-workspace-publish:s2345678:" + workspaceID
	bCommand.RequestHash = hashBytes("publish-project-gate-b")
	if _, err := service.ReserveTaskWorkspacePublish(ctx, bCommand); err != nil {
		t.Fatalf("reserve candidate B: %v", err)
	}
	publishedB, err := service.CommitTaskWorkspacePublish(ctx, bCommand, bFiles, nil, bDirectories, bManifest, func(_ context.Context, digest string) ([]byte, error) {
		body, ok := blocks[digest]
		if !ok {
			return nil, errors.New("unexpected candidate B block")
		}
		return append([]byte(nil), body...), nil
	})
	if err != nil || publishedB.State != app.TaskWorkspacePublishSucceeded || publishedB.BaseRevision != published.PublishedRevision {
		t.Fatalf("publish candidate B: %+v err=%v", publishedB, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET applied_revision=$3 WHERE host_id=$1 AND workspace_id=$2 AND desired_revision=$3`, fixture.host.ID, workspaceID, publishedB.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1`, current.ID, publishedB.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	// Create the B check operations before the terminal candidate result. The
	// result event records the completed Task step that owns the publication;
	// its Host receipts can then arrive late and be replayed incrementally.
	bBuild := createRun("build_b", "build", build, publishedB.PublishedRevision, 0, true, bSnapshot, false)
	bTypecheck := createRun("typecheck_b", "typecheck", typecheck, publishedB.PublishedRevision, 0, true, bSnapshot, false)
	bLint := createRun("lint_b", "lint", lint, publishedB.PublishedRevision, 0, true, bSnapshot, false)
	for _, item := range []struct {
		run   gateRun
		check task.PlanVerificationCheck
	}{{bBuild, build}, {bTypecheck, typecheck}, {bLint, lint}} {
		shell, ok := taskValidationReplayShellResultFromJSON(string(item.run.raw))
		if !ok {
			t.Fatalf("parse candidate B %s result", item.check.Kind)
		}
		receipt := taskValidationProjectGateReceipt(shell)
		if receipt == nil {
			t.Fatalf("candidate B %s result is missing its fixture receipt", item.check.Kind)
		}
		row := taskValidationReplayBinding{executionID: item.run.id, operationBindingVersion: bindingVersion,
			operationCheckpoint: publishedB.PublishedRevision}
		if !validTaskValidationProjectGateReceipt(receipt, item.check, claim,
			taskValidationReplayTask{workspaceID: workspaceID}, row, shell) {
			t.Fatalf("candidate B %s fixture receipt failed validation: operation=%s checkpoint=%d snapshot=%s preflight=%t",
				item.check.Kind, receipt.OperationID, receipt.WorkspaceCheckpointRevision, receipt.WorkspaceSnapshotSHA256After, receipt.Preflight != nil)
		}
	}
	seedCandidateResult(publishedB, bManifest, "s2345678")
	proofB := makeProof(publishedB, bSnapshot)
	if got := replay(proofB); got.State != app.TaskValidationReplayPending {
		t.Fatalf("candidate B without its own gate receipts did not remain pending: %+v", got)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, store, lateA.id, string(lateA.raw)); err != nil {
		t.Fatal(err)
	}
	if got := replay(proofB); got.State != app.TaskValidationReplayPending {
		t.Fatalf("late candidate A build receipt changed candidate B: %+v", got)
	}

	if err := storeTaskValidationReplayTestHostResult(ctx, store, bBuild.id, string(bBuild.raw)); err != nil {
		t.Fatal(err)
	}
	partialBuild := replay(proofB)
	if partialBuild.State != app.TaskValidationReplayPending || len(partialBuild.Checks) != 3 || partialBuild.Checks[0].OperationID != bBuild.id || partialBuild.Checks[0].Status != app.TaskValidationReplayPass || partialBuild.Checks[1].Status != app.TaskValidationReplayPending || partialBuild.Checks[2].Status != app.TaskValidationReplayPending {
		t.Fatalf("candidate B with only a build receipt should stay pending: %+v", partialBuild)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, store, bTypecheck.id, string(bTypecheck.raw)); err != nil {
		t.Fatal(err)
	}
	partialTypecheck := replay(proofB)
	if partialTypecheck.State != app.TaskValidationReplayPending || partialTypecheck.Checks[0].OperationID != bBuild.id || partialTypecheck.Checks[1].OperationID != bTypecheck.id || partialTypecheck.Checks[1].Status != app.TaskValidationReplayPass || partialTypecheck.Checks[2].Status != app.TaskValidationReplayPending {
		t.Fatalf("candidate B without its lint receipt should stay pending: %+v", partialTypecheck)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, store, bLint.id, string(bLint.raw)); err != nil {
		t.Fatal(err)
	}
	completeB := replay(proofB)
	if completeB.State != app.TaskValidationReplayPass || completeB.Checks[0].OperationID != bBuild.id || completeB.Checks[1].OperationID != bTypecheck.id || completeB.Checks[2].OperationID != bLint.id {
		t.Fatalf("candidate B with all of its own gate receipts did not pass: %+v", completeB)
	}
	for _, run := range []gateRun{lateA, bBuild, bTypecheck, bLint} {
		if err := storeTaskValidationReplayTestHostResult(ctx, store, run.id, string(run.raw)); err != nil {
			t.Fatal(err)
		}
	}
	if got := replay(proofB); got.State != app.TaskValidationReplayPass || got.Checks[0].OperationID != bBuild.id || got.Checks[1].OperationID != bTypecheck.id || got.Checks[2].OperationID != bLint.id {
		t.Fatalf("redelivered/late receipts changed the fully verified B candidate: %+v", got)
	}
}
