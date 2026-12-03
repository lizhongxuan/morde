//go:build linux

package runtimeactions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"time"

	"morde-runtime/contract"
)

// executeProjectGate is selected only by a server-bound plan check. Ordinary
// shell calls retain their original command semantics and cannot request this
// adapter through model-controlled arguments.
func (h *ShellHandler) executeProjectGate(ctx context.Context, request contract.ExecuteRequest, command string,
	root *os.Root, dir *os.File, jailWorkspace, jailCWD, relativeCWD, snapshotBefore string) (json.RawMessage, error) {
	gate := request.ProjectGateCheck
	cwd := filepath.ToSlash(relativeCWD)
	if gate == nil || !contract.ValidProjectGateCheck(*gate) || request.WorkspaceViewID == "" ||
		request.WorkspaceViewRole != "" || request.RegressionTestPair != nil || gate.WorkingDirectory != cwd ||
		gate.WorkspaceSnapshotSHA256 != snapshotBefore ||
		(gate.Kind == "build" && command != "go build ./...") ||
		(gate.Kind == "typecheck" && command != "npm run typecheck") {
		return nil, ErrInvalidShellRequest
	}
	result := shellResult{ExitCode: 125, Stderr: "The project check could not be verified in this environment."}
	var receipt *contract.ProjectGateReceipt
	commandSHA := sha256.Sum256([]byte(command))
	base := contract.ProjectGateReceipt{
		Version: 1, Kind: gate.Kind, OperationID: request.OperationID, TaskID: request.TaskID,
		WorkspaceID: request.WorkspaceID, WorkspaceDirectory: request.WorkspaceDirectory, BindingVersion: request.BindingVersion,
		WorkspaceViewID: request.WorkspaceViewID, WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision,
		WorkingDirectory: cwd, CommandSHA256: hex.EncodeToString(commandSHA[:]), WorkspaceSnapshotSHA256Before: snapshotBefore,
	}
	switch gate.Kind {
	case "build":
		checked, err := h.runGateGoBuild(ctx, request.OperationID, root, dir, jailWorkspace, jailCWD, snapshotBefore)
		if err != nil {
			if ctx.Err() == context.DeadlineExceeded {
				break
			}
			return nil, err
		}
		if checked.Build.timedOut {
			result = shellResult{ExitCode: 124, TimedOut: true, Stderr: "The project check timed out."}
		}
		if checked.Verified && checked.Executed {
			result = projectGateStageResult(checked.Build, checked.Build.exitCode)
			base.RunnerContract, base.DefinitionPath = contract.ProjectGateGoBuildRunner, path.Join(cwd, "Makefile")
			base.ExecutionCommand = checked.ExecutionCommand
			base.DefinitionSHA256, base.EnvironmentSHA256, base.ToolchainSHA256 = checked.DefinitionSHA256, contract.TrustedGoEnvironmentSHA256(), checked.ToolchainSHA256
			base.TargetInventorySHA256, base.TargetCount = checked.Inventory.RootPackagesSHA256, checked.Inventory.RootPackageCount
			base.DependencyInventorySHA256, base.DependencyCount = checked.Inventory.DependenciesSHA256, checked.Inventory.DependencyCount
			receipt = &base
		}
	case "typecheck":
		checked, err := h.runGateTypeScriptCheck(ctx, request.OperationID, root, dir, jailWorkspace, jailCWD, snapshotBefore)
		if err != nil {
			if ctx.Err() == context.DeadlineExceeded {
				break
			}
			return nil, err
		}
		if checked.Check.timedOut {
			result = shellResult{ExitCode: 124, TimedOut: true, Stderr: "The project check timed out."}
		}
		if checked.Verified && checked.Executed {
			result = projectGateStageResult(checked.Check, checked.ExitCode)
			// The adapter's JSON report contains internal paths and inventory;
			// the operation result needs only a clear outcome for the Agent.
			result.Stdout, result.Stderr = "TypeScript check completed.", checked.DiagnosticText
			base.RunnerContract, base.DefinitionPath = contract.ProjectGateTypeScriptRunner, path.Join(cwd, "package.json")
			base.ExecutionCommand, base.DependencyLockSHA256 = contract.ProjectGateTypeScriptExecution, checked.LockSHA256
			base.DefinitionSHA256, base.EnvironmentSHA256, base.ToolchainSHA256 = checked.DefinitionSHA256, contract.ProjectGateTypeScriptEnvironmentSHA256(), checked.ToolchainSHA256
			base.TargetInventorySHA256, base.TargetCount = checked.SourceInventorySHA256, checked.SourceCount
			base.DependencyInventorySHA256, base.DependencyCount = checked.InputInventorySHA256, checked.InputCount
			receipt = &base
		}
	}
	if receipt == nil && ctx.Err() == context.DeadlineExceeded {
		result = shellResult{ExitCode: 124, TimedOut: true, Stderr: "The project check timed out."}
	}
	snapshotContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	snapshotAfter, err := taskWorkspaceSnapshotSHA256(snapshotContext, root)
	if err != nil {
		return nil, err
	}
	if snapshotAfter != snapshotBefore {
		receipt = nil
		result = shellResult{ExitCode: 125, Stderr: "The project changed while the check was running."}
	}
	if receipt != nil {
		receipt.WorkspaceSnapshotSHA256After = snapshotAfter
		receipt.ExitCode = result.ExitCode
	}
	revision := request.WorkspaceCheckpointRevision
	return json.Marshal(shellTaskWorkspaceResult{
		ExitCode: result.ExitCode, Stdout: result.Stdout, Stderr: result.Stderr,
		StdoutTruncated: result.StdoutTruncated, StderrTruncated: result.StderrTruncated, TimedOut: result.TimedOut,
		TaskID: request.TaskID, WorkspaceID: request.WorkspaceID, BindingVersion: request.BindingVersion,
		WorkspaceViewID: request.WorkspaceViewID, WorkspaceCheckpointRevision: &revision,
		WorkspaceSnapshotSHA256Before: snapshotBefore, WorkspaceSnapshotSHA256After: snapshotAfter, ProjectGateReceipt: receipt,
	})
}

func projectGateStageResult(stage shellGoStageResult, exitCode int) shellResult {
	return shellResult{ExitCode: exitCode, Stdout: stage.visibleStdout.String(), Stderr: stage.visibleStderr.String(),
		StdoutTruncated: stage.visibleStdout.truncated, StderrTruncated: stage.visibleStderr.truncated, TimedOut: stage.timedOut}
}
