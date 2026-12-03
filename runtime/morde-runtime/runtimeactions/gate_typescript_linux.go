//go:build linux

package runtimeactions

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"morde-runtime/contract"
)

const (
	gateTypeScriptVersion   = "5.9.3"
	gateTypeScriptIntegrity = "sha512-jl1vZzPDinLr9eUt3J/t7V6FgNEw9QjvBPdysz9KfQDD41fQrC2Y4vKQdiaUpFT4bXlb1RHhLpp8wtm6M5TgSw=="
	// SHA-256 of sorted, newline-separated "relative-path<TAB>file-sha256"
	// entries from every file in the official 5.9.3 npm tarball. Nested
	// node_modules are never copied into the isolated compiler.
	gateTypeScriptCompilerSHA256     = "89e8e7338df5cedbcb85b6a756de9521abcfcde70ffc540aef8a015749fe9e10"
	gateTypeScriptCompilerFiles      = 132
	gateTypeScriptMaxCompilerBytes   = 128 << 20
	gateTypeScriptMaxLockBytes       = 8 << 20
	gateTypeScriptMaxInputs          = 16384
	gateTypeScriptMaxPackages        = 4096
	gateTypeScriptMaxDependencyFiles = 200000
	gateTypeScriptMaxDependencyBytes = int64(2 << 30)
	gateTypeScriptExecutionPolicy    = "typescript-solution-builder-force-isolated-v2"
)

var errGateTypeScriptUnverified = errors.New("TypeScript check cannot be verified")

// Internal facts only; the caller must bind these to the authorized gate,
// operation and candidate. Verified never means that a nonzero check passed.
type gateTypeScriptResult struct {
	Executed, Verified                                                        bool
	Check                                                                     shellGoStageResult
	ExitCode                                                                  int
	DefinitionSHA256, LockSHA256, NodeSHA256, CompilerSHA256, ToolchainSHA256 string
	ExecutionPolicy, ProbeSHA256                                              string
	DiagnosticText                                                            string
	SourceInventorySHA256, InputInventorySHA256                               string
	TargetInventorySHA256, DependencyInventorySHA256                          string
	SourceCount, InputCount, ProjectCount                                     int
	TargetCount, DependencyCount                                              int
}

type gateTypeScriptReport struct {
	Exit         int      `json:"exit"`
	Unsafe       bool     `json:"unsafe"`
	Projects     int      `json:"projects"`
	Sources      []string `json:"sources"`
	Roots        []string `json:"roots"`
	Inputs       []string `json:"inputs"`
	Diagnostics  []string `json:"diagnostics"`
	MappedFiles  []string `json:"mappedFiles"`
	Dependencies []string `json:"dependencies"`
}

type gateTypeScriptLockedPackage struct {
	Version              string            `json:"version"`
	Resolved             string            `json:"resolved"`
	Integrity            string            `json:"integrity"`
	Link                 bool              `json:"link,omitempty"`
	Dependencies         map[string]string `json:"dependencies,omitempty"`
	DevDependencies      map[string]string `json:"devDependencies,omitempty"`
	OptionalDependencies map[string]string `json:"optionalDependencies,omitempty"`
	PeerDependencies     map[string]string `json:"peerDependencies,omitempty"`
}

type gateTypeScriptLock struct {
	LockfileVersion int                                    `json:"lockfileVersion"`
	Packages        map[string]gateTypeScriptLockedPackage `json:"packages"`
}

// runGateTypeScriptPreflight records the exact TypeScript inputs available to
// the forced solution build without asking TypeScript for diagnostics.
func (h *ShellHandler) runGateTypeScriptPreflight(ctx context.Context, request contract.ExecuteRequest, root *os.Root, dir *os.File,
	jailWorkspace, jailCWD, snapshotBefore string) (contract.ProjectGatePreflightReceipt, error) {
	var receipt contract.ProjectGatePreflightReceipt
	check := request.ProjectGateCheck
	if ctx == nil || root == nil || dir == nil || check == nil || !contract.ValidProjectGateCheck(*check) ||
		check.Phase != "preflight" || check.Kind != "typecheck" || check.WorkspaceSnapshotSHA256 != snapshotBefore ||
		!filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) ||
		!pathWithinRoot("/home/gem/workspace", filepath.Clean(jailWorkspace)) ||
		!pathWithinRoot(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD)) || !validShellSHA256(snapshotBefore) ||
		request.OperationID == "" || request.TaskID == "" || request.WorkspaceID == "" || request.WorkspaceDirectory == "" ||
		request.BindingVersion < 1 || request.WorkspaceViewID == "" || request.WorkspaceCheckpointRevision < 0 ||
		request.OperationID != contract.ProjectGatePreflightOperationID(request.TaskID, check.ParentOperationID, check.Kind, snapshotBefore) {
		return receipt, nil
	}
	rootInfo, rootErr := root.Stat(".")
	workspaceInfo, workspaceErr := dir.Stat()
	if rootErr != nil || workspaceErr != nil || !rootInfo.IsDir() || !os.SameFile(rootInfo, workspaceInfo) {
		return receipt, nil
	}
	before, err := taskWorkspaceSnapshotSHA256(ctx, root)
	if err != nil || before != snapshotBefore {
		return receipt, nil
	}
	cwd, err := filepath.Rel(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD))
	if err != nil || check.WorkingDirectory != filepath.ToSlash(cwd) {
		return receipt, nil
	}
	definitionPath := filepath.Join(cwd, "package.json")
	definition, err := gateTypeScriptReadFile(root, definitionPath, contract.MaxProjectGateDefinitionBytes)
	if err != nil || !contract.ValidateProjectGateDefinition("typecheck", filepath.ToSlash(cwd), "npm run typecheck", filepath.ToSlash(definitionPath), definition) ||
		!gateTypeScriptNoProjectNPMConfig(root, cwd) || !gateTypeScriptValidShim(root, cwd) {
		return receipt, nil
	}
	lockPath := filepath.Join(cwd, "package-lock.json")
	lock, err := gateTypeScriptReadFile(root, lockPath, gateTypeScriptMaxLockBytes)
	if err != nil || !gateTypeScriptValidLock(lock) || !gateTypeScriptLockMatchesDefinition(definition, lock) {
		return receipt, nil
	}
	dependencyInventory, dependencyCount, err := gateTypeScriptDependencyInventory(ctx, root, cwd, lock)
	if err != nil {
		return receipt, nil
	}
	node, err := findTrustedExecutable([]string{"/usr/local/bin/node", "/usr/bin/node", "/bin/node"})
	if err != nil || !gateTypeScriptNoSystemNPMConfig(node) {
		return receipt, nil
	}
	toolchainBefore, _, librariesBefore, err := gateTypeScriptToolchainSHA256(ctx, node)
	if err != nil {
		return receipt, nil
	}
	compiler, err := gateTypeScriptPrepareCompiler(root, filepath.Join(cwd, "node_modules", "typescript"))
	if err != nil {
		return receipt, nil
	}
	defer func() { _ = compiler.Close(); _ = os.RemoveAll(compiler.Name()) }()
	stage, err := h.runTrustedGateStage(ctx, request.OperationID, "ts-preflight", h.gateTypeScriptCommand(node, dir, compiler, jailWorkspace, jailCWD, "preflight"))
	if err != nil || !stage.clean || stage.timedOut || stage.exitCode != 0 || stage.stdoutTruncated || stage.stderrTruncated {
		return receipt, nil
	}
	report, err := gateTypeScriptParseReport(root, stage.stdout.String(), jailWorkspace, jailCWD)
	if err != nil || report.Exit != 0 || !gateTypeScriptMappedFilesTrusted(report.MappedFiles, node, librariesBefore) {
		return receipt, nil
	}
	if _, err := gateTypeScriptDependencyInputsTrusted(root, report.Dependencies, jailWorkspace,
		filepath.Join(jailWorkspace, cwd, "node_modules"), lock); err != nil {
		return receipt, nil
	}
	targetInventory, targetCount, err := gateTypeScriptTargetInventory(report, jailWorkspace, jailCWD)
	if err != nil || targetCount == 0 {
		return receipt, nil
	}
	after, err := taskWorkspaceSnapshotSHA256(ctx, root)
	if err != nil || after != before {
		return receipt, nil
	}
	dependencyAfter, dependencyCountAfter, err := gateTypeScriptDependencyInventory(ctx, root, cwd, lock)
	if err != nil || dependencyAfter != dependencyInventory || dependencyCountAfter != dependencyCount {
		return receipt, nil
	}
	toolchainAfter, _, _, err := gateTypeScriptToolchainSHA256(ctx, node)
	if err != nil || toolchainAfter != toolchainBefore {
		return receipt, nil
	}
	definitionSum := sha256.Sum256(definition)
	lockSum := sha256.Sum256(lock)
	commandSum := sha256.Sum256([]byte(contract.ProjectGateCommand("typecheck")))
	receipt = contract.ProjectGatePreflightReceipt{
		Version: 1, Kind: "typecheck", RunnerContract: contract.ProjectGateTypeScriptRunner,
		OperationID: request.OperationID, ParentOperationID: check.ParentOperationID, TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
		WorkspaceDirectory: request.WorkspaceDirectory, BindingVersion: request.BindingVersion,
		WorkspaceViewID: request.WorkspaceViewID, WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision,
		WorkingDirectory: filepath.ToSlash(cwd), CommandSHA256: hex.EncodeToString(commandSum[:]),
		DefinitionPath: filepath.ToSlash(definitionPath), DefinitionSHA256: hex.EncodeToString(definitionSum[:]),
		DependencyLockSHA256: hex.EncodeToString(lockSum[:]), WorkspaceSnapshotSHA256: before,
		EnvironmentSHA256: contract.ProjectGateTypeScriptEnvironmentSHA256(), ToolchainSHA256: toolchainBefore,
		DependencyInventorySHA256: dependencyInventory, DependencyCount: dependencyCount,
		TargetInventorySHA256: targetInventory, TargetCount: targetCount,
	}
	receipt.PreflightSHA256, err = contract.ProjectGatePreflightSHA256(receipt)
	if err != nil || !contract.ValidProjectGatePreflightReceipt(receipt) {
		return contract.ProjectGatePreflightReceipt{}, nil
	}
	return receipt, nil
}

