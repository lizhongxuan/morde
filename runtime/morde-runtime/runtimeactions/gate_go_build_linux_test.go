//go:build linux

package runtimeactions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"morde-runtime/contract"
)

func gateGoBuildTestWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGateGoBuildInventory(t *testing.T) {
	workspace := t.TempDir()
	gateGoBuildTestWrite(t, filepath.Join(workspace, "project", "go.mod"), "module example.invalid/project\n")
	gateGoBuildTestWrite(t, filepath.Join(workspace, "project", "one.go"), "package project\n")
	gateGoBuildTestWrite(t, filepath.Join(workspace, "project", "two.go"), "package project\n")
	gateGoBuildTestWrite(t, filepath.Join(workspace, "project", "ignored.go"), "package project\nimport \"C\"\n")
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const jailWorkspace, jailCWD, goRoot = "/home/gem/workspace/w1", "/home/gem/workspace/w1/project", "/usr/local/go"
	valid := gateGoBuildListPackage{
		Dir: jailCWD, ImportPath: "example.invalid/project", Name: "project",
		GoFiles: []string{"one.go", "two.go"},
		Module:  &gateGoBuildModule{Path: "example.invalid/project", Main: true, Dir: jailCWD, GoMod: jailCWD + "/go.mod"},
	}
	encode := func(pkgs ...gateGoBuildListPackage) string {
		t.Helper()
		var content strings.Builder
		encoder := json.NewEncoder(&content)
		for _, pkg := range pkgs {
			if err := encoder.Encode(pkg); err != nil {
				t.Fatal(err)
			}
		}
		return content.String()
	}
	inventory, err := gateGoBuildInventoryFromList(root, encode(valid), jailWorkspace, jailCWD, goRoot)
	if err != nil || inventory.RootPackageCount != 1 || inventory.DependencyCount != 1 || len(inventory.RootPackagesSHA256) != 64 || len(inventory.DependenciesSHA256) != 64 {
		t.Fatalf("valid package inventory = %+v, %v", inventory, err)
	}
	reordered := valid
	reordered.GoFiles = []string{"two.go", "one.go"}
	if got, err := gateGoBuildInventoryFromList(root, encode(reordered), jailWorkspace, jailCWD, goRoot); err != nil || !reflect.DeepEqual(got, inventory) {
		t.Fatalf("file order changed the package inventory: %+v, %v", got, err)
	}
	for name, mutate := range map[string]func(*gateGoBuildListPackage){
		"dependency without roots": func(p *gateGoBuildListPackage) { p.DepOnly = true },
		"missing source":           func(p *gateGoBuildListPackage) { p.GoFiles = []string{"absent.go"} },
		"source outside package":   func(p *gateGoBuildListPackage) { p.GoFiles = []string{"../one.go"} },
		"no source":                func(p *gateGoBuildListPackage) { p.GoFiles = nil },
		"duplicate source":         func(p *gateGoBuildListPackage) { p.GoFiles = []string{"one.go", "one.go"} },
		"external module": func(p *gateGoBuildListPackage) {
			p.Module = &gateGoBuildModule{Path: "example.invalid/dep", Version: "v1.0.0", Dir: jailCWD, GoMod: jailCWD + "/go.mod"}
		},
		"external replacement": func(p *gateGoBuildListPackage) {
			p.Module = &gateGoBuildModule{Path: "example.invalid/dep", Replace: &gateGoBuildModule{Path: "example.invalid/dep", Version: "v1.0.0", Dir: jailCWD, GoMod: jailCWD + "/go.mod"}}
		},
		"outside workspace": func(p *gateGoBuildListPackage) { p.Dir = "/tmp/other" },
		"outside cwd":       func(p *gateGoBuildListPackage) { p.Dir = jailWorkspace },
		"cgo":               func(p *gateGoBuildListPackage) { p.CgoFiles = []string{"cgo.go"} },
		"ignored cgo":       func(p *gateGoBuildListPackage) { p.IgnoredGo = []string{"ignored.go"} },
		"C source":          func(p *gateGoBuildListPackage) { p.CFiles = []string{"native.c"} },
		"incomplete":        func(p *gateGoBuildListPackage) { p.Incomplete = true },
		"reported error":    func(p *gateGoBuildListPackage) { p.Error = json.RawMessage(`{"Err":"not found"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			pkg := valid
			mutate(&pkg)
			if got, err := gateGoBuildInventoryFromList(root, encode(pkg), jailWorkspace, jailCWD, goRoot); err == nil {
				t.Fatalf("unsupported inventory was accepted: %+v", got)
			}
		})
	}
	for name, output := range map[string]string{
		"empty":             "",
		"malformed":         `{`,
		"duplicate package": encode(valid, valid),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := gateGoBuildInventoryFromList(root, output, jailWorkspace, jailCWD, goRoot); err == nil {
				t.Fatal("invalid package list was accepted")
			}
		})
	}
	for _, tc := range []struct {
		name   string
		stderr string
		want   bool
	}{
		{name: "candidate compiler diagnostic", stderr: "# example.invalid/project\n./one.go:2:4: invalid expression\n", want: true},
		{name: "compiler unavailable", stderr: "go: error obtaining buildID for go tool compile: fork/exec: resource temporarily unavailable\n"},
		{name: "storage exhaustion", stderr: "# example.invalid/project\ncompile: no space left on device\n"},
		{name: "compiler internal error", stderr: "./one.go:2:4: internal compiler error: compiler fault\n"},
		{name: "mixed unknown failure", stderr: "# example.invalid/project\n./one.go:2:4: invalid expression\ncompile: signal: killed\n"},
		{name: "outside candidate", stderr: "/tmp/other.go:2:4: invalid expression\n"},
		{name: "nonexistent file", stderr: "./missing.go:2:4: invalid expression\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateGoBuildSourceFailure(root, jailWorkspace, jailCWD, tc.stderr); got != tc.want {
				t.Fatalf("source failure classification=%t want %t", got, tc.want)
			}
		})
	}
	vendor := filepath.Join(workspace, "project", "vendor")
	if err := os.Symlink("missing", vendor); err != nil {
		t.Fatal(err)
	}
	if _, err := gateGoBuildInventoryFromList(root, encode(valid), jailWorkspace, jailCWD, goRoot); err == nil {
		t.Fatal("vendored dependency symlink was accepted")
	}
	if err := os.Remove(vendor); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := gateGoBuildInventoryFromList(root, encode(valid), jailWorkspace, jailCWD, goRoot); err == nil {
		t.Fatal("workspace with an unbound VCS toolchain was accepted")
	}
}

func TestGateGoBuildCoverageComplete(t *testing.T) {
	for _, tc := range []struct {
		name        string
		extra       map[string]string
		directories []string
		link        bool
		want        bool
	}{
		{name: "all package directories", extra: map[string]string{"sub/sub.go": "package sub\n"}, directories: []string{"project", "project/sub"}, want: true},
		{name: "nested module", extra: map[string]string{"nested/go.mod": "module example.invalid/nested\n", "nested/bad.go": "package nested\n"}, directories: []string{"project", "project/nested"}},
		{name: "ignored hidden package", extra: map[string]string{".hidden/bad.go": "package hidden\n"}, directories: []string{"project"}},
		{name: "ignored underscore package", extra: map[string]string{"_hidden/bad.go": "package hidden\n"}, directories: []string{"project"}},
		{name: "ignored testdata package", extra: map[string]string{"testdata/bad.go": "package hidden\n"}, directories: []string{"project"}},
		{name: "other package missing from list", extra: map[string]string{"other/file.go": "package other\n"}, directories: []string{"project"}},
		{name: "non-Go ignored data", extra: map[string]string{"testdata/data.txt": "data"}, directories: []string{"project"}, want: true},
		{name: "directory symlink", directories: []string{"project"}, link: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			gateGoBuildTestWrite(t, filepath.Join(workspace, "project", "root.go"), "package project\n")
			for file, content := range tc.extra {
				gateGoBuildTestWrite(t, filepath.Join(workspace, "project", file), content)
			}
			if tc.link {
				if err := os.Symlink(".", filepath.Join(workspace, "project", "link")); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if got := gateGoBuildCoverageComplete(context.Background(), root, "project", tc.directories); got != tc.want {
				t.Fatalf("coverage complete=%t want %t", got, tc.want)
			}
		})
	}
}

func TestGateGoBuildToolchainFingerprint(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("toolchain trust requires a root-owned fixture")
	}
	base, err := os.MkdirTemp("/root", "morde-gate-toolchain-")
	if err != nil {
		t.Skipf("root-owned private fixture unavailable: %v", err)
	}
	defer os.RemoveAll(base)
	unsafeParent := filepath.Join(base, "unsafe")
	if err := os.Mkdir(unsafeParent, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeParent, 0o777); err != nil {
		t.Fatal(err)
	}
	unsafeRoot := filepath.Join(unsafeParent, "go")
	gateGoBuildTestWrite(t, filepath.Join(unsafeRoot, "bin", "go"), "go toolchain\n")
	if _, err := gateGoBuildToolchainSHA256(context.Background(), unsafeRoot); err == nil {
		t.Fatal("toolchain under a writable ancestor was accepted")
	}
	root := filepath.Join(base, "safe")
	file := filepath.Join(root, "bin", "go")
	gateGoBuildTestWrite(t, file, "go toolchain one\n")
	first, err := gateGoBuildToolchainSHA256(context.Background(), root)
	if err != nil || len(first) != 64 {
		t.Fatalf("fingerprint: %q, %v", first, err)
	}
	second, err := gateGoBuildToolchainSHA256(context.Background(), root)
	if err != nil || second != first {
		t.Fatalf("unchanged toolchain fingerprint: %q, %v", second, err)
	}
	gateGoBuildTestWrite(t, file, "go toolchain two\n")
	changed, err := gateGoBuildToolchainSHA256(context.Background(), root)
	if err != nil || changed == first {
		t.Fatalf("toolchain content change not captured: %q, %v", changed, err)
	}
	if err := os.Chmod(file, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := gateGoBuildToolchainSHA256(context.Background(), root); err == nil {
		t.Fatal("world-writable toolchain accepted")
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("bin/go", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := gateGoBuildToolchainSHA256(context.Background(), root); err == nil {
		t.Fatal("toolchain symlink accepted")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gateGoBuildToolchainSHA256(cancelled, root); err == nil {
		t.Fatal("cancelled fingerprint accepted")
	}
}

func TestGateGoBuildRejectsMismatchedWorkspace(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	other, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	handler := &ShellHandler{goPath: "/usr/local/go/bin/go"}
	result, err := handler.runGateGoBuild(context.Background(), "omismatch", root, other,
		"/home/gem/workspace/w1", "/home/gem/workspace/w1", strings.Repeat("a", 64))
	if err != nil || result.Executed || result.Verified {
		t.Fatalf("different candidate and mount were accepted: %+v, %v", result, err)
	}
}

func TestGateGoBuildRejectsGoWorkMarkers(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "project"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if !gateGoBuildNoWorkspaceMarkers(root, "project", "go.work") {
		t.Fatal("workspace without go.work rejected")
	}
	marker := filepath.Join(workspace, "go.work")
	gateGoBuildTestWrite(t, marker, "go 1.25\n")
	if gateGoBuildNoWorkspaceMarkers(root, "project", "go.work") {
		t.Fatal("ancestor go.work was accepted")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", marker); err != nil {
		t.Fatal(err)
	}
	if gateGoBuildNoWorkspaceMarkers(root, "project", "go.work") {
		t.Fatal("go.work symlink was accepted")
	}
}

func TestGateGoBuildExecuteProjectGate(t *testing.T) {
	if os.Getenv("MORDE_RUNTIME_GO_BUILD_INTEGRATION") != "1" {
		t.Skip("set MORDE_RUNTIME_GO_BUILD_INTEGRATION=1 in an isolated Linux runtime")
	}
	workDir, err := os.MkdirTemp("", "morde-gate-execute-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(workDir)
	if err := os.Chmod(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	handler, err := NewShellHandler(ShellOptions{DefaultWorkDir: workDir})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.workspaceRoot.Close()
	const taskID, workspaceID = "q1234567", "w1234567"
	viewID := "v" + strings.Repeat("a", 64)
	viewDir := filepath.Join(workDir, ".morde-task-views", taskID, viewID)
	project := filepath.Join(viewDir, "project")
	definition := "build:\n\tgo build ./...\n"
	gateGoBuildTestWrite(t, filepath.Join(project, "go.mod"), "module example.invalid/project\n\ngo 1.25\n")
	gateGoBuildTestWrite(t, filepath.Join(project, "Makefile"), definition)
	gateGoBuildTestWrite(t, filepath.Join(project, "value.go"), "package project\nfunc Value() int { return 1 }\n")
	if err := os.Chown(viewDir, int(handler.credential.Uid), int(handler.credential.Gid)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(viewDir, 0o770); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		root, err := os.OpenRoot(viewDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		value, err := taskWorkspaceSnapshotSHA256(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	arguments, err := json.Marshal(map[string]any{"command": "go build ./...", "cwd": filepath.Join(workDir, workspaceID, "project"), "timeout": 120})
	if err != nil {
		t.Fatal(err)
	}
	request := func(operationID, boundSnapshot string) contract.ExecuteRequest {
		return contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID, BindingVersion: 1,
			WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 1, WorkspaceDirectory: taskID + "/" + viewID,
			OperationID: operationID, LeaseVersion: 1, Capability: shellCapability, Action: shellAction,
			Arguments: arguments, ProjectGateCheck: &contract.ProjectGateCheck{Version: 1, Kind: "build", WorkingDirectory: "project", WorkspaceSnapshotSHA256: boundSnapshot}}
	}
	execute := func(operationID, boundSnapshot string) shellTaskWorkspaceResult {
		t.Helper()
		encoded, err := handler.Execute(context.Background(), request(operationID, boundSnapshot))
		if err != nil {
			t.Fatal(err)
		}
		var result shellTaskWorkspaceResult
		if err := json.Unmarshal(encoded, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := snapshot()
	result := execute("ogateok1", before)
	receipt := result.ProjectGateReceipt
	definitionHash := sha256.Sum256([]byte(definition))
	commandHash := sha256.Sum256([]byte("go build ./..."))
	if result.ExitCode != 0 || receipt == nil || receipt.Version != 1 || receipt.Kind != "build" || receipt.RunnerContract != contract.ProjectGateGoBuildRunner ||
		receipt.OperationID != "ogateok1" || receipt.TaskID != taskID || receipt.WorkspaceID != workspaceID ||
		receipt.WorkspaceDirectory != taskID+"/"+viewID || receipt.BindingVersion != 1 ||
		receipt.WorkspaceViewID != viewID || receipt.WorkspaceCheckpointRevision != 1 || receipt.WorkingDirectory != "project" ||
		receipt.DefinitionPath != "project/Makefile" || receipt.DefinitionSHA256 != hex.EncodeToString(definitionHash[:]) ||
		receipt.CommandSHA256 != hex.EncodeToString(commandHash[:]) || receipt.EnvironmentSHA256 != contract.TrustedGoEnvironmentSHA256() ||
		receipt.WorkspaceSnapshotSHA256Before != before || receipt.WorkspaceSnapshotSHA256After != before || receipt.ExitCode != 0 ||
		len(receipt.ToolchainSHA256) != 64 || len(receipt.TargetInventorySHA256) != 64 || len(receipt.DependencyInventorySHA256) != 64 ||
		receipt.TargetCount == 0 || receipt.DependencyCount == 0 {
		t.Fatalf("successful project gate result: %+v, receipt=%+v", result, receipt)
	}
	gateGoBuildTestWrite(t, filepath.Join(project, "value.go"), "package project\nfunc Value() int { return \"bad\" }\n")
	badSnapshot := snapshot()
	failed := execute("ogateer1", badSnapshot)
	if failed.ExitCode == 0 || failed.ProjectGateReceipt == nil || failed.ProjectGateReceipt.ExitCode != failed.ExitCode ||
		failed.ProjectGateReceipt.WorkspaceSnapshotSHA256Before != badSnapshot {
		t.Fatalf("compiler failure did not carry a bound failure receipt: %+v", failed)
	}
	if _, err := handler.Execute(context.Background(), request("ogatest1", strings.Repeat("b", 64))); !errors.Is(err, ErrInvalidShellRequest) {
		t.Fatalf("stale candidate snapshot: %v", err)
	}
	if err := os.Remove(filepath.Join(project, "value.go")); err != nil {
		t.Fatal(err)
	}
	ordinary := request("oordina1", snapshot())
	ordinary.ProjectGateCheck = nil
	encoded, err := handler.Execute(context.Background(), ordinary)
	if err != nil {
		t.Fatal(err)
	}
	var ordinaryResult shellTaskWorkspaceResult
	if err := json.Unmarshal(encoded, &ordinaryResult); err != nil {
		t.Fatal(err)
	}
	if ordinaryResult.ExitCode != 0 || ordinaryResult.ProjectGateReceipt != nil || !strings.Contains(ordinaryResult.Stderr, "matched no packages") {
		t.Fatalf("ordinary shell command did not retain Go's empty-project behavior: %+v", ordinaryResult)
	}
}

// This runs the actual read-only bubblewrap/cgroup runner in an isolated Linux
// image. The fixtures are synthetic and do not constitute a project receipt.
func TestGateGoBuildIsolatedRunner(t *testing.T) {
	if os.Getenv("MORDE_RUNTIME_GO_BUILD_INTEGRATION") != "1" {
		t.Skip("set MORDE_RUNTIME_GO_BUILD_INTEGRATION=1 in an isolated Linux runtime")
	}
	workDir, err := os.MkdirTemp("", "morde-gate-build-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(workDir)
	if err := os.Chmod(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	handler, err := NewShellHandler(ShellOptions{DefaultWorkDir: workDir})
	if err != nil {
		t.Fatal(err)
	}
	defer handler.workspaceRoot.Close()
	if handler.goPath != "/usr/local/go/bin/go" {
		t.Fatalf("test requires /usr/local/go/bin/go, got %q", handler.goPath)
	}
	for i, tc := range []struct {
		name           string
		goMod          string
		source         string
		extra          map[string]string
		workspaceExtra map[string]string
		definition     string
		verifyGoWork   bool
		verifyVendor   bool
		verifyScope    bool
		linkDirectory  bool
		wantRun        bool
		wantChecked    bool
		wantExit       int
	}{
		{name: "build success", source: "package project\nfunc Value() int { return 1 }\n", wantRun: true, wantChecked: true},
		{name: "main output stays temporary", source: "package main\nfunc main() {}\n", wantRun: true, wantChecked: true},
		{name: "compiler failure", source: "package project\nfunc Value() int { return \"wrong\" }\n", wantRun: true, wantChecked: true, wantExit: 1},
		{name: "broken unrelated library with main", source: "package main\nfunc main() {}\n", extra: map[string]string{"sub/sub.go": "package sub\nconst Value int = \"wrong\"\n"}, wantRun: true, wantChecked: true, wantExit: 1},
		{name: "local dependency inside candidate", goMod: "module example.invalid/project\n\ngo 1.25\n\nrequire example.invalid/dep v0.0.0\nreplace example.invalid/dep => ../dep\n", source: "package project\nimport \"example.invalid/dep\"\nconst Value=dep.Value\n", workspaceExtra: map[string]string{"dep/go.mod": "module example.invalid/dep\n\ngo 1.25\n", "dep/dep.go": "package dep\nconst Value=1\n"}, wantRun: true, wantChecked: true},
		{name: "go work overrides dependency", goMod: "module example.invalid/project\n\ngo 1.25\n\nrequire example.invalid/dep v0.0.0\nreplace example.invalid/dep => ../good\n", source: "package project\nimport \"example.invalid/dep\"\nfunc Value() int { return dep.Value }\n", workspaceExtra: map[string]string{"go.work": "go 1.25\n\nuse ./project\nreplace example.invalid/dep => ./bad\n", "good/go.mod": "module example.invalid/dep\n\ngo 1.25\n", "good/dep.go": "package dep\nconst Value=1\n", "bad/go.mod": "module example.invalid/dep\n\ngo 1.25\n", "bad/dep.go": "package dep\nconst Value=\"wrong\"\n"}, verifyGoWork: true},
		{name: "vendor overrides dependency", goMod: "module example.invalid/project\n\ngo 1.25\n\nrequire example.invalid/dep v0.0.0\nreplace example.invalid/dep => ../dep\n", source: "package project\nimport \"example.invalid/dep\"\nfunc Value() int { return dep.Value }\n", workspaceExtra: map[string]string{"dep/go.mod": "module example.invalid/dep\n\ngo 1.25\n", "dep/dep.go": "package dep\nconst Value=1\n"}, extra: map[string]string{"vendor/modules.txt": "# example.invalid/dep v0.0.0 => ../dep\n## explicit; go 1.25\nexample.invalid/dep\n# example.invalid/dep => ../dep\n", "vendor/example.invalid/dep/dep.go": "package dep\nconst Value=\"wrong\"\n"}, verifyVendor: true},
		{name: "ignored source packages", source: "package project\nconst Value=1\n", extra: map[string]string{"nested/go.mod": "module example.invalid/nested\n\ngo 1.25\n", "nested/bad.go": "package nested\nvar Broken int = \"wrong\"\n", "_hidden/bad.go": "package hidden\nvar Broken int = \"wrong\"\n", "testdata/bad.go": "package testdata\nvar Broken int = \"wrong\"\n"}, verifyScope: true},
		{name: "directory symlink", source: "package project\nconst Value=1\n", linkDirectory: true},
		{name: "empty module", source: ""},
		{name: "unavailable external dependency", goMod: "module example.invalid/project\n\ngo 1.25\n\nrequire example.invalid/unknown v1.0.0\n", source: "package project\nimport _ \"example.invalid/unknown\"\n"},
		{name: "cgo is unsupported", source: "package project\nimport \"C\"\n"},
		{name: "changed project definition", source: "package project\n", definition: "build:\n\tgo test ./...\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := filepath.Join(workDir, "case", string(rune('a'+i)))
			project := filepath.Join(workspace, "project")
			goMod := tc.goMod
			if goMod == "" {
				goMod = "module example.invalid/project\n\ngo 1.25\n"
			}
			gateGoBuildTestWrite(t, filepath.Join(project, "go.mod"), goMod)
			definition := tc.definition
			if definition == "" {
				definition = "build:\n\tgo build ./...\n"
			}
			gateGoBuildTestWrite(t, filepath.Join(project, "Makefile"), definition)
			if tc.source != "" {
				gateGoBuildTestWrite(t, filepath.Join(project, "value.go"), tc.source)
			}
			for path, content := range tc.extra {
				gateGoBuildTestWrite(t, filepath.Join(project, path), content)
			}
			for path, content := range tc.workspaceExtra {
				gateGoBuildTestWrite(t, filepath.Join(workspace, path), content)
			}
			if tc.linkDirectory {
				if err := os.Symlink("..", filepath.Join(project, "linked")); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			dir, err := root.Open(".")
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if tc.verifyGoWork {
				for _, probe := range []struct {
					work        string
					wantSuccess bool
				}{{work: "off", wantSuccess: true}, {work: "auto"}} {
					command := exec.CommandContext(ctx, "/usr/local/go/bin/go", "build", "./...")
					command.Dir = project
					command.Env = []string{"PATH=/usr/local/go/bin:/usr/bin:/bin", "HOME=/tmp", "GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=" + probe.work, "GOCACHE=" + filepath.Join(workDir, "probe-cache"), "GOPATH=" + filepath.Join(workDir, "probe-path"), "GOTELEMETRY=off"}
					output, err := command.CombinedOutput()
					if (err == nil) != probe.wantSuccess {
						t.Fatalf("GOWORK=%s real build success=%t, output=%s", probe.work, err == nil, output)
					}
				}
			}
			if tc.verifyVendor {
				for _, probe := range []struct {
					args        []string
					wantSuccess bool
				}{{args: []string{"build", "./..."}}, {args: []string{"build", "-mod=readonly", "./..."}, wantSuccess: true}} {
					command := exec.CommandContext(ctx, "/usr/local/go/bin/go", probe.args...)
					command.Dir = project
					command.Env = []string{"PATH=/usr/local/go/bin:/usr/bin:/bin", "HOME=/tmp", "GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off", "GOCACHE=" + filepath.Join(workDir, "probe-cache"), "GOPATH=" + filepath.Join(workDir, "probe-path"), "GOTELEMETRY=off"}
					output, err := command.CombinedOutput()
					if (err == nil) != probe.wantSuccess {
						t.Fatalf("go %s success=%t, output=%s", strings.Join(probe.args, " "), err == nil, output)
					}
				}
			}
			if tc.verifyScope {
				for _, probe := range []struct {
					directory   string
					args        []string
					wantSuccess bool
				}{
					{args: []string{"build", "-mod=readonly", "./..."}, wantSuccess: true},
					{directory: "nested", args: []string{"build", "./..."}},
					{args: []string{"build", "./_hidden"}},
					{args: []string{"build", "./testdata"}},
				} {
					command := exec.CommandContext(ctx, "/usr/local/go/bin/go", probe.args...)
					command.Dir = filepath.Join(project, probe.directory)
					command.Env = []string{"PATH=/usr/local/go/bin:/usr/bin:/bin", "HOME=/tmp", "GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off", "GOCACHE=" + filepath.Join(workDir, "probe-cache"), "GOPATH=" + filepath.Join(workDir, "probe-path"), "GOTELEMETRY=off"}
					output, err := command.CombinedOutput()
					if (err == nil) != probe.wantSuccess {
						t.Fatalf("go %s in %s success=%t, output=%s", strings.Join(probe.args, " "), probe.directory, err == nil, output)
					}
				}
			}
			snapshot, err := taskWorkspaceSnapshotSHA256(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			operationID := "obuild" + string(rune('a'+i))
			if err := handler.beginOperation(operationID); err != nil {
				t.Fatal(err)
			}
			defer handler.completeOperation(operationID)
			jail := "/home/gem/workspace/w1234567"
			got, err := handler.runGateGoBuild(ctx, operationID, root, dir, jail, jail+"/project", snapshot)
			if err != nil || got.Executed != tc.wantRun || got.Verified != tc.wantChecked || got.Executed && got.Build.exitCode != tc.wantExit {
				stderr := ""
				if got.Build.stderr != nil {
					stderr = got.Build.stderr.String()
				}
				t.Fatalf("actual execution: run=%t verified=%t exit=%d error=%v stderr=%s", got.Executed, got.Verified, got.Build.exitCode, err, stderr)
			}
			if got.Verified && (got.Inventory.RootPackageCount == 0 || got.Inventory.DependencyCount == 0 || len(got.ToolchainSHA256) != 64 ||
				len(got.DefinitionSHA256) != 64 || got.DefinitionPath != "project/Makefile" || got.ExecutionCommand == "") {
				t.Fatalf("verified result omitted its inputs: %+v", got)
			}
		})
	}
}
