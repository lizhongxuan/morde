package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"morde-runtime/contract"

	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

type projectGatePreflightOperationResult struct {
	ExitCode                      int                                   `json:"exit_code"`
	TaskID                        string                                `json:"task_id"`
	WorkspaceID                   string                                `json:"workspace_id"`
	BindingVersion                int64                                 `json:"binding_version"`
	WorkspaceViewID               string                                `json:"workspace_view_id"`
	WorkspaceCheckpointRevision   *int64                                `json:"workspace_checkpoint_revision"`
	WorkspaceSnapshotSHA256Before string                                `json:"workspace_snapshot_sha256_before"`
	WorkspaceSnapshotSHA256After  string                                `json:"workspace_snapshot_sha256_after"`
	Preflight                     *contract.ProjectGatePreflightReceipt `json:"project_gate_preflight_receipt"`
}

func projectGatePreflightResult(operation runtimeclient.Operation, fence runtimeclient.HostFence, gate runtimeclient.ProjectGateCheck,
	preflightOperationID string, current task.Task, workspaceID string, bindingVersion int64,
	viewID string, checkpoint int64) (contract.ProjectGatePreflightReceipt, bool) {
	var result projectGatePreflightOperationResult
	if operation.Status != runtimeclient.OperationSucceeded || operation.HostID != fence.HostID ||
		operation.RuntimeGeneration != fence.RuntimeGeneration || operation.RuntimeInstanceID != fence.RuntimeInstanceID ||
		operation.ControlVersion != fence.ControlVersion || operation.TaskID != current.ID ||
		operation.OperationID != preflightOperationID || operation.LeaseVersion != current.Lease.Version ||
		operation.WorkspaceID != workspaceID || operation.BindingVersion != bindingVersion ||
		operation.WorkspaceViewID != viewID || operation.WorkspaceCheckpointRevision != checkpoint ||
		json.Unmarshal(operation.Result, &result) != nil || result.ExitCode != 0 || result.TaskID != current.ID ||
		result.WorkspaceID != workspaceID || result.BindingVersion != bindingVersion || result.WorkspaceViewID != viewID ||
		result.WorkspaceCheckpointRevision == nil || *result.WorkspaceCheckpointRevision != checkpoint ||
		result.WorkspaceSnapshotSHA256Before != gate.WorkspaceSnapshotSHA256 ||
		result.WorkspaceSnapshotSHA256After != gate.WorkspaceSnapshotSHA256 || result.Preflight == nil {
		return contract.ProjectGatePreflightReceipt{}, false
	}
	receipt := *result.Preflight
	command := contract.ProjectGateCommand(gate.Kind)
	commandSHA := sha256.Sum256([]byte(command))
	if !contract.ValidProjectGatePreflightReceipt(receipt) || receipt.OperationID != preflightOperationID ||
		receipt.ParentOperationID != gate.ParentOperationID || receipt.TaskID != current.ID ||
		receipt.WorkspaceID != workspaceID || receipt.WorkspaceDirectory != current.ID+"/"+viewID ||
		receipt.BindingVersion != bindingVersion || receipt.WorkspaceViewID != viewID ||
		receipt.WorkspaceCheckpointRevision != checkpoint || receipt.Kind != gate.Kind ||
		receipt.WorkingDirectory != gate.WorkingDirectory || receipt.CommandSHA256 != hex.EncodeToString(commandSHA[:]) ||
		receipt.WorkspaceSnapshotSHA256 != gate.WorkspaceSnapshotSHA256 {
		return contract.ProjectGatePreflightReceipt{}, false
	}
	return receipt, true
}
