//go:build linux

package runtimeactions

import (
	"context"
	"crypto/sha256"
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
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"morde-runtime/contract"
)

// The build adapter only proves modules whose dependency files are in the
// candidate or the trusted Go installation. An external module cache needs a
// separate immutable, authenticated cache contract before it can be accepted.
const (
	maxGateGoBuildListBytes       = 8 << 20
	maxGateGoBuildPackages        = 4096
	maxGateGoBuildPackageFiles    = 4096
	maxGateGoBuildCoverageEntries = 100000
	maxGateGoToolchainFiles       = 100000
	maxGateGoToolchainTotalBytes  = int64(2 << 30)
	maxGateGoBuildDefinitionSize  = 256 << 10
	maxGateGoBuildIgnoredGoBytes  = 1 << 20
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

type gateGoBuildListPackage struct {
	Dir        string             `json:"Dir"`
	ImportPath string             `json:"ImportPath"`
	Name       string             `json:"Name"`
	Standard   bool               `json:"Standard"`
	DepOnly    bool               `json:"DepOnly"`
	Incomplete bool               `json:"Incomplete"`
	Error      json.RawMessage    `json:"Error"`
	DepsErrors []json.RawMessage  `json:"DepsErrors"`
	Module     *gateGoBuildModule `json:"Module"`
	GoFiles    []string           `json:"GoFiles"`
	IgnoredGo  []string           `json:"IgnoredGoFiles"`
	CgoFiles   []string           `json:"CgoFiles"`
	CFiles     []string           `json:"CFiles"`
	CXXFiles   []string           `json:"CXXFiles"`
	MFiles     []string           `json:"MFiles"`
	FFiles     []string           `json:"FFiles"`
	SwigFiles  []string           `json:"SwigFiles"`
	SwigCXX    []string           `json:"SwigCXXFiles"`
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
	SoleRootMain       bool
}

// A verified result says the isolated check ran against the bound candidate;
// it is not a wire receipt. A verified nonzero exit is a genuine build
// failure, while any unsupported or uncertain precondition stays unverified.
type gateGoBuildResult struct {
	Executed         bool
	Verified         bool
	Build            shellGoStageResult
	Inventory        gateGoBuildInventory
	ToolchainSHA256  string
	DefinitionPath   string
	DefinitionSHA256 string
	ExecutionCommand string
}

// runGateGoBuild is only for an explicitly authorized project gate. It must
// not replace a general shell command: the temporary output directory keeps
// build artifacts out of the read-only candidate during a gate check.
func (h *ShellHandler) runGateGoBuild(ctx context.Context, operationID string, sourceRoot *os.Root, workspaceDir *os.File,
	jailWorkspace, jailCWD, snapshotBefore string) (gateGoBuildResult, error) {
	var result gateGoBuildResult
	if ctx == nil || sourceRoot == nil || workspaceDir == nil || h.goPath != "/usr/local/go/bin/go" ||
		!filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) ||
		filepath.Clean(jailWorkspace) != jailWorkspace || filepath.Clean(jailCWD) != jailCWD ||
		!pathWithinRoot("/home/gem/workspace", jailWorkspace) || jailWorkspace == "/home/gem/workspace" ||
		!pathWithinRoot(jailWorkspace, jailCWD) || !validShellSHA256(snapshotBefore) {
		return result, nil
	}
	sourceInfo, err := sourceRoot.Stat(".")
	if err != nil || !sourceInfo.IsDir() {
		return result, nil
	}
	boundInfo, err := workspaceDir.Stat()
	if err != nil || !boundInfo.IsDir() || !os.SameFile(sourceInfo, boundInfo) {
		return result, nil
	}
	goRoot := "/usr/local/go"
	before, err := taskWorkspaceSnapshotSHA256(ctx, sourceRoot)
	if err != nil || before != snapshotBefore {
		return result, nil
	}
	toolchainBefore, err := gateGoBuildToolchainSHA256(ctx, goRoot)
	if err != nil {
		return result, nil
	}
	relativeCWD, err := filepath.Rel(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD))
	if err != nil || !gateGoBuildNoWorkspaceMarkers(sourceRoot, relativeCWD, "go.work") {
		return result, nil
	}
	definitionPath := filepath.Join(relativeCWD, "Makefile")
	definition, err := sourceRoot.Open(definitionPath)
	if err != nil {
		return result, nil
	}
	definitionContent, readErr := io.ReadAll(io.LimitReader(definition, maxGateGoBuildDefinitionSize+1))
	closeErr := definition.Close()
	if readErr != nil || closeErr != nil || len(definitionContent) > maxGateGoBuildDefinitionSize ||
		!contract.ValidateProjectGateDefinition("build", relativeCWD, "go build ./...", definitionPath, definitionContent) {
		return result, nil
	}
	// With cgo disabled, ./... can silently omit an entire cgo-only package.
	// Require the normal cgo-enabled selection before checking that the
	// selected and ignored files do not actually depend on cgo.
	cgo, err := h.runTrustedGoStage(ctx, operationID, "gate-build-cgo-env", []string{"env", "CGO_ENABLED"},
		workspaceDir, jailWorkspace, jailCWD, nil)
	if err != nil {
		return result, err
	}
	if !successfulTrustedGoStage(cgo) || strings.TrimSpace(cgo.stdout.String()) != "1" {
		return result, nil
	}
	list, err := h.runTrustedGoStage(ctx, operationID, "gate-build-list", []string{"list", "-mod=readonly", "-deps", "-json", "./..."},
		workspaceDir, jailWorkspace, jailCWD, nil)
	if err != nil {
		return result, err
	}
	if !successfulTrustedGoStage(list) {
		return result, nil
	}
	inventory, err := gateGoBuildInventoryFromList(sourceRoot, list.stdout.String(), jailWorkspace, jailCWD, goRoot)
	if err != nil || !gateGoBuildCoverageComplete(ctx, sourceRoot, relativeCWD, inventory.RootDirectories) {
		return result, nil
	}
	// -o with multiple packages ignores unrelated non-main packages. Redirect
	// output only for a single main package; otherwise retain Go's ordinary
	// multi-package behavior. Readonly mode prevents module-file updates.
	buildArgs := []string{"build", "-mod=readonly", "./..."}
	if inventory.SoleRootMain {
		buildArgs = []string{"build", "-mod=readonly", "-o", "/tmp/morde-go-build-executable", "./..."}
	}
	build, err := h.runTrustedGoStage(ctx, operationID, "gate-build-execute", buildArgs,
		workspaceDir, jailWorkspace, jailCWD, nil)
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
	if err != nil || after != before {
		return result, nil
	}
	toolchainAfter, err := gateGoBuildToolchainSHA256(ctx, goRoot)
	if err != nil || toolchainAfter != toolchainBefore {
		return result, nil
	}
	result.Verified = true
	result.Inventory = inventory
	result.ToolchainSHA256 = toolchainBefore
	definitionDigest := sha256.Sum256(definitionContent)
	result.DefinitionPath = filepath.ToSlash(definitionPath)
	result.DefinitionSHA256 = hex.EncodeToString(definitionDigest[:])
	return result, nil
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

