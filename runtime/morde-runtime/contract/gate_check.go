package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

const (
	ProjectGateGoBuildRunner       = "go-build-isolated-v2"
	ProjectGateTypeScriptRunner    = "typescript-solution-builder-force-isolated-v2"
	ProjectGateGoLintRunner        = "golangci-lint-isolated-v2"
	ProjectGateSnapshotCapability  = "workspace.task_gate_snapshot.v2"
	ProjectGateGoLintEnvironment   = "morde.go-lint-gate-environment.v4\x00PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin\x00HOME=/home/gem\x00USER=gem\x00LOGNAME=gem\x00SHELL=/bin/bash\x00LANG=C.UTF-8\x00TERM=xterm-256color\x00TZ=Asia/Shanghai\x00PWD=authorized-gate-cwd\x00GOROOT=/usr/local/go\x00GOENV=off\x00GOWORK=off\x00GOTOOLCHAIN=local\x00GOPROXY=file:///tmp/morde-go-build-proxy\x00GOSUMDB=off\x00TMPDIR=/tmp/morde-go-lint-operation/tmp\x00XDG_CACHE_HOME=/tmp/morde-go-lint-operation/cache\x00GOLANGCI_LINT_CACHE=/tmp/morde-go-lint-operation/cache/golangci-lint\x00GOCACHE=/tmp/morde-go-lint-operation/cache/go-build\x00GOPATH=/tmp/morde-go-lint-operation/gopath\x00GOMODCACHE=/tmp/morde-go-lint-operation/gopath/pkg/mod\x00CGO_ENABLED=1\x00GOOS=runtime-default-linux\x00GOARCH=runtime-default\x00read-only-workspace\x00network-isolated"
	ProjectGateTypeScriptExecution = "TypeScript createSolutionBuilder(force=true, pretty=false)"
)

// ProjectGateTypeScriptEnvironmentSHA256 identifies the fixed sandbox and
// adapter policy, rather than claiming that an entire machine image is pinned.
func ProjectGateTypeScriptEnvironmentSHA256() string {
	digest := sha256.Sum256([]byte("morde.typescript-gate-environment.v2\x00" + ProjectGateTypeScriptRunner +
		"\x00HOME=/home/gem\x00PATH=/usr/bin:/bin\x00LANG=C.UTF-8\x00read-only-workspace\x00network-isolated"))
	return hex.EncodeToString(digest[:])
}

// ProjectGateGoBuildEnvironmentSHA256 identifies the no-network builder
// contract, including the candidate-verified local module proxy. It is not a
// claim that the compiler, operating system or dependencies came from a
// particular external publisher; those identities are separately attested.
func ProjectGateGoBuildEnvironmentSHA256() string {
	digest := sha256.New()
	writeTrustedGoField(digest, 'v', "morde.go-build-gate-environment.v3")
	writeTrustedGoField(digest, 'r', ProjectGateGoBuildRunner)
	for _, entry := range TrustedGoEnvironment() {
		value := entry.Value
		switch entry.Name {
		case "PWD":
			value = "authorized-gate-cwd"
		case "GOPROXY":
			value = "file:///tmp/morde-go-build-proxy"
		}
		writeTrustedGoField(digest, 'n', entry.Name)
		writeTrustedGoField(digest, 'v', value)
	}
	writeTrustedGoField(digest, 'n', "CGO_ENABLED")
	writeTrustedGoField(digest, 'v', "1")
	writeTrustedGoField(digest, 'n', "GOOS")
	writeTrustedGoField(digest, 'v', "runtime-default-linux")
	writeTrustedGoField(digest, 'n', "GOARCH")
	writeTrustedGoField(digest, 'v', "runtime-default")
	writeTrustedGoField(digest, 't', TrustedGoTelemetryMode)
	writeTrustedGoField(digest, 'p', "read-only-workspace;network-isolated;tmpfs")
	return hex.EncodeToString(digest.Sum(nil))
}

func ProjectGateGoLintEnvironmentSHA256() string {
	digest := sha256.Sum256([]byte(ProjectGateGoLintEnvironment))
	return hex.EncodeToString(digest[:])
}

