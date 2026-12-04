package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"morde-runtime/contract"

	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func testProjectGatePreflightReceipt(t *testing.T, receipt contract.ProjectGateReceipt) *contract.ProjectGatePreflightReceipt {
	t.Helper()
	commandSHA := hashTextDigest(contract.ProjectGateCommand(receipt.Kind))
	preflight := &contract.ProjectGatePreflightReceipt{
		Version: 1, Kind: receipt.Kind, RunnerContract: receipt.RunnerContract,
		OperationID:       contract.ProjectGatePreflightOperationID(receipt.TaskID, receipt.OperationID, receipt.Kind, receipt.WorkspaceSnapshotSHA256Before),
		ParentOperationID: receipt.OperationID, TaskID: receipt.TaskID, WorkspaceID: receipt.WorkspaceID,
		WorkspaceDirectory: receipt.WorkspaceDirectory, BindingVersion: receipt.BindingVersion,
		WorkspaceViewID: receipt.WorkspaceViewID, WorkspaceCheckpointRevision: receipt.WorkspaceCheckpointRevision,
		WorkingDirectory: receipt.WorkingDirectory, CommandSHA256: commandSHA,
		DefinitionPath: receipt.DefinitionPath, DefinitionSHA256: receipt.DefinitionSHA256,
		ConfigurationPath: receipt.ConfigurationPath, ConfigurationSHA256: receipt.ConfigurationSHA256,
		DependencyLockSHA256: receipt.DependencyLockSHA256, ModuleDefinitionSHA256: receipt.ModuleDefinitionSHA256,
		ModuleLockSHA256: receipt.ModuleLockSHA256, WorkspaceSnapshotSHA256: receipt.WorkspaceSnapshotSHA256Before,
		EnvironmentSHA256: receipt.EnvironmentSHA256, ToolchainSHA256: receipt.ToolchainSHA256,
		CGOToolchainSHA256: receipt.CGOToolchainSHA256, DependencyInventorySHA256: receipt.DependencyInventorySHA256,
		DependencyCount: receipt.DependencyCount, DependencyInputInventorySHA256: receipt.DependencyInputInventorySHA256,
		DependencyInputCount: receipt.DependencyInputCount, TargetInventorySHA256: receipt.TargetInventorySHA256,
		TargetCount: receipt.TargetCount,
	}
	digest, err := contract.ProjectGatePreflightSHA256(*preflight)
	if err != nil {
		t.Fatal(err)
	}
	preflight.PreflightSHA256 = digest
	if !contract.ValidProjectGatePreflightReceipt(*preflight) {
		t.Fatal("test preflight receipt is invalid")
	}
	return preflight
}

