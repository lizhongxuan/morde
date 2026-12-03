//go:build linux

package runtimeactions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"morde-runtime/contract"
	"morde-runtime/runtimecore"
)

func TestCgroupPopulated(t *testing.T) {
	for _, test := range []struct {
		name      string
		content   string
		populated bool
		wantErr   bool
	}{
		{name: "empty", content: "populated 0\nfrozen 0\n"},
		{name: "live", content: "populated 1\nfrozen 0\n", populated: true},
		{name: "missing field", content: "frozen 0\n", wantErr: true},
		{name: "invalid value", content: "populated 2\n", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cgroup.events")
			if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := cgroupPopulated(path)
			if (err != nil) != test.wantErr || got != test.populated {
				t.Fatalf("cgroupPopulated()=(%v,%v), want (%v,error=%v)", got, err, test.populated, test.wantErr)
			}
		})
	}
}

func TestTrustedGoWaitsOnlyForNaturallyEmptyCgroup(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "events")
	next := filepath.Join(dir, "next")
	if err := os.WriteFile(events, []byte("populated 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("populated 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		changed <- os.Rename(next, events)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !waitForNaturalCgroupExit(ctx, events, time.Millisecond) {
		t.Fatal("a naturally emptied cgroup was not observed")
	}
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(events, []byte("populated 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	timed, cancelTimed := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelTimed()
	if waitForNaturalCgroupExit(timed, events, time.Millisecond) {
		t.Fatal("a still populated cgroup was treated as clean after timeout")
	}
	if waitForNaturalCgroupExit(ctx, filepath.Join(dir, "missing"), time.Millisecond) {
		t.Fatal("unreadable cgroup events were treated as clean")
	}
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := os.WriteFile(events, []byte("populated 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if waitForNaturalCgroupExit(cancelled, events, time.Millisecond) {
		t.Fatal("cancelled work was treated as clean")
	}
}

func TestTaskWorkspaceManifestSHA256IsStableAndTracksMutation(t *testing.T) {
	rootPath := t.TempDir()
	if err := os.Mkdir(filepath.Join(rootPath, "src"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootPath, "src", "main.go"), []byte("package main\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	first, err := taskWorkspaceManifestSHA256(context.Background(), root)
	if err != nil {
		t.Fatalf("first manifest digest: %v", err)
	}
	second, err := taskWorkspaceManifestSHA256(context.Background(), root)
	if err != nil {
		t.Fatalf("second manifest digest: %v", err)
	}
	if first == "" || first != second {
		t.Fatalf("stable Workspace digests differ: %q != %q", first, second)
	}
	if err := os.WriteFile(filepath.Join(rootPath, "src", "main.go"), []byte("package main\nfunc main() {}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	changed, err := taskWorkspaceManifestSHA256(context.Background(), root)
	if err != nil {
		t.Fatalf("changed manifest digest: %v", err)
	}
	if changed == first {
		t.Fatal("Workspace content mutation did not change the manifest digest")
	}
}

func TestTaskWorkspaceManifestSHA256FailsClosedOnSpecialFile(t *testing.T) {
	rootPath := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(rootPath, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if digest, err := taskWorkspaceManifestSHA256(context.Background(), root); err == nil || digest != "" {
		t.Fatalf("special file produced a manifest proof: digest=%q err=%v", digest, err)
	}
}

func TestTaskWorkspaceManifestSHA256FailsClosedOnScanError(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if digest, err := taskWorkspaceManifestSHA256(context.Background(), root); err == nil || digest != "" {
		t.Fatalf("closed root produced a manifest proof: digest=%q err=%v", digest, err)
	}
}

func TestShellTaskWorkspaceResultPreservesOutputAndSnapshotIdentity(t *testing.T) {
	revision := int64(0)
	result := shellTaskWorkspaceResult{
		ExitCode: 7, Stdout: "stdout", Stderr: "stderr", StdoutTruncated: true, StderrTruncated: false, TimedOut: true,
		TaskID: "q1234567", WorkspaceID: "w1234567", BindingVersion: 3, WorkspaceViewID: "v" + strings.Repeat("a", 64),
		WorkspaceCheckpointRevision:   &revision,
		WorkspaceManifestSHA256Before: strings.Repeat("b", 64), WorkspaceManifestSHA256After: strings.Repeat("c", 64),
		WorkspaceSnapshotSHA256Before: strings.Repeat("d", 64), WorkspaceSnapshotSHA256After: strings.Repeat("e", 64),
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"exit_code": float64(7), "stdout": "stdout", "stderr": "stderr", "stdout_truncated": true,
		"stderr_truncated": false, "timed_out": true, "task_id": "q1234567", "workspace_id": "w1234567",
		"binding_version": float64(3), "workspace_view_id": "v" + strings.Repeat("a", 64),
		"workspace_checkpoint_revision": float64(0), "workspace_manifest_sha256_before": strings.Repeat("b", 64),
		"workspace_manifest_sha256_after":  strings.Repeat("c", 64),
		"workspace_snapshot_sha256_before": strings.Repeat("d", 64),
		"workspace_snapshot_sha256_after":  strings.Repeat("e", 64),
	} {
		if got[key] != want {
			t.Errorf("result field %q = %#v, want %#v", key, got[key], want)
		}
	}
	legacyEncoded, err := json.Marshal(shellResult{ExitCode: 0, Stdout: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	var legacy map[string]any
	if err := json.Unmarshal(legacyEncoded, &legacy); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"task_id", "workspace_id", "binding_version", "workspace_view_id", "workspace_checkpoint_revision",
		"workspace_manifest_sha256_before", "workspace_manifest_sha256_after",
		"workspace_snapshot_sha256_before", "workspace_snapshot_sha256_after",
	} {
		if _, ok := legacy[key]; ok {
			t.Errorf("non-Task shell result unexpectedly includes %q", key)
		}
	}
}

func TestGoTestASTInventoryMatchesOneStructuredExecutionWithoutListingSideEffects(t *testing.T) {
	workspacePath := t.TempDir()
	packagePath := "example.test/pkg/one"
	noTestPackagePath := "example.test/pkg/empty"
	if err := os.MkdirAll(filepath.Join(workspacePath, "pkg", "one"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspacePath, "pkg", "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"pkg/one/one_test.go":      "package one\nimport \"testing\"\nfunc TestAlpha(t *testing.T) {}\n",
		"pkg/one/external_test.go": "package one_test\nimport check \"testing\"\nfunc TestExternal(t *check.T) {}\n",
	} {
		if err := os.WriteFile(filepath.Join(workspacePath, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(workspacePath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	listed := strings.Join([]string{
		`{"ImportPath":"` + packagePath + `","Dir":"` + filepath.Join("/workspace", "pkg/one") + `","Name":"one","TestGoFiles":["one_test.go"],"XTestGoFiles":["external_test.go"]}`,
		`{"ImportPath":"` + noTestPackagePath + `","Dir":"` + filepath.Join("/workspace", "pkg/empty") + `","Name":"empty"}`,
	}, "\n")
	source, _, _, ok := parseGoSourceInventory(listed, "/workspace", "/workspace")
	if !ok || len(source.all) != 2 || len(source.testBearing) != 1 {
		t.Fatalf("source inventory=(%+v,%v)", source, ok)
	}
	discovered, sourceDigest, sourceCount, ok := scanGoTestSourceFiles(root, source)
	if !ok || sourceDigest == "" || sourceCount != 2 || len(flattenGoTestInventory(discovered)) != 2 {
		t.Fatalf("AST inventory=(%v,%q,%d,%v)", discovered, sourceDigest, sourceCount, ok)
	}

	runEvents := []goTestEvent{
		{Action: "start", Package: packagePath},
		{Action: "run", Package: packagePath, Test: "TestAlpha"},
		{Action: "run", Package: packagePath, Test: "TestAlpha/sub"},
		{Action: "pass", Package: packagePath, Test: "TestAlpha/sub"},
		{Action: "pass", Package: packagePath, Test: "TestAlpha"},
		{Action: "run", Package: packagePath, Test: "TestExternal"},
		{Action: "pass", Package: packagePath, Test: "TestExternal"},
		{Action: "output", Package: packagePath, Output: "PASS\n"},
		{Action: "output", Package: packagePath, Output: "ok  \t" + packagePath + "\t0.001s\n"},
		{Action: "pass", Package: packagePath},
		{Action: "start", Package: noTestPackagePath},
		{Action: "output", Package: noTestPackagePath, Output: "? " + noTestPackagePath + " [no test files]\n"},
		{Action: "skip", Package: noTestPackagePath},
	}
	executed, executedPackages, stats, ok := parseGoTestRun(encodeGoTestEvents(t, runEvents), discovered, source)
	if !ok || stats.passed != 3 || stats.failed != 0 || stats.skipped != 0 ||
		stats.passedRoots != 2 || stats.failedRoots != 0 || stats.skippedRoots != 0 ||
		len(executedPackages) != 1 || !executedPackages[packagePath] {
		t.Fatalf("execution inventory=(%v,%v,%+v,%v)", executed, executedPackages, stats, ok)
	}
	if !sameStringSet(flattenGoTestInventory(discovered), flattenGoTestInventory(executed)) {
		t.Fatalf("discovered roots %v do not match executed roots %v", discovered, executed)
	}
}

func TestGoTestASTInventoryFailsClosedForUnsupportedDefinitions(t *testing.T) {
	for _, sourceText := range []string{
		"package pkg\nimport \"testing\"\nfunc TestAlpha() {}\n",
		"package pkg\nfunc ExampleAlpha() {}\n",
		"package pkg\nimport \"testing\"\nfunc TestMain(m *testing.M) {}\n",
	} {
		t.Run(strings.ReplaceAll(sourceText, "\n", "_"), func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "pkg_test.go"), []byte(sourceText), 0o600); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			inventory := goSourceInventory{
				all: map[string]goPackageInventory{"example.test/pkg": {
					importPath: "example.test/pkg", relativeDir: ".", testGoFiles: []string{"pkg_test.go"},
				}},
				testBearing: map[string]bool{"example.test/pkg": true},
			}
			if tests, _, _, ok := scanGoTestSourceFiles(root, inventory); ok {
				t.Fatalf("unsupported source unexpectedly produced inventory: %v", tests)
			}
		})
	}
}

func TestGoTestRunParserFailsClosedOnIncompleteOrSkippedEvents(t *testing.T) {
	packagePath := "example.test/pkg"
	source := goSourceInventory{
		all: map[string]goPackageInventory{packagePath: {
			importPath: packagePath, relativeDir: ".", testGoFiles: []string{"pkg_test.go"},
		}},
		testBearing: map[string]bool{packagePath: true},
	}
	discovered := map[string]map[string]bool{packagePath: {"TestAlpha": true}}
	for _, test := range []struct {
		name   string
		output string
	}{
		{name: "missing terminal", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath}, {Action: "run", Package: packagePath, Test: "TestAlpha"}, {Action: "pass", Package: packagePath},
		})},
		{name: "unknown event", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath}, {Action: "bogus", Package: packagePath},
		})},
		{name: "malformed trailing json", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath}, {Action: "run", Package: packagePath, Test: "TestAlpha"},
			{Action: "pass", Package: packagePath, Test: "TestAlpha"}, {Action: "pass", Package: packagePath},
		}) + `{"Action":`},
		{name: "test before package start", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "run", Package: packagePath, Test: "TestAlpha"},
		})},
		{name: "event after package terminal", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath}, {Action: "run", Package: packagePath, Test: "TestAlpha"},
			{Action: "pass", Package: packagePath, Test: "TestAlpha"}, {Action: "pass", Package: packagePath},
			{Action: "output", Package: packagePath, Output: "PASS\n"},
		})},
		{name: "duplicate package start", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath}, {Action: "start", Package: packagePath},
		})},
		{name: "build failure has no executed failing test", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath},
			{Action: "output", Package: packagePath, Output: "FAIL\t" + packagePath + "\t[build failed]\n"},
			{Action: "fail", Package: packagePath},
		})},
		{name: "failure summary cannot replace a test run", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath},
			{Action: "output", Package: packagePath, Output: "FAIL\t" + packagePath + "\t0.001s\n"},
			{Action: "fail", Package: packagePath},
		})},
		{name: "failure summary for another package", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath}, {Action: "run", Package: packagePath, Test: "TestAlpha"},
			{Action: "output", Package: packagePath, Test: "TestAlpha", Output: "assertion failed\n"},
			{Action: "fail", Package: packagePath, Test: "TestAlpha"},
			{Action: "output", Package: packagePath, Output: "FAIL\texample.test/other\t0.001s\n"},
			{Action: "fail", Package: packagePath},
		})},
		{name: "failure summary without duration", output: encodeGoTestEvents(t, []goTestEvent{
			{Action: "start", Package: packagePath}, {Action: "run", Package: packagePath, Test: "TestAlpha"},
			{Action: "output", Package: packagePath, Test: "TestAlpha", Output: "assertion failed\n"},
			{Action: "fail", Package: packagePath, Test: "TestAlpha"},
			{Action: "output", Package: packagePath, Output: "FAIL\t" + packagePath + "\tno-duration\n"},
			{Action: "fail", Package: packagePath},
		})},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, _, _, valid := parseGoTestRun(test.output, discovered, source); valid {
				t.Fatal("incomplete runner events produced a valid inventory")
			}
		})
	}

	skipEvents := []goTestEvent{
		{Action: "start", Package: packagePath},
		{Action: "run", Package: packagePath, Test: "TestAlpha"},
		{Action: "skip", Package: packagePath, Test: "TestAlpha"},
		{Action: "pass", Package: packagePath},
	}
	_, _, stats, valid := parseGoTestRun(encodeGoTestEvents(t, skipEvents), discovered, source)
	if !valid || stats.skipped != 1 {
		t.Fatalf("skip event parse=(%+v,%v), want one recorded skip", stats, valid)
	}
	subtestSkipEvents := []goTestEvent{
		{Action: "start", Package: packagePath},
		{Action: "run", Package: packagePath, Test: "TestAlpha"},
		{Action: "run", Package: packagePath, Test: "TestAlpha/subtest"},
		{Action: "skip", Package: packagePath, Test: "TestAlpha/subtest"},
		{Action: "pass", Package: packagePath, Test: "TestAlpha"},
		{Action: "output", Package: packagePath, Output: "PASS\n"},
		{Action: "pass", Package: packagePath},
	}
	_, _, stats, valid = parseGoTestRun(encodeGoTestEvents(t, subtestSkipEvents), discovered, source)
	if !valid || stats.skipped != 1 || stats.skippedRoots != 0 || stats.passed != 1 || stats.passedRoots != 1 {
		t.Fatalf("subtest skip parse=(%+v,%v), want skip event counted without a skipped root", stats, valid)
	}
}

