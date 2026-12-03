//go:build linux

package runtimeactions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"morde-runtime/contract"
)

func TestGateTypeScriptLockRejectsAmbiguityAndUnpinnedCompiler(t *testing.T) {
	valid := `{"lockfileVersion":3,"packages":{"node_modules/typescript":{"version":"5.9.3","integrity":"` + gateTypeScriptIntegrity + `"}}}`
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"approved", valid, true},
		{"wrong version", strings.Replace(valid, "5.9.3", "5.9.2", 1), false},
		{"wrong integrity", strings.Replace(valid, gateTypeScriptIntegrity, "sha512-fake", 1), false},
		{"duplicate", strings.Replace(valid, `"version":"5.9.3"`, `"version":"5.9.2","version":"5.9.3"`, 1), false},
		{"trailing json", valid + `{}`, false},
		{"unverified package", strings.Replace(valid, `"node_modules/typescript":`, `"node_modules/fake":{},"node_modules/typescript":`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateTypeScriptValidLock([]byte(tc.value)); got != tc.valid {
				t.Fatalf("valid = %v", got)
			}
		})
	}
}

func TestGateTypeScriptRequiresNoOtherDeclaredDependencies(t *testing.T) {
	if !gateTypeScriptOnlyCompilerDependency([]byte(`{"devDependencies":{"typescript":"5.9.3"}}`)) {
		t.Fatal("isolated compiler declaration rejected")
	}
	for _, input := range []string{
		`{"dependencies":{"react":"1.0.0"}}`,
		`{"devDependencies":{"@types/node":"1.0.0"}}`,
		`{"optionalDependencies":null}`,
		`{"bundledDependencies":["anything"]}`,
	} {
		if gateTypeScriptOnlyCompilerDependency([]byte(input)) {
			t.Fatalf("unverified dependencies accepted: %s", input)
		}
	}
}

func TestGateTypeScriptDiagnosticsAreBounded(t *testing.T) {
	text := gateTypeScriptDiagnosticText([]string{strings.Repeat("界", 500) + "\x00"})
	if !utf8.ValidString(text) || len(text) > 1024 || strings.ContainsRune(text, 0) {
		t.Fatalf("invalid bounded diagnostics: %q", text)
	}
}

