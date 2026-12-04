//go:build linux

package runtimeactions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
	gateGoLintVersion          = "2.15.0"
	gateGoLintMakeRecipe       = "go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations"
	gateGoLintExecutionCommand = "golangci-lint run ./cmd/... ./internal/... ./migrations"
	gateGoLintConfig           = ".golangci.yml"
	gateGoLintMaxConfigBytes   = 1 << 20
	gateGoLintMaxListBytes     = 32 << 20
	gateGoLintMaxFiles         = 100000
	gateGoLintMaxSourceBytes   = int64(512 << 20)
	gateGoLintTmpfsMount       = "/tmp/morde-go-lint-operation"
	gateGoLintTmpfsBudgetBytes = uint64(512 << 20)
	gateGoLintTmpfsMagic       = 0x01021994
)

var errGateGoLintUnverified = errors.New("Go lint inputs cannot be verified")

// gateGoLintResult contains trusted facts for the caller to bind to the
// operation and candidate. Verified describes runner identity and coverage;
// a verified non-zero exit is a genuine lint failure.
type gateGoLintResult struct {
	Executed                  bool
	Verified                  bool
	Check                     shellGoStageResult
	DefinitionSHA256          string
	ToolchainSHA256           string
	DependencyInventorySHA256 string
	DependencyCount           int
	TargetInventorySHA256     string
	TargetCount               int
	ExecutionCommand          string
}

type gateGoLintPackage struct {
	Dir            string            `json:"Dir"`
	ImportPath     string            `json:"ImportPath"`
	ForTest        string            `json:"ForTest"`
	Incomplete     bool              `json:"Incomplete"`
	Error          json.RawMessage   `json:"Error"`
	DepsErrors     []json.RawMessage `json:"DepsErrors"`
	GoFiles        []string          `json:"GoFiles"`
	CgoFiles       []string          `json:"CgoFiles"`
	CFiles         []string          `json:"CFiles"`
	CXXFiles       []string          `json:"CXXFiles"`
	MFiles         []string          `json:"MFiles"`
	HFiles         []string          `json:"HFiles"`
	FFiles         []string          `json:"FFiles"`
	SwigFiles      []string          `json:"SwigFiles"`
	SwigCXXFiles   []string          `json:"SwigCXXFiles"`
	TestGoFiles    []string          `json:"TestGoFiles"`
	XTestGoFiles   []string          `json:"XTestGoFiles"`
	EmbedFiles     []string          `json:"EmbedFiles"`
	TestEmbedFiles []string          `json:"TestEmbedFiles"`
}

type gateGoLintSource struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type gateGoLintPackageInventory struct {
	SHA256   string
	Files    int
	Packages int
	Paths    []string
}

type gateGoLintTmpfs struct {
	directory string
	file      *os.File
}

func (temporary *gateGoLintTmpfs) close() {
	if temporary == nil {
		return
	}
	if temporary.file != nil {
		_ = temporary.file.Close()
	}
	if temporary.directory != "" {
		_ = os.RemoveAll(temporary.directory)
	}
}

func (h *ShellHandler) createGateGoLintTmpfs() (*gateGoLintTmpfs, error) {
	if h == nil || h.credential == nil || h.credential.Uid == 0 || h.credential.Gid == 0 {
		return nil, errGateGoLintUnverified
	}
	const base = "/run"
	baseInfo, err := os.Lstat(base)
	if err != nil || !baseInfo.IsDir() || baseInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errGateGoLintUnverified
	}
	baseStat, ok := baseInfo.Sys().(*syscall.Stat_t)
	if !ok || baseStat.Uid != 0 || baseInfo.Mode().Perm()&0o022 != 0 {
		return nil, errGateGoLintUnverified
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs(base, &filesystem); err != nil || filesystem.Type != gateGoLintTmpfsMagic || filesystem.Bsize <= 0 ||
		uint64(filesystem.Bavail)*uint64(filesystem.Bsize) < gateGoLintTmpfsBudgetBytes {
		return nil, errGateGoLintUnverified
	}
	directory, err := os.MkdirTemp(base, "morde-go-lint-")
	if err != nil {
		return nil, errGateGoLintUnverified
	}
	temporary := &gateGoLintTmpfs{directory: directory}
	cleanup := true
	defer func() {
		if cleanup {
			temporary.close()
		}
	}()
	if err := os.Chown(directory, int(h.credential.Uid), int(h.credential.Gid)); err != nil {
		return nil, errGateGoLintUnverified
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return nil, errGateGoLintUnverified
	}
	for _, child := range []string{"tmp", "cache", "gopath"} {
		childPath := filepath.Join(directory, child)
		if err := os.Mkdir(childPath, 0o700); err != nil {
			return nil, errGateGoLintUnverified
		}
		if err := os.Chown(childPath, int(h.credential.Uid), int(h.credential.Gid)); err != nil {
			return nil, errGateGoLintUnverified
		}
	}
	temporary.file, err = os.Open(directory)
	if err != nil {
		return nil, errGateGoLintUnverified
	}
	opened, err := temporary.file.Stat()
	created, statErr := os.Lstat(directory)
	var temporaryFilesystem syscall.Statfs_t
	filesystemErr := syscall.Statfs(directory, &temporaryFilesystem)
	var openedStat *syscall.Stat_t
	openedStatOK := false
	if err == nil {
		openedStat, openedStatOK = opened.Sys().(*syscall.Stat_t)
	}
	if err != nil || statErr != nil || filesystemErr != nil || !os.SameFile(opened, created) || !opened.IsDir() ||
		opened.Mode().Perm() != 0o700 || !openedStatOK || openedStat.Uid != h.credential.Uid ||
		openedStat.Gid != h.credential.Gid || temporaryFilesystem.Type != filesystem.Type {
		return nil, errGateGoLintUnverified
	}
	cleanup = false
	return temporary, nil
}