func TestGoTestRunParserReturnsExactFailureRootsAndSignature(t *testing.T) {
	packagePath := "example.test/pkg"
	source := goSourceInventory{
		all: map[string]goPackageInventory{packagePath: {
			importPath: packagePath, relativeDir: ".", testGoFiles: []string{"pkg_test.go"},
		}},
		testBearing: map[string]bool{packagePath: true},
	}
	discovered := map[string]map[string]bool{packagePath: {"TestAlpha": true}}
	events := []goTestEvent{
		{Action: "start", Package: packagePath},
		{Action: "run", Package: packagePath, Test: "TestAlpha"},
		{Action: "output", Package: packagePath, Test: "TestAlpha", Output: "expected 1, got 2\n"},
		{Action: "fail", Package: packagePath, Test: "TestAlpha"},
		{Action: "output", Package: packagePath, Output: "FAIL\n"},
		{Action: "output", Package: packagePath, Output: "FAIL\t" + packagePath + "\t0.001s\n"},
		{Action: "fail", Package: packagePath},
	}
	output := encodeGoTestEvents(t, events)
	executed, packages, stats, valid := parseGoTestRun(output, discovered, source)
	if !valid || len(packages) != 1 || !packages[packagePath] ||
		!sameStringSet(flattenGoTestInventory(discovered), flattenGoTestInventory(executed)) ||
		stats.failedRoots != 1 || stats.passedRoots != 0 || stats.skippedRoots != 0 ||
		stats.failed != 1 || stats.passed != 0 || stats.skipped != 0 ||
		stats.failureSignatureSHA256 == "" || len(stats.failureSignatureSHA256) != sha256.Size*2 {
		t.Fatalf("failed test parse=(%v,%v,%+v,%v)", executed, packages, stats, valid)
	}
	_, _, replayed, valid := parseGoTestRun(output, discovered, source)
	if !valid || replayed.failureSignatureSHA256 != stats.failureSignatureSHA256 {
		t.Fatalf("identical failure output changed its signature: first=%+v replay=%+v valid=%v", stats, replayed, valid)
	}
	changed := encodeGoTestEvents(t, []goTestEvent{
		{Action: "start", Package: packagePath}, {Action: "run", Package: packagePath, Test: "TestAlpha"},
		{Action: "output", Package: packagePath, Test: "TestAlpha", Output: "expected 1, got 3\n"},
		{Action: "fail", Package: packagePath, Test: "TestAlpha"}, {Action: "output", Package: packagePath, Output: "FAIL\n"},
		{Action: "fail", Package: packagePath},
	})
	_, _, changedStats, valid := parseGoTestRun(changed, discovered, source)
	if !valid || changedStats.failureSignatureSHA256 == stats.failureSignatureSHA256 {
		t.Fatalf("changed assertion output did not change failure signature: first=%+v changed=%+v valid=%v", stats, changedStats, valid)
	}
}