func TestGateTypeScriptRejectsProjectAndAncestorNPMConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if !gateTypeScriptNoProjectNPMConfig(root, "a/b") {
		t.Fatal("clean project rejected")
	}
	for _, relative := range []string{".npmrc", "a/.npmrc", "a/b/.npmrc"} {
		file := filepath.Join(dir, relative)
		if err := os.WriteFile(file, []byte("script-shell=/bin/true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if gateTypeScriptNoProjectNPMConfig(root, "a/b") {
			t.Fatalf("%s was accepted", relative)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("missing", filepath.Join(dir, "a", "b", ".npmrc")); err != nil {
		t.Fatal(err)
	}
	if gateTypeScriptNoProjectNPMConfig(root, "a/b") {
		t.Fatal("dangling npmrc symlink was accepted")
	}
	if gateTypeScriptNoProjectNPMConfig(root, "../outside") {
		t.Fatal("escaping cwd was accepted")
	}
}

func TestGateTypeScriptRejectsProjectAndAncestorNodeShadow(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, scope := range []string{".", "a", "a/b"} {
		bin := filepath.Join(dir, scope, "node_modules", ".bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		shadow := filepath.Join(bin, "node")
		if err := os.WriteFile(shadow, []byte("#!/bin/sh\nexit 23\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if gateTypeScriptNoProjectNPMConfig(root, "a/b") {
			t.Fatalf("node shadow in %s was accepted", scope)
		}
		if err := os.Remove(shadow); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing", shadow); err != nil {
			t.Fatal(err)
		}
		if gateTypeScriptNoProjectNPMConfig(root, "a/b") {
			t.Fatalf("node symlink in %s was accepted", scope)
		}
		if err := os.Remove(shadow); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGateTypeScriptRejectsSubstitutedShim(t *testing.T) {
	workspace := t.TempDir()
	shimDir := filepath.Join(workspace, "node_modules", ".bin")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	shim := filepath.Join(shimDir, "tsc")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if gateTypeScriptValidShim(root, ".") {
		t.Fatal("executable pretending to be tsc was accepted")
	}
	if err := os.Remove(shim); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../other/bin/tsc", shim); err != nil {
		t.Fatal(err)
	}
	if gateTypeScriptValidShim(root, ".") {
		t.Fatal("substituted symlink was accepted")
	}
	if err := os.Remove(shim); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../typescript/bin/tsc", shim); err != nil {
		t.Fatal(err)
	}
	if !gateTypeScriptValidShim(root, ".") {
		t.Fatal("normal npm tsc shim was rejected")
	}
}

func TestGateTypeScriptRejectsSymlinkedShimDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "fake", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../typescript/bin/tsc", filepath.Join(dir, "fake", "bin", "tsc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../fake/bin", filepath.Join(dir, "node_modules", ".bin")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if gateTypeScriptValidShim(root, ".") {
		t.Fatal("symlinked .bin changed the tsc target")
	}
}

// Run with a local Node and the official pinned package supplied as test
// inputs. These tests invoke the actual TypeScript builder, not a mock.
func TestGateTypeScriptCompilerAndRealProbe(t *testing.T) {
	bundle := os.Getenv("MORDE_TEST_TYPESCRIPT_BUNDLE")
	node := os.Getenv("MORDE_TEST_NODE")
	if bundle == "" || node == "" {
		t.Skip("local pinned TypeScript bundle and Node are required")
	}
	toolchainBefore, nodeBefore, libraries, err := gateTypeScriptToolchainSHA256(context.Background(), node)
	if err != nil {
		t.Fatalf("Node dependency inventory: %v", err)
	}
	root, err := os.OpenRoot(bundle)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	compiler, err := gateTypeScriptPrepareCompiler(root, ".")
	if err != nil {
		t.Fatalf("official compiler was rejected: %v", err)
	}
	defer compiler.Close()
	licensePath := filepath.Join(compiler.Name(), "LICENSE.txt")
	license, err := os.ReadFile(licensePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(licensePath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(licensePath, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered, err := os.OpenRoot(compiler.Name())
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := gateTypeScriptPrepareCompiler(tampered, "."); err == nil {
		accepted.Close()
		os.RemoveAll(accepted.Name())
		t.Fatal("tampered compiler was accepted")
	}
	if err := tampered.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(licensePath, license, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(licensePath, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(compiler.Name(), "/tmp/morde-ts-compiler"); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll("/tmp/morde-ts-compiler")

	for _, tc := range []struct {
		name, source, config      string
		exit                      int
		verified                  bool
		dependency, escape, stale bool
	}{
		{"success", `const count: number = 1;`, `{"compilerOptions":{"strict":true,"noEmit":true},"include":["src"]}`, 0, true, false, false, false},
		{"type error", `const count: number = "wrong";`, `{"compilerOptions":{"strict":true,"noEmit":true},"include":["src"]}`, 1, true, false, false, false},
		{"noCheck", `const count: number = "wrong";`, `{"compilerOptions":{"strict":true,"noEmit":true,"noCheck":true},"include":["src"]}`, 0, false, false, false, false},
		{"file nocheck", "\ufeff// \t@ts-nocheck\nconst count: number = \"wrong\";", `{"compilerOptions":{"strict":true,"noEmit":true},"include":["src"]}`, 0, false, false, false, false},
		{"excluded source", `const count: number = 1;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, false, false, false, false},
		{"excluded declaration", `const count: number = 1;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, false, false, false, false},
		{"skipped declaration", `import { count } from './extra'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true},"files":["src/index.ts"]}`, 0, false, false, false, false},
		{"checked declaration", `import { count } from './extra'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, true, false, false, false},
		{"imported source", `import { count } from './extra'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, true, false, false, false},
		{"references outside", `const count: number = 1;`, `{}`, 0, false, false, false, false},
		{"empty", ``, `{"files":[]}`, 1, false, false, false, false},
		{"third party", `import { count } from 'fake'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true,"moduleResolution":"node"},"include":["src"]}`, 0, false, true, false, false},
		{"escaping source", ``, `{"compilerOptions":{"noEmit":true},"files":["escape.ts"]}`, 1, false, false, true, false},
		{"escaping glob", `const count: number = 1;`, `{"compilerOptions":{"noEmit":true},"include":["src","/usr/lib/**/*.ts"]}`, 0, false, false, false, false},
		{"stale cache", `const count: number = "wrong";`, `{"compilerOptions":{"incremental":true,"strict":true,"noEmit":true,"tsBuildInfoFile":"state.tsbuildinfo"},"include":["src"]}`, 1, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			write := func(name, contents string) {
				t.Helper()
				file := filepath.Join(workspace, name)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("tsconfig.json", tc.config)
			if tc.source != "" {
				write("src/index.ts", tc.source)
			}
			workdir := workspace
			if tc.name == "excluded source" {
				write("src/excluded.ts", `const hidden: number = "wrong";`)
			}
			if tc.name == "excluded declaration" {
				write("src/extra.d.ts", `export type Invalid = UnknownType;`)
			}
			if tc.name == "skipped declaration" {
				write("src/extra.d.ts", `export const count: UnknownType;`)
			}
			if tc.name == "checked declaration" {
				write("src/extra.d.ts", `export const count: number;`)
			}
			if tc.name == "imported source" {
				write("src/extra.ts", `export const count: number = 1;`)
			}
			if tc.name == "references outside" {
				write("a/tsconfig.json", `{"files":[],"references":[{"path":"../b"}]}`)
				write("a/bad.ts", `const hidden: number = "wrong";`)
				write("b/tsconfig.json", `{"compilerOptions":{"noEmit":true,"composite":true},"files":["good.ts"]}`)
				write("b/good.ts", `const count: number = 1;`)
				workdir = filepath.Join(workspace, "a")
			}
			if tc.dependency {
				write("node_modules/fake/index.d.ts", `export const count: number;`)
			}
			if tc.escape {
				external := filepath.Join(t.TempDir(), "external.ts")
				if err := os.WriteFile(external, []byte(`const count: number = 1;`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(external, filepath.Join(workspace, "escape.ts")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.stale {
				write("src/index.ts", `const count: number = 1;`)
				initial := exec.Command(node, "/tmp/morde-ts-compiler/bin/tsc", "-b", "--pretty", "false")
				initial.Dir = workspace
				if output, err := initial.CombinedOutput(); err != nil {
					t.Fatalf("prime cache: %v: %s", err, output)
				}
				write("src/index.ts", tc.source)
				old := time.Now().Add(-time.Hour)
				if err := os.Chtimes(filepath.Join(workspace, "src/index.ts"), old, old); err != nil {
					t.Fatal(err)
				}
				ordinary := exec.Command(node, "/tmp/morde-ts-compiler/bin/tsc", "-b", "--pretty", "false")
				ordinary.Dir = workspace
				if output, err := ordinary.CombinedOutput(); err != nil {
					t.Fatalf("expected cached false success: %v: %s", err, output)
				}
			}
			cmd := exec.Command(node, "--no-addons", "-e", gateTypeScriptProbe, workspace)
			cmd.Dir = workdir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("Node failed: %v: %s", err, out)
			}
			var report gateTypeScriptReport
			if err := json.Unmarshal(out, &report); err != nil {
				t.Fatalf("invalid output: %v: %s", err, out)
			}
			if !gateTypeScriptMappedFilesTrusted(report.MappedFiles, node, libraries) {
				t.Fatalf("mapped files not in trusted Node dependency inventory: %s", out)
			}
			workspaceRoot, err := os.OpenRoot(workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer workspaceRoot.Close()
			_, err = gateTypeScriptParseReport(workspaceRoot, string(out), workspace, workdir)
			if (err == nil) != tc.verified {
				t.Fatalf("verified = %v, report = %s", err == nil, out)
			}
			if tc.verified && report.Exit != tc.exit {
				t.Fatalf("exit = %d, want %d: %s", report.Exit, tc.exit, out)
			}
			if tc.stale {
				if _, err := os.Stat(filepath.Join(workspace, "state.tsbuildinfo")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	toolchainAfter, nodeAfter, _, err := gateTypeScriptToolchainSHA256(context.Background(), node)
	if err != nil || toolchainBefore != toolchainAfter || nodeBefore != nodeAfter {
		t.Fatalf("Node toolchain changed during checks: %v", err)
	}
}

// This opt-in test uses the actual ShellHandler, cgroup and bubblewrap. It
// requires an isolated Linux Host with the gem account and the approved local
// TypeScript package; ordinary Docker without delegated cgroups cannot run it.
func TestGateTypeScriptShellHandlerIntegration(t *testing.T) {
	if os.Getenv("MORDE_RUNTIME_TYPESCRIPT_GATE_INTEGRATION") != "1" {
		t.Skip("real Linux cgroup/bubblewrap gate integration was not enabled")
	}
	bundle := os.Getenv("MORDE_TEST_TYPESCRIPT_BUNDLE")
	if bundle == "" {
		t.Skip("local approved TypeScript package is unavailable")
	}
	account, err := user.Lookup("gem")
	if err != nil {
		t.Skip("isolated Linux Host has no gem account")
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		t.Fatal(err)
	}
	workDir, err := os.MkdirTemp("", "morde-ts-gate-integration-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(workDir)
	if err := os.Chmod(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const taskID, workspaceID = "q1234567", "w1234567"
	viewID := "v" + strings.Repeat("a", 64)
	view := filepath.Join(workDir, ".morde-task-views", taskID, viewID)
	project := filepath.Join(view, "project")
	if err := os.MkdirAll(filepath.Join(project, "node_modules", ".bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(view, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(view, 0o770); err != nil {
		t.Fatal(err)
	}
	bundleRoot, err := os.OpenRoot(bundle)
	if err != nil {
		t.Fatal(err)
	}
	defer bundleRoot.Close()
	compiler, err := gateTypeScriptPrepareCompiler(bundleRoot, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { compiler.Close(); os.RemoveAll(compiler.Name()) }()
	compilerRoot, err := os.OpenRoot(compiler.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer compilerRoot.Close()
	if err := os.CopyFS(filepath.Join(project, "node_modules", "typescript"), compilerRoot.FS()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../typescript/bin/tsc", filepath.Join(project, "node_modules", ".bin", "tsc")); err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(project, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	goodPackage := `{"scripts":{"typecheck":"tsc -b --pretty false"},"devDependencies":{"typescript":"5.9.3"}}`
	write("package.json", goodPackage)
	write("package-lock.json", `{"lockfileVersion":3,"packages":{"node_modules/typescript":{"version":"5.9.3","integrity":"`+gateTypeScriptIntegrity+`"}}}`)
	write("tsconfig.json", `{"compilerOptions":{"strict":true,"noEmit":true},"files":["index.ts"]}`)
	write("index.ts", `const count: number = 1;`)
	handler, err := NewShellHandler(ShellOptions{DefaultWorkDir: workDir})
	if err != nil {
		t.Skipf("real Linux cgroup/bubblewrap is unavailable: %v (category: %s)", err, ShellFailureCategoryOf(err))
	}
	defer handler.workspaceRoot.Close()
	root, err := os.OpenRoot(view)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	nextOperation := 0
	run := func(command string, planned bool) shellTaskWorkspaceResult {
		t.Helper()
		snapshot, err := taskWorkspaceSnapshotSHA256(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		arguments, err := json.Marshal(map[string]any{"command": command, "cwd": filepath.Join(workDir, workspaceID, "project"), "timeout": 60})
		if err != nil {
			t.Fatal(err)
		}
		nextOperation++
		request := contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID, WorkspaceDirectory: taskID + "/" + viewID,
			BindingVersion: 1, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 1, WorkspaceViewSnapshotSHA256: snapshot,
			OperationID: fmt.Sprintf("o%07d", nextOperation), LeaseVersion: 1, Capability: shellCapability, Action: shellAction, Arguments: arguments}
		if planned {
			request.ProjectGateCheck = &contract.ProjectGateCheck{Version: 1, Kind: "typecheck", WorkingDirectory: "project", WorkspaceSnapshotSHA256: snapshot}
		}
		encoded, err := handler.Execute(context.Background(), request)
		if err != nil {
			t.Fatalf("ShellHandler.Execute: %v", err)
		}
		var result shellTaskWorkspaceResult
		if err := json.Unmarshal(encoded, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	debug := func() string {
		t.Helper()
		const debugOperation = "o9999999"
		if err := handler.beginOperation(debugOperation); err != nil {
			t.Fatal(err)
		}
		dir, err := root.Open(".")
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		snapshot, err := taskWorkspaceSnapshotSHA256(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		jail := filepath.Join("/home/gem/workspace", workspaceID)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		checked, checkErr := handler.runGateTypeScriptCheck(ctx, debugOperation, root, dir, jail, filepath.Join(jail, "project"), snapshot)
		handler.completeOperation(debugOperation)
		stdout, stderr := "", ""
		if checked.Check.stdout != nil {
			stdout = checked.Check.stdout.String()
		}
		if checked.Check.stderr != nil {
			stderr = checked.Check.stderr.String()
		}
		_, _, _, chainErr := gateTypeScriptToolchainSHA256(context.Background(), "/usr/local/bin/node")
		var chainDetails []string
		for _, executable := range []string{"/usr/local/bin/node", "/bin/bash", "/bin/sh", "/usr/bin/env"} {
			_, _, _, err := gateTypeScriptExecutableChain(context.Background(), executable)
			chainDetails = append(chainDetails, fmt.Sprintf("%s:%v", executable, err))
		}
		_, npmErr := gateTypeScriptNPMTreeSHA256(context.Background(), "/usr/local/lib/node_modules/npm")
		ldd := exec.Command("/usr/bin/ldd", "/usr/local/bin/node")
		ldd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
		lddOut, lddErr := ldd.CombinedOutput()
		for _, line := range strings.Split(string(lddOut), "\n") {
			for _, field := range strings.Fields(line) {
				if filepath.IsAbs(field) {
					resolved, _, err := gateTypeScriptTrustedSystemFile(field)
					chainDetails = append(chainDetails, fmt.Sprintf("%s->%s:%v", field, resolved, err))
				}
			}
		}
		return fmt.Sprintf("executed=%v verified=%v error=%v node-policy=%v chain-error=%v chains=%v npm=%v ldd=%q ldd-error=%v stage-exit=%d stdout=%q stderr=%q",
			checked.Executed, checked.Verified, checkErr, gateTypeScriptNoSystemNPMConfig("/usr/local/bin/node"), chainErr, chainDetails, npmErr, lddOut, lddErr, checked.Check.exitCode, stdout, stderr)
	}
	good := run("npm run typecheck", true)
	if good.ExitCode != 0 || good.ProjectGateReceipt == nil || good.ProjectGateReceipt.WorkingDirectory != "project" ||
		good.ProjectGateReceipt.TargetCount == 0 || good.ProjectGateReceipt.WorkspaceSnapshotSHA256Before != good.ProjectGateReceipt.WorkspaceSnapshotSHA256After {
		t.Fatalf("successful project gate did not produce a bound receipt: %+v; %s", good, debug())
	}
	write("index.ts", `const count: number = "wrong";`)
	bad := run("npm run typecheck", true)
	if bad.ExitCode == 0 || bad.ExitCode == 125 || bad.ProjectGateReceipt == nil {
		t.Fatalf("type error was not recorded as a verified failure: %+v; %s", bad, debug())
	}
	write("package.json", `{"scripts":{"typecheck":"true"},"devDependencies":{"typescript":"5.9.3"}}`)
	fake := run("npm run typecheck", true)
	if fake.ProjectGateReceipt != nil || fake.ExitCode != 125 {
		t.Fatalf("fake script received gate evidence: %+v", fake)
	}
	write("package.json", `{"scripts":{"typecheck":"tsc -b --pretty false"},"devDependencies":{"typescript":"5.9.3","fake":"1.0.0"}}`)
	untrusted := run("npm run typecheck", true)
	if untrusted.ProjectGateReceipt != nil || untrusted.ExitCode != 125 {
		t.Fatalf("unverified dependency received gate evidence: %+v", untrusted)
	}
	write("package.json", goodPackage)
	ordinary := run("printf 'ordinary-shell-ok'", false)
	if ordinary.ProjectGateReceipt != nil || ordinary.ExitCode != 0 || ordinary.Stdout != "ordinary-shell-ok" {
		t.Fatalf("ordinary unmarked shell changed semantics: %+v", ordinary)
	}
}
