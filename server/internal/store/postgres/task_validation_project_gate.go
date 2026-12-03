package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"path"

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
	return receipt.Kind != "typecheck" || regularFileMatches(path.Join(receipt.WorkingDirectory, "package-lock.json"), receipt.DependencyLockSHA256)
}

func taskValidationProjectGateReceipt(shell taskValidationReplayShellResult) *contract.ProjectGateReceipt {
	if shell.VerificationCheck == nil || shell.VerificationCheck.ProjectGate == nil {
		return nil
	}
	nested := shell.VerificationCheck.ProjectGate
	if shell.ProjectGateReceipt != nil && *shell.ProjectGateReceipt != *nested {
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
		receipt.RunnerContract == contract.ProjectGateGoBuildRunner && receipt.EnvironmentSHA256 == contract.TrustedGoEnvironmentSHA256() &&
		(receipt.ExecutionCommand == "go build -mod=readonly ./..." ||
			receipt.ExecutionCommand == "go build -mod=readonly -o /tmp/morde-go-build-executable ./..."):
		definition = path.Join(cwd, "Makefile")
	case check.Kind == task.PlanVerificationCheckTypecheck && check.Command == "npm run typecheck" &&
		receipt.RunnerContract == contract.ProjectGateTypeScriptRunner && receipt.EnvironmentSHA256 == contract.ProjectGateTypeScriptEnvironmentSHA256() &&
		receipt.ExecutionCommand == contract.ProjectGateTypeScriptExecution && validReplayDigest(receipt.DependencyLockSHA256):
		definition = path.Join(cwd, "package.json")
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
		validReplayDigest(receipt.WorkspaceSnapshotSHA256Before) &&
		receipt.WorkspaceSnapshotSHA256Before == shell.WorkspaceSnapshotSHA256Before &&
		receipt.WorkspaceSnapshotSHA256Before == receipt.WorkspaceSnapshotSHA256After &&
		receipt.WorkspaceSnapshotSHA256After == shell.WorkspaceSnapshotSHA256After &&
		receipt.ExitCode == shell.ExitCode && !shell.TimedOut
}