func TestTrustedGoRunnerEnvironmentAndToolchainDigestsAreStable(t *testing.T) {
	version := "go version go1.25.3 linux/amd64"
	environment := contract.TrustedGoEnvironmentSHA256()
	toolchain := contract.TrustedGoToolchainSHA256(version)
	if len(environment) != sha256.Size*2 || len(toolchain) != sha256.Size*2 ||
		environment != contract.TrustedGoEnvironmentSHA256() || toolchain != contract.TrustedGoToolchainSHA256(version) ||
		toolchain == contract.TrustedGoToolchainSHA256("go version go1.25.4 linux/amd64") {
		t.Fatalf("runner identities are not stable or distinct: env=%q toolchain=%q", environment, toolchain)
	}
	var workEnvFound bool
	for _, entry := range contract.TrustedGoEnvironment() {
		if entry.Name == "GOWORK" && entry.Value == "off" {
			workEnvFound = true
		}
	}
	if !workEnvFound {
		t.Fatal("Trusted Go environment does not disable ambient go.work files")
	}
}

func TestParseRegressionTestPairCommandUsesNarrowTargetedWhitelist(t *testing.T) {
	for _, test := range []struct {
		command string
		valid   bool
	}{
		{command: "go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v .", valid: true},
		{command: "go test -vet=off -run '^TestPairCase$' -count=1 -v ./internal/app", valid: true},
		{command: "go test -run=^TestPairCase$ .", valid: true},
		{command: "go test ./pkg -run TestAgentFix", valid: true},
		{command: "go test -run TestAgentFix", valid: true},
		{command: `go test -run "^TestDoubleQuoted$" ./pkg`, valid: true},
		{command: `go test -run="^TestDoubleQuoted$" ./pkg`, valid: true},
		{command: "go test -count 1 -run=TestOtherFix -v ./internal/app", valid: true},
		{command: "go test ./..."},
		{command: "go test -run '^TestPairCase$' .", valid: true},
		{command: "go test -vet=all -run '^TestPairCase$' -count=1 -v ."},
		{command: "go test -vet=off -run 'TestPairCase' -count=1 -v .", valid: true},
		{command: "go test -vet=off -run '^TestPairCase$' -count=2 -v ."},
		{command: "go test -vet=off -run '^TestPairCase$' -count=1 -v .; echo unsafe"},
		{command: "go test -run TestPairCase ./../outside"},
		{command: "go test -run TestPairCase ./pkg;id"},
		{command: "go test -run TestPairCase -run TestOther ."},
		{command: "go test -run 'TestPairCase.*' ."},
		{command: `go test -run "^TestDoubleQuoted$|id$" .`},
	} {
		got, ok := parseRegressionTestPairCommand(test.command)
		if ok != test.valid {
			t.Fatalf("parseRegressionTestPairCommand(%q)=(%+v,%v), want valid=%v", test.command, got, ok, test.valid)
		}
		if ok && (got.spec.ScopeMode != "targeted" || got.spec.TestSelector == "" || got.spec.PackageSelector == "./..." ||
			got.vetOff != strings.Contains(test.command, "-vet=off") || !got.countOne ||
			got.verbose != strings.Contains(test.command, " -v ")) {
			t.Fatalf("pair command parsed to unexpected scope/options: %+v", got)
		}
	}
}