// runGateTypeScriptCheck is for explicitly selected project gates only. It
// remeasures every preflight fact before launching the forced solution build.
func (h *ShellHandler) runGateTypeScriptCheck(ctx context.Context, operationID string, sourceRoot *os.Root, workspaceDir *os.File,
	jailWorkspace, jailCWD, snapshotBefore string, expected contract.ProjectGatePreflightReceipt) (gateTypeScriptResult, error) {
	var result gateTypeScriptResult
	if ctx == nil || sourceRoot == nil || workspaceDir == nil || !filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) ||
		!pathWithinRoot("/home/gem/workspace", filepath.Clean(jailWorkspace)) ||
		!pathWithinRoot(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD)) || !validShellSHA256(snapshotBefore) ||
		!contract.ValidProjectGatePreflightReceipt(expected) || expected.Kind != "typecheck" ||
		expected.RunnerContract != contract.ProjectGateTypeScriptRunner || expected.OperationID == "" || expected.OperationID == operationID ||
		expected.OperationID != contract.ProjectGatePreflightOperationID(expected.TaskID, expected.ParentOperationID, expected.Kind, snapshotBefore) ||
		expected.WorkspaceSnapshotSHA256 != snapshotBefore || expected.EnvironmentSHA256 != contract.ProjectGateTypeScriptEnvironmentSHA256() {
		return result, nil
	}
	rootInfo, rootErr := sourceRoot.Stat(".")
	workspaceInfo, workspaceErr := workspaceDir.Stat()
	if rootErr != nil || workspaceErr != nil || !rootInfo.IsDir() || !os.SameFile(rootInfo, workspaceInfo) {
		return result, nil
	}
	before, err := taskWorkspaceSnapshotSHA256(ctx, sourceRoot)
	if err != nil || before != snapshotBefore {
		return result, nil
	}
	cwd, err := filepath.Rel(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD))
	if err != nil {
		return result, nil
	}
	if !gateTypeScriptNoProjectNPMConfig(sourceRoot, cwd) {
		return result, nil
	}
	definitionPath := filepath.Join(cwd, "package.json")
	definition, err := gateTypeScriptReadFile(sourceRoot, definitionPath, contract.MaxProjectGateDefinitionBytes)
	if err != nil || !contract.ValidateProjectGateDefinition("typecheck", filepath.ToSlash(cwd), "npm run typecheck", filepath.ToSlash(definitionPath), definition) {
		return result, nil
	}
	definitionSum := sha256.Sum256(definition)
	commandSum := sha256.Sum256([]byte(contract.ProjectGateCommand("typecheck")))
	if expected.WorkingDirectory != filepath.ToSlash(cwd) || expected.DefinitionPath != filepath.ToSlash(definitionPath) ||
		expected.DefinitionSHA256 != hex.EncodeToString(definitionSum[:]) || expected.CommandSHA256 != hex.EncodeToString(commandSum[:]) {
		return result, nil
	}
	lockPath := filepath.Join(cwd, "package-lock.json")
	lock, err := gateTypeScriptReadFile(sourceRoot, lockPath, gateTypeScriptMaxLockBytes)
	if err != nil || !gateTypeScriptValidLock(lock) || !gateTypeScriptLockMatchesDefinition(definition, lock) {
		return result, nil
	}
	lockSum := sha256.Sum256(lock)
	if expected.DependencyLockSHA256 != hex.EncodeToString(lockSum[:]) {
		return result, nil
	}
	dependencyInventory, dependencyCount, err := gateTypeScriptDependencyInventory(ctx, sourceRoot, cwd, lock)
	if err != nil {
		return result, nil
	}
	if dependencyInventory != expected.DependencyInventorySHA256 || dependencyCount != expected.DependencyCount {
		return result, nil
	}
	// npm resolves tsc through this project-local shim. A different executable
	// or symlink target is not equivalent to the verified TypeScript package.
	if !gateTypeScriptValidShim(sourceRoot, cwd) {
		return result, nil
	}
	node, err := findTrustedExecutable([]string{"/usr/local/bin/node", "/usr/bin/node", "/bin/node"})
	if err != nil {
		return result, nil
	}
	if !gateTypeScriptNoSystemNPMConfig(node) {
		return result, nil
	}
	toolchainBefore, nodeBefore, librariesBefore, err := gateTypeScriptToolchainSHA256(ctx, node)
	if err != nil {
		return result, nil
	}
	if toolchainBefore != expected.ToolchainSHA256 {
		return result, nil
	}
	compiler, err := gateTypeScriptPrepareCompiler(sourceRoot, filepath.Join(cwd, "node_modules", "typescript"))
	if err != nil {
		return result, nil
	}
	defer os.RemoveAll(compiler.Name())
	defer compiler.Close()
	command := h.gateTypeScriptCommand(node, workspaceDir, compiler, jailWorkspace, jailCWD, "execute")
	stage, err := h.runTrustedGateStage(ctx, operationID, "ts-check", command)
	result.Check = stage
	if err != nil {
		return result, err
	}
	result.Executed = stage.clean && !stage.timedOut
	if !result.Executed || stage.exitCode != 0 || stage.stdoutTruncated || stage.stderrTruncated {
		return result, nil
	}
	report, err := gateTypeScriptParseReport(sourceRoot, stage.stdout.String(), jailWorkspace, jailCWD)
	if err != nil || !gateTypeScriptMappedFilesTrusted(report.MappedFiles, node, librariesBefore) {
		return result, nil
	}
	dependencyInputs, err := gateTypeScriptDependencyInputsTrusted(sourceRoot, report.Dependencies, jailWorkspace,
		filepath.Join(jailWorkspace, cwd, "node_modules"), lock)
	if err != nil {
		return result, nil
	}
	if !gateTypeScriptTargetMatchesPreflight(report, jailWorkspace, jailCWD, expected.TargetInventorySHA256, expected.TargetCount) {
		return result, nil
	}
	after, err := taskWorkspaceSnapshotSHA256(ctx, sourceRoot)
	if err != nil || after != before {
		return result, nil
	}
	toolchainAfter, nodeAfter, _, err := gateTypeScriptToolchainSHA256(ctx, node)
	if err != nil || nodeAfter != nodeBefore || toolchainAfter != toolchainBefore {
		return result, nil
	}
	dependencyAfter, dependencyCountAfter, err := gateTypeScriptDependencyInventory(ctx, sourceRoot, cwd, lock)
	if err != nil || dependencyAfter != dependencyInventory || dependencyCountAfter != dependencyCount ||
		dependencyAfter != expected.DependencyInventorySHA256 || dependencyCountAfter != expected.DependencyCount {
		return result, nil
	}
	result.Verified = true
	result.ExitCode = report.Exit
	probeSum := sha256.Sum256([]byte(gateTypeScriptProbe))
	result.DefinitionSHA256 = hex.EncodeToString(definitionSum[:])
	result.LockSHA256 = hex.EncodeToString(lockSum[:])
	result.NodeSHA256 = nodeBefore
	result.CompilerSHA256 = gateTypeScriptCompilerSHA256
	result.ToolchainSHA256 = toolchainBefore
	result.ExecutionPolicy, result.ProbeSHA256 = gateTypeScriptExecutionPolicy, hex.EncodeToString(probeSum[:])
	if report.Exit != 0 {
		result.DiagnosticText = gateTypeScriptDiagnosticText(report.Diagnostics)
	}
	result.SourceInventorySHA256 = hashStringInventory(report.Sources)
	result.InputInventorySHA256 = hashStringInventory(append(append([]string(nil), report.Inputs...), dependencyInputs...))
	result.TargetInventorySHA256, result.TargetCount = expected.TargetInventorySHA256, expected.TargetCount
	result.SourceCount, result.InputCount, result.ProjectCount = len(report.Sources), len(dependencyInputs), report.Projects
	result.DependencyInventorySHA256, result.DependencyCount = dependencyInventory, dependencyCount
	return result, nil
}

