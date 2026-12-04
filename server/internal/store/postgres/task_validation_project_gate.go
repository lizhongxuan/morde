package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"reflect"

	"morde-runtime/contract"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func taskValidationProjectGateMatchesCandidate(receipt *contract.ProjectGateReceipt, files []workspace.File) bool {
	if receipt == nil {
		return false
	}
	regularFileMatches := func(filePath, digest string) bool {
		for _, file := range files {
			if file.Path == filePath {
				return workspace.CanonicalFileKind(file.Kind) == workspace.FileKindRegular && file.SHA256 == digest
			}
		}
		return false
	}
	if !regularFileMatches(receipt.DefinitionPath, receipt.DefinitionSHA256) {
		return false
	}
	switch receipt.Kind {
	case "typecheck":
		return regularFileMatches(path.Join(receipt.WorkingDirectory, "package-lock.json"), receipt.DependencyLockSHA256)
	case "build":
		return regularFileMatches(path.Join(receipt.WorkingDirectory, "go.mod"), receipt.ModuleDefinitionSHA256) &&
			regularFileMatches(path.Join(receipt.WorkingDirectory, "go.sum"), receipt.ModuleLockSHA256)
	case "lint":
		return regularFileMatches(path.Join(receipt.WorkingDirectory, "go.mod"), receipt.ModuleDefinitionSHA256) &&
			regularFileMatches(path.Join(receipt.WorkingDirectory, "go.sum"), receipt.ModuleLockSHA256) &&
			regularFileMatches(receipt.ConfigurationPath, receipt.ConfigurationSHA256)
	default:
		return false
	}
}

func taskValidationProjectGateReceipt(shell taskValidationReplayShellResult) *contract.ProjectGateReceipt {
	if shell.VerificationCheck == nil || shell.VerificationCheck.ProjectGate == nil {
		return nil
	}
	nested := shell.VerificationCheck.ProjectGate
	if shell.ProjectGateReceipt != nil && !reflect.DeepEqual(shell.ProjectGateReceipt, nested) {
		return nil
	}
	return nested
}

// A runner receipt is usable only inside the already-authenticated durable
// operation. Candidate publication and the final snapshot are checked by the
// surrounding replay, not inferred from the receipt or its self-reported SHA.
func validTaskValidationProjectGateReceipt(receipt *contract.ProjectGateReceipt, check task.PlanVerificationCheck,
	claim app.TaskValidationReviewClaim, current taskValidationReplayTask, row taskValidationReplayBinding,
	shell taskValidationReplayShellResult) bool {
	if receipt == nil || receipt.Version != 1 || check.ScopeMode != task.PlanVerificationScopeFullSuite ||
		len(check.CoveragePaths) != 1 || len(check.Selectors) != 0 {
		return false
	}
	cwd := check.WorkingDirectory
	if cwd == "" {
		cwd = "."
	}
	if check.CoveragePaths[0] != cwd || receipt.WorkingDirectory != cwd || receipt.Kind != string(check.Kind) {
		return false
	}
	var definition string
	switch {
	case check.Kind == task.PlanVerificationCheckBuild && check.Command == "go build ./..." &&
		receipt.RunnerContract == contract.ProjectGateGoBuildRunner && receipt.EnvironmentSHA256 == contract.ProjectGateGoBuildEnvironmentSHA256() &&
		(receipt.ExecutionCommand == "go build -mod=readonly ./..." ||
			receipt.ExecutionCommand == "go build -mod=readonly -o /tmp/morde-go-build-executable ./..."):
		definition = path.Join(cwd, "Makefile")
	case check.Kind == task.PlanVerificationCheckTypecheck && check.Command == "npm run typecheck" &&
		receipt.RunnerContract == contract.ProjectGateTypeScriptRunner && receipt.EnvironmentSHA256 == contract.ProjectGateTypeScriptEnvironmentSHA256() &&
		receipt.ExecutionCommand == contract.ProjectGateTypeScriptExecution && validReplayDigest(receipt.DependencyLockSHA256):
		definition = path.Join(cwd, "package.json")
	case check.Kind == task.PlanVerificationCheckLint && check.Command == "make lint" && cwd == "server" &&
		receipt.RunnerContract == contract.ProjectGateGoLintRunner && receipt.EnvironmentSHA256 == contract.ProjectGateGoLintEnvironmentSHA256() &&
		receipt.ExecutionCommand == "golangci-lint run ./cmd/... ./internal/... ./migrations":
		definition = path.Join(cwd, "Makefile")
	default:
		return false
	}
	commandSHA := sha256.Sum256([]byte(check.Command))
	return receipt.OperationID != "" && receipt.OperationID == row.executionID && receipt.TaskID == claim.TaskID &&
		receipt.WorkspaceID == current.workspaceID && receipt.WorkspaceDirectory == claim.TaskID+"/"+shell.WorkspaceViewID &&
		receipt.BindingVersion == row.operationBindingVersion && receipt.WorkspaceViewID == shell.WorkspaceViewID &&
		shell.WorkspaceCheckpointRevision != nil && receipt.WorkspaceCheckpointRevision == row.operationCheckpoint &&
		receipt.WorkspaceCheckpointRevision == *shell.WorkspaceCheckpointRevision &&
		receipt.CommandSHA256 == hex.EncodeToString(commandSHA[:]) && receipt.DefinitionPath == definition &&
		validReplayDigest(receipt.DefinitionSHA256) && validReplayDigest(receipt.ToolchainSHA256) &&
		validReplayDigest(receipt.DependencyInventorySHA256) && receipt.DependencyCount > 0 &&
		validReplayDigest(receipt.TargetInventorySHA256) && receipt.TargetCount > 0 &&
		((receipt.Kind == "typecheck" && validReplayDigest(receipt.DependencyInputInventorySHA256) && receipt.DependencyInputCount >= 0) ||
			(receipt.Kind != "typecheck" && receipt.DependencyInputInventorySHA256 == "" && receipt.DependencyInputCount == 0)) &&
		taskValidationProjectGatePreflightMatchesReceipt(receipt, row.executionID, current, row, shell) &&
		validReplayDigest(receipt.WorkspaceSnapshotSHA256Before) &&
		receipt.WorkspaceSnapshotSHA256Before == shell.WorkspaceSnapshotSHA256Before &&
		receipt.WorkspaceSnapshotSHA256Before == receipt.WorkspaceSnapshotSHA256After &&
		receipt.WorkspaceSnapshotSHA256After == shell.WorkspaceSnapshotSHA256After &&
		receipt.ExitCode == shell.ExitCode && !shell.TimedOut
}