func TestProjectGateReceiptRequiresCurrentOperationAndInputs(t *testing.T) {
	for _, tc := range []struct {
		kind, command, cwd, file, runner, environment, execution string
	}{
		{"build", "go build ./...", "server", "server/Makefile", contract.ProjectGateGoBuildRunner, contract.ProjectGateGoBuildEnvironmentSHA256(), "go build -mod=readonly ./..."},
		{"typecheck", "npm run typecheck", "web/portal", "web/portal/package.json", contract.ProjectGateTypeScriptRunner, contract.ProjectGateTypeScriptEnvironmentSHA256(), contract.ProjectGateTypeScriptExecution},
		{"lint", "make lint", "server", "server/Makefile", contract.ProjectGateGoLintRunner, contract.ProjectGateGoLintEnvironmentSHA256(), "golangci-lint run ./cmd/... ./internal/... ./migrations"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckKind(tc.kind), Command: tc.command,
				WorkingDirectory: tc.cwd, ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{tc.cwd}}
			claim, current, row, shell, _ := taskValidationRunnerCoverageFixture(check)
			checkpoint := row.operationCheckpoint
			shell.TaskID, shell.WorkspaceID, shell.BindingVersion = claim.TaskID, current.workspaceID, row.operationBindingVersion
			shell.WorkspaceCheckpointRevision = &checkpoint
			receipt := contract.ProjectGateReceipt{
				Version: 1, Kind: tc.kind, RunnerContract: tc.runner, OperationID: row.executionID, TaskID: claim.TaskID,
				ExecutionCommand: tc.execution,
				WorkspaceID:      current.workspaceID, WorkspaceDirectory: claim.TaskID + "/" + shell.WorkspaceViewID,
				BindingVersion: row.operationBindingVersion, WorkspaceViewID: shell.WorkspaceViewID,
				WorkspaceCheckpointRevision: checkpoint, WorkingDirectory: tc.cwd, CommandSHA256: hashTextDigest(tc.command),
				DefinitionPath: tc.file, DefinitionSHA256: hashTextDigest("definition"),
				WorkspaceSnapshotSHA256Before: shell.WorkspaceSnapshotSHA256Before, WorkspaceSnapshotSHA256After: shell.WorkspaceSnapshotSHA256After,
				EnvironmentSHA256: tc.environment, ToolchainSHA256: hashTextDigest("toolchain"),
				DependencyInventorySHA256: hashTextDigest("dependencies"), DependencyCount: 1,
				TargetInventorySHA256: hashTextDigest("targets"), TargetCount: 1,
			}
			if tc.kind == "typecheck" {
				receipt.DependencyLockSHA256 = hashTextDigest("lock")
				receipt.DependencyInputInventorySHA256 = hashTextDigest("dependency input evidence")
				receipt.DependencyInputCount = 2
			} else {
				receipt.ModuleDefinitionSHA256, receipt.ModuleLockSHA256 = hashTextDigest("go.mod"), hashTextDigest("go.sum")
			}
			if tc.kind == "build" {
				receipt.CGOToolchainSHA256 = hashTextDigest("c toolchain")
			}
			if tc.kind == "lint" {
				receipt.ConfigurationPath, receipt.ConfigurationSHA256 = "server/.golangci.yml", hashTextDigest("lint config")
			}
			receipt.Preflight = testProjectGatePreflightReceipt(t, receipt)
			if !validTaskValidationProjectGateReceipt(&receipt, check, claim, current, row, shell) {
				t.Fatal("complete receipt rejected")
			}
			cloneReceipt := func(source contract.ProjectGateReceipt) contract.ProjectGateReceipt {
				cloned := source
				if source.Preflight != nil {
					preflight := *source.Preflight
					cloned.Preflight = &preflight
				}
				return cloned
			}
			mutations := map[string]func(*contract.ProjectGateReceipt){
				"other operation":      func(r *contract.ProjectGateReceipt) { r.OperationID = "o7654321" },
				"other task":           func(r *contract.ProjectGateReceipt) { r.TaskID = "t7654321" },
				"other view":           func(r *contract.ProjectGateReceipt) { r.WorkspaceViewID = "other" },
				"other checkpoint":     func(r *contract.ProjectGateReceipt) { r.WorkspaceCheckpointRevision++ },
				"other working dir":    func(r *contract.ProjectGateReceipt) { r.WorkingDirectory = "." },
				"other definition":     func(r *contract.ProjectGateReceipt) { r.DefinitionPath = "Makefile" },
				"missing definition":   func(r *contract.ProjectGateReceipt) { r.DefinitionSHA256 = "" },
				"missing toolchain":    func(r *contract.ProjectGateReceipt) { r.ToolchainSHA256 = "" },
				"other environment":    func(r *contract.ProjectGateReceipt) { r.EnvironmentSHA256 = hashTextDigest("unknown") },
				"no targets":           func(r *contract.ProjectGateReceipt) { r.TargetCount = 0 },
				"no dependency inputs": func(r *contract.ProjectGateReceipt) { r.DependencyCount = 0 },
				"missing preflight":    func(r *contract.ProjectGateReceipt) { r.Preflight = nil },
				"tampered preflight":   func(r *contract.ProjectGateReceipt) { r.Preflight.PreflightSHA256 = hashTextDigest("tampered") },
				"candidate changed":    func(r *contract.ProjectGateReceipt) { r.WorkspaceSnapshotSHA256After = hashTextDigest("changed") },
				"mismatched exit":      func(r *contract.ProjectGateReceipt) { r.ExitCode = 1 },
				"unsupported runner":   func(r *contract.ProjectGateReceipt) { r.RunnerContract = "shell-exit-code" },
			}
			if tc.kind == "typecheck" {
				mutations["missing dependency file evidence"] = func(r *contract.ProjectGateReceipt) { r.DependencyInputInventorySHA256 = "" }
				mutations["changed dependency file evidence"] = func(r *contract.ProjectGateReceipt) { r.DependencyInputInventorySHA256 = hashTextDigest("changed") }
			}
			for name, mutate := range mutations {
				t.Run(name, func(t *testing.T) {
					modified := cloneReceipt(receipt)
					mutate(&modified)
					if validTaskValidationProjectGateReceipt(&modified, check, claim, current, row, shell) {
						t.Fatal("inconsistent receipt accepted")
					}
				})
			}
			failure := cloneReceipt(receipt)
			failure.ExitCode, shell.ExitCode = 1, 1
			if !validTaskValidationProjectGateReceipt(&failure, check, claim, current, row, shell) {
				t.Fatal("verified compiler failure rejected")
			}
			shell.TimedOut = true
			if validTaskValidationProjectGateReceipt(&failure, check, claim, current, row, shell) {
				t.Fatal("timed out execution accepted")
			}
		})
	}
}