// Project and Workspace npm configuration can alter the script shell. The
// sandbox supplies an empty HOME; all project-level npmrc files are rejected.
func gateTypeScriptNoProjectNPMConfig(root *os.Root, cwd string) bool {
	if root == nil || filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd || cwd == ".." || strings.HasPrefix(cwd, ".."+string(filepath.Separator)) {
		return false
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := root.Lstat(filepath.Join(dir, ".npmrc")); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		// npm prepends each ancestor's .bin to PATH; tsc's env shebang
		// otherwise may run a project-provided node instead of the Runtime's.
		if _, err := root.Lstat(filepath.Join(dir, "node_modules", ".bin", "node")); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if dir == "." {
			return true
		}
	}
}

// The ordinary shell resolves npm from PATH and supplies an empty HOME. The
// supported npm layout has a fixed default prefix; reject nonstandard npm
// layouts or any global/builtin npmrc instead of guessing its script shell.
func gateTypeScriptNoSystemNPMConfig(node string) bool {
	if node != "/usr/local/bin/node" {
		return false
	}
	npm := "/usr/local/bin/npm"
	info, err := os.Lstat(npm)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Readlink(npm)
	if err != nil || target != "../lib/node_modules/npm/bin/npm-cli.js" {
		return false
	}
	if _, _, err := gateTypeScriptTrustedSystemFile(npm); err != nil {
		return false
	}
	for _, name := range []string{"/usr/local/etc/npmrc", "/usr/local/lib/node_modules/npm/npmrc"} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func gateTypeScriptDiagnosticText(diagnostics []string) string {
	var lines []string
	length := 0
	for _, diagnostic := range diagnostics {
		if len(lines) >= 20 {
			break
		}
		text := strings.Map(func(r rune) rune {
			if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
				return -1
			}
			return r
		}, diagnostic)
		if len(text) > 1024 {
			text = text[:1024]
			for !utf8.ValidString(text) {
				text = text[:len(text)-1]
			}
		}
		if text == "" || length+len(text) > 8192 {
			continue
		}
		lines = append(lines, text)
		length += len(text)
	}
	return strings.Join(lines, "\n")
}