// runGateGoLintPreflight fixes the linter, Go toolchain, candidate config,
// selected package graph and source inventory before a lint operation starts.
// Unsupported environments return a zero receipt and nil error; cancellation
// or loss of the process fence returns an error.
func (h *ShellHandler) runGateGoLintPreflight(ctx context.Context, request contract.ExecuteRequest, root *os.Root,
	dir *os.File, jailWorkspace, jailCWD, snapshotBefore string) (contract.ProjectGatePreflightReceipt, error) {
	if ctx == nil || request.ProjectGateCheck == nil {
		return contract.ProjectGatePreflightReceipt{}, nil
	}
	temporary, err := h.createGateGoLintTmpfs()
	if err != nil {
		return contract.ProjectGatePreflightReceipt{}, nil
	}
	defer temporary.close()
	proxy, err := gateGoBuildPrepareModuleProxy(ctx, root, request.ProjectGateCheck.WorkingDirectory, "")
	if err != nil {
		return contract.ProjectGatePreflightReceipt{}, nil
	}
	defer func() {
		_ = proxy.File.Close()
		_ = os.RemoveAll(proxy.Directory)
	}()
	return h.prepareGateGoLint(ctx, request, root, dir, proxy, temporary.file, jailWorkspace, jailCWD, snapshotBefore,
		request.OperationID, request.OperationID)
}

// runGateGoLint rechecks the complete preflight identity and then runs the
// exact package selectors from the candidate Makefile using the already
// installed root-owned linter of the pinned version. If that trusted binary or
// a bound dependency is missing, the check stays unverified.
func (h *ShellHandler) runGateGoLint(ctx context.Context, operationID string, request contract.ExecuteRequest, root *os.Root,
	dir *os.File, jailWorkspace, jailCWD, snapshotBefore string,
	expected contract.ProjectGatePreflightReceipt) (gateGoLintResult, error) {
	var result gateGoLintResult
	if ctx == nil || request.ProjectGateCheck == nil || request.ProjectGateCheck.Phase != "execute" ||
		request.ProjectGateCheck.Kind != "lint" || request.OperationID != operationID ||
		!contract.ProjectGateCheckMatchesOperation(*request.ProjectGateCheck, request.TaskID, operationID,
			request.WorkspaceID, request.BindingVersion, request.WorkspaceViewID, request.WorkspaceCheckpointRevision) ||
		!contract.ValidProjectGatePreflightReceipt(expected) || request.ProjectGateCheck.Preflight == nil ||
		*request.ProjectGateCheck.Preflight != expected {
		return result, nil
	}
	temporary, err := h.createGateGoLintTmpfs()
	if err != nil {
		return result, nil
	}
	defer temporary.close()
	proxy, err := gateGoBuildPrepareModuleProxy(ctx, root, expected.WorkingDirectory, "")
	if err != nil {
		return result, nil
	}
	defer func() {
		_ = proxy.File.Close()
		_ = os.RemoveAll(proxy.Directory)
	}()
	actual, err := h.prepareGateGoLint(ctx, request, root, dir, proxy, temporary.file, jailWorkspace, jailCWD, snapshotBefore,
		expected.OperationID, operationID)
	if err != nil || !contract.ValidProjectGatePreflightReceipt(actual) || actual != expected {
		return result, err
	}
	tool, _, err := gateGoLintTrustedTool(ctx)
	if err != nil {
		return result, nil
	}
	toolchainBefore, _, _, err := h.gateGoLintFingerprints(ctx)
	if err != nil || toolchainBefore != expected.ToolchainSHA256 {
		return result, nil
	}
	command := h.gateGoLintCommand(tool, []string{"run", "./cmd/...", "./internal/...", "./migrations"},
		dir, proxy.File, temporary.file, jailWorkspace, jailCWD)
	stage, err := h.runTrustedGateStage(ctx, operationID, "gate-lint-run", command)
	result.Check = stage
	if err != nil {
		return result, err
	}
	result.Executed = stage.clean && !stage.timedOut && !stage.stdoutTruncated && !stage.stderrTruncated
	if !result.Executed || gateGoLintRuntimeFailure(stage.stdout.String(), stage.stderr.String(), stage.exitCode) {
		return result, nil
	}
	after, err := taskWorkspaceSnapshotSHA256(ctx, root)
	if err != nil || after != snapshotBefore {
		return result, nil
	}
	toolchainAfter, _, _, err := h.gateGoLintFingerprints(ctx)
	if err != nil || toolchainAfter != expected.ToolchainSHA256 {
		return result, nil
	}
	result.Verified = true
	result.DefinitionSHA256 = expected.DefinitionSHA256
	result.ToolchainSHA256 = expected.ToolchainSHA256
	result.DependencyInventorySHA256 = expected.DependencyInventorySHA256
	result.DependencyCount = expected.DependencyCount
	result.TargetInventorySHA256 = expected.TargetInventorySHA256
	result.TargetCount = expected.TargetCount
	result.ExecutionCommand = gateGoLintExecutionCommand
	return result, nil
}

