//go:build linux

package runtimeactions

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"morde-runtime/contract"
)

// Build module inputs are staged into a private local proxy only after their
// candidate go.sum hashes authenticate both go.mod and module zip contents.
const (
	maxGateGoBuildListBytes       = 8 << 20
	maxGateGoBuildPackages        = 4096
	maxGateGoBuildPackageFiles    = 4096
	maxGateGoBuildCoverageEntries = 100000
	maxGateGoToolchainFiles       = 100000
	maxGateGoToolchainTotalBytes  = int64(2 << 30)
	maxGateGoBuildDefinitionSize  = 256 << 10
	maxGateGoBuildIgnoredGoBytes  = 1 << 20
	maxGateGoBuildSumFileBytes    = 8 << 20
	maxGateGoBuildModuleCount     = 4096
	maxGateGoBuildModuleZipBytes  = int64(256 << 20)
	maxGateGoBuildModuleTreeBytes = int64(1 << 30)
	maxGateGoBuildModuleFiles     = 200000
	maxGateGoSystemToolchainFiles = 500000
	maxGateGoSystemToolchainBytes = int64(8 << 30)
	gateGoBuildJailModuleCache    = "/tmp/morde-go-path/pkg/mod"
	gateGoBuildJailProxy          = "/tmp/morde-go-build-proxy"
)

var errGateGoBuildUnverified = errors.New("Go build inputs cannot be verified")

type gateGoBuildModule struct {
	Path    string             `json:"Path"`
	Version string             `json:"Version"`
	Dir     string             `json:"Dir"`
	GoMod   string             `json:"GoMod"`
	Main    bool               `json:"Main"`
	Replace *gateGoBuildModule `json:"Replace"`
}

type gateGoBuildModuleSum struct {
	Path        string
	Version     string
	ZipH1       string
	GoModH1     string
	ZipVerified bool
	ModVerified bool
}

type gateGoBuildModuleProxy struct {
	Directory string
	File      *os.File
	SHA256    string
	Modules   map[string]gateGoBuildModuleSum
}

type gateGoBuildListPackage struct {
	Dir          string             `json:"Dir"`
	ImportPath   string             `json:"ImportPath"`
	Name         string             `json:"Name"`
	Standard     bool               `json:"Standard"`
	DepOnly      bool               `json:"DepOnly"`
	Incomplete   bool               `json:"Incomplete"`
	Error        json.RawMessage    `json:"Error"`
	DepsErrors   []json.RawMessage  `json:"DepsErrors"`
	Module       *gateGoBuildModule `json:"Module"`
	GoFiles      []string           `json:"GoFiles"`
	IgnoredGo    []string           `json:"IgnoredGoFiles"`
	CgoFiles     []string           `json:"CgoFiles"`
	CgoCFLAGS    []string           `json:"CgoCFLAGS"`
	CgoCPPFLAGS  []string           `json:"CgoCPPFLAGS"`
	CgoCXXFLAGS  []string           `json:"CgoCXXFLAGS"`
	CgoFFLAGS    []string           `json:"CgoFFLAGS"`
	CgoLDFLAGS   []string           `json:"CgoLDFLAGS"`
	CgoPkgConfig []string           `json:"CgoPkgConfig"`
	CFiles       []string           `json:"CFiles"`
	CXXFiles     []string           `json:"CXXFiles"`
	HFiles       []string           `json:"HFiles"`
	MFiles       []string           `json:"MFiles"`
	FFiles       []string           `json:"FFiles"`
	SwigFiles    []string           `json:"SwigFiles"`
	SwigCXX      []string           `json:"SwigCXXFiles"`
}

// These inventories are internal facts, not wire receipts. The caller must
// independently bind them to the requested command, runtime environment,
// Workspace snapshot and operation before using them as gate evidence.
type gateGoBuildInventory struct {
	RootPackagesSHA256 string
	RootPackageCount   int
	RootDirectories    []string
	DependenciesSHA256 string
	DependencyCount    int
	ModulesSHA256      string
	ModuleCount        int
	SoleRootMain       bool
}

type gateGoBuildPreflightFacts struct {
	Inventory              gateGoBuildInventory
	DefinitionPath         string
	DefinitionSHA256       string
	ModuleDefinitionSHA256 string
	ModuleLockSHA256       string
	WorkspaceSHA256        string
	EnvironmentSHA256      string
	ToolchainSHA256        string
	CGOToolchainSHA256     string
	DependencySHA256       string
	DependencyCount        int
}

// A verified result says the isolated check ran against the bound candidate;
// it is not a wire receipt. A verified nonzero exit is a genuine build
// failure, while any unsupported or uncertain precondition stays unverified.
type gateGoBuildResult struct {
	Executed                  bool
	Verified                  bool
	Build                     shellGoStageResult
	Inventory                 gateGoBuildInventory
	ToolchainSHA256           string
	CGOToolchainSHA256        string
	DependencyInventorySHA256 string
	DependencyCount           int
	DefinitionPath            string
	DefinitionSHA256          string
	ExecutionCommand          string
}

// runGateGoBuild is only for an explicitly authorized project gate. It must
// not replace a general shell command: the temporary output directory keeps
// build artifacts out of the read-only candidate during a gate check.
func (h *ShellHandler) runGateGoBuild(ctx context.Context, operationID string, sourceRoot *os.Root, workspaceDir *os.File,
	jailWorkspace, jailCWD, snapshotBefore string, expected contract.ProjectGatePreflightReceipt) (gateGoBuildResult, error) {
	var result gateGoBuildResult
	facts, proxy, err := h.prepareGateGoBuild(ctx, operationID, sourceRoot, workspaceDir, jailWorkspace, jailCWD, snapshotBefore)
	if err != nil || facts == nil || proxy == nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return result, err
		}
		return result, nil
	}
	if expected.Kind != "build" || expected.ParentOperationID != operationID {
		_ = proxy.File.Close()
		_ = os.RemoveAll(proxy.Directory)
		return result, nil
	}
	defer func() {
		_ = proxy.File.Close()
		_ = os.RemoveAll(proxy.Directory)
	}()
	current, err := gateGoBuildPreflightReceipt(expected.OperationID, expected.ParentOperationID, expected.TaskID, expected.WorkspaceID,
		expected.WorkspaceDirectory, expected.BindingVersion, expected.WorkspaceViewID, expected.WorkspaceCheckpointRevision, *facts)
	if err != nil || !contract.ValidProjectGatePreflightReceipt(expected) || current != expected {
		return result, nil
	}
	goRoot := "/usr/local/go"
	// -o with multiple packages ignores unrelated non-main packages. Redirect
	// output only for a single main package; otherwise retain Go's ordinary
	// multi-package behavior. Readonly mode prevents module-file updates.
	buildArgs := []string{"build", "-mod=readonly", "./..."}
	if facts.Inventory.SoleRootMain {
		buildArgs = []string{"build", "-mod=readonly", "-o", "/tmp/morde-go-build-executable", "./..."}
	}
	build, err := h.runGateGoBuildStage(ctx, operationID, "gate-build-execute", buildArgs,
		workspaceDir, jailWorkspace, jailCWD, proxy)
	result.Build = build
	result.ExecutionCommand = "go " + strings.Join(buildArgs, " ")
	if err != nil {
		return result, err
	}
	result.Executed = build.clean && !build.timedOut
	if !result.Executed || build.stdoutTruncated || build.stderrTruncated {
		return result, nil
	}
	if build.exitCode != 0 && (strings.TrimSpace(build.stdout.String()) != "" ||
		!gateGoBuildSourceFailure(sourceRoot, jailWorkspace, jailCWD, build.stderr.String())) {
		return result, nil
	}
	after, err := taskWorkspaceSnapshotSHA256(ctx, sourceRoot)
	if err != nil || after != facts.WorkspaceSHA256 {
		return result, nil
	}
	toolchainAfter, err := gateGoBuildToolchainSHA256(ctx, goRoot)
	if err != nil || toolchainAfter != facts.ToolchainSHA256 {
		return result, nil
	}
	cgoAfter, err := gateGoBuildCGOToolchainSHA256(ctx)
	if err != nil || cgoAfter != facts.CGOToolchainSHA256 {
		return result, nil
	}
	result.Verified = true
	result.Inventory = facts.Inventory
	result.ToolchainSHA256 = facts.ToolchainSHA256
	result.CGOToolchainSHA256 = facts.CGOToolchainSHA256
	result.DependencyInventorySHA256 = facts.DependencySHA256
	result.DependencyCount = facts.DependencyCount
	result.DefinitionPath = facts.DefinitionPath
	result.DefinitionSHA256 = facts.DefinitionSHA256
	return result, nil
}