func TestRegressionPairRejectsAmbiguousUnanchoredTestSelection(t *testing.T) {
	tests := map[string]map[string]bool{"example/pkg": {"TestAgentFix": true, "TestAgentFixExtra": true, "TestOther": true}}
	if regressionPairSelectorMatchesOnlyTarget(tests, "TestAgentFix", "TestAgentFix") {
		t.Fatal("unanchored selector also matches a second test")
	}
	if !regressionPairSelectorMatchesOnlyTarget(tests, "^TestAgentFix$", "TestAgentFix") ||
		!regressionPairSelectorMatchesOnlyTarget(tests, "TestOther", "TestOther") ||
		regressionPairSelectorMatchesOnlyTarget(tests, "TestMissing", "TestMissing") {
		t.Fatal("pair selector did not bind exactly one discovered target")
	}
	selected := []string{"example/pkg\x00TestAgentFix"}
	if !sameGoTestSelectionAfterScan(selected, tests, "^TestAgentFix$") ||
		sameGoTestSelectionAfterScan(selected, tests, "^TestOther$") ||
		sameGoTestSelectionAfterScan(selected, tests, "") {
		t.Fatal("post-run inventory must compare only the selected test, without hiding actual inventory drift")
	}
}

func TestRegressionPairPreflightFallbackHonorsStop(t *testing.T) {
	handler := &ShellHandler{operations: map[string]operationRecord{
		"ready": {phase: operationRunning}, "stopped": {phase: operationStopRequested},
		"active": {phase: operationRunning, groupPath: "/active"},
	}}
	if !handler.prepareAfterRegressionPairPreflight("ready") || handler.operations["ready"].phase != operationPreparing {
		t.Fatal("completed preflight did not restore ordinary launch state")
	}
	if handler.prepareAfterRegressionPairPreflight("stopped") || handler.prepareAfterRegressionPairPreflight("active") ||
		handler.prepareAfterRegressionPairPreflight("missing") || handler.operations["stopped"].phase != operationStopRequested {
		t.Fatal("preflight fallback ignored a stop, active cgroup, or missing operation")
	}
}

func TestRegressionPairUsesBoundedDefaultTimeoutOnlyWhenOmitted(t *testing.T) {
	for _, entry := range []struct {
		name, arguments string
		max             time.Duration
		paired          bool
		want            time.Duration
	}{
		{name: "ordinary command keeps 30 seconds", arguments: `{"command":"go test -run TestFix"}`, max: maxShellTimeout, want: 30 * time.Second},
		{name: "authorized pair defaults to configured maximum", arguments: `{"command":"go test -run TestFix"}`, max: maxShellTimeout, paired: true, want: 5 * time.Minute},
		{name: "lower configured maximum bounds pair", arguments: `{"command":"go test -run TestFix"}`, max: 90 * time.Second, paired: true, want: 90 * time.Second},
		{name: "maximum below ordinary default is respected", arguments: `{"command":"go test -run TestFix"}`, max: 10 * time.Second, paired: true, want: 10 * time.Second},
		{name: "explicit short timeout is respected", arguments: `{"command":"go test -run TestFix","timeout":7}`, max: maxShellTimeout, paired: true, want: 7 * time.Second},
		{name: "explicit long timeout is respected", arguments: `{"command":"go test -run TestFix","timeout":60}`, max: maxShellTimeout, paired: true, want: 60 * time.Second},
	} {
		t.Run(entry.name, func(t *testing.T) {
			args, ordinary, err := parseShellArguments(json.RawMessage(entry.arguments), entry.max)
			if err != nil {
				t.Fatal(err)
			}
			if got := shellOperationTimeout(args, ordinary, entry.max, entry.paired); got != entry.want {
				t.Fatalf("effective timeout = %s, want %s", got, entry.want)
			}
		})
	}
	if _, _, err := parseShellArguments(json.RawMessage(`{"command":"go test -run TestFix","timeout":91}`), 90*time.Second); err == nil {
		t.Fatal("explicit timeout above the handler cap was accepted")
	}
}

func TestRegressionPairFallbackRetainsOriginalDeadline(t *testing.T) {
	started := time.Now().Add(-10 * time.Second)
	ctx, cancel := shellFallbackContext(context.Background(), started, 30*time.Second)
	deadline, ok := ctx.Deadline()
	cancel()
	if !ok || !deadline.Equal(started.Add(30*time.Second)) {
		t.Fatalf("fallback deadline = %v, want original start plus 30 seconds", deadline)
	}
	expired, cancelExpired := shellFallbackContext(context.Background(), time.Now().Add(-31*time.Second), 30*time.Second)
	defer cancelExpired()
	if !errors.Is(expired.Err(), context.DeadlineExceeded) {
		t.Fatal("expired preflight incorrectly reset the ordinary command timeout")
	}
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	stopped, cancelStopped := shellFallbackContext(parent, time.Now(), 30*time.Second)
	defer cancelStopped()
	if !errors.Is(stopped.Err(), context.Canceled) {
		t.Fatal("fallback ignored cancellation of the original operation")
	}
}

func TestRegressionPairTimeoutDoesNotReturnPartialReceipts(t *testing.T) {
	// Model a timeout after a candidate succeeded but baseline work or the
	// following snapshot check has exhausted the shared deadline.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	partial := json.RawMessage(`{"exit_code":0,"regression_test_pair_receipt":{"version":1}}`)
	encoded, err := regressionPairExecutionResult(expired, partial, ErrInvalidShellRequest)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		ExitCode int             `json:"exit_code"`
		TimedOut bool            `json:"timed_out"`
		Pair     json.RawMessage `json:"regression_test_pair_receipt"`
	}
	if err := json.Unmarshal(encoded, &result); err != nil || result.ExitCode != 124 || !result.TimedOut || len(result.Pair) != 0 {
		t.Fatalf("timed-out pair returned an invalid or partial result: %s, %v", encoded, err)
	}
	stopped, cancelStopped := context.WithCancel(context.Background())
	cancelStopped()
	if encoded, err := regressionPairExecutionResult(stopped, partial, nil); !errors.Is(err, ErrShellOperationCancelled) || encoded != nil {
		t.Fatalf("cancelled pair returned a result: %s, %v", encoded, err)
	}
	if encoded, err := regressionPairExecutionResult(context.Background(), nil, errRegressionPairUnavailable); !errors.Is(err, errRegressionPairUnavailable) || encoded != nil {
		t.Fatalf("preflight failure was not preserved for ordinary fallback: %s, %v", encoded, err)
	}
}

