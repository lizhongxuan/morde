package app

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

func TestFailedCheckPreservesSnapshotIdentityAfterRedaction(t *testing.T) {
	revision, checkpoint := int64(4), int64(9)
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567", CurrentRevision: &revision,
		WorkspaceCheckpointRevision: &checkpoint}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	requestDigest := sha256.Sum256([]byte("verification request"))
	snapshot := strings.Repeat("c", 64)
	output, err := json.Marshal(taskStepShellOutput{ExitCode: 1, TaskID: current.ID, WorkspaceID: current.WorkspaceID,
		BindingVersion: 3, WorkspaceViewID: "v" + strings.Repeat("a", 64), WorkspaceCheckpointRevision: &checkpoint,
		WorkspaceSnapshotSHA256Before: snapshot, WorkspaceSnapshotSHA256After: snapshot,
		Stdout: "private stdout", Stderr: "private stderr"})
	if err != nil {
		t.Fatal(err)
	}
	attested, ok := attestTaskValidationShellResult(current, 2, "verify", check, 3, requestDigest[:], string(output))
	if !ok {
		t.Fatal("complete failed result did not receive its check receipt")
	}
	redacted := safeCloudDSHToolFailureResult(runtimeToolShellExec, AgentToolResult{Status: AgentToolFailed, Output: attested})
	var saved taskStepShellOutput
	if err := decodeStrictRuntimeResult([]byte(redacted.Output), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.VerificationCheck == nil || saved.WorkspaceSnapshotSHA256Before != snapshot || saved.WorkspaceSnapshotSHA256After != snapshot {
		t.Fatalf("failure redaction removed check or candidate identity: %+v", saved)
	}
	if saved.Stdout != "" || saved.Stderr != "" {
		t.Fatal("failure redaction disclosed output")
	}
	again := safeCloudDSHToolFailureResult(runtimeToolShellExec, redacted)
	if again.Output != redacted.Output {
		t.Fatal("failure redaction changed the receipt when replayed")
	}
}

func TestTimedOutLinuxShellResultReachesFailedCheckReceipt(t *testing.T) {
	path := os.Getenv("MORDE_TEST_LINUX_TIMEOUT_RESULT")
	if path == "" {
		t.Skip("requires a result produced by the isolated Linux shell integration test")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mapping, ok := runtimeToolMappingByName(runtimeToolShellExec)
	if !ok {
		t.Fatal("shell tool mapping is unavailable")
	}
	result, err := mapRuntimeToolResult(mapping, runtimeclient.Operation{OperationID: "o1234567",
		Status: runtimeclient.OperationSucceeded, Result: raw}, nil)
	if err != nil || result.Status != AgentToolFailed {
		t.Fatalf("map timed-out shell result: status=%s err=%v", result.Status, err)
	}
	var shell taskStepShellOutput
	if err := decodeStrictRuntimeResult([]byte(result.Output), &shell); err != nil || !shell.TimedOut || shell.ExitCode != 124 {
		t.Fatalf("timeout result was rejected or lost: exit=%d timed_out=%t err=%v", shell.ExitCode, shell.TimedOut, err)
	}
	revision := int64(4)
	current := task.Task{ID: shell.TaskID, WorkspaceID: shell.WorkspaceID, CurrentRevision: &revision,
		WorkspaceCheckpointRevision: shell.WorkspaceCheckpointRevision}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckBuild, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "sleep 5", CoveragePaths: []string{"."}}
	digest := sha256.Sum256([]byte("synthetic timeout request"))
	attested, ok := attestTaskValidationShellResult(current, 2, "verify", check, shell.BindingVersion, digest[:], result.Output)
	if !ok {
		t.Fatal("Linux timeout did not receive a bound check receipt")
	}
	redacted := safeCloudDSHToolFailureResult(runtimeToolShellExec, AgentToolResult{Status: AgentToolFailed, Output: attested})
	var saved taskStepShellOutput
	if err := decodeStrictRuntimeResult([]byte(redacted.Output), &saved); err != nil || saved.VerificationCheck == nil ||
		!saved.TimedOut || saved.ExitCode != 124 || saved.WorkspaceSnapshotSHA256Before != shell.WorkspaceSnapshotSHA256Before ||
		saved.WorkspaceSnapshotSHA256After != shell.WorkspaceSnapshotSHA256After {
		t.Fatalf("timeout receipt lost failure or candidate identity: exit=%d timed_out=%t err=%v", saved.ExitCode, saved.TimedOut, err)
	}
}

func TestFailedCheckRedactionDoesNotCopyUnvalidatedSnapshotText(t *testing.T) {
	output, err := json.Marshal(taskStepShellOutput{ExitCode: 1,
		WorkspaceSnapshotSHA256Before: "untrusted sensitive text", WorkspaceSnapshotSHA256After: strings.Repeat("b", 64)})
	if err != nil {
		t.Fatal(err)
	}
	redacted := safeCloudDSHToolFailureResult(runtimeToolShellExec, AgentToolResult{Status: AgentToolFailed, Output: string(output)})
	var saved taskStepShellOutput
	if err := decodeStrictRuntimeResult([]byte(redacted.Output), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.WorkspaceSnapshotSHA256Before != "" || saved.WorkspaceSnapshotSHA256After != "" {
		t.Fatal("failure redaction copied unvalidated snapshot content")
	}
}