func (h *ShellHandler) prepareGateGoLint(ctx context.Context, request contract.ExecuteRequest, root *os.Root, dir *os.File,
	proxy *gateGoBuildModuleProxy, temporary *os.File,
	jailWorkspace, jailCWD, snapshotBefore, preflightOperationID, stageOperationID string) (contract.ProjectGatePreflightReceipt, error) {
	var receipt contract.ProjectGatePreflightReceipt
	gate := request.ProjectGateCheck
	if ctx == nil || root == nil || dir == nil || proxy == nil || proxy.File == nil || temporary == nil || gate == nil || !contract.ValidProjectGateCheck(*gate) ||
		gate.Kind != "lint" || gate.WorkingDirectory == "" || request.WorkspaceViewID == "" ||
		(gate.Phase != "preflight" && gate.Phase != "execute") ||
		request.WorkspaceViewRole != "" || request.RegressionTestPair != nil || request.OutputCapture != nil ||
		preflightOperationID != contract.ProjectGatePreflightOperationID(request.TaskID, gate.ParentOperationID, gate.Kind, snapshotBefore) ||
		!filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) ||
		filepath.Clean(jailWorkspace) != jailWorkspace || filepath.Clean(jailCWD) != jailCWD ||
		!pathWithinRoot("/home/gem/workspace", jailWorkspace) || jailWorkspace == "/home/gem/workspace" ||
		!pathWithinRoot(jailWorkspace, jailCWD) || !validShellSHA256(snapshotBefore) || gate.WorkspaceSnapshotSHA256 != snapshotBefore {
		return receipt, nil
	}
	if gate.Phase == "preflight" && request.OperationID != preflightOperationID ||
		gate.Phase == "execute" && request.OperationID != gate.ParentOperationID {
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
	workingDirectory, err := filepath.Rel(jailWorkspace, jailCWD)
	if err != nil || filepath.ToSlash(workingDirectory) != gate.WorkingDirectory {
		return receipt, nil
	}
	definitionPath := filepath.ToSlash(filepath.Join(workingDirectory, "Makefile"))
	definition, err := gateGoLintReadFile(root, filepath.FromSlash(definitionPath), contract.MaxProjectGateDefinitionBytes)
	if err != nil || !contract.ValidateProjectGateDefinition("lint", gate.WorkingDirectory, "make lint", definitionPath, definition) {
		return receipt, nil
	}
	configPath := filepath.ToSlash(filepath.Join(workingDirectory, gateGoLintConfig))
	config, err := gateGoLintReadFile(root, filepath.FromSlash(configPath), gateGoLintMaxConfigBytes)
	if err != nil || len(config) == 0 || !gateGoLintValidConfig(config) || !gateGoLintNoAncestorConfig(root, workingDirectory) {
		return receipt, nil
	}
	goMod, err := gateGoLintReadFile(root, filepath.Join(workingDirectory, "go.mod"), 4<<20)
	if err != nil || !gateGoLintValidGoModule(goMod) {
		return receipt, nil
	}
	goSum, err := gateGoLintReadFile(root, filepath.Join(workingDirectory, "go.sum"), maxGateGoBuildSumFileBytes)
	if err != nil {
		return receipt, nil
	}
	tool, linterSHA, err := gateGoLintTrustedTool(ctx)
	if err != nil {
		return receipt, nil
	}
	goList, err := h.runTrustedGoLintList(ctx, stageOperationID, dir, proxy.File, temporary, jailWorkspace, jailCWD)
	if err != nil || !successfulTrustedGoStage(goList) || goList.stdoutTruncated || len(goList.stdout.String()) > gateGoLintMaxListBytes {
		if errors.Is(err, ErrShellOperationCancelled) {
			return receipt, err
		}
		return receipt, nil
	}
	cgoToolchainBefore, err := gateGoBuildCGOToolchainSHA256(ctx)
	if err != nil {
		return receipt, nil
	}
	moduleInventory, err := gateGoBuildInventoryFromList(root, goList.stdout.String(), jailWorkspace, jailCWD,
		"/usr/local/go", proxy.Modules, true)
	if err != nil || moduleInventory.RootPackageCount == 0 || moduleInventory.DependencyCount == 0 {
		return receipt, nil
	}
	packageList, err := h.runTrustedGoLintSourceList(ctx, stageOperationID, dir, proxy.File, temporary, jailWorkspace, jailCWD)
	if err != nil || !successfulTrustedGoStage(packageList) || packageList.stdoutTruncated || len(packageList.stdout.String()) > gateGoLintMaxListBytes {
		if errors.Is(err, ErrShellOperationCancelled) {
			return receipt, err
		}
		return receipt, nil
	}
	rootInventory, err := buildGateGoLintPackageInventory(root, packageList.stdout.String(), workingDirectory,
		jailWorkspace, jailCWD, moduleInventory.RootDirectories)
	if err != nil || rootInventory.Packages == 0 || rootInventory.Files == 0 {
		return receipt, nil
	}
	version, versionErr := h.runTrustedGoLintVersion(ctx, stageOperationID, dir, proxy.File, temporary, tool, jailWorkspace, jailCWD)
	if versionErr != nil || !successfulTrustedGoStage(version) || version.stdoutTruncated || version.stderrTruncated ||
		!gateGoLintVersionIsPinned(version.stdout.String(), version.stderr.String()) {
		if errors.Is(versionErr, ErrShellOperationCancelled) {
			return receipt, versionErr
		}
		return receipt, nil
	}
	toolchainSHA, linterDependenciesSHA, cgoToolchainAfter, err := h.gateGoLintFingerprints(ctx)
	if err != nil || linterSHA == "" || cgoToolchainAfter != cgoToolchainBefore {
		return receipt, nil
	}
	definitionSum := sha256.Sum256(definition)
	goModSum := sha256.Sum256(goMod)
	goSumSum := sha256.Sum256(goSum)
	configSum := sha256.Sum256(config)
	commandSum := sha256.Sum256([]byte("make lint"))
	dependencyInventory := hashStringInventory([]string{
		"golangci-lint:" + linterSHA,
		"toolchain-dependencies:" + linterDependenciesSHA,
		"module-cache:" + proxy.SHA256,
		"module-graph:" + moduleInventory.DependenciesSHA256,
		"module-manifest:" + hex.EncodeToString(goModSum[:]),
		"module-lock:" + hex.EncodeToString(goSumSum[:]),
		"lint-config:" + hex.EncodeToString(configSum[:]),
	})
	dependencyCount := moduleInventory.DependencyCount + len(proxy.Modules) + 1
	targetInventory := hashStringInventory(append(append([]string(nil), rootInventory.Paths...),
		"config:"+configPath+":"+hex.EncodeToString(configSum[:]),
		"makefile:"+definitionPath+":"+hex.EncodeToString(definitionSum[:]),
		"go.mod:"+filepath.ToSlash(filepath.Join(workingDirectory, "go.mod"))+":"+hex.EncodeToString(goModSum[:]),
		"go.sum:"+filepath.ToSlash(filepath.Join(workingDirectory, "go.sum"))+":"+hex.EncodeToString(goSumSum[:]),
	))
	if receipt, err = gateGoLintPreflightReceipt(request, preflightOperationID, gate.ParentOperationID, gate.WorkingDirectory,
		hex.EncodeToString(commandSum[:]), definitionPath, hex.EncodeToString(definitionSum[:]), configPath,
		hex.EncodeToString(configSum[:]), hex.EncodeToString(goModSum[:]), hex.EncodeToString(goSumSum[:]), snapshotBefore,
		contract.ProjectGateGoLintEnvironmentSHA256(), toolchainSHA, dependencyInventory, dependencyCount,
		targetInventory, rootInventory.Packages); err != nil || !contract.ValidProjectGatePreflightReceipt(receipt) {
		return contract.ProjectGatePreflightReceipt{}, nil
	}
	return receipt, nil
}