func gateTypeScriptValidShim(root *os.Root, cwd string) bool {
	for _, parent := range []string{filepath.Join(cwd, "node_modules"), filepath.Join(cwd, "node_modules", ".bin")} {
		info, err := root.Lstat(parent)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	shim := filepath.Join(cwd, "node_modules", ".bin", "tsc")
	info, err := root.Lstat(shim)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := root.Readlink(shim)
	return err == nil && target == "../typescript/bin/tsc"
}

func gateTypeScriptReadFile(root *os.Root, path string, max int64) ([]byte, error) {
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > max {
		return nil, errGateTypeScriptUnverified
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(data)) > max {
		return nil, errGateTypeScriptUnverified
	}
	return data, nil
}

func gateTypeScriptValidLock(data []byte) bool {
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	if !gateTypeScriptUniqueJSON(decoder, 0) {
		return false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false
	}
	var lock gateTypeScriptLock
	if json.Unmarshal(data, &lock) != nil || (lock.LockfileVersion != 2 && lock.LockfileVersion != 3) ||
		lock.Packages == nil || len(lock.Packages) < 2 || len(lock.Packages) > gateTypeScriptMaxPackages {
		return false
	}
	compiler, ok := lock.Packages["node_modules/typescript"]
	if !ok || compiler.Version != gateTypeScriptVersion || compiler.Integrity != gateTypeScriptIntegrity {
		return false
	}
	for name, pkg := range lock.Packages {
		if name == "" {
			continue
		}
		if !strings.HasPrefix(name, "node_modules/") || path.Clean(name) != name || strings.ContainsAny(name, "\\\x00\r\n") ||
			strings.Contains(name, "/../") || strings.HasSuffix(name, "/..") || strings.Contains(name, "/./") ||
			pkg.Link || pkg.Version == "" || strings.ContainsAny(pkg.Version, "\x00\r\n") || !gateTypeScriptNPMIntegrity(pkg.Integrity) ||
			!gateTypeScriptNPMResolved(pkg.Resolved) {
			return false
		}
	}
	return true
}

func gateTypeScriptLockMatchesDefinition(definition, lockData []byte) bool {
	var packageJSON struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
	}
	var lock gateTypeScriptLock
	if json.Unmarshal(definition, &packageJSON) != nil || json.Unmarshal(lockData, &lock) != nil {
		return false
	}
	root, ok := lock.Packages[""]
	if !ok {
		// Old package-lock v2/v3 files may omit the root entry only when no
		// direct dependencies are declared. npm-generated locks normally have it.
		return len(packageJSON.Dependencies)+len(packageJSON.DevDependencies)+len(packageJSON.OptionalDependencies)+len(packageJSON.PeerDependencies) == 0
	}
	return gateTypeScriptSamePackageSpecs(packageJSON.Dependencies, root.Dependencies) &&
		gateTypeScriptSamePackageSpecs(packageJSON.DevDependencies, root.DevDependencies) &&
		gateTypeScriptSamePackageSpecs(packageJSON.OptionalDependencies, root.OptionalDependencies) &&
		gateTypeScriptSamePackageSpecs(packageJSON.PeerDependencies, root.PeerDependencies)
}

func gateTypeScriptSamePackageSpecs(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for name, version := range left {
		if version == "" || right[name] != version {
			return false
		}
	}
	return true
}

func gateTypeScriptNPMIntegrity(value string) bool {
	parts := strings.Fields(value)
	if len(parts) == 0 || len(parts) > 4 {
		return false
	}
	seen, hasSHA512 := make(map[string]bool), false
	for _, part := range parts {
		algorithm, encoded, ok := strings.Cut(part, "-")
		if !ok || seen[algorithm] || (algorithm != "sha512" && algorithm != "sha384" && algorithm != "sha256" && algorithm != "sha1") {
			return false
		}
		seen[algorithm] = true
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(encoded)
		}
		if err != nil {
			return false
		}
		want := map[string]int{"sha512": 64, "sha384": 48, "sha256": 32, "sha1": 20}[algorithm]
		if len(decoded) != want {
			return false
		}
		hasSHA512 = hasSHA512 || algorithm == "sha512"
	}
	return hasSHA512
}

func gateTypeScriptNPMResolved(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Host == "registry.npmjs.org" && u.User == nil &&
		u.RawQuery == "" && u.Fragment == "" && strings.HasPrefix(u.Path, "/") && !strings.ContainsAny(value, "\x00\r\n")
}

// shortcut: lock SRI fixes the requested npm package identities, while this
// inventory fingerprints installed package bytes; independently checking
// tarball origin requires a populated offline npm cache.
func gateTypeScriptDependencyInventory(ctx context.Context, root *os.Root, cwd string, lockData []byte) (string, int, error) {
	if ctx == nil || root == nil || !gateTypeScriptValidLock(lockData) || filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd ||
		cwd == ".." || strings.HasPrefix(cwd, ".."+string(filepath.Separator)) {
		return "", 0, errGateTypeScriptUnverified
	}
	var lock gateTypeScriptLock
	if json.Unmarshal(lockData, &lock) != nil {
		return "", 0, errGateTypeScriptUnverified
	}
	nodeModules := filepath.Join(cwd, "node_modules")
	info, err := root.Lstat(nodeModules)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", 0, errGateTypeScriptUnverified
	}
	rootPath, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", 0, errGateTypeScriptUnverified
	}
	modulesPath, err := filepath.EvalSymlinks(filepath.Join(root.Name(), nodeModules))
	if err != nil || !pathWithinRoot(rootPath, modulesPath) {
		return "", 0, errGateTypeScriptUnverified
	}
	var entries []string
	var total int64
	err = fs.WalkDir(root.FS(), filepath.ToSlash(nodeModules), func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil || len(entries) >= gateTypeScriptMaxDependencyFiles {
			return errGateTypeScriptUnverified
		}
		fileInfo, err := root.Lstat(name)
		if err != nil {
			return errGateTypeScriptUnverified
		}
		mode := strconv.FormatUint(uint64(fileInfo.Mode().Perm()), 8)
		switch {
		case fileInfo.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(name)
			resolved, resolveErr := filepath.EvalSymlinks(filepath.Join(root.Name(), filepath.FromSlash(name)))
			if err != nil || resolveErr != nil || filepath.IsAbs(target) || !pathWithinRoot(modulesPath, resolved) {
				return errGateTypeScriptUnverified
			}
			relativeTarget, err := filepath.Rel(modulesPath, resolved)
			if err != nil {
				return errGateTypeScriptUnverified
			}
			entries = append(entries, "link:"+filepath.ToSlash(name)+":"+mode+":"+target+":"+filepath.ToSlash(relativeTarget))
		case fileInfo.IsDir():
			entries = append(entries, "dir:"+filepath.ToSlash(name)+":"+mode)
		case fileInfo.Mode().IsRegular():
			if fileInfo.Size() < 0 || fileInfo.Size() > gateTypeScriptMaxDependencyBytes-total {
				return errGateTypeScriptUnverified
			}
			file, err := root.Open(name)
			if err != nil {
				return errGateTypeScriptUnverified
			}
			digest := sha256.New()
			n, copyErr := io.Copy(digest, io.LimitReader(file, gateTypeScriptMaxDependencyBytes-total+1))
			closeErr := file.Close()
			if copyErr != nil || closeErr != nil || n != fileInfo.Size() {
				return errGateTypeScriptUnverified
			}
			total += n
			entries = append(entries, "file:"+filepath.ToSlash(name)+":"+mode+":"+hex.EncodeToString(digest.Sum(nil)))
		default:
			return errGateTypeScriptUnverified
		}
		return nil
	})
	if err != nil || len(entries) == 0 {
		return "", 0, errGateTypeScriptUnverified
	}
	lockSum := sha256.Sum256(lockData)
	entries = append(entries, "package-lock:"+hex.EncodeToString(lockSum[:]))
	packageCount := len(lock.Packages)
	if _, ok := lock.Packages[""]; ok {
		packageCount--
	}
	return hashStringInventory(entries), packageCount, nil
}

