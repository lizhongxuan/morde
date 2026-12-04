//go:build linux

package runtimeactions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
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
	valid := gateTypeScriptTestLock()
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"approved full lock", valid, true},
		{"wrong compiler version", strings.Replace(valid, `"node_modules/typescript":{"version":"5.9.3"`, `"node_modules/typescript":{"version":"5.9.2"`, 1), false},
		{"wrong compiler integrity", strings.Replace(valid, gateTypeScriptIntegrity, "sha512-fake", 1), false},
		{"duplicate", strings.Replace(valid, `"version":"5.9.3"`, `"version":"5.9.2","version":"5.9.3"`, 1), false},
		{"trailing json", valid + `{}`, false},
		{"missing resolved", strings.Replace(valid, `"resolved":"https://registry.npmjs.org/fake/-/fake-1.0.0.tgz",`, "", 1), false},
		{"invalid package path", strings.Replace(valid, `"node_modules/fake"`, `"node_modules/../fake"`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateTypeScriptValidLock([]byte(tc.value)); got != tc.valid {
				t.Fatalf("valid = %v", got)
			}
		})
	}
}

func gateTypeScriptTestLock() string {
	return `{"lockfileVersion":3,"packages":{"":{"devDependencies":{"typescript":"5.9.3","fake":"1.0.0"}},"node_modules/typescript":{"version":"5.9.3","resolved":"https://registry.npmjs.org/typescript/-/typescript-5.9.3.tgz","integrity":"` + gateTypeScriptIntegrity + `"},"node_modules/fake":{"version":"1.0.0","resolved":"https://registry.npmjs.org/fake/-/fake-1.0.0.tgz","integrity":"` + gateTypeScriptIntegrity + `"}}}`
}

func gateTypeScriptTestLockWithFakeIntegrity(integrity string) string {
	lock := gateTypeScriptTestLock()
	old := `"node_modules/fake":{"version":"1.0.0","resolved":"https://registry.npmjs.org/fake/-/fake-1.0.0.tgz","integrity":"` + gateTypeScriptIntegrity + `"}`
	updated := strings.Replace(old, gateTypeScriptIntegrity, integrity, 1)
	return strings.Replace(lock, old, updated, 1)
}

type gateTypeScriptTestTarEntry struct {
	name     string
	typeflag byte
	data     []byte
}