func TestRegressionPairFindsActualChangedTestDeclaration(t *testing.T) {
	candidatePath, baselinePath := t.TempDir(), t.TempDir()
	candidateBytes := []byte("package pkg\nimport \"testing\"\nfunc TestAgentFix(t *testing.T) { t.Error(\"new assertion\") }\nfunc TestOther(t *testing.T) {}\n")
	baselineBytes := []byte("package pkg\nimport \"testing\"\nfunc TestAgentFix(t *testing.T) { t.Error(\"old assertion\") }\n")
	if err := os.WriteFile(filepath.Join(candidatePath, "fix_test.go"), candidateBytes, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baselinePath, "old_test.go"), baselineBytes, 0o640); err != nil {
		t.Fatal(err)
	}
	candidateRoot, err := os.OpenRoot(candidatePath)
	if err != nil {
		t.Fatal(err)
	}
	defer candidateRoot.Close()
	baselineRoot, err := os.OpenRoot(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	defer baselineRoot.Close()
	candidate := goSourceInventory{all: map[string]goPackageInventory{"example/pkg": {importPath: "example/pkg", relativeDir: ".", testGoFiles: []string{"fix_test.go"}}}}
	baseline := goSourceInventory{all: map[string]goPackageInventory{"example/pkg": {importPath: "example/pkg", relativeDir: ".", testGoFiles: []string{"old_test.go"}}}}
	path, candidateDigest, found, ok := regressionPairTestDeclaration(candidateRoot, candidate, "TestAgentFix")
	_, baselineDigest, baselineFound, baselineOK := regressionPairTestDeclaration(baselineRoot, baseline, "TestAgentFix")
	if !ok || !found || !baselineOK || !baselineFound || path != "fix_test.go" || candidateDigest == baselineDigest {
		t.Fatalf("target test declaration identity invalid: path=%q candidate=%q baseline=%q found=%t/%t valid=%t/%t",
			path, candidateDigest, baselineDigest, found, baselineFound, ok, baselineOK)
	}
	_, _, missing, valid := regressionPairTestDeclaration(baselineRoot, baseline, "TestNewTarget")
	if !valid || missing {
		t.Fatal("new test was not identified as absent from the baseline")
	}
	if _, _, _, valid := regressionPairTestDeclaration(candidateRoot, candidate, "TestAgentFix;touch"); valid {
		t.Fatal("invalid target produced a test declaration identity")
	}
}