// ProjectGatePreflightReceipt fixes the identity and scope that the trusted
// Runtime observed before it dispatches the project compiler. The following
// check request carries this receipt back to the Runtime, which rechecks every
// field before running the compiler. This is an execution-time binding, not a
// claim that a digest alone proves the provenance of a machine or dependency.
type ProjectGatePreflightReceipt struct {
	Version                        int    `json:"version"`
	Kind                           string `json:"kind"`
	RunnerContract                 string `json:"runner_contract"`
	OperationID                    string `json:"operation_id"`
	ParentOperationID              string `json:"parent_operation_id"`
	TaskID                         string `json:"task_id"`
	WorkspaceID                    string `json:"workspace_id"`
	WorkspaceDirectory             string `json:"workspace_directory"`
	BindingVersion                 int64  `json:"binding_version"`
	WorkspaceViewID                string `json:"workspace_view_id"`
	WorkspaceCheckpointRevision    int64  `json:"workspace_checkpoint_revision"`
	WorkingDirectory               string `json:"working_directory"`
	CommandSHA256                  string `json:"command_sha256"`
	DefinitionPath                 string `json:"definition_path"`
	DefinitionSHA256               string `json:"definition_sha256"`
	ConfigurationPath              string `json:"configuration_path,omitempty"`
	ConfigurationSHA256            string `json:"configuration_sha256,omitempty"`
	DependencyLockSHA256           string `json:"dependency_lock_sha256,omitempty"`
	ModuleDefinitionSHA256         string `json:"module_definition_sha256,omitempty"`
	ModuleLockSHA256               string `json:"module_lock_sha256,omitempty"`
	WorkspaceSnapshotSHA256        string `json:"workspace_snapshot_sha256"`
	EnvironmentSHA256              string `json:"environment_sha256"`
	ToolchainSHA256                string `json:"toolchain_sha256"`
	CGOToolchainSHA256             string `json:"cgo_toolchain_sha256,omitempty"`
	DependencyInventorySHA256      string `json:"dependency_inventory_sha256"`
	DependencyCount                int    `json:"dependency_count"`
	DependencyInputInventorySHA256 string `json:"dependency_input_inventory_sha256,omitempty"`
	DependencyInputCount           int    `json:"dependency_input_count,omitempty"`
	TargetInventorySHA256          string `json:"target_inventory_sha256"`
	TargetCount                    int    `json:"target_count"`
	PreflightSHA256                string `json:"preflight_sha256"`
}

// ProjectGatePreflightSHA256 returns the digest of all preflight facts except
// the digest field itself. Struct field order makes this serialization stable.
func ProjectGatePreflightSHA256(receipt ProjectGatePreflightReceipt) (string, error) {
	receipt.PreflightSHA256 = ""
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte("morde.project-gate-preflight.v1\x00"), encoded...))
	return hex.EncodeToString(digest[:]), nil
}

func ValidProjectGatePreflightReceipt(receipt ProjectGatePreflightReceipt) bool {
	if receipt.Version != 1 || !validProjectGateKind(receipt.Kind) ||
		receipt.Kind == "lint" && receipt.RunnerContract != ProjectGateGoLintRunner ||
		receipt.Kind == "build" && receipt.RunnerContract != ProjectGateGoBuildRunner ||
		receipt.Kind == "typecheck" && receipt.RunnerContract != ProjectGateTypeScriptRunner ||
		!validProjectGateOperationID(receipt.OperationID) || !validProjectGateOperationID(receipt.ParentOperationID) ||
		receipt.OperationID != ProjectGatePreflightOperationID(receipt.TaskID, receipt.ParentOperationID, receipt.Kind, receipt.WorkspaceSnapshotSHA256) ||
		receipt.TaskID == "" || receipt.WorkspaceID == "" ||
		receipt.WorkspaceDirectory == "" || receipt.BindingVersion < 1 || receipt.WorkspaceViewID == "" ||
		receipt.WorkspaceCheckpointRevision < 0 || !validProjectGatePath(receipt.WorkingDirectory, true) ||
		!validProjectGateDigest(receipt.CommandSHA256) || receipt.DefinitionPath == "" || !validProjectGateDigest(receipt.DefinitionSHA256) ||
		!validProjectGateDigest(receipt.WorkspaceSnapshotSHA256) || !validProjectGateDigest(receipt.EnvironmentSHA256) ||
		!validProjectGateDigest(receipt.ToolchainSHA256) || !validProjectGateDigest(receipt.DependencyInventorySHA256) ||
		receipt.DependencyCount < 1 || !validProjectGateDigest(receipt.TargetInventorySHA256) || receipt.TargetCount < 1 {
		return false
	}
	if receipt.Kind == "typecheck" && !validProjectGateDigest(receipt.DependencyLockSHA256) ||
		receipt.Kind != "typecheck" && receipt.DependencyLockSHA256 != "" {
		return false
	}
	if receipt.Kind == "typecheck" && (!validProjectGateDigest(receipt.DependencyInputInventorySHA256) || receipt.DependencyInputCount < 0) ||
		receipt.Kind != "typecheck" && (receipt.DependencyInputInventorySHA256 != "" || receipt.DependencyInputCount != 0) {
		return false
	}
	if receipt.Kind == "lint" && (receipt.ConfigurationPath == "" || !validProjectGatePath(receipt.ConfigurationPath, false) ||
		!validProjectGateDigest(receipt.ConfigurationSHA256)) || receipt.Kind != "lint" &&
		(receipt.ConfigurationPath != "" || receipt.ConfigurationSHA256 != "") {
		return false
	}
	if receipt.Kind == "build" || receipt.Kind == "lint" {
		if !validProjectGateDigest(receipt.ModuleDefinitionSHA256) || !validProjectGateDigest(receipt.ModuleLockSHA256) {
			return false
		}
	} else if receipt.ModuleDefinitionSHA256 != "" || receipt.ModuleLockSHA256 != "" {
		return false
	}
	if receipt.Kind == "build" && !validProjectGateDigest(receipt.CGOToolchainSHA256) ||
		receipt.Kind != "build" && receipt.CGOToolchainSHA256 != "" {
		return false
	}
	digest, err := ProjectGatePreflightSHA256(receipt)
	return err == nil && validProjectGateDigest(receipt.PreflightSHA256) && digest == receipt.PreflightSHA256
}