func TestProjectGateReceiptRequiresBrokerAttestation(t *testing.T) {
	receipt := &contract.ProjectGateReceipt{OperationID: "o1234567"}
	shell := taskValidationReplayShellResult{ProjectGateReceipt: receipt}
	if taskValidationProjectGateReceipt(shell) != nil {
		t.Fatal("unattested receipt accepted")
	}
	shell.VerificationCheck = &app.TaskValidationCheckExecutionReceipt{ProjectGate: receipt}
	if taskValidationProjectGateReceipt(shell) == nil {
		t.Fatal("matching receipt rejected")
	}
	encoded, err := json.Marshal(struct {
		ProjectGateReceipt *contract.ProjectGateReceipt             `json:"project_gate_receipt"`
		VerificationCheck  *app.TaskValidationCheckExecutionReceipt `json:"verification_check"`
	}{ProjectGateReceipt: receipt, VerificationCheck: shell.VerificationCheck})
	if err != nil {
		t.Fatal(err)
	}
	var roundTripped taskValidationReplayShellResult
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatal(err)
	}
	if roundTripped.ProjectGateReceipt == roundTripped.VerificationCheck.ProjectGate ||
		taskValidationProjectGateReceipt(roundTripped) == nil {
		t.Fatal("matching serialized receipts with distinct nested allocations were rejected")
	}
	other := *receipt
	other.OperationID = "o7654321"
	shell.VerificationCheck.ProjectGate = &other
	if taskValidationProjectGateReceipt(shell) != nil {
		t.Fatal("conflicting receipts accepted")
	}
	shell.ProjectGateReceipt = nil // failure redaction retains the nested attestation.
	if taskValidationProjectGateReceipt(shell) == nil {
		t.Fatal("attested failure receipt lost on redaction")
	}
}