func gateTypeScriptUniqueJSON(decoder *json.Decoder, depth int) bool {
	if depth > 128 {
		return false
	}
	t, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return true
	}
	switch delim {
	case '{':
		keys := make(map[string]bool)
		for decoder.More() {
			key, err := decoder.Token()
			s, ok := key.(string)
			if err != nil || !ok || keys[s] {
				return false
			}
			keys[s] = true
			if !gateTypeScriptUniqueJSON(decoder, depth+1) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for decoder.More() {
			if !gateTypeScriptUniqueJSON(decoder, depth+1) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim(']')
	}
	return false
}

// Only verified bytes are exposed in the sandbox. The source package may
// contain arbitrary nested node_modules, so these are not copied or executed.
func gateTypeScriptPrepareCompiler(root *os.Root, relative string) (*os.File, error) {
	compiler, err := root.OpenRoot(relative)
	if err != nil {
		return nil, errGateTypeScriptUnverified
	}
	defer compiler.Close()
	temp, err := os.MkdirTemp("", "morde-ts-compiler-")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(temp)
		}
	}()
	var entries []string
	var total int64
	err = fs.WalkDir(compiler.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == "node_modules" && entry.IsDir() {
			return fs.SkipDir
		}
		if strings.ContainsAny(path, "\t\r\n\x00") {
			return errGateTypeScriptUnverified
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(temp, path), 0o755)
		}
		if !entry.Type().IsRegular() || len(entries) >= gateTypeScriptCompilerFiles {
			return errGateTypeScriptUnverified
		}
		f, err := compiler.Open(path)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > gateTypeScriptMaxCompilerBytes-total {
			_ = f.Close()
			return errGateTypeScriptUnverified
		}
		out, err := os.OpenFile(filepath.Join(temp, path), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
		if err != nil {
			_ = f.Close()
			return err
		}
		hash := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(out, hash), io.LimitReader(f, gateTypeScriptMaxCompilerBytes-total+1))
		closeOut, closeIn := out.Close(), f.Close()
		if copyErr != nil || closeOut != nil || closeIn != nil || n != info.Size() {
			return errGateTypeScriptUnverified
		}
		total += n
		entries = append(entries, filepath.ToSlash(path)+"\t"+hex.EncodeToString(hash.Sum(nil)))
		return nil
	})
	if err != nil || len(entries) != gateTypeScriptCompilerFiles {
		return nil, errGateTypeScriptUnverified
	}
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	if hex.EncodeToString(sum[:]) != gateTypeScriptCompilerSHA256 {
		return nil, errGateTypeScriptUnverified
	}
	// The child is unprivileged; it can traverse but cannot mutate this copy.
	if err := os.Chmod(temp, 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(temp)
	if err != nil {
		return nil, err
	}
	keep = true
	return f, nil
}

func gateTypeScriptFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 512<<20 {
		return "", errGateTypeScriptUnverified
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Runtime system binaries and libraries are trusted only when their complete
// path is root-owned and cannot be changed by the unprivileged workspace user.
func gateTypeScriptTrustedSystemFile(path string) (string, string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(resolved) {
		return "", "", fmt.Errorf("resolve %s: %w", path, errGateTypeScriptUnverified)
	}
	for current := resolved; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 {
			return "", "", fmt.Errorf("permissions %s: %w", current, errGateTypeScriptUnverified)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || (current == resolved && !info.Mode().IsRegular()) || (current != resolved && !info.IsDir()) {
			return "", "", fmt.Errorf("owner or type %s: %w", current, errGateTypeScriptUnverified)
		}
		if current == "/" {
			break
		}
	}
	digest, err := gateTypeScriptFileSHA256(resolved)
	return resolved, digest, err
}

// ldd runs only on root-owned Runtime executables, with no inherited loader
// variables. Unknown, missing or untrusted libraries fail closed.
func gateTypeScriptExecutableChain(ctx context.Context, executable string) (string, string, map[string]bool, error) {
	resolvedNode, nodeSHA, err := gateTypeScriptTrustedSystemFile(executable)
	if err != nil {
		return "", "", nil, fmt.Errorf("executable: %w", err)
	}
	ldd, err := findTrustedExecutable([]string{"/usr/bin/ldd", "/bin/ldd"})
	if err != nil {
		return "", "", nil, fmt.Errorf("ldd executable: %w", err)
	}
	if _, _, err = gateTypeScriptTrustedSystemFile(ldd); err != nil {
		return "", "", nil, fmt.Errorf("ldd file: %w", err)
	}
	boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(boundedCtx, ldd, resolvedNode)
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	output, err := command.Output()
	if err != nil || len(output) == 0 || len(output) > 64<<10 {
		return "", "", nil, fmt.Errorf("ldd: %w", errGateTypeScriptUnverified)
	}
	items := []string{"executable:" + resolvedNode + ":" + nodeSHA}
	libraries := map[string]bool{resolvedNode: true}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if (fields[0] == "linux-vdso.so.1" || fields[0] == "linux-gate.so.1") && len(fields) == 2 {
			continue
		}
		var candidate string
		switch {
		case len(fields) == 4 && fields[1] == "=>" && strings.HasPrefix(fields[3], "(0x"):
			candidate = fields[2]
		case len(fields) == 2 && strings.HasPrefix(fields[1], "(0x"):
			candidate = fields[0]
		default:
			return "", "", nil, fmt.Errorf("ldd entry %q: %w", line, errGateTypeScriptUnverified)
		}
		if !filepath.IsAbs(candidate) {
			return "", "", nil, errGateTypeScriptUnverified
		}
		resolved, digest, err := gateTypeScriptTrustedSystemFile(candidate)
		if err != nil || libraries[resolved] {
			return "", "", nil, fmt.Errorf("library %s: %w", candidate, errGateTypeScriptUnverified)
		}
		libraries[resolved] = true
		items = append(items, "library:"+resolved+":"+digest)
	}
	if len(libraries) < 2 {
		return "", "", nil, errGateTypeScriptUnverified
	}
	return hashStringInventory(items), nodeSHA, libraries, nil
}