// ProjectGatePreflightOperationID returns a stable, operation-store-safe ID
// for the preflight paired with a durable task tool operation.
func ProjectGatePreflightOperationID(taskID, operationID, kind, snapshot string) string {
	seed := "morde.project-gate-preflight-operation.v1\x00" + taskID + "\x00" + operationID + "\x00" + kind + "\x00" + snapshot
	digest := sha256.Sum256([]byte(seed))
	value := uint64(0)
	for _, b := range digest[:8] {
		value = value<<8 | uint64(b)
	}
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	var suffix [7]byte
	for i := len(suffix) - 1; i >= 0; i-- {
		suffix[i] = alphabet[value%uint64(len(alphabet))]
		value /= uint64(len(alphabet))
	}
	result := "o" + string(suffix[:])
	if result == operationID {
		digest = sha256.Sum256(append(digest[:], 1))
		value = 0
		for _, b := range digest[:8] {
			value = value<<8 | uint64(b)
		}
		for i := len(suffix) - 1; i >= 0; i-- {
			suffix[i] = alphabet[value%uint64(len(alphabet))]
			value /= uint64(len(alphabet))
		}
		result = "o" + string(suffix[:])
	}
	return result
}

// ProjectGateCheck requests an isolated preflight or the following isolated
// equivalent of a plan-bound project check. It is separate from ordinary
// shell execution and cannot be supplied by a project script or model tool.
type ProjectGateCheck struct {
	Version                 int                          `json:"version"`
	Kind                    string                       `json:"kind"`
	Phase                   string                       `json:"phase"`
	ParentOperationID       string                       `json:"parent_operation_id"`
	WorkingDirectory        string                       `json:"working_directory"`
	WorkspaceSnapshotSHA256 string                       `json:"workspace_snapshot_sha256"`
	Preflight               *ProjectGatePreflightReceipt `json:"preflight,omitempty"`
}

func ValidProjectGateCheck(value ProjectGateCheck) bool {
	if value.Version != 2 || !validProjectGateKind(value.Kind) || !validProjectGateOperationID(value.ParentOperationID) ||
		!validProjectGatePath(value.WorkingDirectory, true) || len(value.WorkspaceSnapshotSHA256) != 64 ||
		strings.ToLower(value.WorkspaceSnapshotSHA256) != value.WorkspaceSnapshotSHA256 {
		return false
	}
	if _, err := hex.DecodeString(value.WorkspaceSnapshotSHA256); err != nil {
		return false
	}
	switch value.Phase {
	case "preflight":
		return value.Preflight == nil
	case "execute":
		if value.Preflight == nil || !ValidProjectGatePreflightReceipt(*value.Preflight) ||
			value.Preflight.ParentOperationID != value.ParentOperationID ||
			value.Preflight.Kind != value.Kind || value.Preflight.WorkingDirectory != value.WorkingDirectory ||
			value.Preflight.WorkspaceSnapshotSHA256 != value.WorkspaceSnapshotSHA256 {
			return false
		}
		commandSHA := sha256.Sum256([]byte(ProjectGateCommand(value.Kind)))
		return value.Preflight.CommandSHA256 == hex.EncodeToString(commandSHA[:])
	default:
		return false
	}
}