func gateGoBuildInventoryFromList(sourceRoot *os.Root, output, jailWorkspace, jailCWD, jailGoRoot string) (gateGoBuildInventory, error) {
	if sourceRoot == nil || len(output) == 0 || len(output) > maxGateGoBuildListBytes ||
		!filepath.IsAbs(jailWorkspace) || !filepath.IsAbs(jailCWD) || !filepath.IsAbs(jailGoRoot) ||
		!pathWithinRoot(filepath.Clean(jailWorkspace), filepath.Clean(jailCWD)) {
		return gateGoBuildInventory{}, errGateGoBuildUnverified
	}
	workspace := filepath.Clean(jailWorkspace)
	cwd := filepath.Clean(jailCWD)
	goSource := filepath.Join(filepath.Clean(jailGoRoot), "src")
	var roots, rootDirectories, dependencies []string
	soleRootMain := false
	seen := make(map[string]struct{})
	decoder := json.NewDecoder(strings.NewReader(output))
	for {
		var pkg gateGoBuildListPackage
		err := decoder.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || len(seen) >= maxGateGoBuildPackages || pkg.ImportPath == "" || pkg.Name == "" ||
			strings.ContainsAny(pkg.ImportPath+pkg.Name, "\x00\r\n") || pkg.Incomplete ||
			len(pkg.Error) > 0 && string(pkg.Error) != "null" || len(pkg.DepsErrors) != 0 ||
			len(pkg.CgoFiles)+len(pkg.CFiles)+len(pkg.CXXFiles)+len(pkg.MFiles)+len(pkg.FFiles)+len(pkg.SwigFiles)+len(pkg.SwigCXX) != 0 ||
			len(pkg.GoFiles) > maxGateGoBuildPackageFiles || len(pkg.IgnoredGo) > maxGateGoBuildPackageFiles {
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
		switch {
		case pkg.Standard && pathWithinRoot(goSource, dir):
			relative, _ := filepath.Rel(filepath.Clean(jailGoRoot), dir)
			location = "goroot/" + filepath.ToSlash(relative)
		case !pkg.Standard && pathWithinRoot(workspace, dir):
			relative, _ := filepath.Rel(workspace, dir)
			if err := gateGoBuildCheckWorkspaceDirectory(sourceRoot, relative); err != nil ||
				!gateGoBuildLocalModule(sourceRoot, workspace, pkg.Module) ||
				!gateGoBuildNoVCS(sourceRoot, relative) || !gateGoBuildIgnoredFilesSafe(sourceRoot, relative, pkg.IgnoredGo) {
				return gateGoBuildInventory{}, errGateGoBuildUnverified
			}
			location = "workspace/" + filepath.ToSlash(relative)
		default:
			return gateGoBuildInventory{}, errGateGoBuildUnverified
		}
		if !pkg.DepOnly {
			if pkg.Standard || !pathWithinRoot(cwd, dir) || len(pkg.GoFiles) == 0 {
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
		sort.Strings(pkg.GoFiles)
		if !pkg.Standard {
			relative, _ := filepath.Rel(workspace, dir)
			for _, file := range pkg.GoFiles {
				info, err := sourceRoot.Stat(filepath.Join(relative, file))
				if err != nil || !info.Mode().IsRegular() {
					return gateGoBuildInventory{}, errGateGoBuildUnverified
				}
			}
		}
		dependencies = append(dependencies, pkg.ImportPath+"\x00"+location+"\x00"+strings.Join(pkg.GoFiles, "\x00"))
	}
	if len(roots) == 0 || len(dependencies) == 0 {
		return gateGoBuildInventory{}, errGateGoBuildUnverified
	}
	sort.Strings(rootDirectories)
	return gateGoBuildInventory{RootPackagesSHA256: hashStringInventory(roots), RootPackageCount: len(roots), RootDirectories: rootDirectories,
		DependenciesSHA256: hashStringInventory(dependencies), DependencyCount: len(dependencies), SoleRootMain: len(roots) == 1 && soleRootMain}, nil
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
func gateGoBuildIgnoredFilesSafe(root *os.Root, directory string, files []string) bool {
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
			if err != nil || path == "C" {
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
