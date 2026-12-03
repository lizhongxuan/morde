package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	ProjectGateGoBuildRunner       = "go-build-isolated-v1"
	ProjectGateTypeScriptRunner    = "typescript-solution-builder-force-isolated-v1"
	ProjectGateSnapshotCapability  = "workspace.task_gate_snapshot"
	ProjectGateTypeScriptExecution = "TypeScript createSolutionBuilder(force=true, pretty=false)"
)

// ProjectGateTypeScriptEnvironmentSHA256 identifies the fixed sandbox and
// adapter policy, rather than claiming that an entire machine image is pinned.
func ProjectGateTypeScriptEnvironmentSHA256() string {
	digest := sha256.Sum256([]byte("morde.typescript-gate-environment.v1\x00" + ProjectGateTypeScriptRunner +
		"\x00HOME=/home/gem\x00PATH=/usr/bin:/bin\x00LANG=C.UTF-8\x00read-only-workspace\x00network-isolated"))
	return hex.EncodeToString(digest[:])
}

// ProjectGateCheck requests an isolated equivalent of a plan-bound project
// check. The caller fixes the Task Workspace snapshot before dispatch; the
// Runtime must measure the same snapshot before and after executing the check.
// It is separate from ordinary shell execution and cannot be supplied by a
// project script or model tool argument.
type ProjectGateCheck struct {
	Version                 int    `json:"version"`
	Kind                    string `json:"kind"`
	WorkingDirectory        string `json:"working_directory"`
	WorkspaceSnapshotSHA256 string `json:"workspace_snapshot_sha256"`
}

func ValidProjectGateCheck(value ProjectGateCheck) bool {
	if value.Version != 1 || (value.Kind != "build" && value.Kind != "typecheck") ||
		!validProjectGatePath(value.WorkingDirectory, true) || len(value.WorkspaceSnapshotSHA256) != 64 ||
		strings.ToLower(value.WorkspaceSnapshotSHA256) != value.WorkspaceSnapshotSHA256 {
		return false
	}
	_, err := hex.DecodeString(value.WorkspaceSnapshotSHA256)
	return err == nil
}

// ProjectGateReceipt is emitted only after the isolated Runtime has checked a
// project's gate definition, executed the actual compiler, and verified its
// source and toolchain inputs. Store must authenticate the enclosing operation
// and the published candidate before accepting it as evidence.
type ProjectGateReceipt struct {
	Version                       int    `json:"version"`
	Kind                          string `json:"kind"`
	RunnerContract                string `json:"runner_contract"`
	OperationID                   string `json:"operation_id"`
	TaskID                        string `json:"task_id"`
	WorkspaceID                   string `json:"workspace_id"`
	WorkspaceDirectory            string `json:"workspace_directory"`
	BindingVersion                int64  `json:"binding_version"`
	WorkspaceViewID               string `json:"workspace_view_id"`
	WorkspaceCheckpointRevision   int64  `json:"workspace_checkpoint_revision"`
	WorkingDirectory              string `json:"working_directory"`
	CommandSHA256                 string `json:"command_sha256"`
	ExecutionCommand              string `json:"execution_command"`
	DefinitionPath                string `json:"definition_path"`
	DefinitionSHA256              string `json:"definition_sha256"`
	DependencyLockSHA256          string `json:"dependency_lock_sha256,omitempty"`
	WorkspaceSnapshotSHA256Before string `json:"workspace_snapshot_sha256_before"`
	WorkspaceSnapshotSHA256After  string `json:"workspace_snapshot_sha256_after"`
	EnvironmentSHA256             string `json:"environment_sha256"`
	ToolchainSHA256               string `json:"toolchain_sha256"`
	DependencyInventorySHA256     string `json:"dependency_inventory_sha256"`
	DependencyCount               int    `json:"dependency_count"`
	TargetInventorySHA256         string `json:"target_inventory_sha256"`
	TargetCount                   int    `json:"target_count"`
	ExitCode                      int    `json:"exit_code"`
}