func (h *ShellHandler) runGateGoBuildPreflight(ctx context.Context, request contract.ExecuteRequest, root *os.Root, dir *os.File,
	jailWorkspace, jailCWD, snapshotBefore string) (contract.ProjectGatePreflightReceipt, error) {
	var empty contract.ProjectGatePreflightReceipt
	gate := request.ProjectGateCheck
	if gate == nil || gate.Phase != "preflight" || gate.Kind != "build" ||
		!contract.ProjectGateCheckMatchesOperation(*gate, request.TaskID, request.OperationID, request.WorkspaceID,
			request.BindingVersion, request.WorkspaceViewID, request.WorkspaceCheckpointRevision) {
		return empty, nil
	}
	facts, proxy, err := h.prepareGateGoBuild(ctx, request.OperationID, root, dir, jailWorkspace, jailCWD, snapshotBefore)
	if err != nil || facts == nil || proxy == nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return empty, err
		}
		return empty, nil
	}
	_ = proxy.File.Close()
	_ = os.RemoveAll(proxy.Directory)
	return gateGoBuildPreflightReceipt(request.OperationID, gate.ParentOperationID, request.TaskID, request.WorkspaceID,
		request.WorkspaceDirectory, request.BindingVersion, request.WorkspaceViewID, request.WorkspaceCheckpointRevision, *facts)
}

func (h *ShellHandler) prepareGateGoBuild(ctx context.Context, operationID string, sourceRoot *os.Root, workspaceDir *os.File,
	jailWorkspace, jailCWD, snapshotBefore string) (*gateGoBuildPreflightFacts, *gateGoBuildModuleProxy, error) {
	if ctx == nil || sourceRoot == nil || workspaceDir == nil || h.goPath != "/usr/local/go/bin/go" ||
		!filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) || filepath.Clean(jailWorkspace) != jailWorkspace ||
		filepath.Clean(jailCWD) != jailCWD || !pathWithinRoot("/home/gem/workspace", jailWorkspace) ||
		jailWorkspace == "/home/gem/workspace" || !pathWithinRoot(jailWorkspace, jailCWD) || !validShellSHA256(snapshotBefore) {
		return nil, nil, errGateGoBuildUnverified
	}
	sourceInfo, err := sourceRoot.Stat(".")
	if err != nil || !sourceInfo.IsDir() {
		return nil, nil, errGateGoBuildUnverified
	}
	boundInfo, err := workspaceDir.Stat()
	if err != nil || !boundInfo.IsDir() || !os.SameFile(sourceInfo, boundInfo) {
		return nil, nil, errGateGoBuildUnverified
	}
	goRoot := "/usr/local/go"
	before, err := taskWorkspaceSnapshotSHA256(ctx, sourceRoot)
	if err != nil || before != snapshotBefore {
		return nil, nil, errGateGoBuildUnverified
	}
	toolchainSHA256, err := gateGoBuildToolchainSHA256(ctx, goRoot)
	if err != nil {
		return nil, nil, errGateGoBuildUnverified
	}
	cgoToolchainSHA256, err := gateGoBuildCGOToolchainSHA256(ctx)
	if err != nil {
		return nil, nil, errGateGoBuildUnverified
	}
	relativeCWD, err := filepath.Rel(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD))
	if err != nil || !gateGoBuildNoWorkspaceMarkers(sourceRoot, relativeCWD, "go.work") {
		return nil, nil, errGateGoBuildUnverified
	}
	definitionPath := filepath.Join(relativeCWD, "Makefile")
	definitionContent, err := gateGoBuildReadCacheFile(ctx, sourceRoot, definitionPath, maxGateGoBuildDefinitionSize)
	if err != nil || !contract.ValidateProjectGateDefinition("build", relativeCWD, "go build ./...", definitionPath, definitionContent) {
		return nil, nil, errGateGoBuildUnverified
	}
	moduleDefinitionPath := filepath.Join(relativeCWD, "go.mod")
	moduleDefinition, err := gateGoBuildReadCacheFile(ctx, sourceRoot, moduleDefinitionPath, maxGateGoBuildDefinitionSize)
	if err != nil || len(moduleDefinition) == 0 {
		return nil, nil, errGateGoBuildUnverified
	}
	moduleLockPath := filepath.Join(relativeCWD, "go.sum")
	moduleLock, err := gateGoBuildReadCandidateGoSum(ctx, sourceRoot, moduleLockPath)
	if err != nil {
		return nil, nil, errGateGoBuildUnverified
	}
	proxy, err := gateGoBuildPrepareModuleProxy(ctx, sourceRoot, relativeCWD, "")
	if err != nil {
		return nil, nil, errGateGoBuildUnverified
	}
	cleanupProxy := true
	defer func() {
		if cleanupProxy {
			_ = proxy.File.Close()
			_ = os.RemoveAll(proxy.Directory)
		}
	}()
	cgo, err := h.runGateGoBuildStage(ctx, operationID, "gate-build-cgo-env", []string{"env", "CGO_ENABLED"},
		workspaceDir, jailWorkspace, jailCWD, proxy)
	if err != nil || !successfulTrustedGoStage(cgo) || strings.TrimSpace(cgo.stdout.String()) != "1" {
		return nil, nil, errGateGoBuildUnverified
	}
	list, err := h.runGateGoBuildStage(ctx, operationID, "gate-build-list", []string{"list", "-mod=readonly", "-deps", "-json", "./..."},
		workspaceDir, jailWorkspace, jailCWD, proxy)
	if err != nil || !successfulTrustedGoStage(list) {
		return nil, nil, errGateGoBuildUnverified
	}
	inventory, err := gateGoBuildInventoryFromList(sourceRoot, list.stdout.String(), jailWorkspace, jailCWD, goRoot, proxy.Modules, true)
	if err != nil || !gateGoBuildCoverageComplete(ctx, sourceRoot, relativeCWD, inventory.RootDirectories) {
		return nil, nil, errGateGoBuildUnverified
	}
	after, err := taskWorkspaceSnapshotSHA256(ctx, sourceRoot)
	if err != nil || after != before || after != snapshotBefore {
		return nil, nil, errGateGoBuildUnverified
	}
	toolchainAfter, err := gateGoBuildToolchainSHA256(ctx, goRoot)
	if err != nil || toolchainAfter != toolchainSHA256 {
		return nil, nil, errGateGoBuildUnverified
	}
	cgoAfter, err := gateGoBuildCGOToolchainSHA256(ctx)
	if err != nil || cgoAfter != cgoToolchainSHA256 {
		return nil, nil, errGateGoBuildUnverified
	}
	moduleDefinitionDigest := sha256.Sum256(moduleDefinition)
	moduleLockDigest := sha256.Sum256(moduleLock)
	definitionDigest := sha256.Sum256(definitionContent)
	facts := &gateGoBuildPreflightFacts{
		Inventory: inventory, DefinitionPath: filepath.ToSlash(definitionPath), DefinitionSHA256: hex.EncodeToString(definitionDigest[:]),
		ModuleDefinitionSHA256: hex.EncodeToString(moduleDefinitionDigest[:]), ModuleLockSHA256: hex.EncodeToString(moduleLockDigest[:]),
		WorkspaceSHA256: snapshotBefore, EnvironmentSHA256: contract.ProjectGateGoBuildEnvironmentSHA256(), ToolchainSHA256: toolchainSHA256,
		CGOToolchainSHA256: cgoToolchainSHA256, DependencySHA256: inventory.DependenciesSHA256,
		DependencyCount: inventory.DependencyCount,
	}
	cleanupProxy = false
	return facts, proxy, nil
}

func gateGoBuildPreflightReceipt(operationID, parentOperationID, taskID, workspaceID, workspaceDirectory string,
	bindingVersion int64, viewID string, checkpoint int64, facts gateGoBuildPreflightFacts) (contract.ProjectGatePreflightReceipt, error) {
	commandDigest := sha256.Sum256([]byte(contract.ProjectGateCommand("build")))
	receipt := contract.ProjectGatePreflightReceipt{
		Version: 1, Kind: "build", RunnerContract: contract.ProjectGateGoBuildRunner, OperationID: operationID,
		ParentOperationID: parentOperationID, TaskID: taskID, WorkspaceID: workspaceID, WorkspaceDirectory: workspaceDirectory,
		BindingVersion: bindingVersion, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: checkpoint,
		WorkingDirectory: filepath.ToSlash(filepath.Dir(facts.DefinitionPath)), CommandSHA256: hex.EncodeToString(commandDigest[:]),
		DefinitionPath: facts.DefinitionPath, DefinitionSHA256: facts.DefinitionSHA256,
		ModuleDefinitionSHA256: facts.ModuleDefinitionSHA256, ModuleLockSHA256: facts.ModuleLockSHA256,
		WorkspaceSnapshotSHA256: facts.WorkspaceSHA256, EnvironmentSHA256: facts.EnvironmentSHA256,
		ToolchainSHA256: facts.ToolchainSHA256, CGOToolchainSHA256: facts.CGOToolchainSHA256,
		DependencyInventorySHA256: facts.DependencySHA256, DependencyCount: facts.DependencyCount,
		TargetInventorySHA256: facts.Inventory.RootPackagesSHA256, TargetCount: facts.Inventory.RootPackageCount,
	}
	digest, err := contract.ProjectGatePreflightSHA256(receipt)
	if err != nil {
		return contract.ProjectGatePreflightReceipt{}, err
	}
	receipt.PreflightSHA256 = digest
	return receipt, nil
}

