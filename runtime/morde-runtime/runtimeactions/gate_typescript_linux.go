//go:build linux

package runtimeactions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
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
	gateTypeScriptCompilerSHA256   = "89e8e7338df5cedbcb85b6a756de9521abcfcde70ffc540aef8a015749fe9e10"
	gateTypeScriptCompilerFiles    = 132
	gateTypeScriptMaxCompilerBytes = 128 << 20
	gateTypeScriptMaxLockBytes     = 8 << 20
	gateTypeScriptMaxInputs        = 16384
	gateTypeScriptExecutionPolicy  = "typescript-solution-builder-force-isolated-v1"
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
	SourceCount, InputCount, ProjectCount                                     int
}

type gateTypeScriptReport struct {
	Exit        int      `json:"exit"`
	Unsafe      bool     `json:"unsafe"`
	Projects    int      `json:"projects"`
	Sources     []string `json:"sources"`
	Roots       []string `json:"roots"`
	Inputs      []string `json:"inputs"`
	Diagnostics []string `json:"diagnostics"`
	MappedFiles []string `json:"mappedFiles"`
}

// runGateTypeScriptCheck is for explicitly selected project gates only. Its
// force rebuild and discarded build-info files deliberately differ from an
// ordinary shell command. No third-party node_modules reads are trusted yet.
func (h *ShellHandler) runGateTypeScriptCheck(ctx context.Context, operationID string, sourceRoot *os.Root, workspaceDir *os.File,
	jailWorkspace, jailCWD, snapshotBefore string) (gateTypeScriptResult, error) {
	var result gateTypeScriptResult
	if ctx == nil || sourceRoot == nil || workspaceDir == nil || !filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) ||
		!pathWithinRoot("/home/gem/workspace", filepath.Clean(jailWorkspace)) ||
		!pathWithinRoot(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD)) || !validShellSHA256(snapshotBefore) {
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
	if !gateTypeScriptOnlyCompilerDependency(definition) {
		return result, nil
	}
	lock, err := gateTypeScriptReadFile(sourceRoot, filepath.Join(cwd, "package-lock.json"), gateTypeScriptMaxLockBytes)
	if err != nil || !gateTypeScriptValidLock(lock) {
		return result, nil
	}
	// npm resolves tsc through this project-local shim. A different executable
	// or symlink target is not equivalent to the verified TypeScript package.
	if !gateTypeScriptValidShim(sourceRoot, cwd) {
		return result, nil
	}
	lockSum := sha256.Sum256(lock)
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
	compiler, err := gateTypeScriptPrepareCompiler(sourceRoot, filepath.Join(cwd, "node_modules", "typescript"))
	if err != nil {
		return result, nil
	}
	defer os.RemoveAll(compiler.Name())
	defer compiler.Close()
	command := h.gateTypeScriptCommand(node, workspaceDir, compiler, jailWorkspace, jailCWD)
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
	after, err := taskWorkspaceSnapshotSHA256(ctx, sourceRoot)
	if err != nil || after != before {
		return result, nil
	}
	toolchainAfter, nodeAfter, _, err := gateTypeScriptToolchainSHA256(ctx, node)
	if err != nil || nodeAfter != nodeBefore || toolchainAfter != toolchainBefore {
		return result, nil
	}
	result.Verified = true
	result.ExitCode = report.Exit
	definitionSum := sha256.Sum256(definition)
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
	result.InputInventorySHA256 = hashStringInventory(report.Inputs)
	result.SourceCount, result.InputCount, result.ProjectCount = len(report.Sources), len(report.Inputs), report.Projects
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
	var lock struct {
		LockfileVersion int `json:"lockfileVersion"`
		Packages        map[string]struct {
			Version   string `json:"version"`
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if json.Unmarshal(data, &lock) != nil || (lock.LockfileVersion != 2 && lock.LockfileVersion != 3) {
		return false
	}
	compiler, ok := lock.Packages["node_modules/typescript"]
	if !ok || compiler.Version != gateTypeScriptVersion || compiler.Integrity != gateTypeScriptIntegrity {
		return false
	}
	for name := range lock.Packages {
		if name != "" && name != "node_modules/typescript" {
			return false
		}
	}
	return true
}

// With no authenticated dependency installer yet, even an absent package can
// change a typecheck result. Accept only projects whose declaration contains
// no packages other than the independently verified TypeScript compiler.
func gateTypeScriptOnlyCompilerDependency(definition []byte) bool {
	var project map[string]json.RawMessage
	if json.Unmarshal(definition, &project) != nil {
		return false
	}
	for _, field := range []string{"dependencies", "devDependencies", "peerDependencies", "optionalDependencies"} {
		raw, present := project[field]
		if !present {
			continue
		}
		var dependencies map[string]json.RawMessage
		if json.Unmarshal(raw, &dependencies) != nil || dependencies == nil {
			return false
		}
		for name := range dependencies {
			if name != "typescript" {
				return false
			}
		}
	}
	for _, field := range []string{"bundledDependencies", "bundleDependencies"} {
		if _, present := project[field]; present {
			return false
		}
	}
	return true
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
		if err != nil || !allowed[resolved] || seen[resolved] {
			return false
		}
		seen[resolved] = true
		if resolved == nodePath {
			seenNode = true
		}
	}
	return seenNode
}

func (h *ShellHandler) gateTypeScriptCommand(node string, workspaceDir, compiler *os.File, jailWorkspace, jailCWD string) *exec.Cmd {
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
		"--", h.setprivPath, "--no-new-privs", "--", node, "--no-addons", "-e", gateTypeScriptProbe, jailWorkspace)
	command := exec.Command(h.bwrapPath, args...)
	command.ExtraFiles = []*os.File{workspaceDir, compiler}
	return command
}