func TestProjectGateDefinitionMustMatchPublishedCandidate(t *testing.T) {
	receipt := &contract.ProjectGateReceipt{Kind: "typecheck", WorkingDirectory: "web/portal",
		DefinitionPath: "web/portal/package.json", DefinitionSHA256: hashTextDigest("package"), DependencyLockSHA256: hashTextDigest("lock")}
	files := []workspace.File{{Path: receipt.DefinitionPath, SHA256: receipt.DefinitionSHA256},
		{Path: "web/portal/package-lock.json", SHA256: receipt.DependencyLockSHA256}}
	if !taskValidationProjectGateMatchesCandidate(receipt, files) {
		t.Fatal("matching published project files were rejected")
	}
	for _, index := range []int{0, 1} {
		changed := append([]workspace.File(nil), files...)
		changed[index].SHA256 = hashTextDigest("different")
		if taskValidationProjectGateMatchesCandidate(receipt, changed) {
			t.Fatal("changed published project file was accepted")
		}
		changed = append([]workspace.File(nil), files...)
		changed[index].Kind = workspace.FileKindSymlink
		if taskValidationProjectGateMatchesCandidate(receipt, changed) {
			t.Fatal("a symbolic link was accepted as the gate definition")
		}
	}

	build := &contract.ProjectGateReceipt{Kind: "build", WorkingDirectory: "server", DefinitionPath: "server/Makefile",
		DefinitionSHA256: hashTextDigest("make"), ModuleDefinitionSHA256: hashTextDigest("go.mod"), ModuleLockSHA256: hashTextDigest("go.sum")}
	buildFiles := []workspace.File{{Path: build.DefinitionPath, SHA256: build.DefinitionSHA256},
		{Path: "server/go.mod", SHA256: build.ModuleDefinitionSHA256}, {Path: "server/go.sum", SHA256: build.ModuleLockSHA256}}
	if !taskValidationProjectGateMatchesCandidate(build, buildFiles) {
		t.Fatal("matching published Go module inputs were rejected")
	}
	buildFiles[2].SHA256 = hashTextDigest("changed go.sum")
	if taskValidationProjectGateMatchesCandidate(build, buildFiles) {
		t.Fatal("changed published go.sum was accepted")
	}

	lint := &contract.ProjectGateReceipt{Kind: "lint", WorkingDirectory: "server", DefinitionPath: "server/Makefile",
		DefinitionSHA256: hashTextDigest("make"), ModuleDefinitionSHA256: hashTextDigest("go.mod"), ModuleLockSHA256: hashTextDigest("go.sum"),
		ConfigurationPath: "server/.golangci.yml", ConfigurationSHA256: hashTextDigest("lint config")}
	lintFiles := []workspace.File{{Path: lint.DefinitionPath, SHA256: lint.DefinitionSHA256},
		{Path: "server/go.mod", SHA256: lint.ModuleDefinitionSHA256}, {Path: "server/go.sum", SHA256: lint.ModuleLockSHA256},
		{Path: lint.ConfigurationPath, SHA256: lint.ConfigurationSHA256}}
	if !taskValidationProjectGateMatchesCandidate(lint, lintFiles) {
		t.Fatal("matching published lint inputs were rejected")
	}
	lintFiles[3].Kind = workspace.FileKindSymlink
	if taskValidationProjectGateMatchesCandidate(lint, lintFiles) {
		t.Fatal("symbolic link lint config was accepted")
	}
}