func TestBuildRegressionTestOverlayIsCandidateTestOnlyAndDigestStable(t *testing.T) {
	candidatePath, baselinePath := t.TempDir(), t.TempDir()
	for _, path := range []string{filepath.Join(candidatePath, "pkg"), filepath.Join(baselinePath, "pkg")} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	candidateBytes := []byte("package pkg\nfunc TestPairCase() {}\n")
	if err := os.WriteFile(filepath.Join(candidatePath, "pkg", "candidate_test.go"), candidateBytes, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baselinePath, "pkg", "baseline_test.go"), []byte("package pkg\nfunc TestOld() {}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	candidateRoot, err := os.OpenRoot(candidatePath)
	if err != nil {
		t.Fatal(err)
	}
	defer candidateRoot.Close()
	baselineRoot, err := os.OpenRoot(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	defer baselineRoot.Close()
	candidate := goSourceInventory{
		all:         map[string]goPackageInventory{"example.invalid/pkg": {importPath: "example.invalid/pkg", relativeDir: "pkg", goFiles: []string{"prod.go"}, testGoFiles: []string{"candidate_test.go"}}},
		testBearing: map[string]bool{"example.invalid/pkg": true},
	}
	baseline := goSourceInventory{
		all:         map[string]goPackageInventory{"example.invalid/pkg": {importPath: "example.invalid/pkg", relativeDir: "pkg", goFiles: []string{"prod.go"}, testGoFiles: []string{"baseline_test.go"}}},
		testBearing: map[string]bool{"example.invalid/pkg": true},
	}
	build, ok := buildRegressionTestOverlay(candidateRoot, baselineRoot, candidate, baseline, "/home/gem/workspace/wabc1234")
	if !ok || len(build.files) != 1 || len(build.files[0].Chunks) != 1 {
		t.Fatalf("buildRegressionTestOverlay=(%+v,%v), want one candidate test source", build, ok)
	}
	if build.files[0].Path != "pkg/candidate_test.go" || build.files[0].Package != "example.invalid/pkg" ||
		build.files[0].Kind != "test" || build.files[0].SizeBytes != int64(len(candidateBytes)) ||
		build.files[0].Chunks[0].SHA256 != build.files[0].SHA256 || build.files[0].Chunks[0].SizeBytes != build.files[0].SizeBytes {
		t.Fatalf("overlay source metadata mismatch: %+v", build.files[0])
	}
	if build.manifest.Replace["/home/gem/workspace/wabc1234/pkg/candidate_test.go"] != "/tmp/morde-regression-candidate/pkg/candidate_test.go" ||
		build.manifest.Replace["/home/gem/workspace/wabc1234/pkg/baseline_test.go"] != "" {
		t.Fatalf("overlay map does not replace candidate and remove baseline test files: %+v", build.manifest.Replace)
	}
	digestFiles := []regressionTestOverlayDigestFile{{
		Path: build.files[0].Path, Package: build.files[0].Package, Kind: build.files[0].Kind,
		SizeBytes: build.files[0].SizeBytes, Mode: build.files[0].Mode, SHA256: build.files[0].SHA256,
	}}
	digestJSON, err := json.Marshal(digestFiles)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(digestJSON)
	if build.digest != hex.EncodeToString(digest[:]) {
		t.Fatalf("overlay digest=%q, want canonical digest %x", build.digest, digest)
	}
}

func TestBuildRegressionTestOverlayRejectsUnlistedPathConflicts(t *testing.T) {
	candidatePath, baselinePath := t.TempDir(), t.TempDir()
	for _, path := range []string{filepath.Join(candidatePath, "pkg"), filepath.Join(baselinePath, "pkg")} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(candidatePath, "pkg", "new_test.go"), []byte("package pkg\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baselinePath, "pkg", "new_test.go"), []byte("package pkg\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	candidateRoot, err := os.OpenRoot(candidatePath)
	if err != nil {
		t.Fatal(err)
	}
	defer candidateRoot.Close()
	baselineRoot, err := os.OpenRoot(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	defer baselineRoot.Close()
	candidate := goSourceInventory{
		all:         map[string]goPackageInventory{"example.invalid/pkg": {importPath: "example.invalid/pkg", relativeDir: "pkg", testGoFiles: []string{"new_test.go"}}},
		testBearing: map[string]bool{"example.invalid/pkg": true},
	}
	baseline := goSourceInventory{
		all:         map[string]goPackageInventory{"example.invalid/pkg": {importPath: "example.invalid/pkg", relativeDir: "pkg"}},
		testBearing: map[string]bool{"example.invalid/pkg": true},
	}
	if build, ok := buildRegressionTestOverlay(candidateRoot, baselineRoot, candidate, baseline, "/home/gem/workspace/wabc1234"); ok || build.digest != "" {
		t.Fatalf("unlisted baseline path conflict produced an overlay: build=%+v ok=%v", build, ok)
	}
}

func TestRegressionPairRunnerReceiptsBindPostSnapshotsToBothViews(t *testing.T) {
	baselineSnapshot := strings.Repeat("a", 64)
	candidateSnapshot := strings.Repeat("b", 64)
	baseline := &shellRunnerCoverageReceipt{WorkspaceSnapshotSHA256Before: baselineSnapshot}
	candidate := &shellRunnerCoverageReceipt{WorkspaceSnapshotSHA256Before: candidateSnapshot}
	if !setRegressionTestPairRunnerPostSnapshots(candidate, baseline, candidateSnapshot, baselineSnapshot) {
		t.Fatal("valid post-run snapshots were not attached to both runner receipts")
	}
	if candidate.WorkspaceSnapshotSHA256After != candidateSnapshot || baseline.WorkspaceSnapshotSHA256After != baselineSnapshot {
		t.Fatalf("post-run identities candidate=%q baseline=%q; want %q and %q",
			candidate.WorkspaceSnapshotSHA256After, baseline.WorkspaceSnapshotSHA256After, candidateSnapshot, baselineSnapshot)
	}
	if setRegressionTestPairRunnerPostSnapshots(candidate, baseline, strings.Repeat("c", 64), baselineSnapshot) {
		t.Fatal("changed candidate snapshot was accepted as a complete pair receipt")
	}
}

func TestTrustedGoVersionRequiresAndReturnsCompleteOutput(t *testing.T) {
	version, ok := parseTrustedGoVersion("go version go1.25.3 linux/amd64\n", "", 0, false, false, true)
	if !ok || version != "go version go1.25.3 linux/amd64" {
		t.Fatalf("version=(%q,%v), want complete go version output", version, ok)
	}
	for _, stdout := range []string{
		"go1.25.3 linux/amd64\n",
		"go version go1.25.3 linux/amd64",
		"go version go1.25.3 linux/amd64\nextra\n",
	} {
		if version, ok := parseTrustedGoVersion(stdout, "", 0, false, false, true); ok {
			t.Fatalf("incomplete version output %q accepted as %q", stdout, version)
		}
	}
}

func TestTrustedGoStageKeepsVisibleAndParserCaptureLimitsSeparate(t *testing.T) {
	stage := newShellGoStageResult(4, 8)
	if _, err := stage.stdoutWriter().Write([]byte("123456")); err != nil {
		t.Fatal(err)
	}
	if got := stage.stdout.String(); got != "123456" || stage.stdout.truncated {
		t.Fatalf("parser capture=(%q,truncated=%v), want complete 6-byte capture", got, stage.stdout.truncated)
	}
	if got := stage.visibleStdout.String(); got != "1234" || !stage.visibleStdout.truncated {
		t.Fatalf("visible output=(%q,truncated=%v), want bounded 4-byte prefix", got, stage.visibleStdout.truncated)
	}
	stage.clean = true
	if !successfulTrustedGoStage(stage) {
		t.Fatal("user-visible truncation incorrectly invalidated complete internal parser capture")
	}

	truncatedCapture := newShellGoStageResult(4, 5)
	_, _ = truncatedCapture.stdoutWriter().Write([]byte("123456"))
	truncatedCapture.clean = true
	if successfulTrustedGoStage(truncatedCapture) {
		t.Fatal("internal parser capture truncation was treated as complete")
	}
}

func encodeGoTestEvents(t *testing.T, events []goTestEvent) string {
	t.Helper()
	lines := make([]string, 0, len(events))
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(encoded))
	}
	return strings.Join(lines, "\n") + "\n"
}

func TestCreateOperationGroupFailsClosedOnOrdinaryFilesystem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operation")
	if err := createOperationGroup(path); err == nil {
		t.Fatal("created an operation domain without cgroup v2 controls")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("partial operation domain remains after failure: %v", err)
	}
}

func TestWasKilledBySIGKILL(t *testing.T) {
	err := exec.Command("/bin/sh", "-c", "kill -KILL $$").Run()
	if !wasKilledBySIGKILL(err) {
		t.Fatalf("SIGKILL process error %v was not recognized", err)
	}
	if wasKilledBySIGKILL(errors.New("unrelated failure")) {
		t.Fatal("non-process error was treated as SIGKILL")
	}
}

func TestBubblewrapBaseArgumentsNeverExposeHostRoot(t *testing.T) {
	args, err := bubblewrapBaseArguments()
	if err != nil {
		t.Skipf("host does not have the Linux system layout required for a shell jail: %v", err)
	}
	for index, arg := range args {
		if arg == "--bind" || arg == "--ro-bind" {
			if index+2 >= len(args) {
				t.Fatalf("incomplete bind arguments: %v", args)
			}
			if args[index+1] == string(filepath.Separator) || args[index+2] == string(filepath.Separator) {
				t.Fatalf("bubblewrap configuration exposes the Host root: %v", args[index:index+3])
			}
			if arg == "--bind" {
				t.Fatalf("base filesystem configuration contains a writable bind: %v", args[index:index+3])
			}
		}
	}
	for _, flag := range []string{"--unshare-user", "--unshare-pid", "--unshare-net", "--disable-userns", "--cap-drop"} {
		if !containsArgument(args, flag) {
			t.Errorf("bubblewrap base arguments omit %q: %v", flag, args)
		}
	}
}

func TestBubblewrapWorkspaceBindUsesInheritedDirectoryDescriptor(t *testing.T) {
	workspace, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	command := (&ShellHandler{bwrapPath: "/usr/bin/bwrap"}).command(shellArguments{Command: "true"}, workspace, "/workspace", "/workspace/nested")
	if len(command.ExtraFiles) != 1 || command.ExtraFiles[0] != workspace {
		t.Fatalf("inherited descriptors=%v, want the verified Workspace directory", command.ExtraFiles)
	}
	bound, cwdSet := false, false
	for index, argument := range command.Args {
		if argument == "--bind" && index+2 < len(command.Args) && command.Args[index+1] == "/proc/self/fd/3" && command.Args[index+2] == "/workspace" {
			bound = true
		}
		if argument == "--chdir" && index+1 < len(command.Args) && command.Args[index+1] == "/workspace/nested" {
			cwdSet = true
		}
	}
	if !bound || !cwdSet {
		t.Fatalf("bubblewrap did not bind and chdir into the verified Workspace: %v", command.Args)
	}
}

func TestTrustedGoJailKeepsTempAndMemoryBounded(t *testing.T) {
	workspace, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	handler := &ShellHandler{bwrapPath: "/usr/bin/bwrap"}
	goArgs := handler.goCommand([]string{"test", "-count=1", "."}, workspace,
		"/home/gem/workspace/wabc1234", "/home/gem/workspace/wabc1234").Args
	shellArgs := handler.command(shellArguments{Command: "true"}, workspace,
		"/home/gem/workspace/wabc1234", "/home/gem/workspace/wabc1234").Args
	hasTmpSize := func(args []string, size int) bool {
		for index := 0; index+3 < len(args); index++ {
			if args[index] == "--size" && args[index+1] == strconv.Itoa(size) && args[index+2] == "--tmpfs" && args[index+3] == "/tmp" {
				return true
			}
		}
		return false
	}
	if maxTrustedGoTempBytes > maxMemoryPerAction || !hasTmpSize(goArgs, maxTrustedGoTempBytes) || !hasTmpSize(shellArgs, maxTempBytes) {
		t.Fatalf("unexpected bounded temporary storage: go=%v shell=%v", goArgs, shellArgs)
	}
}

func TestShellPathIncludesVerifiedGoToolchainForFallback(t *testing.T) {
	workspace, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	for _, entry := range []struct {
		goPath  string
		include bool
	}{
		{goPath: "/usr/local/go/bin/go", include: true},
		{goPath: "/usr/bin/go", include: false},
		{include: false},
	} {
		handler := &ShellHandler{bwrapPath: "/usr/bin/bwrap", goPath: entry.goPath}
		command := handler.command(shellArguments{Command: "go version"}, workspace,
			"/home/gem/workspace/wabc1234", "/home/gem/workspace/wabc1234")
		found := false
		for i := 0; i+2 < len(command.Args); i++ {
			if command.Args[i] == "--setenv" && command.Args[i+1] == "PATH" {
				found = strings.HasPrefix(command.Args[i+2], "/usr/local/go/bin:")
			}
		}
		if found != entry.include {
			t.Fatalf("Go path %q included in shell PATH=%t, want %t", entry.goPath, found, entry.include)
		}
	}
}

func TestTrustedGoJailUsesPrivateReadOnlyTelemetryOffMode(t *testing.T) {
	workspace, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	mode, err := openTrustedGoTelemetryMode()
	if err != nil {
		t.Fatal(err)
	}
	defer mode.Close()
	handler := &ShellHandler{bwrapPath: "/usr/bin/bwrap"}
	for _, entry := range []struct {
		name    string
		overlay *regressionTestOverlayMount
		wantFD  string
	}{
		{name: "candidate", wantFD: "4"},
		{name: "baseline overlay", overlay: &regressionTestOverlayMount{candidateDir: workspace, overlayDir: workspace}, wantFD: "6"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			command := handler.goCommandWithRegressionOverlay([]string{"env", "GOTELEMETRY"}, workspace,
				"/home/gem/workspace/wabc1234", "/home/gem/workspace/wabc1234", entry.overlay, mode)
			foundMode, foundPrivateConfig := false, false
			for i := 0; i+2 < len(command.Args); i++ {
				foundMode = foundMode || command.Args[i] == "--ro-bind-data" && command.Args[i+1] == entry.wantFD &&
					command.Args[i+2] == "/home/gem/.config/go/telemetry/mode"
				foundPrivateConfig = foundPrivateConfig || command.Args[i] == "--setenv" && command.Args[i+1] == "XDG_CONFIG_HOME" &&
					command.Args[i+2] == "/home/gem/.config"
			}
			if !foundMode || !foundPrivateConfig || command.ExtraFiles[len(command.ExtraFiles)-1] != mode {
				t.Fatalf("Go jail is missing its fixed read-only telemetry configuration: %v", command.Args)
			}
		})
	}
	contents, err := io.ReadAll(mode)
	if err != nil || string(contents) != "off\n" {
		t.Fatalf("Go telemetry mode contents = %q, %v", contents, err)
	}
}