// gateGoBuildParseSums reads the candidate's exact module checksums. A cached
// module is usable only when its zip and go.mod match these candidate-bound
// hashes; cache ziphash files alone are not evidence.
func gateGoBuildParseSums(content []byte) (map[string]gateGoBuildModuleSum, error) {
	if len(content) > maxGateGoBuildSumFileBytes {
		return nil, errGateGoBuildUnverified
	}
	modules := make(map[string]gateGoBuildModuleSum)
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || !gateGoBuildValidModulePath(fields[0]) || !strings.HasPrefix(fields[2], "h1:") ||
			!gateGoBuildValidH1(fields[2]) || strings.ContainsAny(line, "\x00\r") {
			return nil, errGateGoBuildUnverified
		}
		modulePath, version := fields[0], fields[1]
		goMod := strings.HasSuffix(version, "/go.mod")
		if goMod {
			version = strings.TrimSuffix(version, "/go.mod")
		}
		if !gateGoBuildValidModuleVersion(version) {
			return nil, errGateGoBuildUnverified
		}
		key := modulePath + "\x00" + version
		entry := modules[key]
		entry.Path, entry.Version = modulePath, version
		if goMod {
			if entry.GoModH1 != "" && entry.GoModH1 != fields[2] {
				return nil, errGateGoBuildUnverified
			}
			entry.GoModH1 = fields[2]
		} else {
			if entry.ZipH1 != "" && entry.ZipH1 != fields[2] {
				return nil, errGateGoBuildUnverified
			}
			entry.ZipH1 = fields[2]
		}
		modules[key] = entry
		if len(modules) > maxGateGoBuildModuleCount {
			return nil, errGateGoBuildUnverified
		}
	}
	return modules, nil
}

func gateGoBuildValidH1(value string) bool {
	if !strings.HasPrefix(value, "h1:") {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, "h1:"))
	return err == nil && len(decoded) == sha256.Size
}

func gateGoBuildValidModulePath(value string) bool {
	if value == "" || strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") || strings.ContainsAny(value, "\\\x00\r\n") {
		return false
	}
	for _, component := range strings.Split(value, "/") {
		if component == "" || component == "." || component == ".." || strings.HasPrefix(component, ".") || strings.HasPrefix(component, "_") {
			return false
		}
		for _, char := range component {
			if char < 0x21 || char > 0x7e || strings.ContainsRune(`!#$%&'()*+,-./0123456789:;=@ABCDEFGHIJKLMNOPQRSTUVWXYZ[]^_abcdefghijklmnopqrstuvwxyz{|}~`, char) == false {
				return false
			}
		}
	}
	return true
}

func gateGoBuildValidModuleVersion(value string) bool {
	if len(value) < 2 || value[0] != 'v' || strings.ContainsAny(value, "\\\x00\r\n") || strings.Contains(value, "..") || strings.Contains(value, "/") {
		return false
	}
	for _, char := range value {
		if char < 0x21 || char > 0x7e || strings.ContainsRune("!#$%&'()*+,-.0123456789:;=@ABCDEFGHIJKLMNOPQRSTUVWXYZ[]^_abcdefghijklmnopqrstuvwxyz{|}~", char) == false {
			return false
		}
	}
	return true
}

func gateGoBuildEscapeModulePath(value string) (string, error) {
	if !gateGoBuildValidModulePath(value) {
		return "", errGateGoBuildUnverified
	}
	var escaped strings.Builder
	for _, char := range value {
		if char >= 'A' && char <= 'Z' {
			escaped.WriteByte('!')
			escaped.WriteRune(char + ('a' - 'A'))
		} else {
			escaped.WriteRune(char)
		}
	}
	return escaped.String(), nil
}

func gateGoBuildEscapeModuleVersion(value string) (string, error) {
	if !gateGoBuildValidModuleVersion(value) {
		return "", errGateGoBuildUnverified
	}
	var escaped strings.Builder
	for _, char := range value {
		if char >= 'A' && char <= 'Z' {
			escaped.WriteByte('!')
			escaped.WriteRune(char + ('a' - 'A'))
		} else {
			escaped.WriteRune(char)
		}
	}
	return escaped.String(), nil
}

func gateGoBuildModuleCacheRoots() []string {
	values := []string{"/home/gem/go/pkg/mod/cache/download", "/root/go/pkg/mod/cache/download", "/go/pkg/mod/cache/download"}
	if home := os.Getenv("HOME"); filepath.IsAbs(home) && filepath.Clean(home) == home && home != "/" {
		values = append(values, filepath.Join(home, "go", "pkg", "mod", "cache", "download"))
	}
	seen := make(map[string]bool)
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func gateGoBuildReadCacheFile(ctx context.Context, root *os.Root, relative string, limit int64) ([]byte, error) {
	if ctx == nil || root == nil || relative == "" || filepath.IsAbs(relative) || filepath.Clean(relative) != relative ||
		relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || limit < 0 {
		return nil, errGateGoBuildUnverified
	}
	parts := strings.Split(filepath.ToSlash(relative), "/")
	for index := 0; index < len(parts)-1; index++ {
		info, err := root.Lstat(filepath.Join(parts[:index+1]...))
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errGateGoBuildUnverified
		}
	}
	info, err := root.Lstat(filepath.FromSlash(relative))
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() < 0 || info.Size() > limit {
		return nil, errGateGoBuildUnverified
	}
	file, err := root.Open(filepath.FromSlash(relative))
	if err != nil {
		return nil, errGateGoBuildUnverified
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !os.SameFile(info, before) || before.Size() != info.Size() {
		return nil, errGateGoBuildUnverified
	}
	content, err := io.ReadAll(io.LimitReader(&gateGoBuildContextReader{ctx: ctx, reader: file}, limit+1))
	after, statErr := file.Stat()
	if err != nil || statErr != nil || int64(len(content)) > limit || int64(len(content)) != before.Size() ||
		!os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		return nil, errGateGoBuildUnverified
	}
	return content, nil
}

func gateGoBuildModuleFileH1(content []byte) string {
	fileDigest := sha256.Sum256(content)
	line := hex.EncodeToString(fileDigest[:]) + "  go.mod\n"
	digest := sha256.Sum256([]byte(line))
	return "h1:" + base64.StdEncoding.EncodeToString(digest[:])
}

// gateGoBuildZipH1 implements the Go module zip hash over the copied archive,
// validating the module root and every entry before it can reach the compiler.
func gateGoBuildZipH1(ctx context.Context, filePath, modulePath, version string) (string, int64, int, error) {
	escapedPath, err := gateGoBuildEscapeModulePath(modulePath)
	if err != nil {
		return "", 0, 0, errGateGoBuildUnverified
	}
	escapedVersion, err := gateGoBuildEscapeModuleVersion(version)
	if err != nil {
		return "", 0, 0, errGateGoBuildUnverified
	}
	archive, err := zip.OpenReader(filePath)
	if err != nil {
		return "", 0, 0, errGateGoBuildUnverified
	}
	defer archive.Close()
	if len(archive.File) == 0 || len(archive.File) > maxGateGoBuildModuleFiles {
		return "", 0, 0, errGateGoBuildUnverified
	}
	prefix := escapedPath + "@" + escapedVersion + "/"
	type zipEntryHash struct {
		name string
		hash string
	}
	entries := make([]zipEntryHash, 0, len(archive.File))
	var total int64
	seen := make(map[string]bool, len(archive.File))
	for _, file := range archive.File {
		if err := ctx.Err(); err != nil {
			return "", 0, 0, errGateGoBuildUnverified
		}
		name := file.Name
		if strings.Contains(name, "\\") || strings.ContainsRune(name, 0) || !strings.HasPrefix(name, prefix) {
			return "", 0, 0, errGateGoBuildUnverified
		}
		relative := strings.TrimPrefix(name, prefix)
		isDirectory := file.FileInfo().IsDir()
		cleanRelative := strings.TrimSuffix(relative, "/")
		clean := path.Clean(cleanRelative)
		if isDirectory && relative != "" && !strings.HasSuffix(name, "/") ||
			!isDirectory && (relative == "" || strings.HasSuffix(name, "/")) || clean != cleanRelative && relative != "" ||
			clean == "." && relative != "" || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			return "", 0, 0, errGateGoBuildUnverified
		}
		if !isDirectory && (!file.Mode().IsRegular() || file.Mode()&os.ModeSymlink != 0) || seen[name] ||
			int64(file.UncompressedSize64) > maxGateGoBuildModuleTreeBytes-total {
			return "", 0, 0, errGateGoBuildUnverified
		}
		seen[name] = true
		total += int64(file.UncompressedSize64)
		digest := sha256.New()
		if !isDirectory {
			reader, err := file.Open()
			if err != nil {
				return "", 0, 0, errGateGoBuildUnverified
			}
			written, copyErr := io.Copy(digest, &gateGoBuildContextReader{ctx: ctx, reader: reader})
			closeErr := reader.Close()
			if copyErr != nil || closeErr != nil || written != int64(file.UncompressedSize64) {
				return "", 0, 0, errGateGoBuildUnverified
			}
		}
		entries = append(entries, zipEntryHash{name: name, hash: hex.EncodeToString(digest.Sum(nil))})
	}
	if len(entries) == 0 {
		return "", 0, 0, errGateGoBuildUnverified
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	var summary strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(&summary, "%s  %s\n", entry.hash, entry.name)
	}
	digest := sha256.Sum256([]byte(summary.String()))
	return "h1:" + base64.StdEncoding.EncodeToString(digest[:]), total, len(entries), nil
}