func gateGoLintPreflightReceipt(request contract.ExecuteRequest, operationID, parentOperationID, cwd, commandSHA,
	definitionPath, definitionSHA, configurationPath, configurationSHA, moduleDefinitionSHA, moduleLockSHA,
	snapshotSHA, environmentSHA, toolchainSHA, dependencySHA string, dependencyCount int,
	targetSHA string, targetCount int) (contract.ProjectGatePreflightReceipt, error) {
	receipt := contract.ProjectGatePreflightReceipt{
		Version: 1, Kind: "lint", RunnerContract: contract.ProjectGateGoLintRunner,
		OperationID: operationID, ParentOperationID: parentOperationID, TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
		WorkspaceDirectory: request.WorkspaceDirectory, BindingVersion: request.BindingVersion,
		WorkspaceViewID: request.WorkspaceViewID, WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision,
		WorkingDirectory: cwd, CommandSHA256: commandSHA, DefinitionPath: definitionPath,
		DefinitionSHA256: definitionSHA, ConfigurationPath: configurationPath, ConfigurationSHA256: configurationSHA,
		ModuleDefinitionSHA256: moduleDefinitionSHA, ModuleLockSHA256: moduleLockSHA,
		WorkspaceSnapshotSHA256: snapshotSHA,
		EnvironmentSHA256:       environmentSHA, ToolchainSHA256: toolchainSHA,
		DependencyInventorySHA256: dependencySHA, DependencyCount: dependencyCount,
		TargetInventorySHA256: targetSHA, TargetCount: targetCount,
	}
	digest, err := contract.ProjectGatePreflightSHA256(receipt)
	if err != nil {
		return contract.ProjectGatePreflightReceipt{}, err
	}
	receipt.PreflightSHA256 = digest
	return receipt, nil
}