func gateTypeScriptWriteNPMCacheTarball(t *testing.T, contentRoot string, entries []gateTypeScriptTestTarEntry) string {
	t.Helper()
	var compressed bytes.Buffer
	zipper := gzip.NewWriter(&compressed)
	archive := tar.NewWriter(zipper)
	for _, entry := range entries {
		typeflag := entry.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		header := &tar.Header{Name: entry.name, Typeflag: typeflag, Mode: 0o644, Size: int64(len(entry.data))}
		if typeflag == tar.TypeDir {
			header.Mode = 0o755
			header.Size = 0
		}
		if typeflag == tar.TypeSymlink {
			header.Linkname = string(entry.data)
			header.Size = 0
		}
		if err := archive.WriteHeader(header); err != nil {
			t.Fatalf("write tar header %q: %v", entry.name, err)
		}
		if typeflag == tar.TypeReg || typeflag == tar.TypeRegA {
			if _, err := archive.Write(entry.data); err != nil {
				t.Fatalf("write tar file %q: %v", entry.name, err)
			}
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	blob := compressed.Bytes()
	digest := sha512.Sum512(blob)
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
	encoded := hex.EncodeToString(digest[:])
	cachePath := filepath.Join(contentRoot, "sha512", encoded[:2], encoded[2:4], encoded[4:])
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	return integrity
}

func gateTypeScriptFakeArchiveEntries(manifest, declaration []byte) []gateTypeScriptTestTarEntry {
	return []gateTypeScriptTestTarEntry{
		{name: "package/package.json", data: manifest},
		{name: "package/index.d.ts", data: declaration},
	}
}

func TestGateTypeScriptLockMatchesDeclaredDependencies(t *testing.T) {
	lock := []byte(gateTypeScriptTestLock())
	if !gateTypeScriptLockMatchesDefinition([]byte(`{"scripts":{"typecheck":"tsc -b --pretty false"},"devDependencies":{"typescript":"5.9.3","fake":"1.0.0"}}`), lock) {
		t.Fatal("lock matching package definition was rejected")
	}
	if gateTypeScriptLockMatchesDefinition([]byte(`{"scripts":{"typecheck":"tsc -b --pretty false"},"devDependencies":{"typescript":"5.9.3","fake":"1.0.0","extra":"1.0.0"}}`), lock) {
		t.Fatal("dependency missing from package-lock was accepted")
	}
}

func TestGateTypeScriptInstalledPackageRoot(t *testing.T) {
	nodeModules := "web/portal/node_modules"
	for _, tc := range []struct {
		dependency  string
		packageDir  string
		packageName string
	}{
		{"web/portal/node_modules/zod/v3/package.json", "web/portal/node_modules/zod", "zod"},
		{"web/portal/node_modules/@types/aria-query/index.d.ts", "web/portal/node_modules/@types/aria-query", "@types/aria-query"},
		{"web/portal/node_modules/outer/node_modules/@scope/inner/lib/index.d.ts", "web/portal/node_modules/outer/node_modules/@scope/inner", "@scope/inner"},
		{"web/portal/node_modules/.pnpm/zod@4.0.0/node_modules/zod/v3/package.json", "web/portal/node_modules/.pnpm/zod@4.0.0/node_modules/zod", "zod"},
	} {
		packageDir, packageName, err := gateTypeScriptInstalledPackageRoot(nodeModules, tc.dependency)
		if err != nil || packageDir != tc.packageDir || packageName != tc.packageName {
			t.Errorf("package root for %q = (%q, %q, %v), want (%q, %q)", tc.dependency, packageDir, packageName, err, tc.packageDir, tc.packageName)
		}
	}
	for _, dependency := range []string{
		"web/portal/node_modules",
		"web/portal/node_modules/@types/index.d.ts",
		"web/portal/node_modules/.pnpm/zod/index.d.ts",
		"web/portal/node_modules/../outside/index.d.ts",
		"web/portal/src/index.d.ts",
	} {
		if _, _, err := gateTypeScriptInstalledPackageRoot(nodeModules, dependency); err == nil {
			t.Errorf("invalid dependency package path accepted: %q", dependency)
		}
	}
}

func TestGateTypeScriptDependencyInventoryPinsInstalledBytes(t *testing.T) {
	dir := t.TempDir()
	cacheRoot := filepath.Join(t.TempDir(), "content-v2")
	write := func(name, value string) {
		t.Helper()
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("node_modules/typescript/package.json", `{"name":"typescript","version":"5.9.3"}`)
	write("node_modules/fake/package.json", `{"name":"fake","version":"1.0.0"}`)
	write("node_modules/fake/index.d.ts", `export type Value = string;`)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	manifest := []byte(`{"name":"fake","version":"1.0.0"}`)
	declaration := []byte(`export type Value = string;`)
	integrity := gateTypeScriptWriteNPMCacheTarball(t, cacheRoot, gateTypeScriptFakeArchiveEntries(manifest, declaration))
	lock := []byte(gateTypeScriptTestLockWithFakeIntegrity(integrity))
	first, count, err := gateTypeScriptDependencyInventory(context.Background(), root, ".", lock)
	if err != nil || count != 2 {
		t.Fatalf("inventory failed: count=%d err=%v", count, err)
	}
	inputs, err := gateTypeScriptDependencyArchiveInputsTrusted(root, []string{filepath.Join(dir, "node_modules/fake/index.d.ts")}, dir,
		filepath.Join(dir, "node_modules"), lock, cacheRoot)
	if err != nil || inputs.Count != 2 || !validShellSHA256(inputs.InventorySHA256) {
		t.Fatalf("SRI-backed dependency input was rejected: inputs=%+v err=%v", inputs, err)
	}
	secondEvidence, err := gateTypeScriptDependencyArchiveInputsTrusted(root, []string{filepath.Join(dir, "node_modules/fake/index.d.ts")}, dir,
		filepath.Join(dir, "node_modules"), lock, cacheRoot)
	if err != nil || secondEvidence.InventorySHA256 != inputs.InventorySHA256 || secondEvidence.Count != inputs.Count {
		t.Fatalf("dependency input evidence is not stable: first=%+v second=%+v err=%v", inputs, secondEvidence, err)
	}
	namedRootIntegrity := gateTypeScriptWriteNPMCacheTarball(t, cacheRoot, []gateTypeScriptTestTarEntry{
		{name: "fake/package.json", data: manifest},
		{name: "fake/index.d.ts", data: declaration},
	})
	namedRootLock := []byte(gateTypeScriptTestLockWithFakeIntegrity(namedRootIntegrity))
	namedRootEvidence, err := gateTypeScriptDependencyArchiveInputsTrusted(root,
		[]string{filepath.Join(dir, "node_modules/fake/index.d.ts")}, dir, filepath.Join(dir, "node_modules"), namedRootLock, cacheRoot)
	if err != nil || namedRootEvidence.Count != inputs.Count || !validShellSHA256(namedRootEvidence.InventorySHA256) {
		t.Fatalf("SRI-backed dependency with a package-named archive root was rejected: evidence=%+v err=%v", namedRootEvidence, err)
	}
	write("node_modules/fake/index.d.ts", `export type Value = number;`)
	second, _, err := gateTypeScriptDependencyInventory(context.Background(), root, ".", lock)
	if err != nil || second == first {
		t.Fatalf("installed byte change was not fingerprinted: first=%s second=%s err=%v", first, second, err)
	}
	if _, err := gateTypeScriptDependencyArchiveInputsTrusted(root, []string{filepath.Join(dir, "node_modules/extra/index.d.ts")}, dir,
		filepath.Join(dir, "node_modules"), lock, cacheRoot); err == nil {
		t.Fatal("dependency without a package manifest and lock mapping was accepted")
	}
}

func TestGateTypeScriptDependencyArchiveSourceProofFailsClosed(t *testing.T) {
	manifest := []byte(`{"name":"fake","version":"1.0.0"}`)
	declaration := []byte(`export type Value = string;`)
	for _, tc := range []struct {
		name       string
		entries    func() []gateTypeScriptTestTarEntry
		mutateTree bool
		missing    bool
		wrongSRI   bool
		ambiguous  bool
	}{
		{name: "unsafe tar path", entries: func() []gateTypeScriptTestTarEntry {
			return append(gateTypeScriptFakeArchiveEntries(manifest, declaration), gateTypeScriptTestTarEntry{name: "package/../escape.js", data: []byte("escape")})
		}},
		{name: "duplicate tar entry", entries: func() []gateTypeScriptTestTarEntry {
			return append(gateTypeScriptFakeArchiveEntries(manifest, declaration), gateTypeScriptTestTarEntry{name: "package/index.d.ts", data: declaration})
		}},
		{name: "mixed tar roots", entries: func() []gateTypeScriptTestTarEntry {
			return append(gateTypeScriptFakeArchiveEntries(manifest, declaration), gateTypeScriptTestTarEntry{name: "other/LICENSE", data: []byte("license")})
		}},
		{name: "unlisted link entry", entries: func() []gateTypeScriptTestTarEntry {
			return append(gateTypeScriptFakeArchiveEntries(manifest, declaration), gateTypeScriptTestTarEntry{name: "package/link.d.ts", typeflag: tar.TypeSymlink, data: []byte("index.d.ts")})
		}},
		{name: "wrong tarball manifest identity", entries: func() []gateTypeScriptTestTarEntry {
			return gateTypeScriptFakeArchiveEntries([]byte(`{"name":"other","version":"1.0.0"}`), declaration)
		}},
		{name: "missing cache", entries: func() []gateTypeScriptTestTarEntry { return gateTypeScriptFakeArchiveEntries(manifest, declaration) }, missing: true},
		{name: "tampered cache SRI", entries: func() []gateTypeScriptTestTarEntry { return gateTypeScriptFakeArchiveEntries(manifest, declaration) }, wrongSRI: true},
		{name: "edited installed file", entries: func() []gateTypeScriptTestTarEntry { return gateTypeScriptFakeArchiveEntries(manifest, declaration) }, mutateTree: true},
		{name: "ambiguous lock identity", entries: func() []gateTypeScriptTestTarEntry { return gateTypeScriptFakeArchiveEntries(manifest, declaration) }, ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			contentRoot := filepath.Join(t.TempDir(), "content-v2")
			write := func(name string, content []byte) {
				t.Helper()
				full := filepath.Join(workspace, name)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, content, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			installedManifest := manifest
			if tc.name == "wrong tarball manifest identity" {
				installedManifest = []byte(`{"name":"fake","version":"1.0.0"}`)
			}
			write("node_modules/fake/package.json", installedManifest)
			write("node_modules/fake/index.d.ts", declaration)
			integrity := gateTypeScriptWriteNPMCacheTarball(t, contentRoot, tc.entries())
			lockData := []byte(gateTypeScriptTestLockWithFakeIntegrity(integrity))
			if tc.ambiguous {
				var lock gateTypeScriptLock
				if err := json.Unmarshal(lockData, &lock); err != nil {
					t.Fatal(err)
				}
				lock.Packages["node_modules/other/node_modules/fake"] = gateTypeScriptLockedPackage{
					Version: "1.0.0", Resolved: "https://registry.npmjs.org/fake/-/fake-1.0.0.tgz",
					Integrity: "sha512-" + base64.StdEncoding.EncodeToString(make([]byte, sha512.Size)),
				}
				lockData, _ = json.Marshal(lock)
			}
			root, err := os.OpenRoot(workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if tc.missing {
				contentRoot = filepath.Join(t.TempDir(), "missing-content-v2")
			}
			if tc.wrongSRI {
				cacheFile := gateTypeScriptTestNPMCacheBlobPath(contentRoot, integrity)
				if err := os.WriteFile(cacheFile, []byte("not the locked tarball"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mutateTree {
				write("node_modules/fake/index.d.ts", []byte(`export type Value = number;`))
			}
			_, err = gateTypeScriptDependencyArchiveInputsTrusted(root, []string{filepath.Join(workspace, "node_modules/fake/index.d.ts")},
				workspace, filepath.Join(workspace, "node_modules"), lockData, contentRoot)
			if err == nil {
				t.Fatal("untrusted dependency archive/input was accepted")
			}
		})
	}
}

func gateTypeScriptTestNPMCacheBlobPath(contentRoot, integrity string) string {
	digest, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(integrity, "sha512-"))
	if err != nil {
		panic(err)
	}
	encoded := hex.EncodeToString(digest)
	return filepath.Join(contentRoot, "sha512", encoded[:2], encoded[2:4], encoded[4:])
}

func TestGateTypeScriptDependencyInventoryRejectsEscapingLinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "typescript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "typescript", "package.json"), []byte(`{"name":"typescript","version":"5.9.3"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "outside.js")
	if err := os.WriteFile(external, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(dir, "node_modules", "fake", "outside.js")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, _, err := gateTypeScriptDependencyInventory(context.Background(), root, ".", []byte(gateTypeScriptTestLock())); err == nil {
		t.Fatal("dependency symlink escaping node_modules was accepted")
	}
}

func TestGateTypeScriptTargetInventoryUsesConfiguredProjectSources(t *testing.T) {
	workspace := "/workspace/candidate"
	report := gateTypeScriptReport{
		Projects: 2,
		Roots:    []string{filepath.Join(workspace, "app/src/main.ts"), filepath.Join(workspace, "node/src/config.ts")},
		Sources:  []string{filepath.Join(workspace, "app/src/main.ts"), filepath.Join(workspace, "node/src/config.ts")},
	}
	first, count, err := gateTypeScriptTargetInventory(report, workspace, workspace)
	if err != nil || count != 2 {
		t.Fatalf("configured sources were rejected: count=%d err=%v", count, err)
	}
	report.Sources = append(report.Sources, filepath.Join(workspace, "server/shared-types.ts"))
	withImportedSource, importedCount, err := gateTypeScriptTargetInventory(report, workspace, workspace)
	if err != nil || importedCount != 3 || withImportedSource == first {
		t.Fatalf("an imported workspace source was omitted from the exact closure: count=%d err=%v", importedCount, err)
	}
	// This file is deliberately present in the repository but absent from the
	// two referenced tsconfig projects, matching the Portal's excluded e2e tree.
	report.Sources = append(report.Sources, filepath.Join(workspace, "app/e2e/example.spec.ts"))
	second, _, err := gateTypeScriptTargetInventory(report, workspace, workspace)
	if err != nil || second == first {
		t.Fatalf("source inventory did not distinguish an added compiler input: err=%v", err)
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
		{"excluded source", `const count: number = 1;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, true, false, false, false},
		{"excluded declaration", `const count: number = 1;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, true, false, false, false},
		{"skipLibCheck semantics", `import { count } from './extra'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true},"files":["src/index.ts"]}`, 0, true, false, false, false},
		{"checked declaration", `import { count } from './extra'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, true, false, false, false},
		{"imported source", `import { count } from './extra'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true},"files":["src/index.ts"]}`, 0, true, false, false, false},
		{"references outside", `const count: number = 1;`, `{}`, 0, false, false, false, false},
		{"empty", ``, `{"files":[]}`, 1, false, false, false, false},
		{"third party", `import { count } from 'fake'; const value: number = count;`, `{"compilerOptions":{"strict":true,"noEmit":true,"moduleResolution":"node"},"include":["src"]}`, 0, true, true, false, false},
		{"solution references", ``, `{"files":[],"references":[{"path":"./tsconfig.app.json"},{"path":"./tsconfig.node.json"}]}`, 0, true, false, false, false},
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
			if tc.name == "skipLibCheck semantics" {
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
			if tc.name == "solution references" {
				write("tsconfig.app.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true},"include":["app/src"]}`)
				write("tsconfig.node.json", `{"compilerOptions":{"strict":true,"noEmit":true,"skipLibCheck":true,"types":[]},"include":["node/*.ts"]}`)
				write("app/src/main.ts", `const appValue: number = 1;`)
				write("app/e2e/excluded.spec.ts", `const excluded: number = "wrong";`)
				write("node/vite.config.ts", `const viteValue: number = 2;`)
				write("node/playwright.config.ts", `const playwrightValue: number = 3;`)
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
			preflightCmd := exec.Command(node, "--no-addons", "-e", gateTypeScriptProbe, workspace, "preflight")
			preflightCmd.Dir = workdir
			preflightOutput, err := preflightCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("Node preflight failed: %v: %s", err, preflightOutput)
			}
			var preflightReport gateTypeScriptReport
			if err := json.Unmarshal(preflightOutput, &preflightReport); err != nil {
				t.Fatalf("invalid preflight output: %v: %s", err, preflightOutput)
			}
			if preflightReport.Dependencies == nil {
				t.Fatalf("preflight probe omitted the dependencies array: %s", preflightOutput)
			}
			cmd := exec.Command(node, "--no-addons", "-e", gateTypeScriptProbe, workspace, "execute")
			cmd.Dir = workdir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("Node failed: %v: %s", err, out)
			}
			var report gateTypeScriptReport
			if err := json.Unmarshal(out, &report); err != nil {
				t.Fatalf("invalid output: %v: %s", err, out)
			}
			if report.Dependencies == nil {
				t.Fatalf("execute probe omitted the dependencies array: %s", out)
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
			_, preflightErr := gateTypeScriptParseReport(workspaceRoot, string(preflightOutput), workspace, workdir)
			if (preflightErr == nil) != tc.verified {
				t.Fatalf("preflight verified = %v, report = %s", preflightErr == nil, preflightOutput)
			}
			if tc.verified {
				preflightTarget, preflightCount, targetErr := gateTypeScriptTargetInventory(preflightReport, workspace, workdir)
				if targetErr != nil || !gateTypeScriptTargetMatchesPreflight(report, workspace, workdir, preflightTarget, preflightCount) {
					t.Fatalf("execute target inventory differs from preflight: %v", targetErr)
				}
			}
			if tc.name == "solution references" {
				if report.Projects != 2 || len(report.Sources) != 3 || strings.Contains(strings.Join(report.Sources, "\n"), "e2e") {
					t.Fatalf("solution project scope drifted: projects=%d sources=%v", report.Projects, report.Sources)
				}
			}
			if tc.dependency && (len(report.Dependencies) == 0 || len(preflightReport.Dependencies) == 0) {
				t.Fatalf("third-party declaration reads were not serialized: preflight=%v execute=%v", preflightReport.Dependencies, report.Dependencies)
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

// Run against the local candidate workspace to prove that the preflight
// project set matches the Portal's two-project tsc -b solution and leaves e2e
// files outside its claimed scope. The caller mounts the tree read-only.
func TestGateTypeScriptPortalProjectClosure(t *testing.T) {
	workspace := os.Getenv("MORDE_TEST_TYPESCRIPT_WORKSPACE")
	node := os.Getenv("MORDE_TEST_NODE")
	if workspace == "" || node == "" {
		t.Skip("read-only candidate workspace and Linux Node are required")
	}
	const portalRelative = "web/portal"
	portal := filepath.Join(workspace, portalRelative)
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	definition, err := gateTypeScriptReadFile(root, filepath.Join(portalRelative, "package.json"), contract.MaxProjectGateDefinitionBytes)
	if err != nil || !contract.ValidateProjectGateDefinition("typecheck", portalRelative, "npm run typecheck", filepath.Join(portalRelative, "package.json"), definition) {
		t.Fatalf("Portal typecheck definition was not accepted: %v", err)
	}
	lock, err := gateTypeScriptReadFile(root, filepath.Join(portalRelative, "package-lock.json"), gateTypeScriptMaxLockBytes)
	if err != nil || !gateTypeScriptValidLock(lock) || !gateTypeScriptLockMatchesDefinition(definition, lock) {
		t.Fatalf("Portal package lock does not match its direct dependencies: %v", err)
	}
	if !gateTypeScriptValidShim(root, portalRelative) || !gateTypeScriptNoProjectNPMConfig(root, portalRelative) {
		t.Fatal("Portal tsc shim or npm configuration is not trusted")
	}
	if _, _, err := gateTypeScriptDependencyInventory(context.Background(), root, portalRelative, lock); err != nil {
		t.Fatalf("Portal installed dependency tree is not fingerprintable: %v", err)
	}
	compiler, err := gateTypeScriptPrepareCompiler(root, filepath.Join(portalRelative, "node_modules", "typescript"))
	if err != nil {
		t.Fatalf("Portal TypeScript compiler is not the pinned bundle: %v", err)
	}
	compilerPath := compiler.Name()
	defer os.RemoveAll(compilerPath)
	if err := compiler.Close(); err != nil {
		t.Fatal(err)
	}
	const mountedCompiler = "/tmp/morde-ts-compiler"
	if _, err := os.Lstat(mountedCompiler); err == nil {
		t.Fatalf("probe compiler path already exists: %s", mountedCompiler)
	}
	if err := os.Rename(compilerPath, mountedCompiler); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mountedCompiler)
	toolchainBefore, _, libraries, err := gateTypeScriptToolchainSHA256(context.Background(), node)
	if err != nil {
		t.Fatalf("Node toolchain is not trusted: %v", err)
	}
	run := func(mode string) (gateTypeScriptReport, error) {
		t.Helper()
		cmd := exec.Command(node, "--no-addons", "-e", gateTypeScriptProbe, workspace, mode)
		cmd.Dir = portal
		out, err := cmd.CombinedOutput()
		if err != nil {
			return gateTypeScriptReport{}, fmt.Errorf("node %s: %w: %s", mode, err, out)
		}
		if !gateTypeScriptMappedFilesTrusted(extractGateTypeScriptMappedFiles(out), node, libraries) {
			return gateTypeScriptReport{}, fmt.Errorf("node %s mapped files are not trusted", mode)
		}
		return gateTypeScriptParseReport(root, string(out), workspace, portal)
	}
	preflight, err := run("preflight")
	if err != nil || preflight.Exit != 0 || preflight.Projects != 2 {
		t.Fatalf("Portal scope preflight failed: projects=%d exit=%d err=%v", preflight.Projects, preflight.Exit, err)
	}
	execute, err := run("execute")
	if err != nil || execute.Exit != 0 || execute.Projects != 2 {
		t.Fatalf("Portal solution check failed: projects=%d exit=%d unsafe=%v roots=%v sources=%v diagnostics=%q err=%v",
			execute.Projects, execute.Exit, execute.Unsafe, execute.Roots, execute.Sources, execute.Diagnostics, err)
	}
	if len(preflight.Dependencies) == 0 || len(execute.Dependencies) == 0 {
		t.Fatalf("Portal probe did not serialize TypeScript dependency reads: preflight=%d execute=%d", len(preflight.Dependencies), len(execute.Dependencies))
	}
	if strings.Join(preflight.Dependencies, "\n") != strings.Join(execute.Dependencies, "\n") {
		t.Fatal("Portal preflight and execute dependency sets differ")
	}
	preflightTarget, preflightCount, err := gateTypeScriptTargetInventory(preflight, workspace, portal)
	if err != nil || !gateTypeScriptTargetMatchesPreflight(execute, workspace, portal, preflightTarget, preflightCount) {
		t.Fatalf("Portal preflight/execute scopes diverged: %v", err)
	}
	for _, source := range execute.Sources {
		if strings.Contains(filepath.ToSlash(source), "/e2e/") {
			t.Fatalf("out-of-scope e2e file was reported as checked: %s", source)
		}
	}
	cacheRoot := os.Getenv("MORDE_TEST_NPM_CACHE_CONTENT_ROOT")
	if cacheRoot == "" {
		cacheRoot = gateTypeScriptNPMCacheContentRoot()
	}
	if _, err := os.Stat(cacheRoot); os.IsNotExist(err) {
		t.Skipf("local npm cache content-v2 is unavailable: %s", cacheRoot)
	} else if err != nil {
		t.Fatalf("cannot inspect npm cache content-v2: %v", err)
	}
	preflightEvidence, err := gateTypeScriptDependencyArchiveInputsTrusted(root, preflight.Dependencies, workspace,
		filepath.Join(portal, "node_modules"), lock, cacheRoot)
	if err != nil {
		t.Fatalf("Portal preflight dependency files are not SRI-backed by npm cache: %v", err)
	}
	executeEvidence, err := gateTypeScriptDependencyArchiveInputsTrusted(root, execute.Dependencies, workspace,
		filepath.Join(portal, "node_modules"), lock, cacheRoot)
	if err != nil || executeEvidence.InventorySHA256 != preflightEvidence.InventorySHA256 || executeEvidence.Count != preflightEvidence.Count {
		t.Fatalf("Portal dependency source evidence differs across probe phases: preflight=%+v execute=%+v err=%v", preflightEvidence, executeEvidence, err)
	}
	toolchainAfter, _, _, err := gateTypeScriptToolchainSHA256(context.Background(), node)
	if err != nil || toolchainAfter != toolchainBefore {
		t.Fatalf("Node toolchain changed during the Portal probe: %v", err)
	}
}

func extractGateTypeScriptMappedFiles(output []byte) []string {
	var report gateTypeScriptReport
	if json.Unmarshal(output, &report) != nil {
		return nil
	}
	return report.MappedFiles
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
	goodPackage := `{"scripts":{"typecheck":"tsc -b --pretty false"},"devDependencies":{"typescript":"5.9.3","fake":"1.0.0"}}`
	write("package.json", goodPackage)
	write("package-lock.json", gateTypeScriptTestLock())
	if err := os.MkdirAll(filepath.Join(project, "node_modules", "fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("node_modules/fake/package.json", `{"name":"fake","version":"1.0.0"}`)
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
		parentOperation := fmt.Sprintf("o%07d", nextOperation)
		makeRequest := func(operationID string, check *contract.ProjectGateCheck) contract.ExecuteRequest {
			return contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID, WorkspaceDirectory: taskID + "/" + viewID,
				BindingVersion: 1, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 1, WorkspaceViewSnapshotSHA256: snapshot,
				OperationID: operationID, LeaseVersion: 1, Capability: shellCapability, Action: shellAction, Arguments: arguments, ProjectGateCheck: check}
		}
		decode := func(encoded []byte, err error) shellTaskWorkspaceResult {
			if err != nil {
				t.Fatalf("ShellHandler.Execute: %v", err)
			}
			var value shellTaskWorkspaceResult
			if err := json.Unmarshal(encoded, &value); err != nil {
				t.Fatal(err)
			}
			return value
		}
		if planned {
			preflightID := contract.ProjectGatePreflightOperationID(taskID, parentOperation, "typecheck", snapshot)
			preflightCheck := &contract.ProjectGateCheck{Version: 2, Kind: "typecheck", Phase: "preflight", ParentOperationID: parentOperation,
				WorkingDirectory: "project", WorkspaceSnapshotSHA256: snapshot}
			preflight := decode(handler.Execute(context.Background(), makeRequest(preflightID, preflightCheck)))
			if preflight.ExitCode != 0 || preflight.ProjectGatePreflightReceipt == nil {
				return preflight
			}
			executeCheck := &contract.ProjectGateCheck{Version: 2, Kind: "typecheck", Phase: "execute", ParentOperationID: parentOperation,
				WorkingDirectory: "project", WorkspaceSnapshotSHA256: snapshot, Preflight: preflight.ProjectGatePreflightReceipt}
			return decode(handler.Execute(context.Background(), makeRequest(parentOperation, executeCheck)))
		}
		return decode(handler.Execute(context.Background(), makeRequest(parentOperation, nil)))
	}
	debug := func() string {
		t.Helper()
		const debugOperation = "o9999999"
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
		preflightID := contract.ProjectGatePreflightOperationID(taskID, debugOperation, "typecheck", snapshot)
		if err := handler.beginOperation(preflightID); err != nil {
			t.Fatal(err)
		}
		request := contract.ExecuteRequest{TaskID: taskID, WorkspaceID: workspaceID, WorkspaceDirectory: taskID + "/" + viewID,
			BindingVersion: 1, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: 1, OperationID: preflightID,
			ProjectGateCheck: &contract.ProjectGateCheck{Version: 2, Kind: "typecheck", Phase: "preflight", ParentOperationID: debugOperation,
				WorkingDirectory: "project", WorkspaceSnapshotSHA256: snapshot}}
		preflight, preflightErr := handler.runGateTypeScriptPreflight(ctx, request, root, dir, jail, filepath.Join(jail, "project"), snapshot)
		handler.completeOperation(preflightID)
		if preflightErr != nil || !contract.ValidProjectGatePreflightReceipt(preflight) {
			return fmt.Sprintf("preflight verified=false error=%v", preflightErr)
		}
		if err := handler.beginOperation(debugOperation); err != nil {
			t.Fatal(err)
		}
		checked, checkErr := handler.runGateTypeScriptCheck(ctx, debugOperation, root, dir, jail, filepath.Join(jail, "project"), snapshot, preflight)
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
	write("package.json", `{"scripts":{"typecheck":"tsc -b --pretty false"},"devDependencies":{"typescript":"5.9.3","fake":"1.0.0","not-locked":"9.9.9"}}`)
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
