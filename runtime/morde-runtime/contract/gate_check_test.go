package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestProjectGatePreflightBindsOperationCandidateAndExecutionInputs(t *testing.T) {
	const (
		taskID     = "t1234567"
		workspace  = "w1234567"
		parentID   = "o1234567"
		viewID     = "v1234567890123456789012345678901234567890123456789012345678901234"
		snapshot   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		contentSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	commandSHA := sha256.Sum256([]byte(ProjectGateCommand("build")))
	receipt := ProjectGatePreflightReceipt{
		Version: 1, Kind: "build", RunnerContract: ProjectGateGoBuildRunner,
		OperationID: ProjectGatePreflightOperationID(taskID, parentID, "build", snapshot), ParentOperationID: parentID,
		TaskID: taskID, WorkspaceID: workspace, WorkspaceDirectory: taskID + "/" + viewID,
		BindingVersion: 1, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 4,
		WorkingDirectory: "server", CommandSHA256: hex.EncodeToString(commandSHA[:]),
		DefinitionPath: "server/Makefile", DefinitionSHA256: contentSHA,
		ModuleDefinitionSHA256: contentSHA, ModuleLockSHA256: contentSHA,
		WorkspaceSnapshotSHA256: snapshot, EnvironmentSHA256: contentSHA, ToolchainSHA256: contentSHA,
		CGOToolchainSHA256: contentSHA, DependencyInventorySHA256: contentSHA, DependencyCount: 53,
		TargetInventorySHA256: contentSHA, TargetCount: 48,
	}
	digest, err := ProjectGatePreflightSHA256(receipt)
	if err != nil {
		t.Fatal(err)
	}
	receipt.PreflightSHA256 = digest
	if !ValidProjectGatePreflightReceipt(receipt) {
		t.Fatal("valid preflight rejected")
	}
	preflight := ProjectGateCheck{Version: 2, Kind: "build", Phase: "preflight", ParentOperationID: parentID,
		WorkingDirectory: "server", WorkspaceSnapshotSHA256: snapshot}
	preflightID := receipt.OperationID
	if !ValidProjectGateCheck(preflight) || !ProjectGateCheckMatchesOperation(preflight, taskID, preflightID, workspace, 1, viewID, 4) {
		t.Fatal("valid preflight operation was rejected")
	}
	execute := preflight
	execute.Phase, execute.Preflight = "execute", &receipt
	if !ValidProjectGateCheck(execute) || !ProjectGateCheckMatchesOperation(execute, taskID, parentID, workspace, 1, viewID, 4) {
		t.Fatal("valid execute operation was rejected")
	}
	if ProjectGateCheckMatchesOperation(execute, taskID, preflightID, workspace, 1, viewID, 4) {
		t.Fatal("execution reused the read-only preflight operation id")
	}

	for name, mutate := range map[string]func(*ProjectGatePreflightReceipt){
		"module content changed": func(r *ProjectGatePreflightReceipt) { r.ModuleLockSHA256 = strings.Repeat("c", 64) },
		"toolchain changed":      func(r *ProjectGatePreflightReceipt) { r.ToolchainSHA256 = strings.Repeat("c", 64) },
		"target scope changed":   func(r *ProjectGatePreflightReceipt) { r.TargetInventorySHA256 = strings.Repeat("c", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := receipt
			mutate(&changed)
			bad := execute
			bad.Preflight = &changed
			if ValidProjectGateCheck(bad) {
				t.Fatal("tampered preflight accepted")
			}
		})
	}
	changedCandidate := execute
	changedCandidate.WorkspaceSnapshotSHA256 = strings.Repeat("d", 64)
	if ValidProjectGateCheck(changedCandidate) {
		t.Fatal("preflight reused against a different candidate")
	}
}

func TestProjectGatePreflightOperationIDIsStableAndDistinct(t *testing.T) {
	one := ProjectGatePreflightOperationID("t1234567", "o1234567", "build", strings.Repeat("a", 64))
	if one != ProjectGatePreflightOperationID("t1234567", "o1234567", "build", strings.Repeat("a", 64)) ||
		one == "o1234567" || len(one) != 8 || one[0] != 'o' {
		t.Fatalf("unexpected preflight operation ID %q", one)
	}
	if one == ProjectGatePreflightOperationID("t1234567", "o1234567", "build", strings.Repeat("b", 64)) {
		t.Fatal("candidate change retained the preflight operation ID")
	}
}

func TestTypecheckPreflightRequiresDependencyFileEvidence(t *testing.T) {
	const taskID, workspace, parentID, viewID = "t1234567", "w1234567", "o1234567", "v1234567890123456789012345678901234567890123456789012345678901234"
	const snapshot = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const contentSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	commandSHA := sha256.Sum256([]byte(ProjectGateCommand("typecheck")))
	newReceipt := func() ProjectGatePreflightReceipt {
		return ProjectGatePreflightReceipt{
			Version: 1, Kind: "typecheck", RunnerContract: ProjectGateTypeScriptRunner,
			OperationID: ProjectGatePreflightOperationID(taskID, parentID, "typecheck", snapshot), ParentOperationID: parentID,
			TaskID: taskID, WorkspaceID: workspace, WorkspaceDirectory: taskID + "/" + viewID,
			BindingVersion: 1, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 4,
			WorkingDirectory: "web/portal", CommandSHA256: hex.EncodeToString(commandSHA[:]),
			DefinitionPath: "web/portal/package.json", DefinitionSHA256: contentSHA,
			DependencyLockSHA256: contentSHA, WorkspaceSnapshotSHA256: snapshot,
			EnvironmentSHA256: contentSHA, ToolchainSHA256: contentSHA,
			DependencyInventorySHA256: contentSHA, DependencyCount: 12,
			DependencyInputInventorySHA256: contentSHA, DependencyInputCount: 3,
			TargetInventorySHA256: contentSHA, TargetCount: 4,
		}
	}
	seal := func(receipt ProjectGatePreflightReceipt) ProjectGatePreflightReceipt {
		t.Helper()
		digest, err := ProjectGatePreflightSHA256(receipt)
		if err != nil {
			t.Fatal(err)
		}
		receipt.PreflightSHA256 = digest
		return receipt
	}
	if receipt := seal(newReceipt()); !ValidProjectGatePreflightReceipt(receipt) {
		t.Fatal("valid typecheck preflight rejected")
	}
	missing := newReceipt()
	missing.DependencyInputInventorySHA256 = ""
	if ValidProjectGatePreflightReceipt(seal(missing)) {
		t.Fatal("typecheck preflight without dependency file evidence accepted")
	}
	negative := newReceipt()
	negative.DependencyInputCount = -1
	if ValidProjectGatePreflightReceipt(seal(negative)) {
		t.Fatal("typecheck preflight with a negative dependency file count accepted")
	}
}