func (h *ShellHandler) gateGoLintFingerprints(ctx context.Context) (string, string, string, error) {
	goSHA, err := gateGoBuildToolchainSHA256(ctx, "/usr/local/go")
	if err != nil {
		return "", "", "", err
	}
	tool, linterSHA, err := gateGoLintTrustedTool(ctx)
	if err != nil {
		return "", "", "", err
	}
	cgoSHA, err := gateGoBuildCGOToolchainSHA256(ctx)
	if err != nil {
		return "", "", "", err
	}
	toolItems := []string{"golangci-lint:" + linterSHA, "go:" + goSHA, "cgo:" + cgoSHA}
	for _, candidate := range []string{h.bwrapPath, h.setprivPath, "/usr/local/go/bin/go"} {
		resolved, digest, err := gateTypeScriptTrustedSystemFile(candidate)
		if err != nil {
			return "", "", "", err
		}
		toolItems = append(toolItems, "system:"+resolved+":"+digest)
	}
	dependencyItems, _, err := gateGoLintExecutableDependencies(ctx, tool)
	if err != nil {
		return "", "", "", err
	}
	toolItems = append(toolItems, dependencyItems...)
	dependencySHA := hashStringInventory(toolItems)
	return hashStringInventory([]string{goSHA, cgoSHA, dependencySHA}), dependencySHA, cgoSHA, nil
}

func gateGoLintTrustedTool(ctx context.Context) (string, string, error) {
	if ctx == nil {
		return "", "", errGateGoLintUnverified
	}
	tool, err := findTrustedExecutable([]string{"/usr/local/bin/golangci-lint", "/usr/bin/golangci-lint"})
	if err != nil {
		return "", "", errGateGoLintUnverified
	}
	_, digest, err := gateTypeScriptTrustedSystemFile(tool)
	if err != nil {
		return "", "", errGateGoLintUnverified
	}
	return tool, digest, nil
}

func gateGoLintExecutableDependencies(ctx context.Context, executable string) ([]string, int, error) {
	if ctx == nil {
		return nil, 0, errGateGoLintUnverified
	}
	ldd, err := findTrustedExecutable([]string{"/usr/bin/ldd", "/bin/ldd"})
	if err != nil {
		return nil, 0, errGateGoLintUnverified
	}
	resolvedLdd, lddSHA, err := gateTypeScriptTrustedSystemFile(ldd)
	if err != nil {
		return nil, 0, errGateGoLintUnverified
	}
	commandCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(commandCtx, ldd, executable)
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	output, err := command.Output()
	if err != nil || len(output) == 0 || len(output) > 64<<10 {
		return nil, 0, errGateGoLintUnverified
	}
	text := strings.TrimSpace(string(output))
	if text == "not a dynamic executable" || text == "statically linked" {
		return []string{"ldd:" + resolvedLdd + ":" + lddSHA, "golangci-lint:static"}, 2, nil
	}
	items := []string{"ldd:" + resolvedLdd + ":" + lddSHA}
	seen := make(map[string]bool)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if (fields[0] == "linux-vdso.so.1" || fields[0] == "linux-gate.so.1") && len(fields) == 2 {
			continue
		}
		var path string
		switch {
		case len(fields) == 4 && fields[1] == "=>" && strings.HasPrefix(fields[3], "(0x"):
			path = fields[2]
		case len(fields) == 2 && strings.HasPrefix(fields[1], "(0x"):
			path = fields[0]
		default:
			return nil, 0, errGateGoLintUnverified
		}
		if !filepath.IsAbs(path) {
			return nil, 0, errGateGoLintUnverified
		}
		resolved, digest, err := gateTypeScriptTrustedSystemFile(path)
		if err != nil || seen[resolved] {
			return nil, 0, errGateGoLintUnverified
		}
		seen[resolved] = true
		items = append(items, "library:"+resolved+":"+digest)
	}
	if len(items) <= 1 {
		return nil, 0, errGateGoLintUnverified
	}
	sort.Strings(items)
	return items, len(items), nil
}