// npm's JS entry can load its bundled modules, so the complete installed npm
// tree and the actual script shells are part of the measured toolchain.
func gateTypeScriptToolchainSHA256(ctx context.Context, node string) (string, string, map[string]bool, error) {
	nodeChain, nodeSHA, nodeLibraries, err := gateTypeScriptExecutableChain(ctx, node)
	if err != nil {
		return "", "", nil, err
	}
	items := []string{"node:" + nodeChain, "typescript:" + gateTypeScriptCompilerSHA256}
	for _, executable := range []string{"/bin/bash", "/bin/sh", "/usr/bin/env"} {
		chain, _, _, err := gateTypeScriptExecutableChain(ctx, executable)
		if err != nil {
			return "", "", nil, err
		}
		items = append(items, "shell:"+executable+":"+chain)
	}
	npm, err := gateTypeScriptNPMTreeSHA256(ctx, "/usr/local/lib/node_modules/npm")
	if err != nil {
		return "", "", nil, err
	}
	items = append(items, "npm:"+npm)
	return hashStringInventory(items), nodeSHA, nodeLibraries, nil
}

func gateTypeScriptNPMTreeSHA256(ctx context.Context, root string) (string, error) {
	if _, _, err := gateTypeScriptTrustedSystemFile(filepath.Join(root, "bin", "npm-cli.js")); err != nil {
		return "", err
	}
	var items []string
	var total int64
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return errGateTypeScriptUnverified
		}
		info, err := os.Lstat(name)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 {
			return errGateTypeScriptUnverified
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return errGateTypeScriptUnverified
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() || len(items) >= 10000 || info.Size() > 256<<20-total {
			return errGateTypeScriptUnverified
		}
		digest, err := gateTypeScriptFileSHA256(name)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil || strings.ContainsAny(relative, "\x00\r\n") {
			return errGateTypeScriptUnverified
		}
		items = append(items, filepath.ToSlash(relative)+":"+strconv.FormatUint(uint64(info.Mode().Perm()), 8)+":"+digest)
		total += info.Size()
		return nil
	})
	if err != nil || len(items) == 0 {
		return "", errGateTypeScriptUnverified
	}
	return hashStringInventory(items), nil
}

// A mapped library not found in the pre-execution dependency inventory may
// have been loaded dynamically, so it cannot receive a trusted receipt.
func gateTypeScriptMappedFilesTrusted(mapped []string, node string, allowed map[string]bool) bool {
	if len(mapped) == 0 || len(mapped) > 256 || len(allowed) < 2 {
		return false
	}
	nodePath, err := filepath.EvalSymlinks(node)
	if err != nil {
		return false
	}
	seenNode := false
	seen := make(map[string]bool)
	for _, file := range mapped {
		if !filepath.IsAbs(file) || filepath.Clean(file) != file {
			return false
		}
		resolved, err := filepath.EvalSymlinks(file)
		if err != nil || (!allowed[resolved] && resolved != "/tmp/morde-ts-compiler/lib/typescript.js") || seen[resolved] {
			return false
		}
		seen[resolved] = true
		if resolved == nodePath {
			seenNode = true
		}
	}
	return seenNode
}

func (h *ShellHandler) gateTypeScriptCommand(node string, workspaceDir, compiler *os.File, jailWorkspace, jailCWD, mode string) *exec.Cmd {
	args := append([]string(nil), h.bwrapBase...)
	args = append(args, "--dir", "/dev", "--dev", "/dev", "--dir", "/proc", "--proc", "/proc",
		"--size", strconv.Itoa(maxTempBytes), "--tmpfs", "/tmp", "--dir", "/home", "--dir", "/home/gem", "--dir", "/home/gem/workspace",
		"--clearenv", "--setenv", "HOME", "/home/gem", "--setenv", "PATH", "/usr/bin:/bin", "--setenv", "LANG", "C.UTF-8",
		"--setenv", "PWD", jailCWD)
	relativeJail, _ := filepath.Rel("/home/gem/workspace", jailWorkspace)
	parent := "/home/gem/workspace"
	for _, component := range strings.Split(relativeJail, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		args = append(args, "--dir", parent)
	}
	args = append(args, "--dir", "/tmp/morde-ts-compiler", "--ro-bind", "/proc/self/fd/4", "/tmp/morde-ts-compiler",
		"--ro-bind", "/proc/self/fd/3", jailWorkspace, "--chdir", jailCWD,
		"--", h.setprivPath, "--no-new-privs", "--", node, "--no-addons", "-e", gateTypeScriptProbe, jailWorkspace, mode)
	command := exec.Command(h.bwrapPath, args...)
	command.ExtraFiles = []*os.File{workspaceDir, compiler}
	return command
}

func gateTypeScriptParseReport(root *os.Root, output, workspace, cwd string) (gateTypeScriptReport, error) {
	var report gateTypeScriptReport
	if len(output) == 0 || len(output) > maxTrustedGoCaptureBytes || json.Unmarshal([]byte(output), &report) != nil || report.Unsafe ||
		report.Exit < 0 || report.Exit > 2 || report.Projects < 1 || report.Projects > 32 || len(report.Sources) == 0 ||
		len(report.Roots) == 0 || len(report.Inputs) == 0 || len(report.Sources) > gateTypeScriptMaxInputs ||
		len(report.Roots) > gateTypeScriptMaxInputs || len(report.Inputs) > gateTypeScriptMaxInputs ||
		len(report.Dependencies) > gateTypeScriptMaxInputs ||
		!filepath.IsAbs(cwd) || !pathWithinRoot(workspace, cwd) {
		return report, errGateTypeScriptUnverified
	}
	inputs := make(map[string]bool)
	for _, input := range report.Inputs {
		if !filepath.IsAbs(input) || filepath.Clean(input) != input || !pathWithinRoot(workspace, input) {
			return report, errGateTypeScriptUnverified
		}
		rel, err := filepath.Rel(workspace, input)
		if err != nil || gateTypeScriptNodeModules(rel) || inputs[rel] {
			return report, errGateTypeScriptUnverified
		}
		info, err := root.Stat(rel)
		if err != nil || !info.Mode().IsRegular() {
			return report, errGateTypeScriptUnverified
		}
		inputs[rel] = true
	}
	seen := make(map[string]bool)
	for _, source := range report.Sources {
		rel, err := filepath.Rel(workspace, source)
		if err != nil || !filepath.IsAbs(source) || !pathWithinRoot(workspace, source) || gateTypeScriptNodeModules(rel) || !inputs[rel] || seen[rel] || !gateTypeScriptSource(rel) {
			return report, errGateTypeScriptUnverified
		}
		seen[rel] = true
	}
	for _, source := range report.Roots {
		rel, err := filepath.Rel(workspace, source)
		if err != nil || !filepath.IsAbs(source) || !pathWithinRoot(cwd, source) || !seen[rel] {
			return report, errGateTypeScriptUnverified
		}
	}
	dependencyRoot := filepath.Join(cwd, "node_modules")
	dependencySeen := make(map[string]bool)
	for _, dependency := range report.Dependencies {
		rel, err := filepath.Rel(workspace, dependency)
		if err != nil || !filepath.IsAbs(dependency) || !pathWithinRoot(dependencyRoot, filepath.Join(workspace, rel)) || dependencySeen[rel] {
			return report, errGateTypeScriptUnverified
		}
		info, err := root.Stat(rel)
		if err != nil || !info.Mode().IsRegular() {
			return report, errGateTypeScriptUnverified
		}
		dependencySeen[rel] = true
	}
	return report, nil
}