func gateTypeScriptParseReport(root *os.Root, output, workspace, cwd string) (gateTypeScriptReport, error) {
	var report gateTypeScriptReport
	if len(output) == 0 || len(output) > maxTrustedGoCaptureBytes || json.Unmarshal([]byte(output), &report) != nil || report.Unsafe ||
		report.Exit < 0 || report.Exit > 2 || report.Projects != 1 || len(report.Sources) == 0 ||
		len(report.Roots) == 0 || len(report.Inputs) == 0 || len(report.Sources) > gateTypeScriptMaxInputs ||
		len(report.Roots) > gateTypeScriptMaxInputs || len(report.Inputs) > gateTypeScriptMaxInputs ||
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
		if err != nil || !filepath.IsAbs(source) || !pathWithinRoot(cwd, source) || !inputs[rel] || seen[rel] || !gateTypeScriptSource(rel) {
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
	if !gateTypeScriptCoversDirectory(root, workspace, cwd, seen) {
		return report, errGateTypeScriptUnverified
	}
	return report, nil
}

func gateTypeScriptSource(name string) bool {
	name = strings.ToLower(name)
	return strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".tsx") || strings.HasSuffix(name, ".mts") || strings.HasSuffix(name, ".cts")
}

// full_suite over a directory must include each first-party TypeScript file.
// Unresolved symlinks cannot prove that another source tree was not skipped.
func gateTypeScriptCoversDirectory(root *os.Root, workspace, cwd string, checked map[string]bool) bool {
	relative, err := filepath.Rel(workspace, cwd)
	if err != nil {
		return false
	}
	count := 0
	err = fs.WalkDir(root.FS(), filepath.ToSlash(relative), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == "node_modules" && entry.IsDir() {
			return fs.SkipDir
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errGateTypeScriptUnverified
		}
		if entry.IsDir() || !gateTypeScriptSource(name) {
			return nil
		}
		if !entry.Type().IsRegular() || !checked[filepath.FromSlash(name)] {
			return errGateTypeScriptUnverified
		}
		count++
		if count > gateTypeScriptMaxInputs {
			return errGateTypeScriptUnverified
		}
		return nil
	})
	return err == nil && count > 0 && count == len(checked)
}

