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

func TestProjectGateReceiptRequiresCurrentOperationAndInputs(t *testing.T) {
	for _, tc := range []struct {
		kind, command, cwd, file, runner, environment, execution string
	}{
		{"build", "go build ./...", "server", "server/Makefile", contract.ProjectGateGoBuildRunner, contract.TrustedGoEnvironmentSHA256(), "go build -mod=readonly ./..."},
		{"typecheck", "npm run typecheck", "web/portal", "web/portal/package.json", contract.ProjectGateTypeScriptRunner, contract.ProjectGateTypeScriptEnvironmentSHA256(), contract.ProjectGateTypeScriptExecution},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckKind(tc.kind), Command: tc.command,
				WorkingDirectory: tc.cwd, ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{tc.cwd}}
			claim, current, row, shell, _ := taskValidationRunnerCoverageFixture(check)
			checkpoint := row.operationCheckpoint
			shell.WorkspaceCheckpointRevision = &checkpoint
			receipt := contract.ProjectGateReceipt{
				Version: 1, Kind: tc.kind, RunnerContract: tc.runner, OperationID: row.executionID, TaskID: claim.TaskID,
				ExecutionCommand: tc.execution, DependencyLockSHA256: hashTextDigest("lock"),
				WorkspaceID: current.workspaceID, WorkspaceDirectory: claim.TaskID + "/" + shell.WorkspaceViewID,
				BindingVersion: row.operationBindingVersion, WorkspaceViewID: shell.WorkspaceViewID,
				WorkspaceCheckpointRevision: checkpoint, WorkingDirectory: tc.cwd, CommandSHA256: hashTextDigest(tc.command),
				DefinitionPath: tc.file, DefinitionSHA256: hashTextDigest("definition"),
				WorkspaceSnapshotSHA256Before: shell.WorkspaceSnapshotSHA256Before, WorkspaceSnapshotSHA256After: shell.WorkspaceSnapshotSHA256After,
				EnvironmentSHA256: tc.environment, ToolchainSHA256: hashTextDigest("toolchain"),
				DependencyInventorySHA256: hashTextDigest("dependencies"), DependencyCount: 1,
				TargetInventorySHA256: hashTextDigest("targets"), TargetCount: 1,
			}
			if !validTaskValidationProjectGateReceipt(&receipt, check, claim, current, row, shell) {
				t.Fatal("complete receipt rejected")
			}
			for name, mutate := range map[string]func(*contract.ProjectGateReceipt){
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
				"candidate changed":    func(r *contract.ProjectGateReceipt) { r.WorkspaceSnapshotSHA256After = hashTextDigest("changed") },
				"mismatched exit":      func(r *contract.ProjectGateReceipt) { r.ExitCode = 1 },
				"unsupported runner":   func(r *contract.ProjectGateReceipt) { r.RunnerContract = "shell-exit-code" },
			} {
				t.Run(name, func(t *testing.T) {
					modified := receipt
					mutate(&modified)
					if validTaskValidationProjectGateReceipt(&modified, check, claim, current, row, shell) {
						t.Fatal("inconsistent receipt accepted")
					}
				})
			}
			failure := receipt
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
		EnvironmentSHA256: contract.TrustedGoEnvironmentSHA256(), ToolchainSHA256: hashTextDigest("toolchain"),
		DependencyInventorySHA256: hashTextDigest("dependencies"), DependencyCount: 1,
		TargetInventorySHA256: hashTextDigest("targets"), TargetCount: 1, ExitCode: 1}
	save()
	if fact := replayCheckFactFromBinding(claim, plan, current, row); fact.Status != app.TaskValidationReplayFail {
		t.Fatalf("bound compiler failure = %q, want fail", fact.Status)
	}
}