func gateGoLintValidConfig(content []byte) bool {
	if len(content) == 0 || len(content) > gateGoLintMaxConfigBytes || !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
		return false
	}
	unsupportedScopeKeys := map[string]bool{
		"build-tags": true, "exclude-dirs": true, "exclude-files": true, "exclude-generated": true,
		"generated": true, "new-from-merge-base": true, "new-from-patch": true, "new-from-rev": true,
		"path-except": true, "paths": true, "paths-except": true, "skip-dirs": true, "skip-dirs-use-default": true,
		"skip-files": true,
	}
	for _, line := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "${") || strings.Contains(trimmed, "{{") || strings.ContainsAny(trimmed, "{}") {
			return false
		}
		if strings.HasPrefix(trimmed, "-") {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
		}
		key, value, found := strings.Cut(trimmed, ":")
		if !found {
			continue
		}
		key = strings.Trim(strings.TrimSpace(key), `"'`)
		value = strings.TrimSpace(value)
		if key == "extends" || key == "path" || key == "<<" || unsupportedScopeKeys[key] ||
			strings.HasPrefix(value, "&") || strings.HasPrefix(value, "*") || strings.HasPrefix(value, "|") || strings.HasPrefix(value, ">") {
			return false
		}
		if key == "tests" && strings.HasPrefix(strings.ToLower(strings.Trim(value, `"' `)), "false") {
			return false
		}
	}
	return true
}

func gateGoLintNoAncestorConfig(root *os.Root, cwd string) bool {
	if root == nil || filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd {
		return false
	}
	for dir := filepath.Dir(cwd); ; dir = filepath.Dir(dir) {
		if dir == "." {
			break
		}
		for _, name := range []string{".golangci.yml", ".golangci.yaml", ".golangci.toml", ".golangci.json"} {
			if _, err := root.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				return false
			}
		}
	}
	return true
}

func gateGoLintValidGoModule(content []byte) bool {
	if len(content) == 0 || len(content) > 4<<20 || bytes.IndexByte(content, 0) >= 0 {
		return false
	}
	moduleLines := 0
	for _, line := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasPrefix(trimmed, "module ") {
			moduleLines++
		}
	}
	return moduleLines == 1
}

func gateGoLintVersionIsPinned(stdout, stderr string) bool {
	output := strings.TrimSpace(stdout + "\n" + stderr)
	if len(output) > 4096 || strings.Contains(output, "\n") {
		return false
	}
	fields := strings.Fields(output)
	for index := 0; index+1 < len(fields); index++ {
		if fields[index] == "version" && fields[index+1] == gateGoLintVersion || fields[index] == "version" && fields[index+1] == "v"+gateGoLintVersion {
			return true
		}
	}
	return false
}

func gateGoLintRuntimeFailure(stdout, stderr string, exitCode int) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	for _, marker := range []string{
		"no go files to analyze", "no files to lint", "failed to load config", "can't load config",
		"cannot load config", "failed to load packages", "could not load packages", "no such file or directory",
		"unknown flag", "unknown command", "unsupported version of golangci-lint config", "could not read config",
	} {
		if strings.Contains(combined, marker) {
			return true
		}
	}
	if exitCode == 0 {
		if strings.TrimSpace(stderr) != "" {
			return true
		}
		for _, marker := range []string{"error", "failed", "fatal", "warning", "cannot", "could not", "no packages"} {
			if strings.Contains(strings.ToLower(stdout), marker) {
				return true
			}
		}
	}
	return false
}