func gateTypeScriptSource(name string) bool {
	name = strings.ToLower(name)
	return strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".tsx") || strings.HasSuffix(name, ".mts") || strings.HasSuffix(name, ".cts")
}

func gateTypeScriptNodeModules(relative string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(relative), "/") {
		if segment == "node_modules" {
			return true
		}
	}
	return false
}

func gateTypeScriptTargetInventory(report gateTypeScriptReport, workspace, cwd string) (string, int, error) {
	if !filepath.IsAbs(workspace) || !filepath.IsAbs(cwd) || !pathWithinRoot(workspace, cwd) ||
		len(report.Sources) == 0 || len(report.Roots) == 0 || report.Projects < 1 {
		return "", 0, errGateTypeScriptUnverified
	}
	items := []string{"projects:" + strconv.Itoa(report.Projects)}
	seen := make(map[string]bool)
	for _, root := range report.Roots {
		if !filepath.IsAbs(root) || !pathWithinRoot(cwd, root) {
			return "", 0, errGateTypeScriptUnverified
		}
		rel, err := filepath.Rel(workspace, root)
		if err != nil || gateTypeScriptNodeModules(rel) || seen["root:"+rel] {
			return "", 0, errGateTypeScriptUnverified
		}
		seen["root:"+rel] = true
		items = append(items, "root:"+filepath.ToSlash(rel))
	}
	sourceSet := make(map[string]bool)
	for _, source := range report.Sources {
		if !filepath.IsAbs(source) || !pathWithinRoot(workspace, source) {
			return "", 0, errGateTypeScriptUnverified
		}
		rel, err := filepath.Rel(workspace, source)
		if err != nil || gateTypeScriptNodeModules(rel) || !gateTypeScriptSource(rel) || sourceSet[rel] {
			return "", 0, errGateTypeScriptUnverified
		}
		sourceSet[rel] = true
		items = append(items, "source:"+filepath.ToSlash(rel))
	}
	for _, root := range report.Roots {
		rel, _ := filepath.Rel(workspace, root)
		if !sourceSet[rel] {
			return "", 0, errGateTypeScriptUnverified
		}
	}
	return hashStringInventory(items), len(sourceSet), nil
}

func gateTypeScriptTargetMatchesPreflight(report gateTypeScriptReport, workspace, cwd, expectedDigest string, expectedCount int) bool {
	digest, count, err := gateTypeScriptTargetInventory(report, workspace, cwd)
	return err == nil && digest == expectedDigest && count == expectedCount
}

func gateTypeScriptDependencyInputsTrusted(root *os.Root, dependencies []string, workspace, nodeModules string, lockData []byte) ([]string, error) {
	if root == nil || !filepath.IsAbs(workspace) || !filepath.IsAbs(nodeModules) || !pathWithinRoot(workspace, nodeModules) ||
		!gateTypeScriptValidLock(lockData) {
		return nil, errGateTypeScriptUnverified
	}
	var lock gateTypeScriptLock
	if json.Unmarshal(lockData, &lock) != nil {
		return nil, errGateTypeScriptUnverified
	}
	nodeModulesRelative, err := filepath.Rel(workspace, nodeModules)
	if err != nil {
		return nil, errGateTypeScriptUnverified
	}
	allowed := make(map[string]bool, len(lock.Packages))
	for packagePath, item := range lock.Packages {
		if packagePath == "" {
			continue
		}
		allowed[gateTypeScriptLockPackageName(packagePath)+"@"+item.Version] = true
	}
	seen := make(map[string]bool)
	var inventory []string
	for _, dependency := range dependencies {
		if !filepath.IsAbs(dependency) || filepath.Clean(dependency) != dependency || !pathWithinRoot(nodeModules, dependency) {
			return nil, errGateTypeScriptUnverified
		}
		rel, err := filepath.Rel(workspace, dependency)
		if err != nil || gateTypeScriptNodeModules(filepath.Dir(rel)) == false {
			return nil, errGateTypeScriptUnverified
		}
		if seen[rel] {
			return nil, errGateTypeScriptUnverified
		}
		seen[rel] = true
		found := false
		for dir := filepath.Dir(rel); pathWithinRoot(nodeModulesRelative, dir); dir = filepath.Dir(dir) {
			manifest, err := gateTypeScriptReadFile(root, filepath.Join(dir, "package.json"), 1<<20)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, errGateTypeScriptUnverified
			}
			var identity struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			}
			if json.Unmarshal(manifest, &identity) != nil || identity.Name == "" || identity.Version == "" {
				return nil, errGateTypeScriptUnverified
			}
			packageIdentity := identity.Name + "@" + identity.Version
			if !allowed[packageIdentity] {
				return nil, errGateTypeScriptUnverified
			}
			inventory = append(inventory, "package:"+packageIdentity, "file:"+filepath.ToSlash(rel))
			found = true
			break
		}
		if !found {
			return nil, errGateTypeScriptUnverified
		}
	}
	sort.Strings(inventory)
	return inventory, nil
}