func gateGoBuildCacheSourcePath(modulePath, version, suffix string) (string, error) {
	escapedPath, err := gateGoBuildEscapeModulePath(modulePath)
	if err != nil {
		return "", err
	}
	escapedVersion, err := gateGoBuildEscapeModuleVersion(version)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.FromSlash(escapedPath), "@v", escapedVersion+suffix), nil
}

func gateGoBuildProxyPath(modulePath, version, suffix string) (string, error) {
	return gateGoBuildCacheSourcePath(modulePath, version, suffix)
}

func gateGoBuildPrepareModuleProxy(ctx context.Context, sourceRoot *os.Root, relativeCWD, cachePath string) (*gateGoBuildModuleProxy, error) {
	if ctx == nil || sourceRoot == nil || filepath.IsAbs(relativeCWD) || filepath.Clean(relativeCWD) != relativeCWD ||
		relativeCWD == ".." || strings.HasPrefix(relativeCWD, ".."+string(filepath.Separator)) {
		return nil, errGateGoBuildUnverified
	}
	content, err := gateGoBuildReadCandidateGoSum(ctx, sourceRoot, filepath.Join(relativeCWD, "go.sum"))
	if err != nil {
		return nil, err
	}
	modules, err := gateGoBuildParseSums(content)
	if err != nil {
		return nil, err
	}
	cachePaths := gateGoBuildModuleCacheRoots()
	if cachePath != "" {
		cachePaths = []string{cachePath}
	}
	cacheRoots := make([]*os.Root, 0, len(cachePaths))
	for _, cacheRootPath := range cachePaths {
		cacheRoot, openErr := gateGoBuildOpenModuleCacheRoot(cacheRootPath)
		if openErr != nil {
			if cachePath != "" {
				return nil, errGateGoBuildUnverified
			}
			continue
		}
		cacheRoots = append(cacheRoots, cacheRoot)
	}
	defer func() {
		for _, cacheRoot := range cacheRoots {
			_ = cacheRoot.Close()
		}
	}()
	proxyDir, err := os.MkdirTemp("", "morde-go-build-proxy-")
	if err != nil {
		return nil, errGateGoBuildUnverified
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(proxyDir)
		}
	}()
	if err := os.Chmod(proxyDir, 0o755); err != nil {
		return nil, errGateGoBuildUnverified
	}
	proxyEntries := make([]string, 0, len(modules)*2)
	var totalZipBytes int64
	keys := make([]string, 0, len(modules))
	for key := range modules {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, errGateGoBuildUnverified
		}
		module := modules[key]
		if module.GoModH1 != "" {
			cacheRelative, pathErr := gateGoBuildCacheSourcePath(module.Path, module.Version, ".mod")
			proxyRelative, proxyErr := gateGoBuildProxyPath(module.Path, module.Version, ".mod")
			if pathErr == nil && proxyErr == nil {
				for _, cacheRoot := range cacheRoots {
					cached, readErr := gateGoBuildReadCacheFile(ctx, cacheRoot, cacheRelative, maxGateGoBuildDefinitionSize)
					if readErr == nil && gateGoBuildModuleFileH1(cached) == module.GoModH1 {
						if err := gateGoBuildWriteProxyFile(proxyDir, proxyRelative, cached); err != nil {
							return nil, err
						}
						module.ModVerified = true
						proxyEntries = append(proxyEntries, proxyRelative+"\x00"+module.GoModH1)
						break
					}
				}
			}
		}
		if module.ZipH1 != "" && module.ModVerified {
			cacheRelative, pathErr := gateGoBuildCacheSourcePath(module.Path, module.Version, ".zip")
			proxyRelative, proxyErr := gateGoBuildProxyPath(module.Path, module.Version, ".zip")
			if pathErr == nil && proxyErr == nil {
				for _, cacheRoot := range cacheRoots {
					cacheFile, openErr := gateGoBuildOpenCacheFile(cacheRoot, cacheRelative, maxGateGoBuildModuleZipBytes)
					if openErr != nil {
						continue
					}
					proxyFilePath := filepath.Join(proxyDir, proxyRelative)
					if err := os.MkdirAll(filepath.Dir(proxyFilePath), 0o755); err != nil {
						_ = cacheFile.Close()
						return nil, errGateGoBuildUnverified
					}
					proxyFile, createErr := os.OpenFile(proxyFilePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
					if createErr != nil {
						_ = cacheFile.Close()
						return nil, errGateGoBuildUnverified
					}
					copied, copyErr := io.Copy(proxyFile, &gateGoBuildContextReader{ctx: ctx, reader: cacheFile})
					closeCacheErr := cacheFile.Close()
					closeProxyErr := proxyFile.Close()
					if copyErr != nil || closeCacheErr != nil || closeProxyErr != nil || copied < 0 || copied > maxGateGoBuildModuleZipBytes ||
						totalZipBytes > maxGateGoBuildModuleTreeBytes-copied {
						return nil, errGateGoBuildUnverified
					}
					actual, uncompressed, entries, hashErr := gateGoBuildZipH1(ctx, proxyFilePath, module.Path, module.Version)
					if hashErr == nil && actual == module.ZipH1 {
						module.ZipVerified = true
						totalZipBytes += copied
						proxyEntries = append(proxyEntries, proxyRelative+"\x00"+module.ZipH1)
						infoPath, _ := gateGoBuildProxyPath(module.Path, module.Version, ".info")
						info, _ := json.Marshal(map[string]string{"Version": module.Version, "Time": "1970-01-01T00:00:00Z"})
						if writeErr := gateGoBuildWriteProxyFile(proxyDir, infoPath, append(info, '\n')); writeErr != nil {
							return nil, writeErr
						}
						if uncompressed > maxGateGoBuildModuleTreeBytes || entries > maxGateGoBuildModuleFiles {
							return nil, errGateGoBuildUnverified
						}
						break
					} else {
						_ = os.Remove(proxyFilePath)
					}
				}
			}
		}
		modules[key] = module
	}
	proxyDigest := sha256.Sum256([]byte(strings.Join(proxyEntries, "\n")))
	proxyRoot, err := os.OpenRoot(proxyDir)
	if err != nil {
		return nil, errGateGoBuildUnverified
	}
	proxyFile, err := proxyRoot.Open(".")
	_ = proxyRoot.Close()
	if err != nil {
		return nil, errGateGoBuildUnverified
	}
	cleanup = false
	return &gateGoBuildModuleProxy{Directory: proxyDir, File: proxyFile, SHA256: hex.EncodeToString(proxyDigest[:]), Modules: modules}, nil
}

func (h *ShellHandler) runGateGoBuildStage(ctx context.Context, operationID, stageName string, argv []string,
	workspaceDir *os.File, jailWorkspace, jailCWD string, proxy *gateGoBuildModuleProxy) (shellGoStageResult, error) {
	if proxy == nil || proxy.File == nil || proxy.Directory == "" || filepath.Clean(proxy.Directory) != proxy.Directory {
		return newShellGoStageResult(h.outputLimit, maxTrustedGoCaptureBytes), ErrProcessDomainUnavailable
	}
	telemetryMode, err := openTrustedGoTelemetryMode()
	if err != nil {
		return newShellGoStageResult(h.outputLimit, maxTrustedGoCaptureBytes), ErrProcessDomainUnavailable
	}
	defer telemetryMode.Close()
	command := h.goCommandWithRegressionOverlay(argv, workspaceDir, jailWorkspace, jailCWD, nil, telemetryMode)
	command.ExtraFiles = append(command.ExtraFiles, proxy.File)
	insertAt := -1
	for index, arg := range command.Args {
		if arg == "--chdir" {
			insertAt = index
			break
		}
	}
	if insertAt < 0 {
		return newShellGoStageResult(h.outputLimit, maxTrustedGoCaptureBytes), ErrProcessDomainUnavailable
	}
	proxyOptions := []string{
		"--dir", gateGoBuildJailProxy,
		"--ro-bind", "/proc/self/fd/5", gateGoBuildJailProxy,
		"--setenv", "GOPROXY", "file://" + gateGoBuildJailProxy,
		"--setenv", "GOSUMDB", "off",
		"--setenv", "CGO_ENABLED", "1",
	}
	command.Args = append(command.Args, make([]string, len(proxyOptions))...)
	copy(command.Args[insertAt+len(proxyOptions):], command.Args[insertAt:len(command.Args)-len(proxyOptions)])
	copy(command.Args[insertAt:], proxyOptions)
	return h.runTrustedGateStage(ctx, operationID, "go-"+stageName, command)
}

func gateGoBuildReadCandidateGoSum(ctx context.Context, root *os.Root, name string) ([]byte, error) {
	if ctx == nil || root == nil || name == "" || filepath.IsAbs(name) || filepath.Clean(name) != name {
		return nil, errGateGoBuildUnverified
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxGateGoBuildSumFileBytes {
		return nil, errGateGoBuildUnverified
	}
	return gateGoBuildReadCacheFile(ctx, root, name, maxGateGoBuildSumFileBytes)
}

func gateGoBuildFindModuleCacheRoot() string {
	for _, root := range gateGoBuildModuleCacheRoots() {
		info, err := os.Lstat(root)
		if err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			canonical, canonicalErr := filepath.EvalSymlinks(root)
			if canonicalErr == nil && canonical == root {
				return root
			}
		}
	}
	return ""
}