func TestProjectGateReplayDoesNotCallPreflightFailureACheckFailure(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckBuild, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go build ./...", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}}
	plan := task.Plan{Revision: 2, Steps: []task.PlanStep{{ID: "build", VerificationCheck: &check}}}
	claim := app.TaskValidationReviewClaim{TaskID: "q1234567", TaskRevision: 4}
	current := taskValidationReplayTask{workspaceID: "w1234567", hostID: "h1234567", authVersion: 3,
		inputRevision: pgtype.Int8{Int64: 1, Valid: true}, checkpointRevision: pgtype.Int8{Int64: 7, Valid: true}}
	digest := sha256.Sum256([]byte("operation request"))
	row := taskValidationReplayBinding{planStepID: "build", executionKind: "operation", executionID: "o1234567",
		agentSessionID: "agent", callID: "call", toolName: "shell_exec", taskRevision: 4, planRevision: 2,
		authorizationVersion: 3, requestDigest: digest[:], operationTaskRevision: 4, operationCallID: "call",
		operationToolName: "shell_exec", operationStatus: "failed", operationWorkspaceID: current.workspaceID,
		operationHostID: current.hostID, operationRuntimeInstanceID: "runtime", operationRequestHash: digest[:],
		operationBindingVersion: 2, operationInputRevision: 1, operationCheckpoint: 7, operationRuntimeGeneration: 1,
		stepTaskRevision: 4, stepSequence: 1, stepStatus: "failed", stepToolName: "shell_exec", stepCallID: "call",
		stepAgentSessionID: "agent", stepRequestDigest: digest[:]}
	commandSHA, checkSHA, coverageSHA, ok := replayPlanCheckDigests(check)
	if !ok {
		t.Fatal("check digest unavailable")
	}
	checkpoint := int64(7)
	view, snapshot := "v"+hashTextDigest("view"), hashTextDigest("snapshot")
	shell := taskValidationReplayShellResult{ExitCode: 125, TaskID: claim.TaskID, WorkspaceID: current.workspaceID,
		BindingVersion: 2, WorkspaceViewID: view, WorkspaceCheckpointRevision: &checkpoint,
		WorkspaceSnapshotSHA256Before: snapshot, WorkspaceSnapshotSHA256After: snapshot,
		VerificationCheck: &app.TaskValidationCheckExecutionReceipt{Version: 2, TaskRevision: 4, PlanRevision: 2,
			CheckID: "build", Kind: "build", Basis: string(check.Basis), CommandSHA256: commandSHA,
			CheckSHA256: checkSHA, CoverageSHA256: coverageSHA, RequestSHA256: hex.EncodeToString(digest[:])}}
	save := func() {
		t.Helper()
		encoded, err := json.Marshal(shell)
		if err != nil {
			t.Fatal(err)
		}
		row.operationResult = string(encoded)
	}
	save()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayPending {
		t.Fatalf("unsupported or failed preflight = %q, want pending", fact.Status)
	}
	row.operationStatus, row.stepStatus, shell.ExitCode = "succeeded", "succeeded", 0
	save()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayPending {
		t.Fatalf("zero shell exit without a runner receipt = %q, want pending", fact.Status)
	}
	row.operationStatus, row.stepStatus = "failed", "failed"
	shell.ExitCode = 1
	shell.VerificationCheck.ProjectGate = &contract.ProjectGateReceipt{Version: 1, Kind: "build",
		RunnerContract: contract.ProjectGateGoBuildRunner, ExecutionCommand: "go build -mod=readonly ./...",
		OperationID: row.executionID, TaskID: claim.TaskID, WorkspaceID: current.workspaceID,
		WorkspaceDirectory: claim.TaskID + "/" + view, BindingVersion: 2, WorkspaceViewID: view,
		WorkspaceCheckpointRevision: 7, WorkingDirectory: "server", CommandSHA256: hashTextDigest(check.Command),
		DefinitionPath: "server/Makefile", DefinitionSHA256: hashTextDigest("definition"),
		WorkspaceSnapshotSHA256Before: snapshot, WorkspaceSnapshotSHA256After: snapshot,
		EnvironmentSHA256: contract.ProjectGateGoBuildEnvironmentSHA256(), ToolchainSHA256: hashTextDigest("toolchain"),
		DependencyInventorySHA256: hashTextDigest("dependencies"), DependencyCount: 1,
		ModuleDefinitionSHA256: hashTextDigest("go.mod"), ModuleLockSHA256: hashTextDigest("go.sum"), CGOToolchainSHA256: hashTextDigest("c toolchain"),
		TargetInventorySHA256: hashTextDigest("targets"), TargetCount: 1, ExitCode: 1}
	shell.VerificationCheck.ProjectGate.Preflight = testProjectGatePreflightReceipt(t, *shell.VerificationCheck.ProjectGate)
	save()
	row.operationStatus, row.stepStatus, shell.ExitCode = "skipped", "skipped", 0
	shell.VerificationCheck.ProjectGate.ExitCode = 0
	save()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayPending {
		t.Fatalf("skipped check with an otherwise valid success receipt = %q, want pending", fact.Status)
	}
	row.operationStatus, row.stepStatus, shell.ExitCode = "failed", "failed", 1
	shell.VerificationCheck.ProjectGate.ExitCode = 1
	save()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayFail {
		t.Fatalf("bound compiler failure = %q, want fail", fact.Status)
	}
}

