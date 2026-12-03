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
		(gate.Kind == "typecheck" && command != "npm run typecheck") ||
		(gate.Kind == "lint" && command != "make lint") ||
		!contract.ProjectGateCheckMatchesOperation(*gate, request.TaskID, request.OperationID, request.WorkspaceID,
			request.BindingVersion, request.WorkspaceViewID, request.WorkspaceCheckpointRevision) {
		return nil, ErrInvalidShellRequest
	}
	if gate.Phase == "preflight" {
		return h.executeProjectGatePreflight(ctx, request, root, dir, jailWorkspace, jailCWD, cwd, snapshotBefore)
	}
	if gate.Phase != "execute" || gate.Preflight == nil {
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
		Preflight: gate.Preflight,
	}
	switch gate.Kind {
	case "build":
		checked, err := h.runGateGoBuild(ctx, request.OperationID, root, dir, jailWorkspace, jailCWD, snapshotBefore, *gate.Preflight)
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
			base.DefinitionSHA256, base.EnvironmentSHA256, base.ToolchainSHA256 = checked.DefinitionSHA256, contract.ProjectGateGoBuildEnvironmentSHA256(), checked.ToolchainSHA256
			base.TargetInventorySHA256, base.TargetCount = checked.Inventory.RootPackagesSHA256, checked.Inventory.RootPackageCount
			base.DependencyInventorySHA256, base.DependencyCount = checked.Inventory.DependenciesSHA256, checked.Inventory.DependencyCount
			base.ModuleDefinitionSHA256, base.ModuleLockSHA256, base.CGOToolchainSHA256 = gate.Preflight.ModuleDefinitionSHA256,
				gate.Preflight.ModuleLockSHA256, gate.Preflight.CGOToolchainSHA256
			receipt = &base
		}
	case "typecheck":
		checked, err := h.runGateTypeScriptCheck(ctx, request.OperationID, root, dir, jailWorkspace, jailCWD, snapshotBefore, *gate.Preflight)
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
			base.TargetInventorySHA256, base.TargetCount = checked.TargetInventorySHA256, checked.TargetCount
			base.DependencyInventorySHA256, base.DependencyCount = checked.DependencyInventorySHA256, checked.DependencyCount
			base.DependencyInputInventorySHA256, base.DependencyInputCount = checked.DependencyInputInventorySHA256, checked.DependencyInputCount
			receipt = &base
		}
	case "lint":
		checked, err := h.runGateGoLint(ctx, request.OperationID, request, root, dir, jailWorkspace, jailCWD, snapshotBefore, *gate.Preflight)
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
			result = projectGateStageResult(checked.Check, checked.Check.exitCode)
			base.RunnerContract, base.DefinitionPath = contract.ProjectGateGoLintRunner, path.Join(cwd, "Makefile")
			base.ExecutionCommand, base.DefinitionSHA256 = checked.ExecutionCommand, checked.DefinitionSHA256
			base.ConfigurationPath, base.ConfigurationSHA256 = gate.Preflight.ConfigurationPath, gate.Preflight.ConfigurationSHA256
			base.EnvironmentSHA256, base.ToolchainSHA256 = contract.ProjectGateGoLintEnvironmentSHA256(), checked.ToolchainSHA256
			base.TargetInventorySHA256, base.TargetCount = checked.TargetInventorySHA256, checked.TargetCount
			base.DependencyInventorySHA256, base.DependencyCount = checked.DependencyInventorySHA256, checked.DependencyCount
			base.ModuleDefinitionSHA256, base.ModuleLockSHA256 = gate.Preflight.ModuleDefinitionSHA256, gate.Preflight.ModuleLockSHA256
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

func (h *ShellHandler) executeProjectGatePreflight(ctx context.Context, request contract.ExecuteRequest, root *os.Root,
	dir *os.File, jailWorkspace, jailCWD, cwd, snapshotBefore string) (json.RawMessage, error) {
	gate := request.ProjectGateCheck
	result := shellTaskWorkspaceResult{ExitCode: 125, Stdout: "", Stderr: "The project check environment could not be verified."}
	var receipt contract.ProjectGatePreflightReceipt
	var err error
	switch gate.Kind {
	case "build":
		receipt, err = h.runGateGoBuildPreflight(ctx, request, root, dir, jailWorkspace, jailCWD, snapshotBefore)
	case "typecheck":
		receipt, err = h.runGateTypeScriptPreflight(ctx, request, root, dir, jailWorkspace, jailCWD, snapshotBefore)
	case "lint":
		receipt, err = h.runGateGoLintPreflight(ctx, request, root, dir, jailWorkspace, jailCWD, snapshotBefore)
	default:
		return nil, ErrInvalidShellRequest
	}
	if err != nil && ctx.Err() == nil {
		return nil, err
	}
	if contract.ValidProjectGatePreflightReceipt(receipt) &&
		projectGatePreflightMatchesRequest(receipt, request, *gate, cwd, snapshotBefore) {
		result.ExitCode, result.ProjectGatePreflightReceipt = 0, &receipt
	}
	snapshotContext, cancelSnapshot := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancelSnapshot()
	snapshotAfter, snapshotErr := taskWorkspaceSnapshotSHA256(snapshotContext, root)
	if snapshotErr != nil {
		return nil, snapshotErr
	}
	if snapshotAfter != snapshotBefore {
		result.ExitCode, result.ProjectGatePreflightReceipt = 125, nil
		result.Stderr = "The candidate changed while its check environment was scanned."
	}
	revision := request.WorkspaceCheckpointRevision
	result.TaskID, result.WorkspaceID, result.BindingVersion = request.TaskID, request.WorkspaceID, request.BindingVersion
	result.WorkspaceViewID, result.WorkspaceCheckpointRevision = request.WorkspaceViewID, &revision
	result.WorkspaceSnapshotSHA256Before, result.WorkspaceSnapshotSHA256After = snapshotBefore, snapshotAfter
	return json.Marshal(result)
}

func projectGatePreflightMatchesRequest(receipt contract.ProjectGatePreflightReceipt, request contract.ExecuteRequest,
	gate contract.ProjectGateCheck, cwd, snapshot string) bool {
	commandSHA := sha256.Sum256([]byte(contract.ProjectGateCommand(gate.Kind)))
	return receipt.Kind == gate.Kind && receipt.OperationID == request.OperationID &&
		receipt.ParentOperationID == gate.ParentOperationID && receipt.TaskID == request.TaskID &&
		receipt.WorkspaceID == request.WorkspaceID && receipt.WorkspaceDirectory == request.WorkspaceDirectory &&
		receipt.BindingVersion == request.BindingVersion && receipt.WorkspaceViewID == request.WorkspaceViewID &&
		receipt.WorkspaceCheckpointRevision == request.WorkspaceCheckpointRevision && receipt.WorkingDirectory == cwd &&
		receipt.CommandSHA256 == hex.EncodeToString(commandSHA[:]) && receipt.WorkspaceSnapshotSHA256 == snapshot
}

func projectGateStageResult(stage shellGoStageResult, exitCode int) shellResult {
	return shellResult{ExitCode: exitCode, Stdout: stage.visibleStdout.String(), Stderr: stage.visibleStderr.String(),
		StdoutTruncated: stage.visibleStdout.truncated, StderrTruncated: stage.visibleStderr.truncated, TimedOut: stage.timedOut}
}