func TestTrustedGoBaselineUsesReadOnlyBindAndRejectsWrites(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("read-only bubblewrap integration requires Runtime root privileges")
	}
	bwrap, err := findTrustedBubblewrap()
	if err != nil {
		t.Skipf("trusted bubblewrap is unavailable: %v", err)
	}
	bwrapBase, err := bubblewrapBaseArguments()
	if err != nil {
		t.Skipf("bubblewrap namespace is unavailable: %v", err)
	}
	setpriv, err := findTrustedSetpriv()
	if err != nil {
		t.Skipf("trusted setpriv is unavailable: %v", err)
	}
	credential, _, err := gemCredential()
	if err != nil {
		t.Skipf("gem credentials are unavailable: %v", err)
	}
	workspacePath := t.TempDir()
	if err := os.Chmod(workspacePath, 0o755); err != nil {
		t.Fatal(err)
	}
	workspace, err := os.Open(workspacePath)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	const jailWorkspace = "/home/gem/workspace/wabc1234"
	handler := &ShellHandler{bwrapPath: bwrap, bwrapBase: bwrapBase, setprivPath: setpriv, goPath: "/bin/sh"}
	run := func(argv ...string) ([]byte, error) {
		command := handler.goCommand(argv, workspace, jailWorkspace, jailWorkspace)
		command.SysProcAttr = &syscall.SysProcAttr{Credential: credential}
		return command.CombinedOutput()
	}
	if output, err := run("-c", "test -r /home/gem/workspace/wabc1234"); err != nil {
		t.Skipf("bubblewrap read-only probe is unavailable: %v: %s", err, output)
	}
	output, err := run("-c", "printf forbidden > /home/gem/workspace/wabc1234/forbidden.txt")
	if err == nil {
		t.Fatalf("write in baseline mount succeeded: %s", output)
	}
	if _, err := os.Lstat(filepath.Join(workspacePath, "forbidden.txt")); !os.IsNotExist(err) {
		t.Fatalf("read-only baseline write created a file: %v", err)
	}
}

