//go:build linux

package runtimeactions

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
	inventory, err := gateGoBuildInventoryFromList(root, encode(valid), jailWorkspace, jailCWD, goRoot, nil, false)
	if err != nil || inventory.RootPackageCount != 1 || inventory.DependencyCount != 1 || len(inventory.RootPackagesSHA256) != 64 || len(inventory.DependenciesSHA256) != 64 {
		t.Fatalf("valid package inventory = %+v, %v", inventory, err)
	}
	reordered := valid
	reordered.GoFiles = []string{"two.go", "one.go"}
	if got, err := gateGoBuildInventoryFromList(root, encode(reordered), jailWorkspace, jailCWD, goRoot, nil, false); err != nil || !reflect.DeepEqual(got, inventory) {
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
			if got, err := gateGoBuildInventoryFromList(root, encode(pkg), jailWorkspace, jailCWD, goRoot, nil, false); err == nil {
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
			if _, err := gateGoBuildInventoryFromList(root, output, jailWorkspace, jailCWD, goRoot, nil, false); err == nil {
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
	if _, err := gateGoBuildInventoryFromList(root, encode(valid), jailWorkspace, jailCWD, goRoot, nil, false); err == nil {
		t.Fatal("vendored dependency symlink was accepted")
	}
	if err := os.Remove(vendor); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := gateGoBuildInventoryFromList(root, encode(valid), jailWorkspace, jailCWD, goRoot, nil, false); err == nil {
		t.Fatal("workspace with an unbound VCS toolchain was accepted")
	}
}

func TestGateGoBuildInventoryAuthenticatesExternalModuleAndCgo(t *testing.T) {
	workspace := t.TempDir()
	project := filepath.Join(workspace, "project")
	gateGoBuildTestWrite(t, filepath.Join(project, "go.mod"), "module example.invalid/project\n")
	gateGoBuildTestWrite(t, filepath.Join(project, "root.go"), "package project\n")
	gateGoBuildTestWrite(t, filepath.Join(project, "cgo.go"), "package project\nimport \"C\"\n")
	gateGoBuildTestWrite(t, filepath.Join(project, "native.c"), "int morde_value(void) { return 1; }\n")
	gateGoBuildTestWrite(t, filepath.Join(project, "native.h"), "int morde_value(void);\n")
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const jailWorkspace, jailCWD, goRoot = "/home/gem/workspace/w1", "/home/gem/workspace/w1/project", "/usr/local/go"
	const modulePath, version = "example.invalid/dep", "v1.2.3"
	escapedPath, err := gateGoBuildEscapeModulePath(modulePath)
	if err != nil {
		t.Fatal(err)
	}
	escapedVersion, err := gateGoBuildEscapeModuleVersion(version)
	if err != nil {
		t.Fatal(err)
	}
	moduleDir := filepath.Join(gateGoBuildJailModuleCache, filepath.FromSlash(escapedPath)+"@"+escapedVersion)
	module := gateGoBuildModule{Path: modulePath, Version: version, Dir: moduleDir, GoMod: filepath.Join(moduleDir, "go.mod")}
	rootPackage := gateGoBuildListPackage{Dir: jailCWD, ImportPath: "example.invalid/project", Name: "project",
		GoFiles: []string{"root.go"}, CgoFiles: []string{"cgo.go"}, CFiles: []string{"native.c"}, HFiles: []string{"native.h"},
		Module: &gateGoBuildModule{Path: "example.invalid/project", Main: true, Dir: jailCWD, GoMod: jailCWD + "/go.mod"}}
	dependency := gateGoBuildListPackage{Dir: moduleDir, ImportPath: modulePath + "/dep", Name: "dep", DepOnly: true,
		GoFiles: []string{"dep.go"}, Module: &module}
	plainRoot := rootPackage
	plainRoot.CgoFiles, plainRoot.CFiles, plainRoot.HFiles = nil, nil, nil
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
	modH1, zipH1 := "h1:"+base64.StdEncoding.EncodeToString(make([]byte, sha256.Size)), "h1:"+base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	verified := gateGoBuildModuleSum{Path: modulePath, Version: version, GoModH1: modH1, ZipH1: zipH1, ModVerified: true, ZipVerified: true}
	if _, err := gateGoBuildInventoryFromList(root, encode(plainRoot, dependency), jailWorkspace, jailCWD, goRoot,
		map[string]gateGoBuildModuleSum{modulePath + "\x00" + version: verified}, false); err != nil {
		t.Fatalf("authenticated external module without cgo accepted: %v", err)
	}
	if _, err := gateGoBuildInventoryFromList(root, encode(rootPackage), jailWorkspace, jailCWD, goRoot, nil, false); err == nil {
		t.Fatal("selected cgo package accepted without system toolchain inventory")
	}
	cgoInventory, err := gateGoBuildInventoryFromList(root, encode(rootPackage), jailWorkspace, jailCWD, goRoot, nil, true)
	if err != nil || cgoInventory.RootPackageCount != 1 || len(cgoInventory.DependenciesSHA256) != 64 {
		t.Fatalf("cgo package with toolchain inventory rejected: %+v, %v", cgoInventory, err)
	}
	verified.ZipVerified = false
	if _, err := gateGoBuildInventoryFromList(root, encode(plainRoot, dependency), jailWorkspace, jailCWD, goRoot,
		map[string]gateGoBuildModuleSum{modulePath + "\x00" + version: verified}, true); err == nil {
		t.Fatal("external module without a verified zip was accepted")
	}
}

func TestGateGoBuildStagesOnlyGoSumAuthenticatedModuleContents(t *testing.T) {
	const modulePath, version = "example.invalid/dep", "v1.2.3"
	workspace := t.TempDir()
	gateGoBuildTestWrite(t, filepath.Join(workspace, "project", "go.mod"), "module example.invalid/project\n")
	cache := t.TempDir()
	gateGoBuildTestWrite(t, filepath.Join(cache, "example.invalid", "dep", "@v", version+".mod"), "module example.invalid/dep\n")
	modBytes, err := os.ReadFile(filepath.Join(cache, "example.invalid", "dep", "@v", version+".mod"))
	if err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(cache, "example.invalid", "dep", "@v", version+".zip")
	writeZip := func(source string) {
		t.Helper()
		file, err := os.Create(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		writer := zip.NewWriter(file)
		entry, err := writer.Create(modulePath + "@" + version + "/dep.go")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, source); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	writeZip("package dep\nconst Value = 1\n")
	zipH1, _, _, err := gateGoBuildZipH1(context.Background(), zipPath, modulePath, version)
	if err != nil {
		t.Fatal(err)
	}
	modH1 := gateGoBuildModuleFileH1(modBytes)
	gateGoBuildTestWrite(t, filepath.Join(workspace, "project", "go.sum"), modulePath+" "+version+" "+zipH1+"\n"+
		modulePath+" "+version+"/go.mod "+modH1+"\n")
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	proxy, err := gateGoBuildPrepareModuleProxy(context.Background(), root, "project", cache)
	if err != nil {
		t.Fatal(err)
	}
	entry := proxy.Modules[modulePath+"\x00"+version]
	if !entry.ModVerified || !entry.ZipVerified || len(proxy.SHA256) != 64 {
		t.Fatalf("candidate-authenticated module was not staged: %+v", entry)
	}
	if _, err := os.Stat(filepath.Join(proxy.Directory, "example.invalid", "dep", "@v", version+".zip")); err != nil {
		t.Fatalf("verified module zip missing from local proxy: %v", err)
	}
	_ = proxy.File.Close()
	_ = os.RemoveAll(proxy.Directory)
	writeZip("package dep\nconst Value = 2\n")
	proxy, err = gateGoBuildPrepareModuleProxy(context.Background(), root, "project", cache)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = proxy.File.Close()
		_ = os.RemoveAll(proxy.Directory)
	}()
	entry = proxy.Modules[modulePath+"\x00"+version]
	if !entry.ModVerified || entry.ZipVerified {
		t.Fatalf("cache zip not matching go.sum was treated as verified: %+v", entry)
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

func TestGateGoBuildCGOToolchainFingerprint(t *testing.T) {
	if os.Getenv("MORDE_RUNTIME_GO_BUILD_CGO_FINGERPRINT") != "1" {
		t.Skip("set MORDE_RUNTIME_GO_BUILD_CGO_FINGERPRINT=1 in the target Linux runtime")
	}
	first, err := gateGoBuildCGOToolchainSHA256(context.Background())
	if err != nil || len(first) != 64 {
		t.Fatalf("trusted cgo system inventory: %q, %v", first, err)
	}
	second, err := gateGoBuildCGOToolchainSHA256(context.Background())
	if err != nil || second != first {
		t.Fatalf("stable cgo system inventory: %q, %v", second, err)
	}
}

func TestGateGoBuildPythonSitecustomizePath(t *testing.T) {
	for _, target := range []string{"/etc/python3.11/sitecustomize.py", "/etc/python3.13/sitecustomize.py"} {
		if !gateGoBuildPythonSitecustomizePath(target) {
			t.Errorf("versioned Python sitecustomize path rejected: %q", target)
		}
	}
	for _, target := range []string{
		"/etc/python3/sitecustomize.py",
		"/etc/python3.123/sitecustomize.py",
		"/etc/python3.13/pip.conf",
		"/etc/python3.13/../python3.14/sitecustomize.py",
		"/tmp/python3.13/sitecustomize.py",
	} {
		if gateGoBuildPythonSitecustomizePath(target) {
			t.Errorf("unscoped Python sitecustomize path accepted: %q", target)
		}
	}
}

func TestGateGoBuildActualServerModuleCache(t *testing.T) {
	serverRoot := os.Getenv("MORDE_RUNTIME_GO_BUILD_SERVER_ROOT")
	if serverRoot == "" {
		t.Skip("set MORDE_RUNTIME_GO_BUILD_SERVER_ROOT to the read-only server module")
	}
	root, err := os.OpenRoot(serverRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	proxy, err := gateGoBuildPrepareModuleProxy(context.Background(), root, ".", "")
	if err != nil {
		t.Fatalf("server module cache inventory: %v", err)
	}
	defer func() {
		_ = proxy.File.Close()
		_ = os.RemoveAll(proxy.Directory)
	}()
	var authenticatedModules, authenticatedArchives int
	for _, module := range proxy.Modules {
		if module.ModVerified {
			authenticatedModules++
		}
		if module.ModVerified && module.ZipVerified {
			authenticatedArchives++
		}
	}
	t.Logf("server go.sum modules=%d, cached candidate-hash-authenticated go.mod=%d, go.zip=%d",
		len(proxy.Modules), authenticatedModules, authenticatedArchives)
	if len(proxy.Modules) == 0 {
		t.Fatal("server go.sum contains no modules to inventory")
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
		"/home/gem/workspace/w1", "/home/gem/workspace/w1", strings.Repeat("a", 64), contract.ProjectGatePreflightReceipt{})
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
	request := func(operationID string, boundSnapshot string, gate *contract.ProjectGateCheck) contract.ExecuteRequest {
		return contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID, BindingVersion: 1,
			WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 1, WorkspaceDirectory: taskID + "/" + viewID,
			WorkspaceViewSnapshotSHA256: boundSnapshot,
			OperationID:                 operationID, LeaseVersion: 1, Capability: shellCapability, Action: shellAction,
			Arguments: arguments, ProjectGateCheck: gate}
	}
	execute := func(operationID, boundSnapshot string) shellTaskWorkspaceResult {
		t.Helper()
		preflightID := contract.ProjectGatePreflightOperationID(taskID, operationID, "build", boundSnapshot)
		preflightCheck := &contract.ProjectGateCheck{Version: 2, Kind: "build", Phase: "preflight", ParentOperationID: operationID,
			WorkingDirectory: "project", WorkspaceSnapshotSHA256: boundSnapshot}
		preflightEncoded, err := handler.Execute(context.Background(), request(preflightID, boundSnapshot, preflightCheck))
		if err != nil {
			t.Fatal(err)
		}
		var preflight shellTaskWorkspaceResult
		if err := json.Unmarshal(preflightEncoded, &preflight); err != nil {
			t.Fatal(err)
		}
		if preflight.ExitCode != 0 || preflight.ProjectGatePreflightReceipt == nil {
			return preflight
		}
		executeCheck := &contract.ProjectGateCheck{Version: 2, Kind: "build", Phase: "execute", ParentOperationID: operationID,
			WorkingDirectory: "project", WorkspaceSnapshotSHA256: boundSnapshot, Preflight: preflight.ProjectGatePreflightReceipt}
		encoded, err := handler.Execute(context.Background(), request(operationID, boundSnapshot, executeCheck))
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
		receipt.CommandSHA256 != hex.EncodeToString(commandHash[:]) || receipt.EnvironmentSHA256 != contract.ProjectGateGoBuildEnvironmentSHA256() ||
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
	stale := strings.Repeat("b", 64)
	stalePreflight := &contract.ProjectGateCheck{Version: 2, Kind: "build", Phase: "preflight", ParentOperationID: "ogatest1",
		WorkingDirectory: "project", WorkspaceSnapshotSHA256: stale}
	if _, err := handler.Execute(context.Background(), request(contract.ProjectGatePreflightOperationID(taskID, "ogatest1", "build", stale), stale, stalePreflight)); !errors.Is(err, ErrInvalidShellRequest) {
		t.Fatalf("stale candidate snapshot: %v", err)
	}
	if err := os.Remove(filepath.Join(project, "value.go")); err != nil {
		t.Fatal(err)
	}
	ordinary := request("oordina1", snapshot(), nil)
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
		{name: "cgo package is covered by the system fingerprint", source: "package project\nimport \"C\"\n", wantRun: true, wantChecked: true},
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
			operationID := "obuild0" + string(rune('a'+i))
			if err := handler.beginOperation(operationID); err != nil {
				t.Fatal(err)
			}
			defer handler.completeOperation(operationID)
			jail := "/home/gem/workspace/w1234567"
			const taskID, workspaceID = "qbuild01", "wbuild01"
			viewID := "v" + strings.Repeat("c", 64)
			preflightID := contract.ProjectGatePreflightOperationID(taskID, operationID, "build", snapshot)
			preflightRequest := contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID, WorkspaceDirectory: taskID + "/" + viewID,
				BindingVersion: 1, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 1, OperationID: preflightID,
				ProjectGateCheck: &contract.ProjectGateCheck{Version: 2, Kind: "build", Phase: "preflight", ParentOperationID: operationID,
					WorkingDirectory: "project", WorkspaceSnapshotSHA256: snapshot}}
			preflightOperationBegun := false
			if err := handler.beginOperation(preflightID); err == nil {
				preflightOperationBegun = true
				defer handler.completeOperation(preflightID)
			}
			var preflight contract.ProjectGatePreflightReceipt
			if preflightOperationBegun {
				preflight, err = handler.runGateGoBuildPreflight(ctx, preflightRequest, root, dir, jail, jail+"/project", snapshot)
			}
			got, executeErr := handler.runGateGoBuild(ctx, operationID, root, dir, jail, jail+"/project", snapshot, preflight)
			if err == nil {
				err = executeErr
			}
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