func gateTypeScriptNodeModules(relative string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(relative), "/") {
		if segment == "node_modules" {
			return true
		}
	}
	return false
}

// The fixed script observes every compiler read, rejects unverified dependency
// reads and external paths, and makes both cache reads and writes ineffective.
const gateTypeScriptProbe = `
const fs = require('node:fs');
const path = require('node:path');
const ts = require('/tmp/morde-ts-compiler/lib/typescript.js');
const root = path.resolve(process.argv[1]);
const scope = path.resolve(process.cwd());
const compiler = '/tmp/morde-ts-compiler';
const report = {exit: 2, unsafe: false, projects: 0, roots: [], sources: [], inputs: [], diagnostics: [], mappedFiles: []};
const roots = new Set(), sources = new Set(), inputs = new Set();
const inside = (base, value) => value === base || value.startsWith(base + '/');
const allowed = p => inside(root, p) || inside(compiler, p);
const modulePath = p => p.split('/').includes('node_modules');
if (!inside(root, scope)) report.unsafe = true;
function resolveExisting(p, read = false) {
  const abs = path.resolve(p);
  if (!allowed(abs)) return undefined;
  try {
    const real = fs.realpathSync(abs);
    if (!allowed(real) || (read && inside(root, real) && (modulePath(real) || modulePath(abs)))) { report.unsafe = true; return undefined; }
    return real;
  } catch (_) { return undefined; }
}
const sys = {...ts.sys};
sys.readFile = (p, ...rest) => {
  if (p.endsWith('.tsbuildinfo')) return undefined;
  const real = resolveExisting(p, true);
  if (!real) { if (!allowed(path.resolve(p))) report.unsafe = true; return undefined; }
  const content = ts.sys.readFile(real, ...rest);
  if (content !== undefined && inside(root, real)) inputs.add(real);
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
try {
  const config = ts.readConfigFile('tsconfig.json', sys.readFile);
  if (config.error) throw new Error('project configuration could not be read');
  const parsed = ts.parseJsonConfigFileContent(config.config, sys, scope, undefined, path.join(scope, 'tsconfig.json'));
  if (parsed.projectReferences?.length) report.unsafe = true;
  const host = ts.createSolutionBuilderHost(sys, ts.createEmitAndSemanticDiagnosticsBuilderProgram,
    d => { if (report.diagnostics.length < 100) report.diagnostics.push(ts.flattenDiagnosticMessageText(d.messageText, '\n')); }, () => {});
  host.writeFile = name => { if (!name.endsWith('.tsbuildinfo')) report.unsafe = true; };
  host.afterProgramEmitAndDiagnostics = builder => {
    const program = builder.getProgram(), options = program.getCompilerOptions();
    report.projects++;
    if (options.noCheck || options.allowJs || options.checkJs || options.skipLibCheck || options.skipDefaultLibCheck ||
        !options.noEmit || program.getProjectReferences()?.length) report.unsafe = true;
    for (const file of program.getRootFileNames()) {
      const real = resolveExisting(file);
      if (!real || !inside(scope, real)) { report.unsafe = true; continue; }
      if (!/\.(ts|tsx|mts|cts)$/i.test(real)) { report.unsafe = true; continue; }
      roots.add(real);
    }
    for (const file of program.getSourceFiles()) {
      const real = resolveExisting(file.fileName);
      if (!real) { report.unsafe = true; continue; }
      if (inside(compiler, real)) { if (!file.isDeclarationFile) report.unsafe = true; continue; }
      if (!inside(root, real)) { report.unsafe = true; continue; }
      if (file.checkJsDirective?.enabled === false || /@\s*ts\s*-\s*nocheck/i.test(file.text)) report.unsafe = true;
      if (inside(scope, real)) {
        if (!/\.(ts|tsx|mts|cts)$/i.test(real)) { report.unsafe = true; continue; }
        sources.add(real);
      }
    }
  };
  report.exit = ts.createSolutionBuilder(host, ['tsconfig.json'], {force: true, pretty: false}).build();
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