func gateGoLintReadFile(root *os.Root, relative string, limit int64) ([]byte, error) {
	if root == nil || relative == "" || filepath.IsAbs(relative) || filepath.Clean(relative) != relative || limit < 0 {
		return nil, errGateGoLintUnverified
	}
	parts := strings.Split(filepath.ToSlash(relative), "/")
	for index, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, errGateGoLintUnverified
		}
		current := filepath.Join(parts[:index+1]...)
		info, err := root.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || index < len(parts)-1 && !info.IsDir() ||
			index == len(parts)-1 && !info.Mode().IsRegular() {
			return nil, errGateGoLintUnverified
		}
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, errGateGoLintUnverified
	}
	content, readErr := io.ReadAll(io.LimitReader(file, limit+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || int64(len(content)) > limit {
		return nil, errGateGoLintUnverified
	}
	return content, nil
}

func (h *ShellHandler) runTrustedGoLintList(ctx context.Context, operationID string, workspaceDir *os.File,
	proxy, temporary *os.File, jailWorkspace, jailCWD string) (shellGoStageResult, error) {
	return h.runTrustedGoLintGo(ctx, operationID, "gate-lint-list", []string{"list", "-mod=readonly", "-deps", "-test", "-json", "./cmd/...", "./internal/...", "./migrations"},
		workspaceDir, proxy, temporary, jailWorkspace, jailCWD)
}

func (h *ShellHandler) runTrustedGoLintSourceList(ctx context.Context, operationID string, workspaceDir *os.File,
	proxy, temporary *os.File, jailWorkspace, jailCWD string) (shellGoStageResult, error) {
	return h.runTrustedGoLintGo(ctx, operationID, "gate-lint-targets", []string{"list", "-mod=readonly", "-test", "-json", "./cmd/...", "./internal/...", "./migrations"},
		workspaceDir, proxy, temporary, jailWorkspace, jailCWD)
}

func (h *ShellHandler) runTrustedGoLintGo(ctx context.Context, operationID, stage string, argv []string,
	workspaceDir, proxy, temporary *os.File, jailWorkspace, jailCWD string) (shellGoStageResult, error) {
	if ctx == nil || workspaceDir == nil || proxy == nil || temporary == nil || h.goPath != "/usr/local/go/bin/go" {
		return newShellGoStageResult(h.outputLimit, maxTrustedGoCaptureBytes), nil
	}
	command := h.gateGoLintCommand(h.goPath, argv, workspaceDir, proxy, temporary, jailWorkspace, jailCWD)
	return h.runTrustedGateStage(ctx, operationID, stage, command)
}

func (h *ShellHandler) runTrustedGoLintVersion(ctx context.Context, operationID string, workspaceDir *os.File,
	proxy, temporary *os.File, tool, jailWorkspace, jailCWD string) (shellGoStageResult, error) {
	if ctx == nil || workspaceDir == nil || proxy == nil || temporary == nil {
		return newShellGoStageResult(h.outputLimit, maxTrustedGoCaptureBytes), nil
	}
	command := h.gateGoLintCommand(tool, []string{"version"}, workspaceDir, proxy, temporary, jailWorkspace, jailCWD)
	return h.runTrustedGateStage(ctx, operationID, "gate-lint-version", command)
}

func (h *ShellHandler) gateGoLintCommand(executable string, argv []string, workspaceDir, proxy *os.File,
	temporary *os.File, jailWorkspace, jailCWD string) *exec.Cmd {
	args := append([]string(nil), h.bwrapBase...)
	args = append(args,
		"--dir", "/dev", "--dev", "/dev", "--dir", "/proc", "--proc", "/proc",
		"--size", strconv.Itoa(maxTrustedGoTempBytes), "--tmpfs", "/tmp",
		"--dir", "/run", "--tmpfs", "/run", "--dir", "/var", "--dir", "/var/tmp", "--tmpfs", "/var/tmp",
		"--dir", "/home", "--dir", "/home/gem", "--dir", "/home/gem/workspace",
		"--dir", "/tmp/morde-go-build-proxy",
		"--ro-bind", "/proc/self/fd/4", "/tmp/morde-go-build-proxy",
		"--dir", gateGoLintTmpfsMount,
		"--bind", "/proc/self/fd/5", gateGoLintTmpfsMount,
		"--clearenv",
		"--setenv", "HOME", "/home/gem",
		"--setenv", "USER", "gem",
		"--setenv", "LOGNAME", "gem",
		"--setenv", "SHELL", "/bin/bash",
		"--setenv", "PATH", "/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin",
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "TERM", "xterm-256color",
		"--setenv", "TZ", "Asia/Shanghai",
		"--setenv", "TMPDIR", gateGoLintTmpfsMount+"/tmp",
		"--setenv", "XDG_CACHE_HOME", gateGoLintTmpfsMount+"/cache",
		"--setenv", "GOLANGCI_LINT_CACHE", gateGoLintTmpfsMount+"/cache/golangci-lint",
		"--setenv", "GOROOT", "/usr/local/go",
		"--setenv", "GOENV", "off",
		"--setenv", "GOWORK", "off",
		"--setenv", "GOTOOLCHAIN", "local",
		"--setenv", "GOPROXY", "file:///tmp/morde-go-build-proxy",
		"--setenv", "GOSUMDB", "off",
		"--setenv", "GOCACHE", gateGoLintTmpfsMount+"/cache/go-build",
		"--setenv", "GOPATH", gateGoLintTmpfsMount+"/gopath",
		"--setenv", "GOMODCACHE", gateGoLintTmpfsMount+"/gopath/pkg/mod",
		"--setenv", "CGO_ENABLED", "1",
		"--setenv", "PWD", jailCWD,
	)
	relativeJail, err := filepath.Rel("/home/gem/workspace", jailWorkspace)
	if err != nil || relativeJail == "." || strings.HasPrefix(relativeJail, ".."+string(filepath.Separator)) {
		return exec.Command("/nonexistent")
	}
	parent := "/home/gem/workspace"
	for _, component := range strings.Split(relativeJail, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		args = append(args, "--dir", parent)
	}
	args = append(args, "--ro-bind", "/proc/self/fd/3", jailWorkspace, "--chdir", jailCWD,
		"--", h.setprivPath, "--no-new-privs", "--", executable)
	args = append(args, argv...)
	command := exec.Command(h.bwrapPath, args...)
	command.ExtraFiles = []*os.File{workspaceDir, proxy, temporary}
	return command
}

func buildGateGoLintPackageInventory(root *os.Root, output, workingDirectory, jailWorkspace, jailCWD string,
	packageDirectories []string) (gateGoLintPackageInventory, error) {
	var result gateGoLintPackageInventory
	if root == nil || len(output) == 0 || len(output) > gateGoLintMaxListBytes || !validGoLintRelativePath(workingDirectory) ||
		!filepath.IsAbs(jailWorkspace) || filepath.Clean(jailWorkspace) != jailWorkspace ||
		!filepath.IsAbs(jailCWD) || filepath.Clean(jailCWD) != jailCWD ||
		!pathWithinRoot("/home/gem/workspace", jailWorkspace) || !pathWithinRoot(jailWorkspace, jailCWD) ||
		filepath.Clean(filepath.Join(jailWorkspace, workingDirectory)) != jailCWD {
		return result, errGateGoLintUnverified
	}
	allowedDirs := make(map[string]bool, len(packageDirectories))
	for _, directory := range packageDirectories {
		if validGoLintRelativePath(directory) {
			allowedDirs[filepath.Clean(directory)] = true
		}
	}
	if len(allowedDirs) == 0 {
		return result, errGateGoLintUnverified
	}
	decoder := json.NewDecoder(strings.NewReader(output))
	packageSet := make(map[string]bool)
	seenPackageDirs := make(map[string]bool)
	files := make(map[string]gateGoLintSource)
	var total int64
	for {
		var pkg gateGoLintPackage
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return result, errGateGoLintUnverified
		}
		if pkg.Dir == "" || !filepath.IsAbs(pkg.Dir) || filepath.Clean(pkg.Dir) != pkg.Dir || !pathWithinRoot(jailCWD, pkg.Dir) || pkg.ImportPath == "" ||
			strings.ContainsAny(pkg.ImportPath+pkg.Dir, "\x00\r\n") || pkg.Incomplete ||
			len(pkg.Error) > 0 && string(pkg.Error) != "null" || len(pkg.DepsErrors) != 0 || packageSet[pkg.ImportPath] {
			return result, errGateGoLintUnverified
		}
		relativeDir, err := filepath.Rel(jailCWD, pkg.Dir)
		if err != nil || !validGoLintRelativePath(relativeDir) || !goLintPathInTarget(relativeDir) {
			return result, errGateGoLintUnverified
		}
		sourceDir := filepath.Clean(filepath.Join(workingDirectory, relativeDir))
		if !allowedDirs[sourceDir] {
			return result, errGateGoLintUnverified
		}
		packageSet[pkg.ImportPath] = true
		seenPackageDirs[sourceDir] = true
		for _, fileName := range gateGoLintPackageFiles(pkg) {
			if !validGoLintRelativePath(fileName) || strings.ContainsAny(fileName, "\\\x00\r\n") {
				return result, errGateGoLintUnverified
			}
			path := filepath.Join(sourceDir, fileName)
			if _, exists := files[path]; exists {
				continue
			}
			content, err := gateGoLintReadFile(root, path, gateGoLintMaxSourceBytes)
			if err != nil {
				return result, errGateGoLintUnverified
			}
			total += int64(len(content))
			if total > gateGoLintMaxSourceBytes || len(files) >= gateGoLintMaxFiles {
				return result, errGateGoLintUnverified
			}
			digest := sha256.Sum256(content)
			files[path] = gateGoLintSource{Path: filepath.ToSlash(path), SHA256: hex.EncodeToString(digest[:]), Size: int64(len(content))}
		}
	}
	if len(packageSet) == 0 || len(files) == 0 || len(packageSet) > gateGoLintMaxFiles {
		return result, errGateGoLintUnverified
	}
	for directory := range allowedDirs {
		if !seenPackageDirs[directory] {
			return result, errGateGoLintUnverified
		}
	}
	packageNames := make([]string, 0, len(packageSet))
	for name := range packageSet {
		packageNames = append(packageNames, "package:"+name)
	}
	sort.Strings(packageNames)
	paths := make([]string, 0, len(files)+len(packageNames))
	paths = append(paths, packageNames...)
	for _, file := range files {
		paths = append(paths, file.Path+":"+file.SHA256+":"+strconv.FormatInt(file.Size, 10))
	}
	sort.Strings(paths)
	return gateGoLintPackageInventory{SHA256: hashStringInventory(paths), Files: len(files), Packages: len(packageSet), Paths: paths}, nil
}

