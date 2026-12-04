//go:build linux

package runtimeactions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"morde-runtime/contract"
)

func TestShellTimedOutTaskWorkspaceReturnsBindableFailure(t *testing.T) {
	if os.Getenv("MORDE_TEST_ISOLATED_SHELL") != "1" {
		t.Skip("requires an isolated Linux cgroup and bubblewrap environment")
	}
	workDir, err := os.MkdirTemp("", "morde-shell-timeout-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })
	if err := os.Chmod(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	handler, err := NewShellHandler(ShellOptions{DefaultWorkDir: workDir})
	if err != nil {
		t.Fatalf("initialize isolated shell: %v (category: %s)", err, ShellFailureCategoryOf(err))
	}
	t.Cleanup(func() { _ = handler.workspaceRoot.Close() })
	taskID, workspaceID := "q1234567", "w1234567"
	viewID := "v" + strings.Repeat("a", 64)
	viewPath := filepath.Join(workDir, ".morde-task-views", taskID, viewID)
	if err := os.MkdirAll(filepath.Dir(viewPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(viewPath, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(viewPath, int(handler.credential.Uid), int(handler.credential.Gid)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(viewPath, 0o770); err != nil {
		t.Fatal(err)
	}
	t.Run("ordinary_shell", func(t *testing.T) {
		request := contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID, BindingVersion: 3,
			WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 9, WorkspaceDirectory: taskID + "/" + viewID,
			OperationID: "o1234567", Capability: shellCapability, Action: shellAction,
			Arguments: json.RawMessage(`{"command":"sleep 5","timeout":1}`)}
		output, err := handler.Execute(context.Background(), request)
		if err != nil {
			t.Fatalf("execute timed-out command: %v", err)
		}
		var result shellTaskWorkspaceResult
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err)
		}
		t.Logf("synthetic_timeout_result=%s", output)
		if !result.TimedOut || result.ExitCode != 124 {
			t.Fatalf("timeout result is not a bindable failure: exit=%d timed_out=%t stderr=%q", result.ExitCode, result.TimedOut, result.Stderr)
		}
		if result.TaskID != taskID || result.WorkspaceID != workspaceID || result.BindingVersion != 3 ||
			result.WorkspaceViewID != viewID || result.WorkspaceCheckpointRevision == nil || *result.WorkspaceCheckpointRevision != 9 ||
			!validShellSHA256(result.WorkspaceSnapshotSHA256Before) || result.WorkspaceSnapshotSHA256Before != result.WorkspaceSnapshotSHA256After {
			t.Fatal("timeout result lost candidate identity")
		}
	})
	t.Run("trusted_go_stage", func(t *testing.T) {
		root, err := os.OpenRoot(viewPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		dir, err := root.Open(".")
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		const operationID = "o2345678"
		if err := handler.beginOperation(operationID); err != nil {
			t.Fatal(err)
		}
		defer handler.completeOperation(operationID)
		handler.goPath = "/usr/bin/sleep"
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		jail := filepath.Join("/home/gem/workspace", workspaceID)
		stage, err := handler.runTrustedGoStage(ctx, operationID, "execute-tests", []string{"5"}, dir, jail, jail, nil)
		if err != nil || !stage.timedOut || stage.exitCode != 124 || stage.clean {
			t.Fatalf("timed-out runner stage: exit=%d timed_out=%t clean=%t err=%v", stage.exitCode, stage.timedOut, stage.clean, err)
		}
	})
}
