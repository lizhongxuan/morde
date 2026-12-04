package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"morde-runtime/contract"

	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

func TestProjectGatePreflightResultRequiresCurrentFencedRuntimeReceipt(t *testing.T) {
	const (
		taskID    = "t1234567"
		workspace = "w1234567"
		viewID    = "v1234567890123456789012345678901234567890123456789012345678901234"
		parentID  = "o1234567"
		snapshot  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		content   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	checkpoint, bindingVersion, leaseVersion := int64(9), int64(3), int64(5)
	fence := runtimeclient.HostFence{HostID: "h1234567", RuntimeGeneration: 2, RuntimeInstanceID: "runtime-current", ControlVersion: 7}
	current := task.Task{ID: taskID, Lease: task.Lease{Version: leaseVersion}}
	gate := runtimeclient.ProjectGateCheck{Version: 2, Kind: "typecheck", Phase: "preflight", ParentOperationID: parentID,
		WorkingDirectory: "web/portal", WorkspaceSnapshotSHA256: snapshot}
	command := contract.ProjectGateCommand(gate.Kind)
	commandDigest := sha256.Sum256([]byte(command))
	preflight := contract.ProjectGatePreflightReceipt{
		Version: 1, Kind: gate.Kind, RunnerContract: contract.ProjectGateTypeScriptRunner,
		OperationID: contract.ProjectGatePreflightOperationID(taskID, parentID, gate.Kind, snapshot), ParentOperationID: parentID,
		TaskID: taskID, WorkspaceID: workspace, WorkspaceDirectory: taskID + "/" + viewID,
		BindingVersion: bindingVersion, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: checkpoint,
		WorkingDirectory: gate.WorkingDirectory, CommandSHA256: hex.EncodeToString(commandDigest[:]),
		DefinitionPath: "web/portal/package.json", DefinitionSHA256: content, DependencyLockSHA256: content,
		WorkspaceSnapshotSHA256: snapshot, EnvironmentSHA256: contract.ProjectGateTypeScriptEnvironmentSHA256(), ToolchainSHA256: content,
		DependencyInventorySHA256: content, DependencyCount: 2, DependencyInputInventorySHA256: content, DependencyInputCount: 3,
		TargetInventorySHA256: content, TargetCount: 4,
	}
	preflightDigest, err := contract.ProjectGatePreflightSHA256(preflight)
	if err != nil {
		t.Fatal(err)
	}
	preflight.PreflightSHA256 = preflightDigest
	result := projectGatePreflightOperationResult{ExitCode: 0, TaskID: taskID, WorkspaceID: workspace,
		BindingVersion: bindingVersion, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: &checkpoint,
		WorkspaceSnapshotSHA256Before: snapshot, WorkspaceSnapshotSHA256After: snapshot, Preflight: &preflight}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	operation := runtimeclient.Operation{HostID: fence.HostID, RuntimeGeneration: fence.RuntimeGeneration,
		RuntimeInstanceID: fence.RuntimeInstanceID, ControlVersion: fence.ControlVersion, TaskID: taskID,
		WorkspaceID: workspace, BindingVersion: bindingVersion, WorkspaceViewID: viewID,
		WorkspaceCheckpointRevision: checkpoint, OperationID: preflight.OperationID,
		LeaseVersion: leaseVersion, Status: runtimeclient.OperationSucceeded, Result: encoded}

	got, ok := projectGatePreflightResult(operation, fence, gate, preflight.OperationID, current,
		workspace, bindingVersion, viewID, checkpoint)
	if !ok || got != preflight {
		t.Fatalf("valid runtime preflight rejected: ok=%t receipt=%+v", ok, got)
	}

	mutations := map[string]func(*runtimeclient.Operation){
		"wrong host fence":        func(op *runtimeclient.Operation) { op.RuntimeGeneration++ },
		"wrong operation":         func(op *runtimeclient.Operation) { op.OperationID = "o7654321" },
		"nonterminal result":      func(op *runtimeclient.Operation) { op.Status = runtimeclient.OperationRunning },
		"wrong workspace binding": func(op *runtimeclient.Operation) { op.BindingVersion++ },
		"receipt changed": func(op *runtimeclient.Operation) {
			var changed projectGatePreflightOperationResult
			if err := json.Unmarshal(op.Result, &changed); err != nil {
				t.Fatal(err)
			}
			changed.Preflight.ToolchainSHA256 = strings.Repeat("c", 64)
			encoded, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			op.Result = encoded
		},
		"dependency file evidence changed": func(op *runtimeclient.Operation) {
			var changed projectGatePreflightOperationResult
			if err := json.Unmarshal(op.Result, &changed); err != nil {
				t.Fatal(err)
			}
			changed.Preflight.DependencyInputInventorySHA256 = strings.Repeat("c", 64)
			encoded, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			op.Result = encoded
		},
		"candidate changed": func(op *runtimeclient.Operation) {
			var changed projectGatePreflightOperationResult
			if err := json.Unmarshal(op.Result, &changed); err != nil {
				t.Fatal(err)
			}
			changed.WorkspaceSnapshotSHA256After = strings.Repeat("c", 64)
			encoded, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			op.Result = encoded
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			changed := operation
			mutate(&changed)
			if _, ok := projectGatePreflightResult(changed, fence, gate, preflight.OperationID, current,
				workspace, bindingVersion, viewID, checkpoint); ok {
				t.Fatal("untrusted preflight result accepted")
			}
		})
	}
}