func gateGoBuildOpenModuleCacheRoot(rootPath string) (*os.Root, error) {
	if !filepath.IsAbs(rootPath) || filepath.Clean(rootPath) != rootPath || rootPath == string(filepath.Separator) {
		return nil, errGateGoBuildUnverified
	}
	info, err := os.Lstat(rootPath)
	canonical, canonicalErr := filepath.EvalSymlinks(rootPath)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || canonicalErr != nil || canonical != rootPath {
		return nil, errGateGoBuildUnverified
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, errGateGoBuildUnverified
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, errGateGoBuildUnverified
	}
	return root, nil
}

func gateGoBuildWriteProxyFile(root, relative string, content []byte) error {
	if root == "" || relative == "" || filepath.IsAbs(relative) || filepath.Clean(relative) != relative ||
		relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errGateGoBuildUnverified
	}
	name := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return errGateGoBuildUnverified
	}
	if err := os.WriteFile(name, content, 0o644); err != nil {
		return errGateGoBuildUnverified
	}
	return nil
}

func gateGoBuildOpenCacheFile(root *os.Root, relative string, limit int64) (*os.File, error) {
	if root == nil || relative == "" || filepath.IsAbs(relative) || filepath.Clean(relative) != relative {
		return nil, errGateGoBuildUnverified
	}
	parts := strings.Split(filepath.ToSlash(relative), "/")
	for index := 0; index < len(parts)-1; index++ {
		info, err := root.Lstat(filepath.Join(parts[:index+1]...))
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errGateGoBuildUnverified
		}
	}
	info, err := root.Lstat(filepath.FromSlash(relative))
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > limit {
		return nil, errGateGoBuildUnverified
	}
	file, err := root.Open(filepath.FromSlash(relative))
	if err != nil {
		return nil, errGateGoBuildUnverified
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() != info.Size() {
		_ = file.Close()
		return nil, errGateGoBuildUnverified
	}
	return file, nil
}

// A nonzero build can also mean an unavailable compiler, storage exhaustion
// or a killed process. Only recognize diagnostics that name actual candidate
// Go files; unknown output remains unverified instead of blaming the project.
func gateGoBuildSourceFailure(root *os.Root, workspace, cwd, stderr string) bool {
	diagnostics := 0
	for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
		if strings.HasPrefix(line, "# ") && len(line) > 2 {
			continue
		}
		file, rest, ok := strings.Cut(line, ":")
		if !ok || !strings.HasSuffix(file, ".go") {
			return false
		}
		lineNumber, message, ok := strings.Cut(rest, ":")
		if !ok {
			return false
		}
		value, err := strconv.ParseUint(lineNumber, 10, 32)
		if err != nil || value == 0 || strings.TrimSpace(message) == "" {
			return false
		}
		lowerMessage := strings.ToLower(message)
		for _, uncertain := range []string{"internal compiler error", "no space left on device", "permission denied", "signal: killed", "out of memory", "resource temporarily unavailable", "i/o error"} {
			if strings.Contains(lowerMessage, uncertain) {
				return false
			}
		}
		path := file
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		path = filepath.Clean(path)
		if !pathWithinRoot(workspace, path) {
			return false
		}
		relative, err := filepath.Rel(workspace, path)
		if err != nil {
			return false
		}
		info, err := root.Stat(relative)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		diagnostics++
	}
	return diagnostics != 0
}