func gateTypeScriptLockPackageName(packagePath string) string {
	index := strings.LastIndex(packagePath, "node_modules/")
	if index < 0 {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(packagePath[index:], "node_modules/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return ""
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) < 2 || parts[1] == "" {
			return ""
		}
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// The fixed script records the exact project closure and dependency reads. Its
// preflight mode builds TypeScript Programs but never requests diagnostics.
const gateTypeScriptProbe = `
const fs = require('node:fs');
const path = require('node:path');
const ts = require('/tmp/morde-ts-compiler/lib/typescript.js');
const root = path.resolve(process.argv[1]);
const scope = path.resolve(process.cwd());
const mode = process.argv[2];
const compiler = '/tmp/morde-ts-compiler';
const report = {exit: 2, unsafe: false, projects: 0, roots: [], sources: [], inputs: [], diagnostics: [], mappedFiles: [], dependencies: []};
const roots = new Set(), sources = new Set(), inputs = new Set(), dependencies = new Set();
const inside = (base, value) => value === base || value.startsWith(base + '/');
const allowed = p => inside(root, p) || inside(compiler, p);
const modulePath = p => p.split('/').includes('node_modules');
if (!inside(root, scope) || !['preflight', 'execute'].includes(mode)) report.unsafe = true;
function resolveExisting(p) {
  const abs = path.resolve(p);
  if (!allowed(abs)) return undefined;
  try {
    const real = fs.realpathSync(abs);
    if (!allowed(real)) { report.unsafe = true; return undefined; }
    return real;
  } catch (_) { return undefined; }
}
const sys = {...ts.sys};
sys.readFile = (p, ...rest) => {
  if (p.endsWith('.tsbuildinfo')) return undefined;
  const real = resolveExisting(p);
  if (!real) { if (!allowed(path.resolve(p))) report.unsafe = true; return undefined; }
  const content = ts.sys.readFile(real, ...rest);
  if (content !== undefined && inside(root, real)) {
    if (modulePath(real)) dependencies.add(real);
    else inputs.add(real);
  }
  return content;
};
sys.fileExists = p => !p.endsWith('.tsbuildinfo') && !!resolveExisting(p) && ts.sys.fileExists(p);
sys.directoryExists = p => !!resolveExisting(p) && ts.sys.directoryExists(p);
sys.realpath = p => resolveExisting(p) || path.resolve(p);
sys.getDirectories = p => {
  if (!allowed(path.resolve(p))) { report.unsafe = true; return []; }
  const real = resolveExisting(p);
  if (!real) return [];
  return ts.sys.getDirectories(real).filter(x => !!resolveExisting(path.resolve(real, x)));
};
sys.readDirectory = (p, ...rest) => {
  if (!allowed(path.resolve(p))) { report.unsafe = true; return []; }
  const real = resolveExisting(p);
  if (!real) return [];
  for (const patterns of [rest[1], rest[2]]) {
    if (!Array.isArray(patterns)) continue;
    for (const pattern of patterns) {
      if (typeof pattern !== 'string' || !inside(inside(root, real) ? root : compiler, path.resolve(real, pattern))) report.unsafe = true;
    }
  }
  return ts.sys.readDirectory(real, ...rest).filter(x => !!resolveExisting(x));
};
function rememberProgram(program) {
  const options = program.getCompilerOptions();
  report.projects++;
  if (options.noCheck || options.allowJs || options.checkJs) {
    report.unsafe = true;
  }
  for (const file of program.getRootFileNames()) {
    const real = resolveExisting(file);
    if (!real || !inside(scope, real) || !/\.(ts|tsx|mts|cts)$/i.test(real)) { report.unsafe = true; continue; }
    roots.add(real);
  }
  for (const file of program.getSourceFiles()) {
    const real = resolveExisting(file.fileName);
    if (!real) { report.unsafe = true; continue; }
    if (inside(compiler, real)) { if (!file.isDeclarationFile) report.unsafe = true; continue; }
    if (!inside(root, real)) { report.unsafe = true; continue; }
    if (/@\s*ts\s*-\s*nocheck/i.test(file.text)) report.unsafe = true;
    if (modulePath(path.relative(root, real))) {
      dependencies.add(real);
    } else {
      inputs.add(real);
      if (/\.(ts|tsx|mts|cts)$/i.test(real)) sources.add(real);
    }
  }
}
function visitProject(configPath, visited, projectConfigs) {
  const configReal = resolveExisting(configPath);
  if (!configReal || !inside(root, configReal) || !configReal.endsWith('.json') || visited.has(configReal)) {
    if (visited.has(configReal)) return;
    report.unsafe = true;
    return;
  }
  visited.add(configReal);
  if (visited.size > 32) { report.unsafe = true; return; }
  const config = ts.readConfigFile(configReal, sys.readFile);
  if (config.error) { report.unsafe = true; return; }
  const parsed = ts.parseJsonConfigFileContent(config.config, sys, path.dirname(configReal), undefined, configReal);
  if (parsed.errors.length || (parsed.fileNames.length === 0 && !(parsed.projectReferences || []).length)) { report.unsafe = true; return; }
  if (parsed.fileNames.length) projectConfigs.push({configReal, parsed});
  for (const reference of parsed.projectReferences || []) {
    const referenced = ts.resolveProjectReferencePath(reference);
    visitProject(referenced, visited, projectConfigs);
  }
}
try {
  const rootConfig = path.join(scope, 'tsconfig.json');
  const projectConfigs = [];
  visitProject(rootConfig, new Set(), projectConfigs);
  if (mode === 'preflight') {
    for (const {parsed} of projectConfigs) {
      const host = ts.createCompilerHost(parsed.options);
      host.readFile = sys.readFile;
      host.fileExists = sys.fileExists;
      host.directoryExists = sys.directoryExists;
      host.getDirectories = sys.getDirectories;
      host.readDirectory = sys.readDirectory;
      host.realpath = sys.realpath;
      host.getCurrentDirectory = () => scope;
      host.getSourceFile = (fileName, languageVersion, onError) => {
        const text = sys.readFile(fileName);
        if (text === undefined) { if (onError) onError('file could not be read'); return undefined; }
        return ts.createSourceFile(fileName, text, languageVersion);
      };
      host.writeFile = name => { if (!allowed(path.resolve(name))) report.unsafe = true; };
      const program = ts.createProgram({rootNames: parsed.fileNames, options: parsed.options, host, projectReferences: parsed.projectReferences});
      rememberProgram(program);
    }
    report.exit = report.unsafe ? 2 : 0;
  } else {
    const host = ts.createSolutionBuilderHost(sys, ts.createEmitAndSemanticDiagnosticsBuilderProgram,
      d => { if (report.diagnostics.length < 100) report.diagnostics.push(ts.flattenDiagnosticMessageText(d.messageText, '\n')); }, () => {});
    host.writeFile = name => { if (!allowed(path.resolve(name))) report.unsafe = true; };
    host.afterProgramEmitAndDiagnostics = builder => rememberProgram(builder.getProgram());
    report.exit = ts.createSolutionBuilder(host, [rootConfig], {force: true, pretty: false}).build();
    if (report.projects !== projectConfigs.length) report.unsafe = true;
  }
} catch (error) { report.unsafe = true; report.diagnostics.push(String(error)); }
report.sources = [...sources].sort();
report.roots = [...roots].sort();
report.inputs = [...inputs].sort();
try {
  const mapped = new Set();
  for (const line of fs.readFileSync('/proc/self/maps', 'utf8').trim().split('\n')) {
    const fields = line.trim().split(/\s+/);
    if (fields.length >= 6 && fields[5].startsWith('/')) {
      if (fields.length !== 6) { report.unsafe = true; continue; }
      mapped.add(fs.realpathSync(fields[5]));
    }
  }
  report.mappedFiles = [...mapped].sort();
} catch (_) { report.unsafe = true; }
console.log(JSON.stringify(report));
`
