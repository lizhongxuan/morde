//go:build linux

package runtimeactions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"morde-runtime/contract"
)

func TestShellJailIntegration(t *testing.T) {
	if os.Getenv("MORDE_RUNTIME_SHELL_INTEGRATION") != "1" {
		t.Skip("set MORDE_RUNTIME_SHELL_INTEGRATION=1 in the Linux Host image")
	}
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		t.Fatalf("unsupported integration architecture %q", runtime.GOARCH)
	}
	account, err := user.Lookup("gem")
	if err != nil {
		t.Fatal("Host image must provision the gem user before running the shell jail integration test")
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	workspaceID := "w1234567"
	workspaceRoot := filepath.Join(defaultShellWorkDir, workspaceID)
	if err := os.Mkdir(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(workspaceRoot)
	if err := os.Chown(workspaceRoot, int(uid), int(gid)); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(workspaceRoot, "morde-jail-probe")
	if err := os.WriteFile(marker, []byte("workspace-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(marker, int(uid), int(gid)); err != nil {
		t.Fatal(err)
	}
	handler, err := NewShellHandler(ShellOptions{})
	if err != nil {
		t.Fatalf("Host image did not pass the real shell jail startup probe: %v", err)
	}
	script := fmt.Sprintf(`set -eu
test "$(id -u)" = "%d"
test "$PWD" = "/home/gem/workspace/%s"
test "$(cat morde-jail-probe)" = workspace-only
test ! -r /run/morde-runtime/credential
test ! -e /var/lib/morde-runtime
test ! -e /root
test ! -e ../w7654321/secret
echo shell-jail-ok`, uid, workspaceID)
	arguments, err := json.Marshal(map[string]any{"command": script, "timeout": 10})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := handler.Execute(context.Background(), contract.ExecuteRequest{
		TaskID: "t1234567", WorkspaceID: workspaceID, WorkspaceDirectory: workspaceID,
		BindingVersion: 1, OperationID: "o1234567", LeaseVersion: 1,
		Capability: shellCapability, Action: shellAction, Arguments: arguments,
	})
	if err != nil {
		t.Fatalf("isolated shell execution failed: %v", err)
	}
	var result shellResult
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 || result.TimedOut || !strings.Contains(result.Stdout, "shell-jail-ok") {
		t.Fatalf("isolated shell result = %+v", result)
	}
}

// This opt-in exercise runs the real Linux jail and Go adapter on synthetic
// local data. It is not a real Issue, DSH task, or G13 acceptance run.
func TestRegressionPairRealRunnerIntegration(t *testing.T) {
	if os.Getenv("MORDE_RUNTIME_REGRESSION_PAIR_INTEGRATION") != "1" {
		t.Skip("set MORDE_RUNTIME_REGRESSION_PAIR_INTEGRATION=1 in an isolated Linux environment")
	}
	account, err := user.Lookup("gem")
	if err != nil {
		t.Fatal(err)
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	workDir, err := os.MkdirTemp("", "morde-regression-pair-integration-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(workDir)
	if err := os.Chmod(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const taskID, workspaceID = "q1234567", "w1234567"
	baselineViewID := "v" + strings.Repeat("a", 64)
	candidateViewID := "v" + strings.Repeat("b", 64)
	parentDir := filepath.Join(workDir, ".morde-task-views", taskID)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baselineDir, candidateDir := filepath.Join(parentDir, baselineViewID), filepath.Join(parentDir, candidateViewID)
	if err := os.Mkdir(baselineDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(candidateDir, 0o770); err != nil {
		t.Fatal(err)
	}
	write := func(dir, name, content string, owner int, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, owner, int(gid)); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	module := "module example.invalid/localpair\n\ngo 1.25\n"
	write(baselineDir, "go.mod", module, 0, 0o440)
	write(baselineDir, "value.go", "package localpair\nfunc Value() int { return 0 }\n", 0, 0o440)
	write(candidateDir, "go.mod", module, int(uid), 0o640)
	write(candidateDir, "value.go", "package localpair\nfunc Value() int { return 1 }\n", int(uid), 0o640)
	write(candidateDir, "regression_test.go", "package localpair\nimport (\"testing\"; \"os\")\nfunc TestAgentWroteFix(t *testing.T) { if err := os.WriteFile(\"/home/gem/.config/go/telemetry/mode\", []byte(\"on\"), 0600); err == nil { t.Fatal(\"telemetry mode was writable\") }; if got := Value(); got != 1 { t.Errorf(\"got %d, want 1\", got) } }\nfunc TestUnrelated(t *testing.T) {}\n", int(uid), 0o640)
	if err := os.Chown(baselineDir, 0, int(gid)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(baselineDir, 0o550); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(candidateDir, int(uid), int(gid)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(candidateDir, 0o770); err != nil {
		t.Fatal(err)
	}
	snapshot := func(path string) string {
		t.Helper()
		root, err := os.OpenRoot(path)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		digest, err := taskWorkspaceSnapshotSHA256(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	baselineSnapshot, candidateSnapshot := snapshot(baselineDir), snapshot(candidateDir)
	handler, err := NewShellHandler(ShellOptions{DefaultWorkDir: workDir})
	if err != nil {
		t.Fatalf("isolated shell startup: %v (category: %s)", err, ShellFailureCategoryOf(err))
	}
	defer handler.workspaceRoot.Close()
	if handler.goPath == "" {
		t.Fatal("trusted Go toolchain is unavailable")
	}
	func() {
		const operationID = "o8765432"
		if err := handler.beginOperation(operationID); err != nil {
			t.Fatal(err)
		}
		defer handler.completeOperation(operationID)
		root, err := os.OpenRoot(candidateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		dir, err := root.Open(".")
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		jail := filepath.Join("/home/gem/workspace", workspaceID)
		stage, err := handler.runTrustedGoStage(ctx, operationID, "telemetry-mode", []string{"env", "GOTELEMETRY"}, dir, jail, jail, nil)
		if err != nil || !successfulTrustedGoStage(stage) || stage.stdout.String() != "off\n" || stage.stderr.String() != "" {
			t.Fatalf("isolated Go telemetry is not disabled: error=%t clean=%t exit=%d mode=%q", err != nil, stage.clean, stage.exitCode, stage.stdout.String())
		}
	}()
	func() {
		arguments, err := json.Marshal(map[string]any{"command": "command -v go", "timeout": 10})
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := handler.Execute(context.Background(), contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID,
			BindingVersion: 1, WorkspaceViewID: candidateViewID, WorkspaceCheckpointRevision: 1,
			WorkspaceDirectory: taskID + "/" + candidateViewID, OperationID: "o9876543", LeaseVersion: 1,
			Capability: shellCapability, Action: shellAction, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		var result shellTaskWorkspaceResult
		if err := json.Unmarshal(encoded, &result); err != nil || result.ExitCode != 0 || result.TimedOut ||
			!strings.HasSuffix(strings.TrimSpace(result.Stdout), "/go") {
			t.Fatalf("ordinary shell cannot resolve the available Go toolchain: exit=%d timed_out=%t", result.ExitCode, result.TimedOut)
		}
	}()
	pair := &contract.RegressionTestPairRequest{BaselineViewID: baselineViewID, BaselineSnapshotSHA256: baselineSnapshot,
		PairingReceiptSHA256: strings.Repeat("c", 64), CandidateViewID: candidateViewID,
		CandidateCheckpointRevision: 1, CandidateSnapshotSHA256: candidateSnapshot}
	identity := &contract.RegressionTestPairIdentity{BaselineViewID: baselineViewID, BaselineSnapshotSHA256: baselineSnapshot,
		PairingReceiptSHA256: pair.PairingReceiptSHA256, BaselineCheckpointRevision: 0,
		CandidateViewID: candidateViewID, CandidateCheckpointRevision: 1, CandidateSnapshotSHA256: candidateSnapshot}
	arguments, err := json.Marshal(map[string]any{"command": "go test -run TestAgentWroteFix"})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := handler.Execute(context.Background(), contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID,
		BindingVersion: 1, WorkspaceViewID: candidateViewID, WorkspaceCheckpointRevision: 1,
		WorkspaceDirectory: taskID + "/" + candidateViewID, WorkspaceViewSnapshotSHA256: candidateSnapshot,
		OperationID: "o1234567", LeaseVersion: 1, Capability: shellCapability, Action: shellAction,
		Arguments: arguments, RegressionTestPair: pair, RegressionTestPairIdentity: identity})
	if err != nil {
		t.Fatalf("real regression pair execution: %v", err)
	}
	var result regressionTestPairWorkspaceResult
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	receipt := result.RegressionTestPairReceipt
	if result.ExitCode != 0 || result.TimedOut || receipt == nil || receipt.BaselineRunner == nil || receipt.CandidateRunner == nil ||
		receipt.BaselineRunner.ExitCode == 0 || receipt.BaselineRunner.FailedTestRootCount != 1 ||
		receipt.BaselineRunner.FailureSignatureSHA256 == "" || receipt.CandidateRunner.ExitCode != 0 ||
		receipt.CandidateRunner.PassedTestRootCount != 1 || receipt.TargetTestName != "TestAgentWroteFix" ||
		receipt.TargetTestPath != "regression_test.go" || receipt.BaselineSnapshotSHA256 != baselineSnapshot ||
		receipt.CandidateSnapshotSHA256 != candidateSnapshot || receipt.BaselineRunner.WorkspaceSnapshotSHA256After != baselineSnapshot ||
		receipt.CandidateRunner.WorkspaceSnapshotSHA256After != candidateSnapshot ||
		receipt.BaselineRunner.EnvironmentSHA256 != receipt.CandidateRunner.EnvironmentSHA256 ||
		receipt.BaselineRunner.ToolchainSHA256 != receipt.CandidateRunner.ToolchainSHA256 {
		// On failure, report only static stage outcomes from the same isolated
		// runner. In particular, do not substitute this diagnostic run for the
		// original execution or manufacture a missing receipt.
		const diagnosticID = "o7654321"
		if err := handler.beginOperation(diagnosticID); err == nil {
			defer handler.completeOperation(diagnosticID)
			root, openErr := os.OpenRoot(candidateDir)
			if openErr == nil {
				defer root.Close()
				dir, dirErr := root.Open(".")
				if dirErr == nil {
					defer dir.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
					defer cancel()
					jail := filepath.Join("/home/gem/workspace", workspaceID)
					var inventory goSourceInventory
					var selected map[string]map[string]bool
					for _, stage := range []struct {
						name string
						args []string
					}{
						{"version", []string{"version"}},
						{"packages", []string{"list", "-json", "."}},
						{"tests", []string{"test", "-json", "-count=1", "-run=^TestAgentWroteFix$", "."}},
					} {
						observed, stageErr := handler.runTrustedGoStage(ctx, diagnosticID, "diagnostic-"+stage.name, stage.args, dir, jail, jail, nil)
						valid := false
						if stageErr == nil {
							switch stage.name {
							case "version":
								_, valid = parseTrustedGoVersion(observed.stdout.String(), observed.stderr.String(), observed.exitCode, observed.stdoutTruncated, observed.stderrTruncated, observed.clean)
							case "packages":
								inventory, _, _, valid = parseGoSourceInventory(observed.stdout.String(), jail, jail)
								if valid {
									all, _, _, ok := scanGoTestSourceFiles(root, inventory)
									selected = selectGoTestRoot(all, "TestAgentWroteFix")
									valid = ok && len(flattenGoTestInventory(selected)) == 1
								}
							case "tests":
								_, _, _, valid = parseGoTestRun(observed.stdout.String(), selected, inventory)
							}
						}
						t.Logf("diagnostic %s: error=%t clean=%t exit=%d timed_out=%t output_truncated=%t parser_valid=%t",
							stage.name, stageErr != nil, observed.clean, observed.exitCode, observed.timedOut,
							observed.stdoutTruncated || observed.stderrTruncated, valid)
					}
				}
			}
		}
		t.Fatalf("real runner did not produce bound red/green facts: result=%+v pair=%+v", result.shellTaskWorkspaceResult, receipt)
	}
	if snapshot(baselineDir) != baselineSnapshot || snapshot(candidateDir) != candidateSnapshot {
		t.Fatal("real runner changed a read-only source snapshot")
	}
}