func gateGoBuildInventoryFromList(sourceRoot *os.Root, output, jailWorkspace, jailCWD, jailGoRoot string,
	moduleSums map[string]gateGoBuildModuleSum, allowCGO bool) (gateGoBuildInventory, error) {
	if sourceRoot == nil || len(output) == 0 || len(output) > maxGateGoBuildListBytes ||
		!filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) || !filepath.IsAbs(jailGoRoot) ||
		!pathWithinRoot(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD)) {
		return gateGoBuildInventory{}, errGateGoBuildUnverified
	}
	workspace := filepath.Clean(jailWorkspace)
	cwd := filepath.Clean(jailCWD)
	goSource := filepath.Join(filepath.Clean(jailGoRoot), "src")
	var roots, rootDirectories, dependencies, moduleDependencies []string
	soleRootMain := false
	seen := make(map[string]struct{})
	seenModules := make(map[string]bool)
	decoder := json.NewDecoder(strings.NewReader(output))
	for {
		var pkg gateGoBuildListPackage
		err := decoder.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		nativeFileCount := len(pkg.CFiles) + len(pkg.CXXFiles) + len(pkg.HFiles) + len(pkg.MFiles) + len(pkg.FFiles) + len(pkg.SwigFiles) + len(pkg.SwigCXX)
		if err != nil || len(seen) >= maxGateGoBuildPackages || pkg.ImportPath == "" || pkg.Name == "" ||
			strings.ContainsAny(pkg.ImportPath+pkg.Name, "\x00\r\n") || pkg.Incomplete ||
			len(pkg.Error) > 0 && string(pkg.Error) != "null" || len(pkg.DepsErrors) != 0 ||
			(!allowCGO && (len(pkg.CgoFiles) != 0 || nativeFileCount != 0)) ||
			len(pkg.GoFiles) > maxGateGoBuildPackageFiles || len(pkg.IgnoredGo) > maxGateGoBuildPackageFiles {
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		if allowCGO && !gateGoBuildCGOFlagsSupported(pkg, workspace, jailGoRoot) {
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		if _, duplicate := seen[pkg.ImportPath]; duplicate {
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		seen[pkg.ImportPath] = struct{}{}
		dir := filepath.Clean(pkg.Dir)
		if !filepath.IsAbs(dir) || pkg.Dir != dir {
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		var location string
		workspaceSource := false
		switch {
		case pkg.Standard && pathWithinRoot(goSource, dir):
			relative, _ := filepath.Rel(filepath.Clean(jailGoRoot), dir)
			location = "goroot/" + filepath.ToSlash(relative)
		case !pkg.Standard && pathWithinRoot(workspace, dir):
			relative, _ := filepath.Rel(workspace, dir)
			if err := gateGoBuildCheckWorkspaceDirectory(sourceRoot, relative); err != nil ||
				!gateGoBuildLocalModule(sourceRoot, workspace, pkg.Module) ||
				!gateGoBuildNoVCS(sourceRoot, relative) || !gateGoBuildIgnoredFilesSafe(sourceRoot, relative, pkg.IgnoredGo, allowCGO) {
				return gateGoBuildInventory{}, errGateGoBuildUnverified
			}
			location = "workspace/" + filepath.ToSlash(relative)
			workspaceSource = true
		case !pkg.Standard && pathWithinRoot(gateGoBuildJailModuleCache, dir):
			if !gateGoBuildCachedModuleVerified(pkg.Module, dir, moduleSums) {
				return gateGoBuildInventory{}, errGateGoBuildUnverified
			}
			location = "module-cache/" + strings.TrimPrefix(filepath.ToSlash(dir), filepath.ToSlash(gateGoBuildJailModuleCache)+"/")
			module := moduleSums[pkg.Module.Path+"\x00"+pkg.Module.Version]
			moduleKey := module.Path + "\x00" + module.Version
			if !seenModules[moduleKey] {
				moduleDependencies = append(moduleDependencies, moduleKey+"\x00"+module.GoModH1+"\x00"+module.ZipH1)
				seenModules[moduleKey] = true
			}
		default:
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		if !pkg.DepOnly {
			if pkg.Standard || !pathWithinRoot(cwd, dir) || len(pkg.GoFiles)+len(pkg.CgoFiles) == 0 {
				return gateGoBuildInventory{}, errGateGoBuildUnverified
			}
			roots = append(roots, pkg.ImportPath+"\x00"+location)
			relative, _ := filepath.Rel(workspace, dir)
			rootDirectories = append(rootDirectories, relative)
			soleRootMain = pkg.Name == "main"
		}
		if err := validGoListFiles(pkg.GoFiles); err != nil {
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		if err := validGoListFiles(pkg.CgoFiles); err != nil {
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		allFiles := append(append([]string(nil), pkg.GoFiles...), pkg.CgoFiles...)
		nativeFiles := append(append(append(append(append(append(append([]string(nil), pkg.CFiles...), pkg.CXXFiles...), pkg.HFiles...), pkg.MFiles...), pkg.FFiles...), pkg.SwigFiles...), pkg.SwigCXX...)
		if !gateGoBuildValidNativeFiles(nativeFiles) {
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		allFiles = append(allFiles, nativeFiles...)
		sort.Strings(allFiles)
		for index := 1; index < len(allFiles); index++ {
			if allFiles[index] == allFiles[index-1] {
				return gateGoBuildInventory{}, errGateGoBuildUnverified
			}
		}
		if workspaceSource {
			relative, _ := filepath.Rel(workspace, dir)
			for _, file := range allFiles {
				info, err := sourceRoot.Stat(filepath.Join(relative, file))
				if err != nil || !info.Mode().IsRegular() {
					return gateGoBuildInventory{}, errGateGoBuildUnverified
				}
			}
		}
		moduleIdentity := ""
		if pkg.Module != nil && !pkg.Module.Main && pkg.Module.Replace == nil {
			module := moduleSums[pkg.Module.Path+"\x00"+pkg.Module.Version]
			moduleIdentity = module.Path + "\x00" + module.Version + "\x00" + module.GoModH1 + "\x00" + module.ZipH1
		}
		cgoIdentity := strings.Join(pkg.CgoCFLAGS, "\x00") + "\x01" + strings.Join(pkg.CgoCPPFLAGS, "\x00") + "\x01" +
			strings.Join(pkg.CgoCXXFLAGS, "\x00") + "\x01" + strings.Join(pkg.CgoFFLAGS, "\x00") + "\x01" +
			strings.Join(pkg.CgoLDFLAGS, "\x00") + "\x01" + strings.Join(pkg.CgoPkgConfig, "\x00")
		dependencies = append(dependencies, pkg.ImportPath+"\x00"+location+"\x00"+moduleIdentity+"\x00"+strings.Join(allFiles, "\x00")+"\x00"+cgoIdentity)
	}
	if len(roots) == 0 || len(dependencies) == 0 {
		return gateGoBuildInventory{}, errGateGoBuildUnverified
	}
	sort.Strings(rootDirectories)
	return gateGoBuildInventory{RootPackagesSHA256: hashStringInventory(roots), RootPackageCount: len(roots), RootDirectories: rootDirectories,
		DependenciesSHA256: hashStringInventory(dependencies), DependencyCount: len(dependencies), ModulesSHA256: hashStringInventory(moduleDependencies),
		ModuleCount: len(moduleDependencies), SoleRootMain: len(roots) == 1 && soleRootMain}, nil
}

func gateGoBuildCGOFlagsSupported(pkg gateGoBuildListPackage, workspace, goRoot string) bool {
	if len(pkg.CgoPkgConfig) != 0 {
		// pkg-config can introduce paths outside the candidate and system roots.
		// Until its resolved .pc inputs are separately captured, keep this pending.
		return false
	}
	sets := [][]string{pkg.CgoCFLAGS, pkg.CgoCPPFLAGS, pkg.CgoCXXFLAGS, pkg.CgoFFLAGS, pkg.CgoLDFLAGS}
	for _, flags := range sets {
		for index := 0; index < len(flags); index++ {
			flag := flags[index]
			if flag == "-Xlinker" || strings.HasPrefix(flag, "@") {
				return false
			}
			if flag == "-I" || flag == "-L" || flag == "-F" || flag == "-isystem" || flag == "-iquote" ||
				flag == "-idirafter" || flag == "--sysroot" || flag == "-include" || flag == "-imacros" ||
				flag == "-include-pch" || flag == "-B" || flag == "-specs" || flag == "-fplugin" || flag == "-T" {
				index++
				if index >= len(flags) || !gateGoBuildCGOPathAllowed(pkg.Dir, flags[index], workspace, goRoot) {
					return false
				}
				continue
			}
			matched := false
			for _, prefix := range []string{"-I", "-L", "-F", "-isystem", "-iquote", "-idirafter", "--sysroot=", "-include=", "-imacros=", "-include-pch=", "-B", "-specs=", "-fplugin=", "-T"} {
				if strings.HasPrefix(flag, prefix) && len(flag) > len(prefix) {
					if !gateGoBuildCGOPathAllowed(pkg.Dir, strings.TrimPrefix(flag, prefix), workspace, goRoot) {
						return false
					}
					matched = true
					break
				}
			}
			if matched {
				continue
			}
			if strings.HasPrefix(flag, "-Wl,") {
				if !gateGoBuildLinkerFlagsSupported(pkg.Dir, strings.TrimPrefix(flag, "-Wl,"), workspace, goRoot) {
					return false
				}
				continue
			}
			if strings.Contains(flag, "/") && !strings.HasPrefix(flag, "-D") &&
				!strings.HasPrefix(flag, "-fdebug-prefix-map=") && !strings.HasPrefix(flag, "-ffile-prefix-map=") {
				return false
			}
		}
	}
	return true
}

func gateGoBuildLinkerFlagsSupported(packageDir, value, workspace, goRoot string) bool {
	parts := strings.Split(value, ",")
	for index := 0; index < len(parts); index++ {
		part := parts[index]
		if part == "-L" || part == "-rpath" || part == "-rpath-link" || part == "--sysroot" || part == "-T" {
			index++
			if index >= len(parts) || !gateGoBuildCGOPathAllowed(packageDir, parts[index], workspace, goRoot) {
				return false
			}
			continue
		}
		for _, prefix := range []string{"-L", "-rpath=", "-rpath-link=", "--sysroot=", "-T"} {
			if strings.HasPrefix(part, prefix) && len(part) > len(prefix) {
				if !gateGoBuildCGOPathAllowed(packageDir, strings.TrimPrefix(part, prefix), workspace, goRoot) {
					return false
				}
				part = ""
				break
			}
		}
		if part != "" && strings.Contains(part, "/") {
			return false
		}
	}
	return true
}

func gateGoBuildCGOPathAllowed(packageDir, pathValue, workspace, goRoot string) bool {
	if pathValue == "" || strings.ContainsAny(pathValue, "\x00\r\n") {
		return false
	}
	pathValue = strings.Trim(pathValue, "\"'")
	if !filepath.IsAbs(pathValue) {
		pathValue = filepath.Join(packageDir, pathValue)
	}
	pathValue = filepath.Clean(pathValue)
	for _, allowed := range []string{"/usr", goRoot, workspace, gateGoBuildJailModuleCache} {
		if pathWithinRoot(allowed, pathValue) {
			return true
		}
	}
	return false
}

func gateGoBuildValidNativeFiles(files []string) bool {
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if file == "" || filepath.Base(file) != file || strings.ContainsAny(file, "\\/\x00\r\n") || seen[file] ||
			filepath.Ext(file) == "" || filepath.Ext(file) == ".go" {
			return false
		}
		seen[file] = true
	}
	return true
}

func gateGoBuildCachedModuleVerified(module *gateGoBuildModule, directory string, modules map[string]gateGoBuildModuleSum) bool {
	if module == nil || module.Main || module.Path == "" || module.Version == "" || module.Replace != nil ||
		!filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return false
	}
	entry, ok := modules[module.Path+"\x00"+module.Version]
	if !ok || !entry.ModVerified || !entry.ZipVerified || entry.GoModH1 == "" || entry.ZipH1 == "" {
		return false
	}
	escapedPath, err := gateGoBuildEscapeModulePath(module.Path)
	if err != nil {
		return false
	}
	escapedVersion, err := gateGoBuildEscapeModuleVersion(module.Version)
	if err != nil {
		return false
	}
	expected := filepath.Join(gateGoBuildJailModuleCache, filepath.FromSlash(escapedPath)+"@"+escapedVersion)
	return filepath.Clean(expected) == filepath.Clean(directory) || pathWithinRoot(expected, directory)
}

// A full-directory build claim must not silently omit another module or a Go
// source directory ignored by ./.... A directory symlink, unreadable entry
// or excessive tree means the scope cannot be proven and remains pending.
func gateGoBuildCoverageComplete(ctx context.Context, root *os.Root, cwd string, packageDirectories []string) bool {
	if ctx == nil || root == nil || filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd ||
		cwd == ".." || strings.HasPrefix(cwd, ".."+string(filepath.Separator)) || len(packageDirectories) == 0 {
		return false
	}
	packages := make(map[string]bool, len(packageDirectories))
	for _, dir := range packageDirectories {
		if filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !pathWithinRoot(cwd, dir) || packages[dir] {
			return false
		}
		packages[dir] = true
	}
	entries := 0
	err := fs.WalkDir(root.FS(), filepath.ToSlash(cwd), func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return errGateGoBuildUnverified
		}
		entries++
		if entries > maxGateGoBuildCoverageEntries {
			return errGateGoBuildUnverified
		}
		path := filepath.FromSlash(name)
		if entry.Type()&os.ModeSymlink != 0 {
			info, err := root.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				return errGateGoBuildUnverified
			}
		}
		if !entry.IsDir() && entry.Name() == "go.mod" && filepath.Dir(path) != cwd {
			return errGateGoBuildUnverified
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".go") && !packages[filepath.Dir(path)] {
			return errGateGoBuildUnverified
		}
		return nil
	})
	return err == nil
}

// Go may invoke a host VCS binary to stamp a main executable. Without an
// independently bound VCS toolchain, such projects remain unsupported.
func gateGoBuildNoVCS(root *os.Root, directory string) bool {
	return gateGoBuildNoWorkspaceMarkers(root, directory, ".git", ".hg", ".svn", ".bzr")
}

// The standard Go runner uses GOWORK=off. A project go.work changes package
// selection and replacements under the default environment, so accepting it
// would claim a different command was checked. Lstat also rejects symlinks.
func gateGoBuildNoWorkspaceMarkers(root *os.Root, directory string, names ...string) bool {
	for {
		for _, name := range names {
			if _, err := root.Lstat(filepath.Join(directory, name)); err == nil || !errors.Is(err, os.ErrNotExist) {
				return false
			}
		}
		if directory == "." {
			return true
		}
		parent := filepath.Dir(directory)
		if parent == directory || !pathWithinRoot(".", parent) {
			return false
		}
		directory = parent
	}
}

// When cgo is unavailable Go can silently move cgo files into IgnoredGoFiles.
// Treat those as unsupported too, rather than certifying a partial build.
func gateGoBuildIgnoredFilesSafe(root *os.Root, directory string, files []string, allowCGO bool) bool {
	if validGoListFiles(files) != nil {
		return false
	}
	for _, name := range files {
		file, err := root.Open(filepath.Join(directory, name))
		if err != nil {
			return false
		}
		content, readErr := io.ReadAll(io.LimitReader(file, maxGateGoBuildIgnoredGoBytes+1))
		closeErr := file.Close()
		if readErr != nil || closeErr != nil || len(content) > maxGateGoBuildIgnoredGoBytes {
			return false
		}
		node, err := parser.ParseFile(token.NewFileSet(), name, content, parser.ImportsOnly)
		if err != nil {
			return false
		}
		for _, spec := range node.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil || path == "C" && !allowCGO {
				return false
			}
		}
	}
	return true
}

func gateGoBuildCheckWorkspaceDirectory(root *os.Root, relative string) error {
	info, err := root.Stat(relative)
	if err != nil || !info.IsDir() {
		return errGateGoBuildUnverified
	}
	return nil
}

func gateGoBuildLocalModule(root *os.Root, workspace string, module *gateGoBuildModule) bool {
	if module == nil || module.Path == "" {
		return false
	}
	selected := module
	if module.Replace != nil {
		selected = module.Replace
		if selected.Replace != nil || selected.Version != "" {
			return false
		}
	} else if !module.Main || module.Version != "" {
		return false
	}
	if !filepath.IsAbs(selected.Dir) || filepath.Clean(selected.Dir) != selected.Dir || !pathWithinRoot(workspace, selected.Dir) {
		return false
	}
	relative, err := filepath.Rel(workspace, selected.Dir)
	if err != nil || gateGoBuildCheckWorkspaceDirectory(root, relative) != nil {
		return false
	}
	// With a main-module vendor directory, default Go builds may use vendored
	// code while -mod=readonly deliberately bypasses it. Neither result can be
	// claimed as the other without authenticating that distinct dependency set.
	if selected.Main {
		if _, err := root.Lstat(filepath.Join(relative, "vendor")); err == nil || !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	if selected.GoMod == "" {
		return false
	}
	if !filepath.IsAbs(selected.GoMod) || filepath.Clean(selected.GoMod) != selected.GoMod || !pathWithinRoot(workspace, selected.GoMod) {
		return false
	}
	modRelative, err := filepath.Rel(workspace, selected.GoMod)
	if err != nil {
		return false
	}
	info, err := root.Stat(modRelative)
	return err == nil && info.Mode().IsRegular()
}

// gateGoBuildToolchainSHA256 fingerprints the complete, root-owned and
// non-writable GOROOT. Callers must compute it both before and after execution;
// it is not sufficient to trust a version string or this value on its own.
func gateGoBuildToolchainSHA256(ctx context.Context, goRoot string) (string, error) {
	if ctx == nil || !filepath.IsAbs(goRoot) || filepath.Clean(goRoot) != goRoot || goRoot == string(filepath.Separator) {
		return "", errGateGoBuildUnverified
	}
	canonical, err := filepath.EvalSymlinks(goRoot)
	if err != nil || canonical != goRoot || !gateGoBuildSecureParents(goRoot) {
		return "", errGateGoBuildUnverified
	}
	rootInfo, err := os.Lstat(goRoot)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return "", errGateGoBuildUnverified
	}
	root, err := os.OpenRoot(goRoot)
	if err != nil {
		return "", errGateGoBuildUnverified
	}
	defer root.Close()
	openedInfo, err := root.Stat(".")
	if err != nil || !os.SameFile(rootInfo, openedInfo) {
		return "", errGateGoBuildUnverified
	}
	digest := sha256.New()
	gateGoBuildHashField(digest, 'v', []byte("morde.go-build-toolchain.v1"))
	var files, total int64
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return errGateGoBuildUnverified
		}
		info, err := entry.Info()
		if err != nil || info.Mode()&os.ModeSymlink != 0 ||
			(!info.IsDir() && !info.Mode().IsRegular()) || info.Mode().Perm()&0o022 != 0 ||
			info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return errGateGoBuildUnverified
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return errGateGoBuildUnverified
		}
		gateGoBuildHashField(digest, 'p', []byte(path))
		var mode [4]byte
		binary.BigEndian.PutUint32(mode[:], uint32(info.Mode().Perm()))
		gateGoBuildHashField(digest, 'm', mode[:])
		if info.IsDir() {
			gateGoBuildHashField(digest, 't', []byte("directory"))
			return nil
		}
		files++
		if files > maxGateGoToolchainFiles || info.Size() < 0 || total > maxGateGoToolchainTotalBytes-info.Size() {
			return errGateGoBuildUnverified
		}
		total += info.Size()
		file, err := root.Open(path)
		if err != nil {
			return errGateGoBuildUnverified
		}
		before, err := file.Stat()
		if err != nil || !os.SameFile(info, before) || before.Size() != info.Size() {
			_ = file.Close()
			return errGateGoBuildUnverified
		}
		content := sha256.New()
		written, copyErr := io.Copy(content, &gateGoBuildContextReader{ctx: ctx, reader: file})
		after, statErr := file.Stat()
		closeErr := file.Close()
		if copyErr != nil || statErr != nil || closeErr != nil || written != before.Size() ||
			!os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) ||
			after.Mode() != before.Mode() {
			return errGateGoBuildUnverified
		}
		gateGoBuildHashField(digest, 't', []byte("file"))
		gateGoBuildHashField(digest, 'c', content.Sum(nil))
		return nil
	})
	if err != nil || files == 0 {
		return "", fmt.Errorf("fingerprint Go toolchain: %w", errGateGoBuildUnverified)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// gateGoBuildCGOToolchainSHA256 fingerprints the immutable system inputs
// visible to the isolated Linux compiler: executable programs, C headers,
// libraries, linkers and system loader data. The Go tree is already fingerprinted
// separately and is excluded here to avoid hashing it twice. Unknown symlink
// targets, writable or non-root-owned inputs, special files and oversized
// installations remain unverified.
func gateGoBuildCGOToolchainSHA256(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", errGateGoBuildUnverified
	}
	allowedRoots := []string{"/usr", "/etc/alternatives", "/etc/ssl/certs", "/etc/ssl/openssl.cnf",
		"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d"}
	rootSet := make(map[string]bool, len(allowedRoots))
	for _, root := range allowedRoots {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return "", errGateGoBuildUnverified
		}
		rootSet[root] = true
	}
	digest := sha256.New()
	gateGoBuildHashField(digest, 'v', []byte("morde.go-build-cgo-system.v1"))
	for _, alias := range []string{"/bin", "/sbin", "/lib", "/lib64"} {
		info, err := os.Lstat(alias)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return "", fmt.Errorf("cgo system alias %s: %w", alias, errGateGoBuildUnverified)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || !gateGoBuildSecureParents(alias) {
			return "", fmt.Errorf("cgo system alias metadata %s: %w", alias, errGateGoBuildUnverified)
		}
		target, err := os.Readlink(alias)
		if err != nil {
			return "", errGateGoBuildUnverified
		}
		resolved, err := filepath.EvalSymlinks(alias)
		if err != nil || !gateGoBuildWithinAnyRoot(allowedRoots, resolved) {
			return "", fmt.Errorf("cgo system alias target %s: %w", alias, errGateGoBuildUnverified)
		}
		gateGoBuildHashField(digest, 'p', []byte(alias))
		gateGoBuildHashField(digest, 'l', []byte(target))
	}
	var fileCount, totalBytes int64
	for _, rootPath := range allowedRoots {
		if !gateGoBuildSecureParents(rootPath) {
			return "", fmt.Errorf("cgo system root parents %s: %w", rootPath, errGateGoBuildUnverified)
		}
		info, err := os.Lstat(rootPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("cgo system root %s: %w", rootPath, errGateGoBuildUnverified)
		}
		if info.Mode().IsRegular() {
			if err := gateGoBuildHashCGOFile(ctx, digest, filepath.Dir(rootPath), filepath.Base(rootPath), info, &fileCount, &totalBytes); err != nil {
				return "", fmt.Errorf("cgo system root file %s: %w", rootPath, err)
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(rootPath)
			if err != nil || !gateGoBuildWithinAnyRoot(allowedRoots, target) {
				return "", fmt.Errorf("cgo system root link target %s: %w", rootPath, errGateGoBuildUnverified)
			}
			link, err := os.Readlink(rootPath)
			if err != nil || gateGoBuildSafeSystemSymlink(info) != nil {
				return "", fmt.Errorf("cgo system root link %s: %w", rootPath, errGateGoBuildUnverified)
			}
			gateGoBuildHashField(digest, 'p', []byte(rootPath))
			gateGoBuildHashField(digest, 'l', []byte(link))
			gateGoBuildHashField(digest, 't', []byte(target))
			continue
		}
		if !info.IsDir() {
			return "", fmt.Errorf("cgo system root type %s: %w", rootPath, errGateGoBuildUnverified)
		}
		root, err := os.OpenRoot(rootPath)
		if err != nil {
			return "", fmt.Errorf("cgo system root open %s: %w", rootPath, errGateGoBuildUnverified)
		}
		rootInfo, err := root.Stat(".")
		if err != nil || !os.SameFile(info, rootInfo) || gateGoBuildSafeSystemMetadata(rootInfo) != nil {
			_ = root.Close()
			return "", fmt.Errorf("cgo system root metadata %s: %w", rootPath, errGateGoBuildUnverified)
		}
		err = fs.WalkDir(root.FS(), ".", func(relative string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return fmt.Errorf("walk entry %s (%v): %w", relative, walkErr, errGateGoBuildUnverified)
			}
			if ctx.Err() != nil {
				return fmt.Errorf("cgo inventory cancelled: %w", errGateGoBuildUnverified)
			}
			if rootPath == "/usr" && (relative == "local/go" || strings.HasPrefix(relative, "local/go/")) {
				if entry.IsDir() && relative == "local/go" {
					return fs.SkipDir
				}
				return nil
			}
			if relative == "." && rootPath == "/usr" {
				gateGoBuildHashField(digest, 'p', []byte(rootPath))
				gateGoBuildHashField(digest, 'd', []byte(strconv.FormatUint(uint64(rootInfo.Mode()), 8)))
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				full := filepath.Join(rootPath, filepath.FromSlash(relative))
				linkInfo, statErr := os.Lstat(full)
				if statErr != nil || gateGoBuildSafeSystemSymlink(linkInfo) != nil {
					return fmt.Errorf("cgo system symlink metadata %s: %w", full, errGateGoBuildUnverified)
				}
				target, targetErr := filepath.EvalSymlinks(full)
				if targetErr != nil || !gateGoBuildWithinAnyRoot(allowedRoots, target) &&
					!gateGoBuildProtectedSystemTarget(digest, target) &&
					!gateGoBuildProtectedPythonSitecustomize(ctx, digest, target, &fileCount, &totalBytes) {
					return fmt.Errorf("cgo system symlink target %s -> %s: %w", full, target, errGateGoBuildUnverified)
				}
				link, err := os.Readlink(full)
				if err != nil {
					return fmt.Errorf("cgo system symlink read %s: %w", full, errGateGoBuildUnverified)
				}
				gateGoBuildHashField(digest, 'p', []byte(filepath.ToSlash(filepath.Join(rootPath, filepath.FromSlash(relative)))))
				gateGoBuildHashField(digest, 'l', []byte(link))
				gateGoBuildHashField(digest, 'm', []byte(strconv.FormatUint(uint64(linkInfo.Mode()), 8)))
				return nil
			}
			full := filepath.Join(rootPath, filepath.FromSlash(relative))
			entryInfo, err := entry.Info()
			if err != nil {
				return fmt.Errorf("cgo system entry info %s: %w", full, errGateGoBuildUnverified)
			}
			if entryInfo.IsDir() {
				if gateGoBuildSafeSystemMetadata(entryInfo) != nil {
					return fmt.Errorf("cgo system directory metadata %s: %w", full, errGateGoBuildUnverified)
				}
				gateGoBuildHashField(digest, 'p', []byte(filepath.ToSlash(full)))
				gateGoBuildHashField(digest, 'd', []byte("directory"))
				gateGoBuildHashField(digest, 'm', []byte(strconv.FormatUint(uint64(entryInfo.Mode()), 8)))
				return nil
			}
			if err := gateGoBuildHashCGOFile(ctx, digest, rootPath, filepath.FromSlash(relative), entryInfo, &fileCount, &totalBytes); err != nil {
				return fmt.Errorf("cgo system file %s: %w", full, err)
			}
			return nil
		})
		closeErr := root.Close()
		if err != nil || closeErr != nil {
			if err != nil {
				return "", fmt.Errorf("cgo system walk %s: %w", rootPath, err)
			}
			return "", fmt.Errorf("cgo system root close %s: %w", rootPath, errGateGoBuildUnverified)
		}
	}
	for _, config := range []string{"/etc/ld.so.cache", "/etc/ld.so.conf"} {
		if _, err := os.Lstat(config); err == nil {
			info, _ := os.Lstat(config)
			if err := gateGoBuildHashCGOFile(ctx, digest, filepath.Dir(config), filepath.Base(config), info, &fileCount, &totalBytes); err != nil {
				return "", fmt.Errorf("cgo system file %s: %w", config, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", errGateGoBuildUnverified
		}
	}
	if fileCount == 0 {
		return "", errGateGoBuildUnverified
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func gateGoBuildWithinAnyRoot(roots []string, candidate string) bool {
	if !filepath.IsAbs(candidate) || filepath.Clean(candidate) != candidate {
		return false
	}
	for _, root := range roots {
		if pathWithinRoot(root, candidate) {
			return true
		}
	}
	return false
}

func gateGoBuildProtectedSystemTarget(digest hash.Hash, target string) bool {
	const protected = "/etc/ssl/private"
	if digest == nil || target != protected || !gateGoBuildSecureParents(protected) {
		return false
	}
	info, err := os.Lstat(protected)
	if err != nil || !info.IsDir() || gateGoBuildSafeSystemMetadata(info) != nil || info.Mode().Perm()&0o077 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	gateGoBuildHashField(digest, 'p', []byte(protected))
	gateGoBuildHashField(digest, 'm', []byte(strconv.FormatUint(uint64(info.Mode().Perm()), 8)))
	gateGoBuildHashField(digest, 'u', []byte(strconv.FormatUint(uint64(stat.Uid), 10)))
	gateGoBuildHashField(digest, 'g', []byte(strconv.FormatUint(uint64(stat.Gid), 10)))
	return true
}

// Python distribution sitecustomize files are outside /usr but can be linked
// into it. Hash only the exact versioned configuration file and its metadata;
// trusting the whole /etc/python tree would widen the compiler fingerprint.
func gateGoBuildProtectedPythonSitecustomize(ctx context.Context, digest hash.Hash, target string,
	fileCount, totalBytes *int64) bool {
	if !gateGoBuildPythonSitecustomizePath(target) || !gateGoBuildSecureParents(target) {
		return false
	}
	info, err := os.Lstat(target)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if err := gateGoBuildHashCGOFile(ctx, digest, filepath.Dir(target), filepath.Base(target), info, fileCount, totalBytes); err != nil {
		return false
	}
	return true
}

func gateGoBuildPythonSitecustomizePath(target string) bool {
	const prefix, suffix = "/etc/python3.", "/sitecustomize.py"
	if !filepath.IsAbs(target) || filepath.Clean(target) != target || !strings.HasPrefix(target, prefix) || !strings.HasSuffix(target, suffix) {
		return false
	}
	minor := strings.TrimSuffix(strings.TrimPrefix(target, prefix), suffix)
	if len(minor) == 0 || len(minor) > 2 || strings.ContainsAny(minor, "/\\") {
		return false
	}
	for _, digit := range minor {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

func gateGoBuildSafeSystemMetadata(info os.FileInfo) error {
	if info == nil || info.Mode().Perm()&0o022 != 0 {
		return errGateGoBuildUnverified
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return errGateGoBuildUnverified
	}
	return nil
}

func gateGoBuildSafeSystemSymlink(info os.FileInfo) error {
	if info == nil || info.Mode()&os.ModeSymlink == 0 {
		return errGateGoBuildUnverified
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return errGateGoBuildUnverified
	}
	return nil
}

func gateGoBuildHashCGOFile(ctx context.Context, digest hash.Hash, rootPath, relative string, info os.FileInfo,
	fileCount, totalBytes *int64) error {
	if ctx == nil || digest == nil || fileCount == nil || totalBytes == nil || info == nil ||
		!info.Mode().IsRegular() || info.Size() < 0 || gateGoBuildSafeSystemMetadata(info) != nil ||
		*fileCount >= maxGateGoSystemToolchainFiles || *totalBytes > maxGateGoSystemToolchainBytes-info.Size() {
		return errGateGoBuildUnverified
	}
	name := filepath.Join(rootPath, relative)
	file, err := os.Open(name)
	if err != nil {
		return errGateGoBuildUnverified
	}
	before, err := file.Stat()
	if err != nil || !os.SameFile(info, before) || before.Size() != info.Size() {
		_ = file.Close()
		return errGateGoBuildUnverified
	}
	content := sha256.New()
	written, copyErr := io.Copy(content, &gateGoBuildContextReader{ctx: ctx, reader: file})
	after, statErr := file.Stat()
	closeErr := file.Close()
	if copyErr != nil || statErr != nil || closeErr != nil || written != before.Size() ||
		!os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		return errGateGoBuildUnverified
	}
	*fileCount++
	*totalBytes += written
	gateGoBuildHashField(digest, 'p', []byte(filepath.ToSlash(filepath.Join(rootPath, relative))))
	gateGoBuildHashField(digest, 'm', []byte(strconv.FormatUint(uint64(info.Mode()), 8)))
	gateGoBuildHashField(digest, 'c', content.Sum(nil))
	return nil
}

// A toolchain protected from non-root writes could still be replaced through a
// writable parent directory. Check every ancestor through the filesystem root.
func gateGoBuildSecureParents(goRoot string) bool {
	for dir := filepath.Dir(goRoot); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return false
		}
		if dir == string(filepath.Separator) {
			return true
		}
	}
}

func gateGoBuildHashField(digest hash.Hash, kind byte, value []byte) {
	_, _ = digest.Write([]byte{kind})
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = digest.Write(size[:])
	_, _ = digest.Write(value)
}

type gateGoBuildContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *gateGoBuildContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