func TestProjectGateLintWithoutReceiptStaysPending(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckLint, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "make lint", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}}
	plan := task.Plan{Revision: 2, Steps: []task.PlanStep{{ID: "lint", VerificationCheck: &check}}}
	claim := app.TaskValidationReviewClaim{TaskID: "q1234567", TaskRevision: 4}
	current := taskValidationReplayTask{workspaceID: "w1234567", hostID: "h1234567", authVersion: 3,
		inputRevision: pgtype.Int8{Int64: 1, Valid: true}, checkpointRevision: pgtype.Int8{Int64: 7, Valid: true}}
	digest := sha256.Sum256([]byte("lint operation request"))
	row := taskValidationReplayBinding{planStepID: "lint", executionKind: "operation", executionID: "o1234567",
		agentSessionID: "agent", callID: "call", toolName: "shell_exec", taskRevision: 4, planRevision: 2,
		authorizationVersion: 3, requestDigest: digest[:], operationTaskRevision: 4, operationCallID: "call",
		operationToolName: "shell_exec", operationStatus: "succeeded", operationWorkspaceID: current.workspaceID,
		operationHostID: current.hostID, operationRuntimeInstanceID: "runtime", operationRequestHash: digest[:],
		operationBindingVersion: 2, operationInputRevision: 1, operationCheckpoint: 7, operationRuntimeGeneration: 1,
		stepTaskRevision: 4, stepSequence: 1, stepStatus: "succeeded", stepToolName: "shell_exec", stepCallID: "call",
		stepAgentSessionID: "agent", stepRequestDigest: digest[:]}
	commandSHA, checkSHA, coverageSHA, ok := replayPlanCheckDigests(check)
	if !ok {
		t.Fatal("lint check digest unavailable")
	}
	checkpoint := int64(7)
	view, snapshot := "v"+hashTextDigest("view"), hashTextDigest("snapshot")
	shell := taskValidationReplayShellResult{ExitCode: 0, TaskID: claim.TaskID, WorkspaceID: current.workspaceID,
		BindingVersion: 2, WorkspaceViewID: view, WorkspaceCheckpointRevision: &checkpoint,
		WorkspaceSnapshotSHA256Before: snapshot, WorkspaceSnapshotSHA256After: snapshot,
		VerificationCheck: &app.TaskValidationCheckExecutionReceipt{Version: 2, TaskRevision: 4, PlanRevision: 2,
			CheckID: "lint", Kind: "lint", Basis: string(check.Basis), CommandSHA256: commandSHA,
			CheckSHA256: checkSHA, CoverageSHA256: coverageSHA, RequestSHA256: hex.EncodeToString(digest[:])}}
	setResult := func() {
		t.Helper()
		encoded, err := json.Marshal(shell)
		if err != nil {
			t.Fatal(err)
		}
		row.operationResult = string(encoded)
	}
	setResult()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayPending {
		t.Fatalf("ordinary zero-exit lint without a trusted receipt = %q, want pending", fact.Status)
	}
	row.operationStatus, row.stepStatus, shell.ExitCode = "failed", "failed", 1
	setResult()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayPending {
		t.Fatalf("ordinary failed lint without a trusted receipt = %q, want pending", fact.Status)
	}
	row.operationStatus, row.stepStatus, shell.ExitCode = "succeeded", "succeeded", 0

	receipt := &contract.ProjectGateReceipt{Version: 1, Kind: "lint", RunnerContract: contract.ProjectGateGoLintRunner,
		ExecutionCommand: "golangci-lint run ./cmd/... ./internal/... ./migrations", OperationID: row.executionID,
		TaskID: claim.TaskID, WorkspaceID: current.workspaceID, WorkspaceDirectory: claim.TaskID + "/" + view,
		BindingVersion: 2, WorkspaceViewID: view, WorkspaceCheckpointRevision: checkpoint,
		WorkingDirectory: "server", CommandSHA256: hashTextDigest(check.Command), DefinitionPath: "server/Makefile",
		DefinitionSHA256: hashTextDigest("makefile"), ConfigurationPath: "server/.golangci.yml",
		ConfigurationSHA256: hashTextDigest("lint config"), WorkspaceSnapshotSHA256Before: snapshot,
		WorkspaceSnapshotSHA256After: snapshot, EnvironmentSHA256: contract.ProjectGateGoLintEnvironmentSHA256(),
		ToolchainSHA256: hashTextDigest("toolchain"), DependencyInventorySHA256: hashTextDigest("dependencies"),
		DependencyCount: 1, ModuleDefinitionSHA256: hashTextDigest("go.mod"), ModuleLockSHA256: hashTextDigest("go.sum"),
		TargetInventorySHA256: hashTextDigest("targets"), TargetCount: 1, ExitCode: 0}
	receipt.Preflight = testProjectGatePreflightReceipt(t, *receipt)
	shell.VerificationCheck.ProjectGate = receipt
	setResult()
	fact := replayCheckFactFromBinding(claim, plan, current, row)
	if fact.Status != app.TaskValidationReplayPass || !fact.ActualCoverageVerified {
		t.Fatalf("complete lint runner receipt = %q/coverage=%t, want pass/verified", fact.Status, fact.ActualCoverageVerified)
	}
	receipt.ExitCode, shell.ExitCode = 1, 1
	row.operationStatus, row.stepStatus = "failed", "failed"
	setResult()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayFail {
		t.Fatalf("complete failing lint runner receipt = %q, want fail", fact.Status)
	}
}