func TestBaselineShellRejectsGenericCommands(t *testing.T) {
	viewID := "v" + strings.Repeat("a", 64)
	handler := &ShellHandler{maxTimeout: maxShellTimeout, outputLimit: defaultOutputLimit, operations: make(map[string]operationRecord)}
	arguments, err := json.Marshal(map[string]string{"command": "echo not trusted"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = handler.Execute(context.Background(), contract.ExecuteRequest{
		TaskID: "qabc1234", WorkspaceID: "wabc1234", BindingVersion: 1,
		WorkspaceViewID: viewID, WorkspaceDirectory: "qabc1234/" + viewID,
		WorkspaceViewRole: contract.WorkspaceViewRoleBaseline, WorkspaceViewSnapshotSHA256: strings.Repeat("b", 64),
		OperationID: "oabc1234", Capability: shellCapability, Action: shellAction, Arguments: arguments,
	})
	if !errors.Is(err, ErrInvalidShellRequest) {
		t.Fatalf("generic baseline command error = %v; want ErrInvalidShellRequest", err)
	}
}

func TestShellWorkspaceRootRejectsDirectoryReplacement(t *testing.T) {
	parentPath := t.TempDir()
	parent, err := os.OpenRoot(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	workspacePath := filepath.Join(parentPath, "w1234567")
	siblingPath := filepath.Join(parentPath, "wsibling")
	replacedPath := filepath.Join(parentPath, "replaced")
	for _, path := range []string{workspacePath, siblingPath} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := parent.Lstat("w1234567")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(workspacePath, replacedPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(siblingPath, workspacePath); err != nil {
		t.Fatal(err)
	}
	if _, err := openShellWorkspaceRoot(parent, "w1234567", expected); !errors.Is(err, ErrInvalidShellRequest) {
		t.Fatalf("opening replaced Workspace error=%v, want ErrInvalidShellRequest", err)
	}
}

func TestEnsureWorkspaceDirectoryChangesOwnershipThroughOpenedRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to assign the Workspace group")
	}
	parent, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	handler := &ShellHandler{workspaceRoot: parent, credential: &syscall.Credential{Uid: 1000, Gid: 1000}}
	workspace, err := handler.ensureWorkspaceDirectory("w1234567")
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	info, err := workspace.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 || stat.Gid != 1000 || info.Mode().Perm() != 0o770 || info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("Workspace ownership/mode=%v, want root:1000 2770", info)
	}
}

func TestAppendBubblewrapReadonlySystemPathRejectsRoot(t *testing.T) {
	if _, err := appendBubblewrapReadonlySystemPath(nil, string(filepath.Separator), "/host-root", true); err == nil {
		t.Fatal("accepted Host root as a system mount")
	}
}

func containsArgument(args []string, target string) bool {
	for _, arg := range args {
		if arg == target {
			return true
		}
	}
	return false
}

func TestGemCredentialClearsSupplementaryGroups(t *testing.T) {
	credential, err := gemCredentialFromIDs("1000", "1001")
	if err != nil {
		t.Fatal(err)
	}
	if credential.Uid != 1000 || credential.Gid != 1001 {
		t.Fatalf("credential IDs=(%d,%d), want (1000,1001)", credential.Uid, credential.Gid)
	}
	if credential.Groups == nil || len(credential.Groups) != 0 {
		t.Fatalf("supplementary groups=%v (nil=%v), want explicit empty slice", credential.Groups, credential.Groups == nil)
	}
	if credential.NoSetGroups {
		t.Fatal("NoSetGroups=true would preserve inherited supplementary groups")
	}
	for _, test := range [][2]string{{"0", "1001"}, {"1000", "0"}, {"bad", "1001"}} {
		if _, err := gemCredentialFromIDs(test[0], test[1]); err == nil {
			t.Errorf("gemCredentialFromIDs(%q,%q) accepted invalid or privileged IDs", test[0], test[1])
		}
	}
}

func TestStopBeforeExecuteConsumesTombstoneAndRejectsReplay(t *testing.T) {
	handler := stateTestHandler(t)
	const id = "oabc1234"
	if _, tracked := handler.requestStop(id); !tracked {
		t.Fatal("failed to retain Stop-before-Execute tombstone")
	}
	if err := handler.beginOperation(id); !errors.Is(err, ErrShellOperationCancelled) {
		t.Fatalf("Execute after Stop error=%v, want cancellation", err)
	}
	if got := handler.operations[id].phase; got != operationComplete {
		t.Fatalf("consumed tombstone phase=%v, want complete", got)
	}
	if err := handler.beginOperation(id); !errors.Is(err, runtimecore.ErrOperationConflict) {
		t.Fatalf("duplicate Execute error=%v, want operation conflict", err)
	}
}

func TestCompletedOperationIDRejectedOnReplay(t *testing.T) {
	handler := stateTestHandler(t)
	const id = "oabc1234"
	if err := handler.beginOperation(id); err != nil {
		t.Fatal(err)
	}
	handler.completeOperation(id)
	if err := handler.beginOperation(id); !errors.Is(err, runtimecore.ErrOperationConflict) {
		t.Fatalf("replayed completed ID error=%v, want operation conflict", err)
	}
}

func TestOperationLedgerCapacityFailsClosed(t *testing.T) {
	handler := stateTestHandler(t)
	for index := 0; index < maxTrackedOperations; index++ {
		handler.operations[strconv.Itoa(index)] = operationRecord{phase: operationComplete}
	}
	if err := handler.beginOperation("oabc1234"); !errors.Is(err, ErrProcessDomainUnavailable) {
		t.Fatalf("beginOperation at capacity error=%v, want fail-closed error", err)
	}
	if _, tracked := handler.requestStop("oabc1234"); tracked {
		t.Fatal("unknown Stop was retained after the bounded ledger filled")
	}
	if len(handler.operations) != maxTrackedOperations {
		t.Fatalf("ledger size=%d, want fixed cap %d", len(handler.operations), maxTrackedOperations)
	}
}

func TestConcurrentStopAndExecuteCannotLeaveOperationLaunchable(t *testing.T) {
	for iteration := 0; iteration < 100; iteration++ {
		handler := stateTestHandler(t)
		id := "oabc1234"
		start := make(chan struct{})
		var beginErr error
		var wait sync.WaitGroup
		wait.Add(2)
		go func() {
			defer wait.Done()
			<-start
			beginErr = handler.beginOperation(id)
		}()
		go func() {
			defer wait.Done()
			<-start
			handler.requestStop(id)
		}()
		close(start)
		wait.Wait()
		if beginErr != nil && !errors.Is(beginErr, ErrShellOperationCancelled) {
			t.Fatalf("beginOperation error=%v, want nil or cancellation", beginErr)
		}
		handler.mu.Lock()
		mayStart := handler.operationMayStartLocked(id)
		handler.mu.Unlock()
		if mayStart {
			t.Fatal("concurrent Stop left the operation launchable")
		}
	}
}

func TestStopDoesNotClaimVerificationWithoutCgroupProof(t *testing.T) {
	handler := &ShellHandler{
		basePath: t.TempDir(), pollInterval: time.Millisecond,
		operations: make(map[string]operationRecord),
	}
	result, err := handler.Stop(context.Background(), contract.Operation{
		OperationID: "oabc1234", Capability: shellCapability, Action: shellAction,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.VerifiedStopped || len(result.PendingIDs) != 1 || result.PendingIDs[0] != "oabc1234" {
		t.Fatalf("Stop result=%+v, want unverified pending operation", result)
	}
}

func stateTestHandler(t *testing.T) *ShellHandler {
	t.Helper()
	return &ShellHandler{basePath: t.TempDir(), operations: make(map[string]operationRecord)}
}