func ProjectGateCheckMatchesOperation(value ProjectGateCheck, taskID, operationID, workspaceID string,
	bindingVersion int64, viewID string, checkpoint int64) bool {
	if !ValidProjectGateCheck(value) || taskID == "" || workspaceID == "" || bindingVersion < 1 || viewID == "" || checkpoint < 0 {
		return false
	}
	preflightID := ProjectGatePreflightOperationID(taskID, value.ParentOperationID, value.Kind, value.WorkspaceSnapshotSHA256)
	switch value.Phase {
	case "preflight":
		return operationID == preflightID
	case "execute":
		p := value.Preflight
		return operationID == value.ParentOperationID && p != nil && p.OperationID == preflightID &&
			p.TaskID == taskID && p.ParentOperationID == value.ParentOperationID && p.WorkspaceID == workspaceID &&
			p.WorkspaceDirectory == taskID+"/"+viewID && p.BindingVersion == bindingVersion && p.WorkspaceViewID == viewID &&
			p.WorkspaceCheckpointRevision == checkpoint
	default:
		return false
	}
}

// ProjectGateReceipt is emitted only after the isolated Runtime has checked a
// project's gate definition, executed the actual compiler, and verified its
// source and toolchain inputs. Store must authenticate the enclosing operation
// and the published candidate before accepting it as evidence.
type ProjectGateReceipt struct {
	Version                        int                          `json:"version"`
	Kind                           string                       `json:"kind"`
	RunnerContract                 string                       `json:"runner_contract"`
	OperationID                    string                       `json:"operation_id"`
	TaskID                         string                       `json:"task_id"`
	WorkspaceID                    string                       `json:"workspace_id"`
	WorkspaceDirectory             string                       `json:"workspace_directory"`
	BindingVersion                 int64                        `json:"binding_version"`
	WorkspaceViewID                string                       `json:"workspace_view_id"`
	WorkspaceCheckpointRevision    int64                        `json:"workspace_checkpoint_revision"`
	WorkingDirectory               string                       `json:"working_directory"`
	CommandSHA256                  string                       `json:"command_sha256"`
	ExecutionCommand               string                       `json:"execution_command"`
	DefinitionPath                 string                       `json:"definition_path"`
	DefinitionSHA256               string                       `json:"definition_sha256"`
	ConfigurationPath              string                       `json:"configuration_path,omitempty"`
	ConfigurationSHA256            string                       `json:"configuration_sha256,omitempty"`
	DependencyLockSHA256           string                       `json:"dependency_lock_sha256,omitempty"`
	ModuleDefinitionSHA256         string                       `json:"module_definition_sha256,omitempty"`
	ModuleLockSHA256               string                       `json:"module_lock_sha256,omitempty"`
	WorkspaceSnapshotSHA256Before  string                       `json:"workspace_snapshot_sha256_before"`
	WorkspaceSnapshotSHA256After   string                       `json:"workspace_snapshot_sha256_after"`
	EnvironmentSHA256              string                       `json:"environment_sha256"`
	ToolchainSHA256                string                       `json:"toolchain_sha256"`
	CGOToolchainSHA256             string                       `json:"cgo_toolchain_sha256,omitempty"`
	DependencyInventorySHA256      string                       `json:"dependency_inventory_sha256"`
	DependencyCount                int                          `json:"dependency_count"`
	DependencyInputInventorySHA256 string                       `json:"dependency_input_inventory_sha256,omitempty"`
	DependencyInputCount           int                          `json:"dependency_input_count,omitempty"`
	TargetInventorySHA256          string                       `json:"target_inventory_sha256"`
	TargetCount                    int                          `json:"target_count"`
	ExitCode                       int                          `json:"exit_code"`
	Preflight                      *ProjectGatePreflightReceipt `json:"preflight,omitempty"`
}

func ProjectGateCommand(kind string) string {
	switch kind {
	case "build":
		return "go build ./..."
	case "typecheck":
		return "npm run typecheck"
	case "lint":
		return "make lint"
	default:
		return ""
	}
}

func validProjectGateKind(kind string) bool {
	return kind == "build" || kind == "typecheck" || kind == "lint"
}

func validProjectGateDigest(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validProjectGateOperationID(value string) bool {
	if len(value) != 8 || value[0] != 'o' {
		return false
	}
	for _, r := range value[1:] {
		if r < 'a' || r > 'z' {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}