func gateGoLintPackageFiles(pkg gateGoLintPackage) []string {
	files := append([]string{}, pkg.GoFiles...)
	files = append(files, pkg.CgoFiles...)
	files = append(files, pkg.CFiles...)
	files = append(files, pkg.CXXFiles...)
	files = append(files, pkg.MFiles...)
	files = append(files, pkg.HFiles...)
	files = append(files, pkg.FFiles...)
	files = append(files, pkg.SwigFiles...)
	files = append(files, pkg.SwigCXXFiles...)
	files = append(files, pkg.TestGoFiles...)
	files = append(files, pkg.XTestGoFiles...)
	files = append(files, pkg.EmbedFiles...)
	files = append(files, pkg.TestEmbedFiles...)
	return files
}

func validGoLintRelativePath(value string) bool {
	clean := filepath.Clean(value)
	return value != "" && !filepath.IsAbs(value) && clean != "." && clean != ".." &&
		!strings.HasPrefix(clean, ".."+string(filepath.Separator)) && !strings.ContainsAny(value, "\\\x00\r\n")
}

func goLintPathInTarget(relative string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(relative)), "/")
	if len(parts) < 2 {
		return false
	}
	switch parts[0] {
	case "cmd", "internal", "migrations":
	default:
		return false
	}
	for _, part := range parts {
		if part == "vendor" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
			return false
		}
	}
	return true
}