func taskValidationProjectGatePreflightMatchesReceipt(receipt *contract.ProjectGateReceipt, operationID string,
	current taskValidationReplayTask, row taskValidationReplayBinding, shell taskValidationReplayShellResult) bool {
	if receipt == nil || receipt.Preflight == nil {
		return false
	}
	preflight := receipt.Preflight
	return contract.ValidProjectGatePreflightReceipt(*preflight) &&
		preflight.OperationID == contract.ProjectGatePreflightOperationID(receipt.TaskID, operationID, receipt.Kind, receipt.WorkspaceSnapshotSHA256Before) &&
		preflight.ParentOperationID == operationID && preflight.Kind == receipt.Kind &&
		preflight.TaskID == receipt.TaskID && preflight.TaskID == shell.TaskID &&
		preflight.WorkspaceID == receipt.WorkspaceID && preflight.WorkspaceID == current.workspaceID &&
		preflight.WorkspaceDirectory == receipt.WorkspaceDirectory &&
		preflight.BindingVersion == receipt.BindingVersion && preflight.BindingVersion == row.operationBindingVersion &&
		preflight.WorkspaceViewID == receipt.WorkspaceViewID && preflight.WorkspaceViewID == shell.WorkspaceViewID &&
		shell.WorkspaceCheckpointRevision != nil &&
		preflight.WorkspaceCheckpointRevision == receipt.WorkspaceCheckpointRevision &&
		preflight.WorkspaceCheckpointRevision == *shell.WorkspaceCheckpointRevision &&
		preflight.WorkingDirectory == receipt.WorkingDirectory && preflight.CommandSHA256 == receipt.CommandSHA256 &&
		preflight.DefinitionPath == receipt.DefinitionPath && preflight.DefinitionSHA256 == receipt.DefinitionSHA256 &&
		preflight.ConfigurationPath == receipt.ConfigurationPath && preflight.ConfigurationSHA256 == receipt.ConfigurationSHA256 &&
		preflight.DependencyLockSHA256 == receipt.DependencyLockSHA256 &&
		preflight.ModuleDefinitionSHA256 == receipt.ModuleDefinitionSHA256 && preflight.ModuleLockSHA256 == receipt.ModuleLockSHA256 &&
		preflight.WorkspaceSnapshotSHA256 == receipt.WorkspaceSnapshotSHA256Before &&
		preflight.EnvironmentSHA256 == receipt.EnvironmentSHA256 && preflight.ToolchainSHA256 == receipt.ToolchainSHA256 &&
		preflight.CGOToolchainSHA256 == receipt.CGOToolchainSHA256 &&
		preflight.DependencyInventorySHA256 == receipt.DependencyInventorySHA256 && preflight.DependencyCount == receipt.DependencyCount &&
		preflight.DependencyInputInventorySHA256 == receipt.DependencyInputInventorySHA256 &&
		preflight.DependencyInputCount == receipt.DependencyInputCount &&
		preflight.TargetInventorySHA256 == receipt.TargetInventorySHA256 && preflight.TargetCount == receipt.TargetCount
}
