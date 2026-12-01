//go:build linux

package runtimeactions

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"hash"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"morde-runtime/contract"
	"morde-runtime/runtimecore"
)

const (
	cgroup2SuperMagic     = 0x63677270
	defaultCgroupRoot     = "/sys/fs/cgroup"
	cgroupName            = "morde-runtime-shell"
	maxPIDsPerAction      = 128
	maxParallelShells     = 2
	maxTrackedOperations  = 1 << 16
	maxMemoryPerAction    = 1 << 30
	maxOutputBytes        = 512 << 10
	maxTempBytes          = 64 << 20
	maxTrustedGoTempBytes = 512 << 20
	cpuQuota              = "50000 100000"
	maxStopCleanup        = 5 * time.Second
	maxTrustedGoExitWait  = 500 * time.Millisecond
)

type operationPhase uint8

const (
	operationPreparing operationPhase = iota + 1
	operationRunning
	operationStopRequested
	operationStoppedBeforeExecute
	operationComplete
)

type operationRecord struct {
	phase     operationPhase
	groupPath string
}

// ShellHandler requires a delegated cgroup v2 hierarchy. It does not fall back
// to process groups because descendants can escape those with setsid(2).
type ShellHandler struct {
	basePath      string
	bwrapPath     string
	bwrapBase     []string
	setprivPath   string
	goPath        string
	setsidPath    string
	credential    *syscall.Credential
	workDir       string
	workspaceRoot *os.Root
	maxTimeout    time.Duration
	pollInterval  time.Duration
	outputLimit   int
	parallel      chan struct{}

	mu         sync.Mutex
	operations map[string]operationRecord
}

// NewShellHandler advertises shell.exec only when the current Linux runtime can
// create per-operation cgroups, use CLONE_INTO_CGROUP, apply bounded resource
// limits, and prevent setuid privilege gains for gem.
func NewShellHandler(options ShellOptions) (*ShellHandler, error) {
	if os.Geteuid() != 0 {
		return nil, shellStartupUnavailable(ShellFailureOther)
	}
	if options.CgroupRoot == "" {
		options.CgroupRoot = defaultCgroupRoot
	}
	if options.MaxTimeout == 0 {
		options.MaxTimeout = maxShellTimeout
	}
	if options.MaxTimeout <= 0 || options.MaxTimeout > maxShellTimeout {
		return nil, ErrInvalidShellRequest
	}
	if options.PollInterval == 0 {
		options.PollInterval = 10 * time.Millisecond
	}
	if options.PollInterval < time.Millisecond || options.PollInterval > time.Second {
		return nil, ErrInvalidShellRequest
	}
	if options.MaxOutputBytes == 0 {
		options.MaxOutputBytes = defaultOutputLimit
	}
	if options.MaxOutputBytes < 1024 || options.MaxOutputBytes > maxOutputBytes {
		return nil, ErrInvalidShellRequest
	}
	if options.DefaultWorkDir == "" {
		options.DefaultWorkDir = defaultShellWorkDir
	}
	if !filepath.IsAbs(options.DefaultWorkDir) || strings.IndexByte(options.DefaultWorkDir, 0) >= 0 {
		return nil, ErrInvalidShellRequest
	}
	workDir, err := filepath.EvalSymlinks(options.DefaultWorkDir)
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureWorkspaceProbe)
	}
	workInfo, err := os.Stat(workDir)
	if err != nil || !workInfo.IsDir() {
		return nil, shellStartupUnavailable(ShellFailureWorkspaceProbe)
	}

	root, err := filepath.EvalSymlinks(options.CgroupRoot)
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureCgroup)
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(root, &fs); err != nil || uint64(fs.Type) != cgroup2SuperMagic {
		return nil, shellStartupUnavailable(ShellFailureCgroup)
	}
	base := filepath.Join(root, cgroupName)
	if err := makeTrustedCgroupDir(base); err != nil {
		return nil, shellStartupUnavailable(ShellFailureCgroup)
	}
	if err := enableResourceControllers(base); err != nil {
		return nil, shellStartupUnavailable(ShellFailureCgroup)
	}
	setpriv, err := findTrustedSetpriv()
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureRequiredTool)
	}
	bwrap, err := findTrustedBubblewrap()
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureRequiredTool)
	}
	bwrapBase, err := bubblewrapBaseArguments()
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureRequiredTool)
	}
	setsid, err := findTrustedExecutable([]string{"/usr/bin/setsid", "/bin/setsid"})
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureRequiredTool)
	}
	// Go is optional for the generic shell capability. Its absence only disables
	// the trusted test adapter; it must not disable ordinary shell execution.
	goTool, _ := findTrustedExecutable([]string{"/usr/local/go/bin/go", "/usr/bin/go", "/bin/go", "/usr/local/bin/go"})
	credential, _, err := gemCredential()
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureOther)
	}
	rootInfo, err := os.Lstat(workDir)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, shellStartupUnavailable(ShellFailureWorkspaceProbe)
	}
	workspaceRoot, err := os.OpenRoot(workDir)
	if err != nil {
		return nil, shellStartupUnavailable(ShellFailureWorkspaceProbe)
	}
	openedRootInfo, err := workspaceRoot.Stat(".")
	if err != nil || !os.SameFile(rootInfo, openedRootInfo) {
		_ = workspaceRoot.Close()
		return nil, shellStartupUnavailable(ShellFailureWorkspaceProbe)
	}
	handler := &ShellHandler{
		basePath: base, bwrapPath: bwrap, bwrapBase: bwrapBase, setprivPath: setpriv, goPath: goTool,
		setsidPath: setsid, credential: credential, workDir: workDir, workspaceRoot: workspaceRoot, maxTimeout: options.MaxTimeout,
		pollInterval: options.PollInterval, outputLimit: options.MaxOutputBytes,
		parallel: make(chan struct{}, maxParallelShells), operations: make(map[string]operationRecord),
	}
	// The probe proves that bubblewrap can build the restricted mount namespace,
	// that sibling workspaces and Host secrets are hidden, and that cgroup.kill
	// removes detached descendants in this exact container.
	if err := handler.probe(); err != nil {
		_ = workspaceRoot.Close()
		return nil, shellStartupUnavailable(ShellFailureWorkspaceProbe)
	}
	return handler, nil
}

func GemCredentialIDs() (uint32, uint32, error) {
	credential, _, err := gemCredential()
	if err != nil {
		return 0, 0, ErrProcessDomainUnavailable
	}
	return credential.Uid, credential.Gid, nil
}

func (h *ShellHandler) Capability() string { return shellCapability }

func (h *ShellHandler) Action() string { return shellAction }

func (h *ShellHandler) SupportsSupplementalOutputCapture() bool { return true }

func (h *ShellHandler) SupportsReadOnlyTaskWorkspaceBaseline() bool { return h.goPath != "" }

type regressionTestPairCommand struct {
	spec              shellGoTestSpec
	requestedSelector string
	vetOff            bool
	countOne          bool
	verbose           bool
}

var errRegressionPairUnavailable = errors.New("regression pair preflight unavailable")

// parseRegressionTestPairCommand keeps pair execution on the typed Go test
// path for one literal test and one package. Selectors are parsed as data,
// never passed through a shell, and both executions force -count=1.
func parseRegressionTestPairCommand(command string) (regressionTestPairCommand, bool) {
	fields := strings.Fields(command)
	if strings.Join(fields, " ") != command || len(fields) < 3 || len(fields) > 10 || fields[0] != "go" || fields[1] != "test" {
		return regressionTestPairCommand{}, false
	}
	var selector string
	packageSelector := "."
	var haveRun, havePackage, haveCount, haveVet, haveVerbose bool
	for i := 2; i < len(fields); i++ {
		field := fields[i]
		switch {
		case field == "-run" || strings.HasPrefix(field, "-run="):
			if haveRun {
				return regressionTestPairCommand{}, false
			}
			haveRun = true
			if field == "-run" {
				i++
				if i >= len(fields) {
					return regressionTestPairCommand{}, false
				}
				selector = fields[i]
			} else {
				selector = strings.TrimPrefix(field, "-run=")
			}
		case field == "-count=1" || field == "-count":
			if haveCount {
				return regressionTestPairCommand{}, false
			}
			haveCount = true
			if field == "-count" {
				i++
				if i >= len(fields) || fields[i] != "1" {
					return regressionTestPairCommand{}, false
				}
			}
		case field == "-vet=off":
			if haveVet {
				return regressionTestPairCommand{}, false
			}
			haveVet = true
		case field == "-v":
			if haveVerbose {
				return regressionTestPairCommand{}, false
			}
			haveVerbose = true
		case !strings.HasPrefix(field, "-") && !havePackage:
			if !validGoTestPackageSelector(field) {
				return regressionTestPairCommand{}, false
			}
			packageSelector, havePackage = field, true
		default:
			return regressionTestPairCommand{}, false
		}
	}
	if !haveRun {
		return regressionTestPairCommand{}, false
	}
	if len(selector) >= 2 && (selector[0] == '\'' && selector[len(selector)-1] == '\'' ||
		selector[0] == '"' && selector[len(selector)-1] == '"') {
		selector = selector[1 : len(selector)-1]
	}
	name := selector
	if strings.HasPrefix(name, "^") && strings.HasSuffix(name, "$") {
		name = strings.TrimSuffix(strings.TrimPrefix(name, "^"), "$")
	}
	if len(name) > 256 {
		return regressionTestPairCommand{}, false
	}
	canonical := "go test -run=^" + name + "$ " + packageSelector
	spec, ok := parseShellGoTestSpec(canonical)
	if !ok || spec.ScopeMode != "targeted" || spec.TestSelector != "^"+name+"$" {
		return regressionTestPairCommand{}, false
	}
	return regressionTestPairCommand{spec: spec, requestedSelector: selector, vetOff: haveVet, countOne: true, verbose: haveVerbose}, true
}

func (h *ShellHandler) Execute(ctx context.Context, request contract.ExecuteRequest) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if request.Capability != shellCapability || request.Action != shellAction || !validOperationID(request.OperationID) ||
		!validWorkspaceDirectory(request.WorkspaceID) || request.BindingVersion < 1 ||
		(request.WorkspaceViewRole != "" && request.WorkspaceViewRole != contract.WorkspaceViewRoleBaseline) ||
		(request.WorkspaceViewID == "" && request.WorkspaceDirectory != request.WorkspaceID) ||
		(request.WorkspaceViewID != "" && (!validTaskWorkspaceDirectory(request.TaskID, request.WorkspaceViewID) || request.WorkspaceDirectory != request.TaskID+"/"+request.WorkspaceViewID)) {
		return nil, ErrInvalidShellRequest
	}
	if err := h.beginOperation(request.OperationID); err != nil {
		return nil, err
	}
	defer h.completeOperation(request.OperationID)

	args, timeout, err := parseShellArguments(request.Arguments, h.maxTimeout)
	if err != nil {
		return nil, err
	}
	baselineRole := request.WorkspaceViewRole == contract.WorkspaceViewRoleBaseline
	trustedSpec, trustedCommand := parseShellGoTestSpec(args.Command)
	var pairCommand regressionTestPairCommand
	if request.RegressionTestPair != nil {
		var pairCommandOK bool
		pairCommand, pairCommandOK = parseRegressionTestPairCommand(args.Command)
		if !pairCommandOK {
			return nil, ErrInvalidShellRequest
		}
		trustedSpec, trustedCommand = pairCommand.spec, true
	}
	if request.RegressionTestPair == nil && request.RegressionTestPairIdentity != nil {
		return nil, ErrInvalidShellRequest
	}
	if baselineRole && (!trustedCommand || h.goPath == "" || request.WorkspaceViewID == "" || !validShellSHA256(request.WorkspaceViewSnapshotSHA256)) {
		return nil, ErrInvalidShellRequest
	}
	if request.RegressionTestPair != nil && (baselineRole || h.goPath == "" || request.WorkspaceViewID == "" ||
		request.RegressionTestPairIdentity == nil || !validRegressionTestPairRequestIdentity(request) ||
		!validShellSHA256(request.WorkspaceViewSnapshotSHA256)) {
		return nil, ErrInvalidShellRequest
	}
	var workspaceRoot *os.Root
	if request.WorkspaceViewID == "" {
		workspaceRoot, err = h.ensureWorkspaceDirectory(request.WorkspaceDirectory)
	} else {
		workspaceRoot, err = h.ensureTaskWorkspaceDirectoryRole(request.TaskID, request.WorkspaceViewID, baselineRole)
	}
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	defer workspaceRoot.Close()
	workspaceDir, err := workspaceRoot.Open(".")
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	defer workspaceDir.Close()
	workspacePath := filepath.Join(h.workDir, request.WorkspaceDirectory)
	logicalWorkspacePath := filepath.Join(h.workDir, request.WorkspaceID)
	if request.WorkspaceViewID != "" {
		workspacePath = filepath.Join(h.workDir, ".morde-task-views", request.TaskID, request.WorkspaceViewID)
	}
	if args.CWD == "" {
		args.CWD = workspacePath
	} else if request.WorkspaceViewID != "" {
		logicalCWD := filepath.Clean(args.CWD)
		relative, relErr := filepath.Rel(logicalWorkspacePath, logicalCWD)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil, ErrInvalidShellRequest
		}
		args.CWD = filepath.Join(workspacePath, relative)
	}
	cleanCWD := filepath.Clean(args.CWD)
	if !filepath.IsAbs(cleanCWD) {
		return nil, ErrInvalidShellRequest
	}
	relativeCWD, relErr := filepath.Rel(workspacePath, cleanCWD)
	info, statErr := workspaceRoot.Stat(relativeCWD)
	if relErr != nil || relativeCWD == ".." || strings.HasPrefix(relativeCWD, ".."+string(filepath.Separator)) || statErr != nil || !info.IsDir() {
		return nil, ErrInvalidShellRequest
	}
	if baselineRole && relativeCWD != "." {
		return nil, ErrInvalidShellRequest
	}
	if request.RegressionTestPair != nil && (relativeCWD != "." || request.Capability != shellCapability || request.Action != shellAction) {
		return nil, ErrInvalidShellRequest
	}
	jailWorkspace := filepath.Join("/home/gem/workspace", request.WorkspaceID)
	jailCWD := filepath.Join(jailWorkspace, relativeCWD)
	operationStarted := time.Now()
	operationTimeout := shellOperationTimeout(args, timeout, h.maxTimeout, request.RegressionTestPair != nil)
	operationContext, cancel := context.WithDeadline(ctx, operationStarted.Add(operationTimeout))
	defer cancel()

	select {
	case h.parallel <- struct{}{}:
		defer func() { <-h.parallel }()
	case <-operationContext.Done():
		if request.RegressionTestPair != nil {
			return regressionPairExecutionResult(operationContext, nil, operationContext.Err())
		}
		return shellResultIfTimedOut(operationContext)
	}
	if operationContext.Err() != nil {
		if request.RegressionTestPair != nil {
			return regressionPairExecutionResult(operationContext, nil, operationContext.Err())
		}
		return shellResultIfTimedOut(operationContext)
	}
	workspaceSnapshotBefore := ""
	if request.WorkspaceViewID != "" {
		workspaceSnapshotBefore, err = taskWorkspaceSnapshotSHA256(operationContext, workspaceRoot)
		if err != nil {
			if request.RegressionTestPair != nil && operationContext.Err() != nil {
				return regressionPairExecutionResult(operationContext, nil, err)
			}
			return nil, fmt.Errorf("scan Task Workspace snapshot before shell execution: %w", err)
		}
		if baselineRole && workspaceSnapshotBefore != request.WorkspaceViewSnapshotSHA256 {
			return nil, ErrInvalidShellRequest
		}
	}
	captureSink := contract.SupplementalOutputSinkFromContext(operationContext)
	if spec, recognized := trustedSpec, trustedCommand; recognized && h.goPath != "" &&
		request.WorkspaceViewID != "" && relativeCWD == "." {
		if captureSink != nil {
			captureSink.MarkSupplementalOutputUnsupported("trusted_go_runner")
		}
		if request.RegressionTestPair != nil {
			paired, pairErr := h.executeRegressionTestPair(operationContext, request, args.Command, pairCommand, workspaceRoot, workspaceDir,
				workspaceSnapshotBefore, jailWorkspace, jailCWD)
			paired, pairErr = regressionPairExecutionResult(operationContext, paired, pairErr)
			if !errors.Is(pairErr, errRegressionPairUnavailable) {
				return paired, pairErr
			}
			// Preflight has not executed tests. Preserve the requested ordinary
			// command and its original total timeout if a pair cannot be proven.
			fallbackContext, cancelFallback := shellFallbackContext(operationContext, operationStarted, timeout)
			defer cancelFallback()
			operationContext = fallbackContext
			if !h.prepareAfterRegressionPairPreflight(request.OperationID) {
				return nil, ErrShellOperationCancelled
			}
		} else {
			result, receipt, runErr := h.executeTrustedGoTest(operationContext, request, args.Command, spec,
				workspaceRoot, workspaceDir, jailWorkspace, jailCWD, workspaceSnapshotBefore)
			if runErr != nil {
				return nil, runErr
			}
			workspaceSnapshotAfter, snapshotErr := taskWorkspaceSnapshotSHA256(ctx, workspaceRoot)
			if snapshotErr != nil {
				return nil, fmt.Errorf("scan Task Workspace snapshot after shell execution: %w", snapshotErr)
			}
			if baselineRole && workspaceSnapshotAfter != request.WorkspaceViewSnapshotSHA256 {
				return nil, ErrInvalidShellRequest
			}
			if receipt != nil {
				receipt.WorkspaceSnapshotSHA256After = workspaceSnapshotAfter
			}
			revision := request.WorkspaceCheckpointRevision
			encoded, marshalErr := json.Marshal(shellTaskWorkspaceResult{
				ExitCode: result.ExitCode, Stdout: result.Stdout, Stderr: result.Stderr,
				StdoutTruncated: result.StdoutTruncated, StderrTruncated: result.StderrTruncated,
				TimedOut: result.TimedOut, TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
				BindingVersion: request.BindingVersion, WorkspaceViewID: request.WorkspaceViewID,
				WorkspaceCheckpointRevision:   &revision,
				WorkspaceSnapshotSHA256Before: workspaceSnapshotBefore, WorkspaceSnapshotSHA256After: workspaceSnapshotAfter,
				CoverageReceipt: receipt,
			})
			if marshalErr != nil {
				return nil, ErrProcessDomainUnavailable
			}
			return encoded, nil
		}
	}

	operationID := request.OperationID
	groupPath := h.groupPath(operationID)
	h.mu.Lock()
	if !h.operationMayStartLocked(operationID) {
		h.mu.Unlock()
		return nil, ErrShellOperationCancelled
	}
	if operationContext.Err() != nil {
		h.mu.Unlock()
		if request.RegressionTestPair != nil {
			return regressionPairExecutionResult(operationContext, nil, operationContext.Err())
		}
		return shellResultIfTimedOut(operationContext)
	}
	if err := createOperationGroup(groupPath); err != nil {
		h.mu.Unlock()
		return nil, ErrProcessDomainUnavailable
	}
	command := h.command(args, workspaceDir, jailWorkspace, jailCWD)
	command.Dir = string(filepath.Separator)
	command.Env = []string{"PATH=/usr/bin:/bin"}
	budget := &outputBudget{limit: h.outputLimit}
	stdout := &boundedBuffer{limit: h.outputLimit, budget: budget, supplemental: captureSink, stream: contract.SupplementalOutputCaptureStdout}
	stderr := &boundedBuffer{limit: h.outputLimit, budget: budget, supplemental: captureSink, stream: contract.SupplementalOutputCaptureStderr}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{
		Credential:  h.credential,
		UseCgroupFD: true,
		CgroupFD:    -1,
	}
	group, err := os.Open(groupPath)
	if err != nil {
		h.mu.Unlock()
		_ = os.Remove(groupPath)
		return nil, ErrProcessDomainUnavailable
	}
	command.SysProcAttr.CgroupFD = int(group.Fd())
	if err := command.Start(); err != nil {
		_ = group.Close()
		h.mu.Unlock()
		_ = os.Remove(groupPath)
		return nil, ErrProcessDomainUnavailable
	}
	_ = group.Close()
	h.operations[operationID] = operationRecord{phase: operationRunning, groupPath: groupPath}
	h.mu.Unlock()

	wait := make(chan error, 1)
	go func() { wait <- command.Wait() }()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-wait:
	case <-operationContext.Done():
		timedOut = errors.Is(operationContext.Err(), context.DeadlineExceeded)
		// Execute never returns while any process in this operation's cgroup
		// remains alive, even if an earlier Stop request timed out.
		h.killUntilEmpty(groupPath)
		waitErr = <-wait
	}
	if operationContext.Err() != nil {
		timedOut = errors.Is(operationContext.Err(), context.DeadlineExceeded)
	}
	// This loop only returns after an empty cgroup is proven; a persistent
	// kernel failure keeps the operation unresolved rather than claiming stop.
	h.killUntilEmpty(groupPath)
	if captureSink != nil && timedOut {
		captureSink.MarkSupplementalOutputIncomplete("source_interrupted")
	}
	if ctx.Err() != nil && !timedOut {
		if captureSink != nil {
			captureSink.MarkSupplementalOutputIncomplete("operation_cancelled")
		}
		return nil, ErrShellOperationCancelled
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, ErrProcessDomainUnavailable
		}
	}
	if request.RegressionTestPair != nil && timedOut {
		// A preflight fallback still reports its timeout to the server as a
		// valid failed shell result; it never carries a pair receipt.
		exitCode = 124
	}
	result := shellResult{
		ExitCode: exitCode, Stdout: stdout.String(), Stderr: stderr.String(),
		StdoutTruncated: stdout.truncated, StderrTruncated: stderr.truncated,
		TimedOut: timedOut,
	}
	var encoded []byte
	if request.WorkspaceViewID != "" {
		workspaceSnapshotAfter, snapshotErr := taskWorkspaceSnapshotSHA256(ctx, workspaceRoot)
		if snapshotErr != nil {
			return nil, fmt.Errorf("scan Task Workspace snapshot after shell execution: %w", snapshotErr)
		}
		revision := request.WorkspaceCheckpointRevision
		encoded, err = json.Marshal(shellTaskWorkspaceResult{
			ExitCode: result.ExitCode, Stdout: result.Stdout, Stderr: result.Stderr,
			StdoutTruncated: result.StdoutTruncated, StderrTruncated: result.StderrTruncated,
			TimedOut: result.TimedOut, TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
			BindingVersion: request.BindingVersion, WorkspaceViewID: request.WorkspaceViewID,
			WorkspaceCheckpointRevision:   &revision,
			WorkspaceSnapshotSHA256Before: workspaceSnapshotBefore, WorkspaceSnapshotSHA256After: workspaceSnapshotAfter,
		})
	} else {
		encoded, err = json.Marshal(result)
	}
	if err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	return encoded, nil
}

// Only a server-authorized pair without an explicit timeout needs a larger
// default for the two cold-cache test runs. All values remain capped by the
// configured ShellHandler maximum.
func shellOperationTimeout(args shellArguments, ordinaryTimeout, maxTimeout time.Duration, pair bool) time.Duration {
	if pair && args.Timeout == 0 {
		return maxTimeout
	}
	return ordinaryTimeout
}

func shellFallbackContext(parent context.Context, started time.Time, ordinaryTimeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithDeadline(parent, started.Add(ordinaryTimeout))
}

func regressionPairExecutionResult(ctx context.Context, result json.RawMessage, err error) (json.RawMessage, error) {
	if ctx.Err() == nil {
		return result, err
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, ErrShellOperationCancelled
	}
	// A server accepts the conventional non-negative exit code and propagates
	// timed_out, while no partial candidate or baseline fact becomes a pair.
	return json.Marshal(shellResult{ExitCode: 124, TimedOut: true})
}

const taskWorkspaceManifestDomain = "morde-task-workspace-manifest-v1"

// taskWorkspaceManifestSHA256 hashes a canonical, content-addressed manifest
// through the already-opened Workspace root. It never follows symlinks while
// walking: targets are included as data. Unsupported filesystem objects or
// concurrent changes fail closed so they cannot become an empty/partial proof.
func taskWorkspaceManifestSHA256(ctx context.Context, root *os.Root) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if root == nil {
		return "", ErrInvalidShellRequest
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	rootInfo, err := root.Stat(".")
	if err != nil || !rootInfo.IsDir() {
		return "", ErrInvalidShellRequest
	}
	manifest := sha256.New()
	writeTaskWorkspaceManifestField(manifest, 'v', []byte(taskWorkspaceManifestDomain))
	if err := writeTaskWorkspaceManifestEntry(manifest, '.', ".", rootInfo); err != nil {
		return "", err
	}
	var walk func(string) error
	walk = func(directory string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		directoryHandle, err := root.Open(directory)
		if err != nil {
			return err
		}
		entries, readErr := directoryHandle.ReadDir(-1)
		closeErr := directoryHandle.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			relative := name
			if directory != "." {
				relative = filepath.Join(directory, name)
			}
			info, err := root.Lstat(relative)
			if err != nil {
				return err
			}
			switch {
			case info.IsDir():
				if err := writeTaskWorkspaceManifestEntry(manifest, 'd', relative, info); err != nil {
					return err
				}
				if err := walk(relative); err != nil {
					return err
				}
				current, err := root.Lstat(relative)
				if err != nil || !sameTaskWorkspaceManifestStat(info, current) {
					return ErrInvalidShellRequest
				}
			case info.Mode()&os.ModeSymlink != 0:
				target, err := root.Readlink(relative)
				if err != nil {
					return err
				}
				current, err := root.Lstat(relative)
				if err != nil || !sameTaskWorkspaceManifestStat(info, current) {
					return ErrInvalidShellRequest
				}
				if err := writeTaskWorkspaceManifestEntry(manifest, 'l', relative, info); err != nil {
					return err
				}
				writeTaskWorkspaceManifestField(manifest, 't', []byte(target))
			case info.Mode().IsRegular():
				file, err := root.Open(relative)
				if err != nil {
					return err
				}
				openedInfo, err := file.Stat()
				if err != nil || !os.SameFile(info, openedInfo) || !sameTaskWorkspaceManifestStat(info, openedInfo) {
					_ = file.Close()
					return ErrInvalidShellRequest
				}
				contentDigest, hashErr := taskWorkspaceFileSHA256(ctx, file)
				finalInfo, statErr := file.Stat()
				closeErr := file.Close()
				current, currentErr := root.Lstat(relative)
				if hashErr != nil {
					return hashErr
				}
				if statErr != nil || closeErr != nil || currentErr != nil ||
					!sameTaskWorkspaceManifestStat(openedInfo, finalInfo) || !sameTaskWorkspaceManifestStat(openedInfo, current) {
					return ErrInvalidShellRequest
				}
				if err := writeTaskWorkspaceManifestEntry(manifest, 'f', relative, info); err != nil {
					return err
				}
				writeTaskWorkspaceManifestField(manifest, 'c', contentDigest)
			default:
				return ErrInvalidShellRequest
			}
		}
		return nil
	}
	if err := walk("."); err != nil {
		return "", err
	}
	finalRootInfo, err := root.Stat(".")
	if err != nil || !sameTaskWorkspaceManifestStat(rootInfo, finalRootInfo) {
		return "", ErrInvalidShellRequest
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(manifest.Sum(nil)), nil
}

func taskWorkspaceFileSHA256(ctx context.Context, file *os.File) ([]byte, error) {
	if file == nil {
		return nil, ErrInvalidShellRequest
	}
	digest := sha256.New()
	buffer := make([]byte, 128<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		count, err := file.Read(buffer)
		if count > 0 {
			_, _ = digest.Write(buffer[:count])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, io.ErrNoProgress
		}
	}
	return digest.Sum(nil), nil
}

func writeTaskWorkspaceManifestEntry(manifest hash.Hash, kind byte, relative string, info os.FileInfo) error {
	if info == nil {
		return ErrInvalidShellRequest
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ErrInvalidShellRequest
	}
	writeTaskWorkspaceManifestField(manifest, 'k', []byte{kind})
	writeTaskWorkspaceManifestField(manifest, 'p', []byte(relative))
	writeTaskWorkspaceManifestField(manifest, 'm', []byte(strconv.FormatUint(uint64(info.Mode()), 10)))
	writeTaskWorkspaceManifestField(manifest, 's', []byte(strconv.FormatInt(info.Size(), 10)))
	writeTaskWorkspaceManifestField(manifest, 't', []byte(strconv.FormatInt(info.ModTime().UnixNano(), 10)))
	writeTaskWorkspaceManifestField(manifest, 'u', []byte(strconv.FormatUint(uint64(stat.Uid), 10)))
	writeTaskWorkspaceManifestField(manifest, 'g', []byte(strconv.FormatUint(uint64(stat.Gid), 10)))
	return nil
}

func writeTaskWorkspaceManifestField(manifest hash.Hash, field byte, value []byte) {
	_, _ = manifest.Write([]byte{field})
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = manifest.Write(size[:])
	_, _ = manifest.Write(value)
}

func sameTaskWorkspaceManifestStat(left, right os.FileInfo) bool {
	if left == nil || right == nil || !os.SameFile(left, right) || left.Mode() != right.Mode() ||
		left.Size() != right.Size() || !left.ModTime().Equal(right.ModTime()) {
		return false
	}
	leftStat, leftOK := left.Sys().(*syscall.Stat_t)
	rightStat, rightOK := right.Sys().(*syscall.Stat_t)
	return leftOK && rightOK && leftStat.Uid == rightStat.Uid && leftStat.Gid == rightStat.Gid
}

func validWorkspaceDirectory(value string) bool {
	if len(value) != 8 || value[0] != 'w' {
		return false
	}
	for _, char := range value[1:] {
		if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9')) {
			return false
		}
	}
	return true
}

func validTaskWorkspaceDirectory(taskID, viewID string) bool {
	if !validIdentifier(taskID, 'q') || len(viewID) != 65 || viewID[0] != 'v' {
		return false
	}
	for _, char := range viewID[1:] {
		if !(char >= '0' && char <= '9') && !(char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func validShellSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

func validIdentifier(value string, prefix byte) bool {
	if len(value) != 8 || value[0] != prefix {
		return false
	}
	for _, char := range value[1:] {
		if !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') {
			return false
		}
	}
	return true
}

func (h *ShellHandler) ensureWorkspaceDirectory(directory string) (*os.Root, error) {
	if h.workspaceRoot == nil || !validWorkspaceDirectory(directory) {
		return nil, ErrInvalidShellRequest
	}
	info, err := h.workspaceRoot.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		if err := h.workspaceRoot.Mkdir(directory, 0o770); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, ErrInvalidShellRequest
		}
		info, err = h.workspaceRoot.Lstat(directory)
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrInvalidShellRequest
	}
	workspaceRoot, err := openShellWorkspaceRoot(h.workspaceRoot, directory, info)
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	openedInfo, err := workspaceRoot.Stat(".")
	if err != nil {
		_ = workspaceRoot.Close()
		return nil, ErrInvalidShellRequest
	}
	stat, ok := openedInfo.Sys().(*syscall.Stat_t)
	if !ok || (stat.Uid != 0 && stat.Uid != h.credential.Uid) {
		_ = workspaceRoot.Close()
		return nil, ErrInvalidShellRequest
	}
	if stat.Uid == 0 {
		if err := workspaceRoot.Chown(".", 0, int(h.credential.Gid)); err != nil {
			_ = workspaceRoot.Close()
			return nil, ErrInvalidShellRequest
		}
		if err := workspaceRoot.Chmod(".", 0o770|os.ModeSetgid); err != nil {
			_ = workspaceRoot.Close()
			return nil, ErrInvalidShellRequest
		}
		openedInfo, err = workspaceRoot.Stat(".")
		if err != nil {
			_ = workspaceRoot.Close()
			return nil, ErrInvalidShellRequest
		}
		stat, ok = openedInfo.Sys().(*syscall.Stat_t)
	}
	ownerAccessible := ok && stat.Uid == h.credential.Uid && openedInfo.Mode().Perm()&0o700 == 0o700
	groupAccessible := ok && stat.Gid == h.credential.Gid && openedInfo.Mode().Perm()&0o070 == 0o070
	if !ownerAccessible && !groupAccessible {
		_ = workspaceRoot.Close()
		return nil, ErrInvalidShellRequest
	}
	return workspaceRoot, nil
}

func (h *ShellHandler) ensureTaskWorkspaceDirectory(taskID, viewID string) (*os.Root, error) {
	return h.ensureTaskWorkspaceDirectoryRole(taskID, viewID, false)
}

func (h *ShellHandler) ensureTaskWorkspaceDirectoryRole(taskID, viewID string, readOnly bool) (*os.Root, error) {
	if h.workspaceRoot == nil || !validTaskWorkspaceDirectory(taskID, viewID) {
		return nil, ErrInvalidShellRequest
	}
	taskViewsInfo, err := h.workspaceRoot.Lstat(".morde-task-views")
	if err != nil || !taskViewsInfo.IsDir() || taskViewsInfo.Mode()&os.ModeSymlink != 0 {
		return nil, ErrInvalidShellRequest
	}
	taskViewsRoot, err := openShellWorkspaceRoot(h.workspaceRoot, ".morde-task-views", taskViewsInfo)
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	defer taskViewsRoot.Close()
	taskInfo, err := taskViewsRoot.Lstat(taskID)
	if err != nil || !taskInfo.IsDir() || taskInfo.Mode()&os.ModeSymlink != 0 {
		return nil, ErrInvalidShellRequest
	}
	taskRoot, err := openShellWorkspaceRoot(taskViewsRoot, taskID, taskInfo)
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	defer taskRoot.Close()
	viewInfo, err := taskRoot.Lstat(viewID)
	if err != nil || !viewInfo.IsDir() || viewInfo.Mode()&os.ModeSymlink != 0 {
		return nil, ErrInvalidShellRequest
	}
	viewRoot, err := openShellWorkspaceRoot(taskRoot, viewID, viewInfo)
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	openedInfo, err := viewRoot.Stat(".")
	stat, ok := openedInfo.Sys().(*syscall.Stat_t)
	ownerOK := ok && stat.Uid == h.credential.Uid && stat.Gid == h.credential.Gid && openedInfo.Mode().Perm()&0o770 == 0o770
	if readOnly {
		ownerOK = ok && stat.Uid == 0 && stat.Gid == h.credential.Gid && openedInfo.Mode().Perm()&0o222 == 0 && openedInfo.Mode().Perm()&0o050 == 0o050
	}
	if err != nil || !ownerOK || !openedInfo.IsDir() || openedInfo.Mode()&os.ModeSymlink != 0 {
		_ = viewRoot.Close()
		return nil, ErrInvalidShellRequest
	}
	return viewRoot, nil
}

func openShellWorkspaceRoot(parent *os.Root, directory string, expected os.FileInfo) (*os.Root, error) {
	workspaceRoot, err := parent.OpenRoot(directory)
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	openedInfo, err := workspaceRoot.Stat(".")
	if err != nil || !os.SameFile(expected, openedInfo) {
		_ = workspaceRoot.Close()
		return nil, ErrInvalidShellRequest
	}
	return workspaceRoot, nil
}

func (h *ShellHandler) Stop(ctx context.Context, operation contract.Operation) (runtimecore.StopResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if operation.Capability != shellCapability || operation.Action != shellAction || !validOperationID(operation.OperationID) {
		return runtimecore.StopResult{}, ErrInvalidShellRequest
	}
	id := operation.OperationID
	groupPath, tracked := h.requestStop(id)
	if !tracked {
		return runtimecore.StopResult{PendingIDs: []string{id}}, nil
	}
	cleanupContext, cancel := context.WithTimeout(ctx, maxStopCleanup)
	defer cancel()
	if err := h.killAndWait(cleanupContext, groupPath); err != nil {
		return runtimecore.StopResult{PendingIDs: []string{id}}, nil
	}
	return runtimecore.StopResult{VerifiedStopped: true, PendingIDs: []string{}}, nil
}

func (h *ShellHandler) command(args shellArguments, workspaceDir *os.File, jailWorkspace, jailCWD string) *exec.Cmd {
	commandArgs := append([]string(nil), h.bwrapBase...)
	shellPath := "/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin"
	if filepath.Dir(h.goPath) == "/usr/local/go/bin" {
		// NewShellHandler has already verified this optional executable. Keep
		// the original Go command usable when paired preflight falls back.
		shellPath = "/usr/local/go/bin:" + shellPath
	}
	commandArgs = append(commandArgs,
		"--dir", "/dev", "--dev", "/dev",
		"--dir", "/proc", "--proc", "/proc",
		"--size", strconv.Itoa(maxTempBytes), "--tmpfs", "/tmp",
		"--dir", "/run", "--tmpfs", "/run",
		"--dir", "/var", "--dir", "/var/tmp", "--tmpfs", "/var/tmp",
		"--dir", "/home", "--dir", "/home/gem", "--dir", "/home/gem/workspace",
		"--clearenv",
		"--setenv", "HOME", "/home/gem",
		"--setenv", "USER", "gem",
		"--setenv", "LOGNAME", "gem",
		"--setenv", "SHELL", "/bin/bash",
		"--setenv", "PATH", shellPath,
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "TERM", "xterm-256color",
		"--setenv", "TZ", "Asia/Shanghai",
		"--setenv", "TMPDIR", "/tmp",
		"--setenv", "PWD", jailCWD,
	)
	relativeJail, _ := filepath.Rel("/home/gem/workspace", jailWorkspace)
	parent := "/home/gem/workspace"
	for _, component := range strings.Split(relativeJail, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		commandArgs = append(commandArgs, "--dir", parent)
	}
	commandArgs = append(commandArgs, "--bind", "/proc/self/fd/3", jailWorkspace,
		"--chdir", jailCWD, "--", h.setprivPath, "--no-new-privs", "--", "/bin/bash", "-c", args.Command)
	command := exec.Command(h.bwrapPath, commandArgs...)
	command.ExtraFiles = []*os.File{workspaceDir}
	return command
}

type shellGoStageResult struct {
	stdout          *boundedBuffer
	stderr          *boundedBuffer
	visibleStdout   *boundedBuffer
	visibleStderr   *boundedBuffer
	exitCode        int
	timedOut        bool
	clean           bool
	stdoutTruncated bool
	stderrTruncated bool
}

const maxTrustedGoPackages = 256
const maxTrustedGoTestSources = 4096
const maxTrustedGoCaptureBytes = 8 << 20

var trustedGoEnvironmentContract = []struct{ name, value string }{
	{name: "HOME", value: "/home/gem"},
	{name: "XDG_CONFIG_HOME", value: "/home/gem/.config"},
	{name: "USER", value: "gem"},
	{name: "LOGNAME", value: "gem"},
	{name: "SHELL", value: "/bin/bash"},
	{name: "PATH", value: "/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin"},
	{name: "LANG", value: "C.UTF-8"},
	{name: "TERM", value: "xterm-256color"},
	{name: "TZ", value: "Asia/Shanghai"},
	{name: "TMPDIR", value: "/tmp"},
	{name: "PWD", value: "<workspace-cwd>"},
	{name: "GOENV", value: "off"},
	{name: "GOWORK", value: "off"},
	{name: "GOTOOLCHAIN", value: "local"},
	{name: "GOPROXY", value: "off"},
	{name: "GOSUMDB", value: "off"},
	{name: "GOCACHE", value: "/tmp/morde-go-build-cache"},
	{name: "GOPATH", value: "/tmp/morde-go-path"},
	{name: "GOMODCACHE", value: "/tmp/morde-go-path/pkg/mod"},
}

const trustedGoTelemetryMode = "off\n"

func trustedGoEnvironmentSHA256() string {
	digest := sha256.New()
	writeTaskWorkspaceManifestField(digest, 'v', []byte("morde.trusted-go-environment.v1"))
	for _, entry := range trustedGoEnvironmentContract {
		writeTaskWorkspaceManifestField(digest, 'n', []byte(entry.name))
		writeTaskWorkspaceManifestField(digest, 'v', []byte(entry.value))
	}
	writeTaskWorkspaceManifestField(digest, 't', []byte(trustedGoTelemetryMode))
	return hex.EncodeToString(digest.Sum(nil))
}

func trustedGoToolchainSHA256(version string) string {
	digest := sha256.Sum256([]byte("morde.trusted-go-toolchain.v1\x00" + version))
	return hex.EncodeToString(digest[:])
}

func appendTrustedGoEnvironment(args []string, cwd string) []string {
	for _, entry := range trustedGoEnvironmentContract {
		value := entry.value
		if entry.name == "PWD" {
			value = cwd
		}
		args = append(args, "--setenv", entry.name, value)
	}
	return args
}

func newShellGoStageResult(visibleLimit, captureLimit int) shellGoStageResult {
	captureBudget := &outputBudget{limit: captureLimit}
	visibleBudget := &outputBudget{limit: visibleLimit}
	return shellGoStageResult{
		stdout:        &boundedBuffer{limit: captureLimit, budget: captureBudget},
		stderr:        &boundedBuffer{limit: captureLimit, budget: captureBudget},
		visibleStdout: &boundedBuffer{limit: visibleLimit, budget: visibleBudget},
		visibleStderr: &boundedBuffer{limit: visibleLimit, budget: visibleBudget},
	}
}

func (stage shellGoStageResult) stdoutWriter() io.Writer {
	return io.MultiWriter(stage.stdout, stage.visibleStdout)
}

func (stage shellGoStageResult) stderrWriter() io.Writer {
	return io.MultiWriter(stage.stderr, stage.visibleStderr)
}

type goListError struct {
	Err string
}

type goListPackage struct {
	ImportPath   string
	Dir          string
	Name         string
	GoFiles      []string
	TestGoFiles  []string
	XTestGoFiles []string
	Incomplete   bool
	Error        *goListError
	DepsErrors   []goListError
}

type goPackageInventory struct {
	importPath   string
	relativeDir  string
	goFiles      []string
	testGoFiles  []string
	xTestGoFiles []string
}

type goSourceInventory struct {
	all         map[string]goPackageInventory
	testBearing map[string]bool
}

type regressionTestOverlayFile struct {
	Path      string                       `json:"path"`
	Package   string                       `json:"package"`
	Kind      string                       `json:"kind"`
	SizeBytes int64                        `json:"size_bytes"`
	Mode      uint32                       `json:"mode"`
	SHA256    string                       `json:"sha256"`
	Chunks    []regressionTestOverlayChunk `json:"chunks"`
}

type regressionTestOverlayChunk struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

type regressionTestOverlayDigestFile struct {
	Path      string `json:"path"`
	Package   string `json:"package"`
	Kind      string `json:"kind"`
	SizeBytes int64  `json:"size_bytes"`
	Mode      uint32 `json:"mode"`
	SHA256    string `json:"sha256"`
}

type regressionTestPairReceipt struct {
	Version                     int                         `json:"version"`
	PairingReceiptSHA256        string                      `json:"pairing_receipt_sha256"`
	PackageSelector             string                      `json:"package_selector"`
	TestSelector                string                      `json:"test_selector"`
	TargetTestName              string                      `json:"target_test_name"`
	TargetTestPath              string                      `json:"target_test_path"`
	TestDefinitionSHA256        string                      `json:"test_definition_sha256"`
	OverlaySHA256               string                      `json:"overlay_sha256"`
	OverlayFiles                []regressionTestOverlayFile `json:"overlay_files"`
	BaselineViewID              string                      `json:"baseline_view_id"`
	BaselineCheckpointRevision  int64                       `json:"baseline_checkpoint_revision"`
	BaselineSnapshotSHA256      string                      `json:"baseline_snapshot_sha256"`
	BaselineRunner              *shellRunnerCoverageReceipt `json:"baseline_runner"`
	CandidateViewID             string                      `json:"candidate_view_id"`
	CandidateCheckpointRevision int64                       `json:"candidate_checkpoint_revision"`
	CandidateSnapshotSHA256     string                      `json:"candidate_snapshot_sha256"`
	CandidateRunner             *shellRunnerCoverageReceipt `json:"candidate_runner"`
}

type regressionTestOverlayMount struct {
	candidateDir *os.File
	overlayDir   *os.File
	manifestPath string
}

type regressionTestOverlayManifest struct {
	Replace map[string]string `json:"Replace"`
}

type regressionTestOverlayBuild struct {
	manifest regressionTestOverlayManifest
	files    []regressionTestOverlayFile
	digest   string
	bytes    []byte
}

type regressionTestPairWorkspaceResult struct {
	shellTaskWorkspaceResult
	RegressionTestPairReceipt *regressionTestPairReceipt `json:"regression_test_pair_receipt,omitempty"`
}

type goTestEvent struct {
	Action  string
	Package string
	Test    string
	Output  string
}

type goTestEventStats struct {
	passed                 int
	failed                 int
	skipped                int
	passedRoots            int
	failedRoots            int
	skippedRoots           int
	failureSignatureSHA256 string
}

func successfulTrustedGoStage(stage shellGoStageResult) bool {
	return stage.exitCode == 0 && completeTrustedGoStage(stage)
}

func completeTrustedGoStage(stage shellGoStageResult) bool {
	return !stage.timedOut && stage.clean &&
		!stage.stdoutTruncated && !stage.stderrTruncated && !stage.stdout.truncated && !stage.stderr.truncated
}

func parseTrustedGoVersion(stdout, stderr string, exitCode int, stdoutTruncated, stderrTruncated, clean bool) (string, bool) {
	if exitCode != 0 || stdoutTruncated || stderrTruncated || !clean || strings.TrimSpace(stderr) != "" {
		return "", false
	}
	if !strings.HasSuffix(stdout, "\n") {
		return "", false
	}
	line := strings.TrimSuffix(stdout, "\n")
	if strings.Contains(line, "\n") || strings.Contains(line, "\r") {
		return "", false
	}
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != "go" || fields[1] != "version" || !strings.HasPrefix(fields[2], "go1.") ||
		!(fields[3] == "linux/amd64" || fields[3] == "linux/arm64") {
		return "", false
	}
	for _, character := range fields[2][2:] {
		if !(character >= '0' && character <= '9') && character != '.' && character != 'a' && character != 'b' && character != 'c' {
			return "", false
		}
	}
	return line, true
}

func parseGoSourceInventory(output, jailWorkspace, jailCWD string) (goSourceInventory, string, int, bool) {
	return parseGoSourceInventoryInternal(output, jailWorkspace, jailCWD, false)
}

func parseGoSourceInventoryInternal(output, jailWorkspace, jailCWD string, allowNoTests bool) (goSourceInventory, string, int, bool) {
	inventory := goSourceInventory{all: make(map[string]goPackageInventory), testBearing: make(map[string]bool)}
	decoder := json.NewDecoder(strings.NewReader(output))
	for {
		var listed goListPackage
		err := decoder.Decode(&listed)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || listed.ImportPath == "" || listed.Dir == "" || listed.Name == "" || listed.Incomplete ||
			listed.Error != nil || len(listed.DepsErrors) != 0 || len(inventory.all) >= maxTrustedGoPackages {
			return goSourceInventory{}, "", 0, false
		}
		if _, duplicate := inventory.all[listed.ImportPath]; duplicate {
			return goSourceInventory{}, "", 0, false
		}
		cleanDir := filepath.Clean(listed.Dir)
		relativeDir, err := filepath.Rel(jailCWD, cleanDir)
		if err != nil || !filepath.IsAbs(cleanDir) || relativeDir == ".." || strings.HasPrefix(relativeDir, ".."+string(filepath.Separator)) ||
			!pathWithinRoot(jailWorkspace, cleanDir) {
			return goSourceInventory{}, "", 0, false
		}
		if err := validGoListFiles(listed.GoFiles); err != nil {
			return goSourceInventory{}, "", 0, false
		}
		if err := validGoListFiles(listed.TestGoFiles); err != nil {
			return goSourceInventory{}, "", 0, false
		}
		if err := validGoListFiles(listed.XTestGoFiles); err != nil {
			return goSourceInventory{}, "", 0, false
		}
		listed.GoFiles = append([]string(nil), listed.GoFiles...)
		listed.TestGoFiles = append([]string(nil), listed.TestGoFiles...)
		listed.XTestGoFiles = append([]string(nil), listed.XTestGoFiles...)
		sort.Strings(listed.GoFiles)
		sort.Strings(listed.TestGoFiles)
		sort.Strings(listed.XTestGoFiles)
		packageInventory := goPackageInventory{importPath: listed.ImportPath, relativeDir: filepath.ToSlash(relativeDir),
			goFiles: listed.GoFiles, testGoFiles: listed.TestGoFiles, xTestGoFiles: listed.XTestGoFiles}
		inventory.all[listed.ImportPath] = packageInventory
		if len(listed.TestGoFiles)+len(listed.XTestGoFiles) > 0 {
			inventory.testBearing[listed.ImportPath] = true
		}
	}
	if len(inventory.all) == 0 {
		return goSourceInventory{}, "", 0, false
	}
	sourceItems := make([]string, 0, len(inventory.testBearing))
	sourceCount := 0
	for importPath := range inventory.testBearing {
		packageInventory := inventory.all[importPath]
		for _, file := range packageInventory.testGoFiles {
			sourceItems = append(sourceItems, importPath+"\x00"+packageInventory.relativeDir+"\x00test\x00"+file)
			sourceCount++
		}
		for _, file := range packageInventory.xTestGoFiles {
			sourceItems = append(sourceItems, importPath+"\x00"+packageInventory.relativeDir+"\x00xtest\x00"+file)
			sourceCount++
		}
	}
	if sourceCount == 0 && !allowNoTests || sourceCount > maxTrustedGoTestSources {
		return goSourceInventory{}, "", 0, false
	}
	return inventory, hashStringInventory(sourceItems), sourceCount, true
}

func scanGoTestSourceFiles(root *os.Root, source goSourceInventory) (map[string]map[string]bool, string, int, bool) {
	if root == nil || len(source.testBearing) == 0 {
		return nil, "", 0, false
	}
	const maxSourceFileBytes = 8 << 20
	const maxSourceTotalBytes = 64 << 20
	tests := make(map[string]map[string]bool)
	sourceItems := make([]string, 0)
	sourceCount, totalBytes := 0, 0
	for packagePath, packageInventory := range source.all {
		if !source.testBearing[packagePath] {
			continue
		}
		for _, entry := range []struct {
			kind  string
			files []string
		}{{kind: "test", files: packageInventory.testGoFiles}, {kind: "xtest", files: packageInventory.xTestGoFiles}} {
			for _, sourceFile := range entry.files {
				relativePath := filepath.Join(packageInventory.relativeDir, sourceFile)
				file, err := root.Open(relativePath)
				if err != nil {
					return nil, "", 0, false
				}
				info, err := file.Stat()
				if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxSourceFileBytes {
					_ = file.Close()
					return nil, "", 0, false
				}
				contents, readErr := io.ReadAll(io.LimitReader(file, maxSourceFileBytes+1))
				closeErr := file.Close()
				if readErr != nil || closeErr != nil || len(contents) > maxSourceFileBytes {
					return nil, "", 0, false
				}
				totalBytes += len(contents)
				if totalBytes > maxSourceTotalBytes {
					return nil, "", 0, false
				}
				parsed, parseErr := parser.ParseFile(token.NewFileSet(), relativePath, contents, parser.AllErrors)
				if parseErr != nil || parsed == nil {
					return nil, "", 0, false
				}
				aliases, dotTesting, aliasesOK := goTestingImportAliases(parsed)
				if !aliasesOK {
					return nil, "", 0, false
				}
				for _, declaration := range parsed.Decls {
					function, ok := declaration.(*ast.FuncDecl)
					if !ok || function.Recv != nil || function.Name == nil {
						continue
					}
					name := function.Name.Name
					if name == "TestMain" {
						if !validGoTestFunctionSignature(function, "T", aliases, dotTesting) {
							return nil, "", 0, false
						}
					} else if isGoTestNameCandidate(name, "Example") || isGoTestNameCandidate(name, "Benchmark") || isGoTestNameCandidate(name, "Fuzz") {
						// These runner kinds are intentionally outside this receipt contract.
						return nil, "", 0, false
					} else if !isGoTestNameCandidate(name, "Test") {
						continue
					}
					if !validGoTestName(name) || !validGoTestFunctionSignature(function, "T", aliases, dotTesting) {
						return nil, "", 0, false
					}
					if tests[packagePath] == nil {
						tests[packagePath] = make(map[string]bool)
					}
					if tests[packagePath][name] {
						return nil, "", 0, false
					}
					tests[packagePath][name] = true
				}
				digest := sha256.Sum256(contents)
				sourceItems = append(sourceItems, packagePath+"\x00"+packageInventory.relativeDir+"\x00"+entry.kind+"\x00"+sourceFile+"\x00"+hex.EncodeToString(digest[:]))
				sourceCount++
			}
		}
	}
	if sourceCount == 0 || sourceCount > maxTrustedGoTestSources || len(flattenGoTestInventory(tests)) == 0 {
		return nil, "", 0, false
	}
	return tests, hashStringInventory(sourceItems), sourceCount, true
}

func goTestingImportAliases(file *ast.File) (map[string]bool, bool, bool) {
	aliases := make(map[string]bool)
	dotTesting := false
	for _, imported := range file.Imports {
		pathValue, err := strconv.Unquote(imported.Path.Value)
		if err != nil {
			return nil, false, false
		}
		if pathValue != "testing" {
			continue
		}
		if imported.Name == nil {
			aliases["testing"] = true
			continue
		}
		switch imported.Name.Name {
		case ".":
			dotTesting = true
		case "_":
			return nil, false, false
		default:
			aliases[imported.Name.Name] = true
		}
	}
	return aliases, dotTesting, true
}

func validGoTestFunctionSignature(function *ast.FuncDecl, testType string, aliases map[string]bool, dotTesting bool) bool {
	if function == nil || function.Type == nil || function.Type.TypeParams != nil && len(function.Type.TypeParams.List) != 0 ||
		function.Type.Results != nil && len(function.Type.Results.List) != 0 || function.Type.Params == nil ||
		len(function.Type.Params.List) != 1 || len(function.Type.Params.List[0].Names) > 1 {
		return false
	}
	pointer, ok := function.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch target := pointer.X.(type) {
	case *ast.Ident:
		return target.Name == testType && dotTesting
	case *ast.SelectorExpr:
		packageName, ok := target.X.(*ast.Ident)
		return ok && target.Sel.Name == testType && aliases[packageName.Name]
	default:
		return false
	}
}

func isGoTestNameCandidate(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(name, prefix)
	if suffix == "" {
		return true
	}
	runeValue, _ := utf8.DecodeRuneInString(suffix)
	return !unicode.IsLower(runeValue)
}

func validGoListFiles(files []string) error {
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if file == "" || filepath.Base(file) != file || !strings.HasSuffix(file, ".go") || file == ".go" || seen[file] {
			return ErrInvalidShellRequest
		}
		seen[file] = true
	}
	return nil
}

func pathWithinRoot(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func parseGoTestRun(output string, discovered map[string]map[string]bool, source goSourceInventory) (map[string]map[string]bool, map[string]bool, goTestEventStats, bool) {
	executed := make(map[string]map[string]bool)
	packageTerminal := make(map[string]string)
	packageStarted := make(map[string]bool)
	testState := make(map[string]string)
	testOutput := make(map[string][]string)
	stats := goTestEventStats{}
	decoder := json.NewDecoder(strings.NewReader(output))
	for {
		var event goTestEvent
		err := decoder.Decode(&event)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || event.Action == "" || event.Package == "" {
			return nil, nil, stats, false
		}
		if _, exists := source.all[event.Package]; !exists {
			return nil, nil, stats, false
		}
		if packageTerminal[event.Package] != "" {
			return nil, nil, stats, false
		}
		if event.Action == "start" {
			if event.Test != "" || packageStarted[event.Package] {
				return nil, nil, stats, false
			}
			packageStarted[event.Package] = true
			continue
		}
		if !packageStarted[event.Package] {
			return nil, nil, stats, false
		}
		if event.Test == "" {
			switch event.Action {
			case "output":
				line := strings.TrimSuffix(event.Output, "\n")
				if !strings.HasSuffix(event.Output, "\n") || strings.Count(event.Output, "\n") != 1 || strings.Contains(event.Output, "\r") ||
					!(line == "PASS" || line == "FAIL" || isGoTestSummaryLine(line, event.Package, true)) {
					return nil, nil, stats, false
				}
			case "pass":
				if packageTerminal[event.Package] != "" {
					return nil, nil, stats, false
				}
				packageTerminal[event.Package] = "pass"
			case "skip":
				if packageTerminal[event.Package] != "" {
					return nil, nil, stats, false
				}
				packageTerminal[event.Package] = "skip"
			case "fail":
				if packageTerminal[event.Package] != "" {
					return nil, nil, stats, false
				}
				packageTerminal[event.Package] = "fail"
			default:
				return nil, nil, stats, false
			}
			continue
		}
		if !source.testBearing[event.Package] {
			return nil, nil, stats, false
		}
		rootName := strings.SplitN(event.Test, "/", 2)[0]
		if !discovered[event.Package][rootName] {
			return nil, nil, stats, false
		}
		key := event.Package + "\x00" + event.Test
		switch event.Action {
		case "run":
			if testState[key] != "" {
				return nil, nil, stats, false
			}
			testState[key] = "running"
			if event.Test == rootName {
				if executed[event.Package] == nil {
					executed[event.Package] = make(map[string]bool)
				}
				if executed[event.Package][rootName] {
					return nil, nil, stats, false
				}
				executed[event.Package][rootName] = true
			}
		case "pause":
			if testState[key] != "running" {
				return nil, nil, stats, false
			}
			testState[key] = "paused"
		case "cont":
			if testState[key] != "paused" {
				return nil, nil, stats, false
			}
			testState[key] = "running"
		case "output":
			if testState[key] != "running" && testState[key] != "paused" {
				return nil, nil, stats, false
			}
			testOutput[key] = append(testOutput[key], event.Output)
		case "pass":
			if testState[key] != "running" && testState[key] != "paused" {
				return nil, nil, stats, false
			}
			testState[key] = "pass"
			stats.passed++
		case "fail":
			if testState[key] != "running" && testState[key] != "paused" {
				return nil, nil, stats, false
			}
			testState[key] = "fail"
			stats.failed++
		case "skip":
			if testState[key] != "running" && testState[key] != "paused" {
				return nil, nil, stats, false
			}
			testState[key] = "skip"
			stats.skipped++
		default:
			return nil, nil, stats, false
		}
	}
	for _, state := range testState {
		if state == "running" || state == "paused" {
			return nil, nil, stats, false
		}
	}
	failedRootsByPackage := make(map[string]int)
	for key, state := range testState {
		packagePath, testName, found := strings.Cut(key, "\x00")
		if !found || strings.Contains(testName, "/") {
			continue
		}
		switch state {
		case "pass":
			stats.passedRoots++
		case "fail":
			stats.failedRoots++
			failedRootsByPackage[packagePath]++
		case "skip":
			stats.skippedRoots++
		default:
			return nil, nil, stats, false
		}
	}
	for packagePath := range source.all {
		terminal := packageTerminal[packagePath]
		if source.testBearing[packagePath] {
			if (terminal != "pass" && terminal != "skip" && terminal != "fail") ||
				terminal == "fail" && failedRootsByPackage[packagePath] == 0 ||
				terminal != "fail" && failedRootsByPackage[packagePath] > 0 ||
				!sameStringSet(mapKeysBool(discovered[packagePath]), mapKeysBool(executed[packagePath])) {
				return nil, nil, stats, false
			}
		} else if terminal != "pass" && terminal != "skip" {
			return nil, nil, stats, false
		}
	}
	packageTerminalIDs := make([]string, 0, len(packageTerminal))
	for packagePath := range packageTerminal {
		packageTerminalIDs = append(packageTerminalIDs, packagePath)
	}
	sourcePackageIDs := make([]string, 0, len(source.all))
	for packagePath := range source.all {
		sourcePackageIDs = append(sourcePackageIDs, packagePath)
	}
	if !sameStringSet(packageTerminalIDs, sourcePackageIDs) {
		return nil, nil, stats, false
	}
	if stats.failedRoots > 0 {
		failureSignature, complete := goTestFailureSignature(testState, testOutput)
		if !complete {
			return nil, nil, stats, false
		}
		stats.failureSignatureSHA256 = failureSignature
	}
	observedTestPackages := make(map[string]bool)
	for packagePath := range packageTerminal {
		if source.testBearing[packagePath] {
			observedTestPackages[packagePath] = true
		}
	}
	return executed, observedTestPackages, stats, true
}

func goTestFailureSignature(testState map[string]string, testOutput map[string][]string) (string, bool) {
	failedKeys := make([]string, 0)
	for key, state := range testState {
		if state == "fail" {
			failedKeys = append(failedKeys, key)
		}
	}
	if len(failedKeys) == 0 {
		return "", false
	}
	sort.Strings(failedKeys)
	digest := sha256.New()
	writeTaskWorkspaceManifestField(digest, 'v', []byte("morde.go.test.failure.v1"))
	for _, key := range failedKeys {
		packagePath, testName, found := strings.Cut(key, "\x00")
		outputs := testOutput[key]
		if !found || len(outputs) == 0 {
			return "", false
		}
		writeTaskWorkspaceManifestField(digest, 'p', []byte(packagePath))
		writeTaskWorkspaceManifestField(digest, 't', []byte(testName))
		for _, output := range outputs {
			writeTaskWorkspaceManifestField(digest, 'o', []byte(output))
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), true
}

func selectGoTestRoot(discovered map[string]map[string]bool, testName string) map[string]map[string]bool {
	selected := make(map[string]map[string]bool)
	for packagePath, tests := range discovered {
		if tests[testName] {
			selected[packagePath] = map[string]bool{testName: true}
		}
	}
	return selected
}

func isGoTestSummaryLine(line, packagePath string, includePass bool) bool {
	if includePass && line == "PASS" {
		return true
	}
	fields := strings.Fields(line)
	if len(fields) == 3 && (fields[0] == "ok" || fields[0] == "FAIL") && fields[1] == packagePath {
		elapsed, err := time.ParseDuration(fields[2])
		return err == nil && elapsed >= 0
	}
	if len(fields) >= 5 && fields[0] == "?" && fields[1] == packagePath && strings.Join(fields[2:], " ") == "[no test files]" {
		return true
	}
	return false
}

func flattenGoTestInventory(inventory map[string]map[string]bool) []string {
	items := make([]string, 0)
	for packagePath, tests := range inventory {
		for testName := range tests {
			items = append(items, packagePath+"\x00"+testName)
		}
	}
	sort.Strings(items)
	return items
}

func sortedGoInventoryKeys(inventory map[string]bool) []string {
	items := make([]string, 0, len(inventory))
	for item := range inventory {
		items = append(items, item)
	}
	sort.Strings(items)
	return items
}

func mapKeysBool(values map[string]bool) []string {
	return sortedGoInventoryKeys(values)
}

func cloneBoolSet(values map[string]bool) map[string]bool {
	clone := make(map[string]bool, len(values))
	for key, value := range values {
		clone[key] = value
	}
	return clone
}

func sameStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	leftCopy := append([]string(nil), left...)
	rightCopy := append([]string(nil), right...)
	sort.Strings(leftCopy)
	sort.Strings(rightCopy)
	for index := range leftCopy {
		if leftCopy[index] != rightCopy[index] {
			return false
		}
	}
	return true
}

func hashStringInventory(items []string) string {
	values := append([]string(nil), items...)
	sort.Strings(values)
	digest := sha256.New()
	for _, item := range values {
		writeTaskWorkspaceManifestField(digest, 'i', []byte(item))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// goCommand runs verification against a read-only Task view so tests cannot
// mutate the source whose identity the runner reports.
func (h *ShellHandler) goCommand(argv []string, workspaceDir *os.File, jailWorkspace, jailCWD string) *exec.Cmd {
	return h.goCommandWithRegressionOverlay(argv, workspaceDir, jailWorkspace, jailCWD, nil, nil)
}

func (h *ShellHandler) goCommandWithRegressionOverlay(argv []string, workspaceDir *os.File, jailWorkspace, jailCWD string,
	overlay *regressionTestOverlayMount, telemetryMode *os.File) *exec.Cmd {
	commandArgs := append([]string(nil), h.bwrapBase...)
	commandArgs = append(commandArgs,
		"--dir", "/dev", "--dev", "/dev",
		"--dir", "/proc", "--proc", "/proc",
		"--size", strconv.Itoa(maxTrustedGoTempBytes), "--tmpfs", "/tmp",
		"--dir", "/run", "--tmpfs", "/run",
		"--dir", "/var", "--dir", "/var/tmp", "--tmpfs", "/var/tmp",
		"--dir", "/home", "--dir", "/home/gem", "--dir", "/home/gem/workspace",
		"--clearenv",
	)
	commandArgs = appendTrustedGoEnvironment(commandArgs, jailCWD)
	extraFiles := []*os.File{workspaceDir}
	if overlay != nil {
		commandArgs = append(commandArgs,
			"--dir", "/tmp/morde-regression-candidate",
			"--ro-bind", "/proc/self/fd/4", "/tmp/morde-regression-candidate",
			"--dir", "/tmp/morde-regression-overlay",
			"--ro-bind", "/proc/self/fd/5", "/tmp/morde-regression-overlay")
		extraFiles = append(extraFiles, overlay.candidateDir, overlay.overlayDir)
	}
	if telemetryMode != nil {
		// Do not consult the Host user's config or start Go's telemetry sidecar.
		// Bubblewrap consumes the inherited pipe into a read-only mode file.
		commandArgs = append(commandArgs,
			"--dir", "/home/gem/.config", "--dir", "/home/gem/.config/go",
			"--dir", "/home/gem/.config/go/telemetry",
			"--ro-bind-data", strconv.Itoa(3+len(extraFiles)), "/home/gem/.config/go/telemetry/mode")
		extraFiles = append(extraFiles, telemetryMode)
	}
	relativeJail, _ := filepath.Rel("/home/gem/workspace", jailWorkspace)
	parent := "/home/gem/workspace"
	for _, component := range strings.Split(relativeJail, string(filepath.Separator)) {
		parent = filepath.Join(parent, component)
		commandArgs = append(commandArgs, "--dir", parent)
	}
	commandArgs = append(commandArgs, "--ro-bind", "/proc/self/fd/3", jailWorkspace,
		"--chdir", jailCWD, "--", h.setprivPath, "--no-new-privs", "--", h.goPath)
	commandArgs = append(commandArgs, argv...)
	command := exec.Command(h.bwrapPath, commandArgs...)
	command.ExtraFiles = extraFiles
	return command
}

func (h *ShellHandler) executeTrustedGoTest(ctx context.Context, request contract.ExecuteRequest, exactCommand string,
	spec shellGoTestSpec, sourceRoot *os.Root, workspaceDir *os.File, jailWorkspace, jailCWD, snapshotBefore string) (shellResult, *shellRunnerCoverageReceipt, error) {
	return h.executeTrustedGoTestConfigured(ctx, request, exactCommand, spec, sourceRoot, workspaceDir,
		jailWorkspace, jailCWD, snapshotBefore, nil, "", nil, false, false, false)
}

func (h *ShellHandler) executeTrustedGoTestConfigured(ctx context.Context, request contract.ExecuteRequest, exactCommand string,
	spec shellGoTestSpec, sourceRoot *os.Root, workspaceDir *os.File, jailWorkspace, jailCWD, snapshotBefore string,
	overlay *regressionTestOverlayMount, stagePrefix string, expectedInventory *goSourceInventory,
	vetOff, countOne, verbose bool) (shellResult, *shellRunnerCoverageReceipt, error) {
	noReceipt := func(stage shellGoStageResult) (shellResult, *shellRunnerCoverageReceipt, error) {
		return shellResult{ExitCode: stage.exitCode, Stdout: stage.visibleStdout.String(), Stderr: stage.visibleStderr.String(),
			StdoutTruncated: stage.visibleStdout.truncated, StderrTruncated: stage.visibleStderr.truncated, TimedOut: stage.timedOut}, nil, nil
	}
	run := func(name string, argv []string) (shellGoStageResult, error) {
		// Trusted verification may inspect an immutable candidate or baseline,
		// but it must not mutate either source while collecting evidence.
		return h.runTrustedGoStage(ctx, request.OperationID, stagePrefix+name, argv, workspaceDir, jailWorkspace, jailCWD, overlay)
	}
	buildTestArgs := func(withJSON bool) []string {
		argv := []string{"test"}
		if withJSON {
			argv = append(argv, "-json")
		}
		if vetOff {
			argv = append(argv, "-vet=off")
		}
		if countOne {
			argv = append(argv, "-count=1")
		}
		if verbose {
			argv = append(argv, "-v")
		}
		if overlay != nil {
			argv = append(argv, "-overlay="+overlay.manifestPath)
		}
		if spec.TestSelector != "" {
			argv = append(argv, "-run="+spec.TestSelector)
		}
		return append(argv, spec.PackageSelector)
	}
	runWithoutReceipt := func() (shellResult, *shellRunnerCoverageReceipt, error) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return shellResult{ExitCode: -1, TimedOut: true}, nil, nil
		}
		if ctx.Err() != nil {
			return shellResult{}, nil, ErrShellOperationCancelled
		}
		stage, err := run("execute-tests", buildTestArgs(true))
		if err != nil {
			return shellResult{}, nil, err
		}
		return noReceipt(stage)
	}
	versionStage, err := run("version", []string{"version"})
	if err != nil {
		return shellResult{}, nil, err
	}
	version, versionOK := parseTrustedGoVersion(versionStage.stdout.String(), versionStage.stderr.String(), versionStage.exitCode,
		versionStage.stdoutTruncated, versionStage.stderrTruncated, versionStage.clean)
	if !versionOK {
		return runWithoutReceipt()
	}
	listArgs := []string{"list", "-json"}
	if overlay != nil {
		listArgs = append(listArgs, "-overlay="+overlay.manifestPath)
	}
	listArgs = append(listArgs, spec.PackageSelector)
	listStage, err := run("packages", listArgs)
	if err != nil {
		return shellResult{}, nil, err
	}
	if !successfulTrustedGoStage(listStage) {
		return runWithoutReceipt()
	}
	sourceInventory, _, _, inventoryOK := parseGoSourceInventory(listStage.stdout.String(), jailWorkspace, jailCWD)
	if !inventoryOK || len(sourceInventory.testBearing) == 0 || spec.ScopeMode == "targeted" && len(sourceInventory.all) != 1 ||
		expectedInventory != nil && !sameGoTestFileInventory(*expectedInventory, sourceInventory) {
		return runWithoutReceipt()
	}
	discoveredTests, sourceSHA, sourceCount, sourceFilesOK := scanGoTestSourceFiles(sourceRoot, sourceInventory)
	if !sourceFilesOK || len(sourceInventory.testBearing) == 0 {
		return runWithoutReceipt()
	}
	discoveredTestIDs := flattenGoTestInventory(discoveredTests)
	discoveredPackages := cloneBoolSet(sourceInventory.testBearing)
	if spec.TestSelector != "" {
		name := strings.TrimSuffix(strings.TrimPrefix(spec.TestSelector, "^"), "$")
		expectedTests := selectGoTestRoot(discoveredTests, name)
		if len(flattenGoTestInventory(expectedTests)) == 0 {
			return runWithoutReceipt()
		}
		discoveredTests = expectedTests
		discoveredTestIDs = flattenGoTestInventory(discoveredTests)
	}
	if len(discoveredTestIDs) == 0 {
		return runWithoutReceipt()
	}
	testStage, err := run("execute-tests", buildTestArgs(true))
	if err != nil {
		return shellResult{}, nil, err
	}
	result := shellResult{ExitCode: testStage.exitCode, Stdout: testStage.visibleStdout.String(), Stderr: testStage.visibleStderr.String(),
		StdoutTruncated: testStage.visibleStdout.truncated, StderrTruncated: testStage.visibleStderr.truncated, TimedOut: testStage.timedOut}
	if !completeTrustedGoStage(testStage) {
		return result, nil, nil
	}
	executedTests, executedPackages, testStats, runOK := parseGoTestRun(testStage.stdout.String(), discoveredTests, sourceInventory)
	if !runOK || len(executedTests) == 0 || len(executedPackages) == 0 ||
		(testStats.failedRoots > 0) != (testStage.exitCode != 0) ||
		testStats.failedRoots > 0 && testStats.failureSignatureSHA256 == "" {
		return result, nil, nil
	}
	executedTestIDs := flattenGoTestInventory(executedTests)
	discoveredPackageIDs := sortedGoInventoryKeys(discoveredPackages)
	executedPackageIDs := sortedGoInventoryKeys(executedPackages)
	if !sameStringSet(discoveredTestIDs, executedTestIDs) || !sameStringSet(discoveredPackageIDs, executedPackageIDs) {
		return result, nil, nil
	}
	postTests, postSourceSHA, postSourceCount, postSourcesOK := scanGoTestSourceFiles(sourceRoot, sourceInventory)
	if !postSourcesOK || postSourceSHA != sourceSHA || postSourceCount != sourceCount ||
		!sameGoTestSelectionAfterScan(discoveredTestIDs, postTests, spec.TestSelector) {
		return result, nil, nil
	}
	commandDigest := sha256.Sum256([]byte(exactCommand))
	testDefinitionDigest, err := hex.DecodeString(sourceSHA)
	if err != nil || len(testDefinitionDigest) != sha256.Size {
		return result, nil, nil
	}
	toolchainDigest := trustedGoToolchainSHA256(version)
	receipt := &shellRunnerCoverageReceipt{
		Version: 1, Runner: "go", RunnerVersion: version, ScopeMode: spec.ScopeMode,
		TestDefinitionSHA256: hex.EncodeToString(testDefinitionDigest),
		EnvironmentSHA256:    trustedGoEnvironmentSHA256(), ToolchainSHA256: toolchainDigest,
		ScopeContract:   "go_test_test_functions_only; examples/benchmarks/fuzz-target unsupported",
		PackageSelector: spec.PackageSelector, TestSelector: spec.TestSelector,
		ExactCommandSHA256: hex.EncodeToString(commandDigest[:]), ExitCode: testStage.exitCode, OperationID: request.OperationID,
		TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
		WorkspaceDirectory: request.WorkspaceDirectory, BindingVersion: request.BindingVersion,
		WorkspaceViewID: request.WorkspaceViewID, WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision,
		WorkspaceCWD: ".", WorkspaceSnapshotSHA256Before: snapshotBefore,
		DiscoveredSourceInventorySHA256: sourceSHA, DiscoveredSourceInventoryCount: sourceCount,
		DiscoveredPackageInventorySHA256: hashStringInventory(discoveredPackageIDs), DiscoveredPackageInventoryCount: len(discoveredPackageIDs),
		ExecutedPackageInventorySHA256: hashStringInventory(executedPackageIDs), ExecutedPackageInventoryCount: len(executedPackageIDs),
		DiscoveredTestInventorySHA256: hashStringInventory(discoveredTestIDs), DiscoveredTestInventoryCount: len(discoveredTestIDs),
		ExecutedTestInventorySHA256: hashStringInventory(executedTestIDs), ExecutedTestInventoryCount: len(executedTestIDs),
		PassedTestCount: testStats.passed, FailedTestCount: testStats.failed, SkippedTestCount: testStats.skipped,
		PassedTestRootCount: testStats.passedRoots, FailedTestRootCount: testStats.failedRoots,
		SkippedTestRootCount: testStats.skippedRoots, FailureSignatureSHA256: testStats.failureSignatureSHA256,
		ParserComplete: true,
	}
	return result, receipt, nil
}

func sameGoTestSelectionAfterScan(discovered []string, postTests map[string]map[string]bool, selector string) bool {
	if selector != "" {
		name := strings.TrimSuffix(strings.TrimPrefix(selector, "^"), "$")
		postTests = selectGoTestRoot(postTests, name)
	}
	return sameStringSet(discovered, flattenGoTestInventory(postTests))
}

const (
	maxRegressionTestOverlayFiles               = 4096
	maxRegressionTestOverlayBytes         int64 = 64 << 20
	maxRegressionTestOverlayFileBytes     int64 = 4 << 20
	maxRegressionTestOverlayManifestBytes       = 1 << 20
)

func validRegressionTestPairRequestIdentity(request contract.ExecuteRequest) bool {
	pair, identity := request.RegressionTestPair, request.RegressionTestPairIdentity
	return pair != nil && identity != nil && contract.ValidRegressionTestPairRequest(*pair) &&
		identity.BaselineViewID == pair.BaselineViewID && identity.BaselineSnapshotSHA256 == pair.BaselineSnapshotSHA256 &&
		identity.PairingReceiptSHA256 == pair.PairingReceiptSHA256 && identity.CandidateViewID == pair.CandidateViewID &&
		identity.CandidateCheckpointRevision == pair.CandidateCheckpointRevision && identity.CandidateSnapshotSHA256 == pair.CandidateSnapshotSHA256 &&
		identity.BaselineViewID != identity.CandidateViewID && identity.BaselineCheckpointRevision >= 0 &&
		identity.BaselineCheckpointRevision < identity.CandidateCheckpointRevision &&
		request.WorkspaceViewID == identity.CandidateViewID && request.WorkspaceCheckpointRevision == identity.CandidateCheckpointRevision &&
		request.WorkspaceViewSnapshotSHA256 == identity.CandidateSnapshotSHA256 &&
		validShellSHA256(identity.BaselineSnapshotSHA256) && validShellSHA256(identity.PairingReceiptSHA256) &&
		validShellSHA256(identity.CandidateSnapshotSHA256)
}

func (h *ShellHandler) executeRegressionTestPair(ctx context.Context, request contract.ExecuteRequest, exactCommand string,
	commandSpec regressionTestPairCommand, candidateRoot *os.Root, candidateDir *os.File, candidateSnapshotBefore, jailWorkspace, jailCWD string) (json.RawMessage, error) {
	identity := request.RegressionTestPairIdentity
	if !validRegressionTestPairRequestIdentity(request) || commandSpec.spec.ScopeMode != "targeted" || commandSpec.spec.TestSelector == "" ||
		strings.TrimSuffix(strings.TrimPrefix(commandSpec.spec.TestSelector, "^"), "$") == "" {
		return nil, ErrInvalidShellRequest
	}
	if candidateSnapshotBefore != identity.CandidateSnapshotSHA256 {
		return nil, ErrInvalidShellRequest
	}
	baselineRoot, err := h.ensureTaskWorkspaceDirectoryRole(request.TaskID, identity.BaselineViewID, true)
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	defer baselineRoot.Close()
	baselineDir, err := baselineRoot.Open(".")
	if err != nil {
		return nil, ErrInvalidShellRequest
	}
	defer baselineDir.Close()
	baselineSnapshotBefore, err := taskWorkspaceSnapshotSHA256(ctx, baselineRoot)
	if err != nil || baselineSnapshotBefore != identity.BaselineSnapshotSHA256 {
		return nil, ErrInvalidShellRequest
	}

	baselineRequest := request
	baselineRequest.WorkspaceViewID = identity.BaselineViewID
	baselineRequest.WorkspaceCheckpointRevision = identity.BaselineCheckpointRevision
	baselineRequest.WorkspaceViewSnapshotSHA256 = identity.BaselineSnapshotSHA256
	baselineRequest.WorkspaceDirectory = request.TaskID + "/" + identity.BaselineViewID
	baselineRequest.WorkspaceViewRole = contract.WorkspaceViewRoleBaseline

	candidateInventory, candidateOK, err := h.trustedGoListInventory(ctx, request, "pair-preflight-candidate", candidateDir, jailWorkspace, jailCWD, nil, commandSpec.spec.PackageSelector, false)
	if err != nil {
		return nil, err
	}
	baselineInventory, baselineOK, err := h.trustedGoListInventory(ctx, baselineRequest, "pair-preflight-baseline", baselineDir, jailWorkspace, jailCWD, nil, commandSpec.spec.PackageSelector, true)
	if err != nil {
		return nil, err
	}
	if !candidateOK || !baselineOK || len(candidateInventory.all) != 1 || len(baselineInventory.all) != 1 ||
		len(candidateInventory.testBearing) != 1 {
		return nil, errRegressionPairUnavailable
	}
	testName := strings.TrimSuffix(strings.TrimPrefix(commandSpec.spec.TestSelector, "^"), "$")
	candidateTests, candidateDefinitionSHA, candidateTestCount, candidateTestsOK := scanGoTestSourceFiles(candidateRoot, candidateInventory)
	if !candidateTestsOK || candidateTestCount == 0 {
		return nil, errRegressionPairUnavailable
	}
	targets := flattenGoTestInventory(selectGoTestRoot(candidateTests, testName))
	if len(targets) != 1 || targets[0] != onlyInventoryTestID(candidateInventory, testName) ||
		!regressionPairSelectorMatchesOnlyTarget(candidateTests, commandSpec.requestedSelector, testName) {
		return nil, errRegressionPairUnavailable
	}
	overlayBuild, overlayOK := buildRegressionTestOverlay(candidateRoot, baselineRoot, candidateInventory, baselineInventory, jailWorkspace)
	if !overlayOK || len(overlayBuild.files) != candidateTestCount {
		return nil, errRegressionPairUnavailable
	}
	targetPath, candidateDeclaration, foundTarget, targetOK := regressionPairTestDeclaration(candidateRoot, candidateInventory, testName)
	_, baselineDeclaration, foundBaseline, baselineTargetOK := regressionPairTestDeclaration(baselineRoot, baselineInventory, testName)
	if !targetOK || !foundTarget || !baselineTargetOK || foundBaseline && baselineDeclaration == candidateDeclaration {
		return nil, errRegressionPairUnavailable
	}
	if candidateSnapshot, snapshotErr := taskWorkspaceSnapshotSHA256(ctx, candidateRoot); snapshotErr != nil || candidateSnapshot != identity.CandidateSnapshotSHA256 {
		return nil, ErrInvalidShellRequest
	}
	if baselineSnapshot, snapshotErr := taskWorkspaceSnapshotSHA256(ctx, baselineRoot); snapshotErr != nil || baselineSnapshot != identity.BaselineSnapshotSHA256 {
		return nil, ErrInvalidShellRequest
	}

	overlayHostDir, err := os.MkdirTemp("", "morde-regression-overlay-")
	if err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	defer os.RemoveAll(overlayHostDir)
	if err := os.Chmod(overlayHostDir, 0o755); err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	overlayManifestHostPath := filepath.Join(overlayHostDir, "overlay.json")
	manifestFile, err := os.OpenFile(overlayManifestHostPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	_, writeErr := manifestFile.Write(overlayBuild.bytes)
	closeErr := manifestFile.Close()
	if writeErr != nil || closeErr != nil || os.Chmod(overlayManifestHostPath, 0o444) != nil {
		return nil, ErrProcessDomainUnavailable
	}
	overlayDir, err := os.Open(overlayHostDir)
	if err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	defer overlayDir.Close()
	overlay := &regressionTestOverlayMount{
		candidateDir: candidateDir, overlayDir: overlayDir,
		manifestPath: "/tmp/morde-regression-overlay/overlay.json",
	}

	candidateResult, candidateReceipt, err := h.executeTrustedGoTestConfigured(ctx, request, exactCommand, commandSpec.spec,
		candidateRoot, candidateDir, jailWorkspace, jailCWD, identity.CandidateSnapshotSHA256, nil,
		"pair-candidate-", &candidateInventory, commandSpec.vetOff, commandSpec.countOne, commandSpec.verbose)
	if err != nil {
		return nil, err
	}
	candidateOnly := func() (json.RawMessage, error) {
		candidateAfter, snapshotErr := taskWorkspaceSnapshotSHA256(ctx, candidateRoot)
		if snapshotErr != nil || candidateAfter != identity.CandidateSnapshotSHA256 {
			return nil, ErrInvalidShellRequest
		}
		if candidateReceipt != nil {
			candidateReceipt.WorkspaceSnapshotSHA256After = candidateAfter
		}
		revision := request.WorkspaceCheckpointRevision
		encoded, marshalErr := json.Marshal(shellTaskWorkspaceResult{ExitCode: candidateResult.ExitCode,
			Stdout: candidateResult.Stdout, Stderr: candidateResult.Stderr, StdoutTruncated: candidateResult.StdoutTruncated,
			StderrTruncated: candidateResult.StderrTruncated, TimedOut: candidateResult.TimedOut, TaskID: request.TaskID,
			WorkspaceID: request.WorkspaceID, BindingVersion: request.BindingVersion, WorkspaceViewID: request.WorkspaceViewID,
			WorkspaceCheckpointRevision: &revision, WorkspaceSnapshotSHA256Before: candidateSnapshotBefore,
			WorkspaceSnapshotSHA256After: candidateAfter, CoverageReceipt: candidateReceipt})
		if marshalErr != nil {
			return nil, ErrProcessDomainUnavailable
		}
		return encoded, nil
	}
	if candidateReceipt == nil {
		return candidateOnly()
	}
	baselineResult, baselineReceipt, err := h.executeTrustedGoTestConfigured(ctx, baselineRequest, exactCommand, commandSpec.spec,
		candidateRoot, baselineDir, jailWorkspace, jailCWD, identity.BaselineSnapshotSHA256, overlay,
		"pair-baseline-", &candidateInventory, commandSpec.vetOff, commandSpec.countOne, commandSpec.verbose)
	if err != nil {
		return nil, err
	}
	if baselineReceipt == nil {
		return candidateOnly()
	}
	candidateSnapshotAfter, err := taskWorkspaceSnapshotSHA256(ctx, candidateRoot)
	if err != nil || candidateSnapshotAfter != identity.CandidateSnapshotSHA256 {
		return nil, ErrInvalidShellRequest
	}
	baselineSnapshotAfter, err := taskWorkspaceSnapshotSHA256(ctx, baselineRoot)
	if err != nil || baselineSnapshotAfter != identity.BaselineSnapshotSHA256 {
		return nil, ErrInvalidShellRequest
	}
	if !setRegressionTestPairRunnerPostSnapshots(candidateReceipt, baselineReceipt, candidateSnapshotAfter, baselineSnapshotAfter) ||
		!validRegressionTestPairRunnerReceipt(candidateReceipt, commandSpec.spec, targets[0], candidateDefinitionSHA) ||
		!validRegressionTestPairRunnerReceipt(baselineReceipt, commandSpec.spec, targets[0], candidateDefinitionSHA) ||
		candidateReceipt.TestDefinitionSHA256 != baselineReceipt.TestDefinitionSHA256 ||
		candidateReceipt.EnvironmentSHA256 != baselineReceipt.EnvironmentSHA256 || candidateReceipt.ToolchainSHA256 != baselineReceipt.ToolchainSHA256 ||
		candidateReceipt.ExactCommandSHA256 != baselineReceipt.ExactCommandSHA256 {
		return nil, ErrInvalidShellRequest
	}
	postOverlayBuild, postOverlayOK := buildRegressionTestOverlay(candidateRoot, baselineRoot, candidateInventory, baselineInventory, jailWorkspace)
	if !postOverlayOK || postOverlayBuild.digest != overlayBuild.digest || !sameRegressionOverlayFiles(postOverlayBuild.files, overlayBuild.files) {
		return nil, ErrInvalidShellRequest
	}
	manifestAfter, err := os.ReadFile(overlayManifestHostPath)
	if err != nil || string(manifestAfter) != string(overlayBuild.bytes) {
		return nil, ErrInvalidShellRequest
	}

	revision := request.WorkspaceCheckpointRevision
	encoded, err := json.Marshal(regressionTestPairWorkspaceResult{
		shellTaskWorkspaceResult: shellTaskWorkspaceResult{
			ExitCode: candidateResult.ExitCode, Stdout: candidateResult.Stdout, Stderr: candidateResult.Stderr,
			StdoutTruncated: candidateResult.StdoutTruncated, StderrTruncated: candidateResult.StderrTruncated,
			TimedOut: candidateResult.TimedOut, TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
			BindingVersion: request.BindingVersion, WorkspaceViewID: request.WorkspaceViewID,
			WorkspaceCheckpointRevision: &revision, WorkspaceSnapshotSHA256Before: candidateSnapshotBefore,
			WorkspaceSnapshotSHA256After: candidateSnapshotAfter, CoverageReceipt: candidateReceipt,
		},
		RegressionTestPairReceipt: &regressionTestPairReceipt{
			Version: 1, PairingReceiptSHA256: identity.PairingReceiptSHA256,
			PackageSelector: commandSpec.spec.PackageSelector, TestSelector: commandSpec.spec.TestSelector,
			TargetTestName: testName, TargetTestPath: targetPath, TestDefinitionSHA256: overlayBuild.digest,
			OverlaySHA256: overlayBuild.digest, OverlayFiles: overlayBuild.files,
			BaselineViewID: identity.BaselineViewID, BaselineCheckpointRevision: identity.BaselineCheckpointRevision,
			BaselineSnapshotSHA256: identity.BaselineSnapshotSHA256, BaselineRunner: baselineReceipt,
			CandidateViewID: identity.CandidateViewID, CandidateCheckpointRevision: identity.CandidateCheckpointRevision,
			CandidateSnapshotSHA256: identity.CandidateSnapshotSHA256, CandidateRunner: candidateReceipt,
		},
	})
	if err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	_ = baselineResult // The baseline outcome is represented by its structured runner receipt.
	return encoded, nil
}

func (h *ShellHandler) trustedGoListInventory(ctx context.Context, request contract.ExecuteRequest, stageName string,
	workspaceDir *os.File, jailWorkspace, jailCWD string, overlay *regressionTestOverlayMount, packageSelector string, allowNoTests bool) (goSourceInventory, bool, error) {
	stage, err := h.runTrustedGoStage(ctx, request.OperationID, stageName, []string{"list", "-json", packageSelector},
		workspaceDir, jailWorkspace, jailCWD, overlay)
	if err != nil {
		return goSourceInventory{}, false, err
	}
	if !successfulTrustedGoStage(stage) {
		return goSourceInventory{}, false, nil
	}
	inventory, _, _, ok := parseGoSourceInventoryInternal(stage.stdout.String(), jailWorkspace, jailCWD, allowNoTests)
	return inventory, ok, nil
}

func regressionPairSelectorMatchesOnlyTarget(tests map[string]map[string]bool, selector, target string) bool {
	anchored := selector == "^"+target+"$"
	if !anchored && selector != target {
		return false
	}
	matches := 0
	for _, names := range tests {
		for name := range names {
			if anchored && name == target || !anchored && strings.Contains(name, target) {
				matches++
			}
		}
	}
	return matches == 1
}

// The candidate's selected test must actually be new or changed, rather than
// letting an unrelated edited test file confer authorship on an old test.
func regressionPairTestDeclaration(root *os.Root, inventory goSourceInventory, target string) (string, string, bool, bool) {
	if root == nil || !validGoTestName(target) {
		return "", "", false, false
	}
	var targetPath, targetDigest string
	found := false
	for _, pkg := range inventory.all {
		files := append(append([]string(nil), pkg.testGoFiles...), pkg.xTestGoFiles...)
		for _, name := range files {
			relative := filepath.Join(pkg.relativeDir, name)
			info, ok := regularTaskWorkspaceFile(root, relative)
			if !ok || info.Size() < 0 || info.Size() > 8<<20 {
				return "", "", false, false
			}
			file, err := root.Open(relative)
			if err != nil {
				return "", "", false, false
			}
			contents, readErr := io.ReadAll(io.LimitReader(file, 8<<20+1))
			opened, statErr := file.Stat()
			closeErr := file.Close()
			after, pathOK := regularTaskWorkspaceFile(root, relative)
			if readErr != nil || statErr != nil || closeErr != nil || !pathOK || int64(len(contents)) != info.Size() ||
				!sameTaskWorkspaceManifestStat(info, opened) || !sameTaskWorkspaceManifestStat(info, after) {
				return "", "", false, false
			}
			fileSet := token.NewFileSet()
			parsed, parseErr := parser.ParseFile(fileSet, relative, contents, parser.AllErrors)
			if parseErr != nil {
				return "", "", false, false
			}
			aliases, dotTesting, aliasesOK := goTestingImportAliases(parsed)
			if !aliasesOK {
				return "", "", false, false
			}
			for _, declaration := range parsed.Decls {
				function, ok := declaration.(*ast.FuncDecl)
				if !ok || function.Recv != nil || function.Name == nil || function.Name.Name != target {
					continue
				}
				if found || !validGoTestFunctionSignature(function, "T", aliases, dotTesting) {
					return "", "", false, false
				}
				start, end := fileSet.Position(function.Pos()).Offset, fileSet.Position(function.End()).Offset
				if start < 0 || end <= start || end > len(contents) {
					return "", "", false, false
				}
				digest := sha256.Sum256(contents[start:end])
				targetPath, targetDigest, found = filepath.ToSlash(relative), hex.EncodeToString(digest[:]), true
			}
		}
	}
	return targetPath, targetDigest, found, true
}

func validRegressionTestPairRunnerReceipt(receipt *shellRunnerCoverageReceipt, spec shellGoTestSpec, testID, definitionSHA string) bool {
	return receipt != nil && receipt.Version == 1 && receipt.Runner == "go" && receipt.ScopeMode == "targeted" &&
		receipt.PackageSelector == spec.PackageSelector && receipt.TestSelector == spec.TestSelector &&
		receipt.TestDefinitionSHA256 == definitionSHA && receipt.ParserComplete &&
		validShellSHA256(receipt.WorkspaceSnapshotSHA256Before) &&
		receipt.WorkspaceSnapshotSHA256After == receipt.WorkspaceSnapshotSHA256Before &&
		receipt.DiscoveredTestInventoryCount == 1 && receipt.ExecutedTestInventoryCount == 1 &&
		receipt.DiscoveredTestInventorySHA256 == hashStringInventory([]string{testID}) &&
		receipt.DiscoveredTestInventorySHA256 == receipt.ExecutedTestInventorySHA256 &&
		receipt.PassedTestRootCount+receipt.FailedTestRootCount == 1 && receipt.SkippedTestCount == 0 && receipt.SkippedTestRootCount == 0 &&
		validShellSHA256(receipt.DiscoveredTestInventorySHA256) && validShellSHA256(receipt.EnvironmentSHA256) &&
		validShellSHA256(receipt.ToolchainSHA256) && validShellSHA256(receipt.ExactCommandSHA256)
}

func setRegressionTestPairRunnerPostSnapshots(candidate, baseline *shellRunnerCoverageReceipt, candidateSnapshot, baselineSnapshot string) bool {
	if candidate == nil || baseline == nil || !validShellSHA256(candidateSnapshot) || !validShellSHA256(baselineSnapshot) ||
		candidate.WorkspaceSnapshotSHA256Before != candidateSnapshot || baseline.WorkspaceSnapshotSHA256Before != baselineSnapshot {
		return false
	}
	candidate.WorkspaceSnapshotSHA256After = candidateSnapshot
	baseline.WorkspaceSnapshotSHA256After = baselineSnapshot
	return true
}

func onlyInventoryTestID(inventory goSourceInventory, testName string) string {
	ids := make([]string, 0, len(inventory.all))
	for packagePath := range inventory.testBearing {
		ids = append(ids, packagePath+"\x00"+testName)
	}
	if len(ids) != 1 {
		return ""
	}
	return ids[0]
}

func sameGoTestFileInventory(expected, actual goSourceInventory) bool {
	if len(expected.all) != len(actual.all) || len(expected.testBearing) != len(actual.testBearing) {
		return false
	}
	for importPath, left := range expected.all {
		right, ok := actual.all[importPath]
		if !ok || left.relativeDir != right.relativeDir || !sameStringSet(left.testGoFiles, right.testGoFiles) ||
			!sameStringSet(left.xTestGoFiles, right.xTestGoFiles) {
			return false
		}
	}
	return true
}

func buildRegressionTestOverlay(candidateRoot, baselineRoot *os.Root, candidate, baseline goSourceInventory, jailWorkspace string) (regressionTestOverlayBuild, bool) {
	if candidateRoot == nil || baselineRoot == nil || len(candidate.all) != 1 || len(baseline.all) != 1 ||
		len(candidate.testBearing) != 1 || !filepath.IsAbs(jailWorkspace) ||
		!pathWithinRoot("/home/gem/workspace", jailWorkspace) {
		return regressionTestOverlayBuild{}, false
	}
	var candidatePackage, baselinePackage goPackageInventory
	for _, item := range candidate.all {
		candidatePackage = item
	}
	for _, item := range baseline.all {
		baselinePackage = item
	}
	if candidatePackage.importPath == "" || candidatePackage.importPath != baselinePackage.importPath || candidatePackage.relativeDir != baselinePackage.relativeDir {
		return regressionTestOverlayBuild{}, false
	}
	candidateFiles := make(map[string]string)
	candidateKinds := make(map[string]string)
	for _, item := range []struct {
		kind  string
		files []string
	}{{kind: "test", files: candidatePackage.testGoFiles}, {kind: "xtest", files: candidatePackage.xTestGoFiles}} {
		for _, name := range item.files {
			if !validRegressionTestFilename(name) {
				return regressionTestOverlayBuild{}, false
			}
			if _, duplicate := candidateFiles[name]; duplicate {
				return regressionTestOverlayBuild{}, false
			}
			candidateFiles[name] = filepath.Join(candidatePackage.relativeDir, name)
			candidateKinds[name] = item.kind
		}
	}
	baselineTests := make(map[string]bool)
	for _, name := range append(append([]string(nil), baselinePackage.testGoFiles...), baselinePackage.xTestGoFiles...) {
		if !validRegressionTestFilename(name) {
			return regressionTestOverlayBuild{}, false
		}
		baselineTests[name] = true
	}
	baselineRegular := make(map[string]bool, len(baselinePackage.goFiles))
	for _, name := range baselinePackage.goFiles {
		baselineRegular[filepath.Join(baselinePackage.relativeDir, name)] = true
	}
	manifest := regressionTestOverlayManifest{Replace: make(map[string]string)}
	for name := range baselineTests {
		if _, replaced := candidateFiles[name]; !replaced {
			baseRel := filepath.Join(baselinePackage.relativeDir, name)
			if _, ok := regularTaskWorkspaceFile(baselineRoot, baseRel); !ok {
				return regressionTestOverlayBuild{}, false
			}
			manifest.Replace[filepath.Join(jailWorkspace, baseRel)] = ""
		}
	}
	files := make([]regressionTestOverlayFile, 0, len(candidateFiles))
	var totalBytes int64
	names := make([]string, 0, len(candidateFiles))
	for name := range candidateFiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		relative := candidateFiles[name]
		if !validRegressionTestRelativePath(relative) || baselineRegular[relative] {
			return regressionTestOverlayBuild{}, false
		}
		if baselineTests[name] {
			baselineRel := filepath.Join(baselinePackage.relativeDir, name)
			if _, ok := regularTaskWorkspaceFile(baselineRoot, baselineRel); !ok {
				return regressionTestOverlayBuild{}, false
			}
		} else if !taskWorkspacePathAbsent(baselineRoot, relative) {
			return regressionTestOverlayBuild{}, false
		}
		fileInfo, fileOK := regularTaskWorkspaceFile(candidateRoot, relative)
		if !fileOK || fileInfo.Size() <= 0 || fileInfo.Size() > maxRegressionTestOverlayFileBytes {
			return regressionTestOverlayBuild{}, false
		}
		file, err := candidateRoot.Open(relative)
		if err != nil {
			return regressionTestOverlayBuild{}, false
		}
		openedInfo, statErr := file.Stat()
		if statErr != nil || !sameTaskWorkspaceManifestStat(fileInfo, openedInfo) {
			_ = file.Close()
			return regressionTestOverlayBuild{}, false
		}
		hasher := sha256.New()
		readSize, copyErr := io.CopyN(hasher, file, fileInfo.Size()+1)
		readInfo, readStatErr := file.Stat()
		closeErr := file.Close()
		pathInfo, pathOK := regularTaskWorkspaceFile(candidateRoot, relative)
		if copyErr != nil && !errors.Is(copyErr, io.EOF) || closeErr != nil || readStatErr != nil || !pathOK ||
			readSize != fileInfo.Size() || !sameTaskWorkspaceManifestStat(fileInfo, readInfo) || !sameTaskWorkspaceManifestStat(fileInfo, pathInfo) {
			return regressionTestOverlayBuild{}, false
		}
		totalBytes += readSize
		if totalBytes > maxRegressionTestOverlayBytes {
			return regressionTestOverlayBuild{}, false
		}
		digest := hex.EncodeToString(hasher.Sum(nil))
		kind := candidateKinds[name]
		files = append(files, regressionTestOverlayFile{
			Path: filepath.ToSlash(relative), Package: candidatePackage.importPath, Kind: kind,
			SizeBytes: readSize, Mode: uint32(fileInfo.Mode().Perm()), SHA256: digest,
			Chunks: []regressionTestOverlayChunk{{SHA256: digest, SizeBytes: readSize}},
		})
		baseKey := filepath.Join(jailWorkspace, baselinePackage.relativeDir, name)
		candidateValue := filepath.ToSlash(filepath.Join("/tmp/morde-regression-candidate", relative))
		manifest.Replace[baseKey] = candidateValue
	}
	if len(files) == 0 || len(files) > maxRegressionTestOverlayFiles {
		return regressionTestOverlayBuild{}, false
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	digestFiles := make([]regressionTestOverlayDigestFile, len(files))
	for index, file := range files {
		digestFiles[index] = regressionTestOverlayDigestFile{Path: file.Path, Package: file.Package, Kind: file.Kind,
			SizeBytes: file.SizeBytes, Mode: file.Mode, SHA256: file.SHA256}
	}
	digestJSON, err := json.Marshal(digestFiles)
	if err != nil {
		return regressionTestOverlayBuild{}, false
	}
	digest := sha256.Sum256(digestJSON)
	manifestJSON, err := json.Marshal(manifest)
	if err != nil || len(manifestJSON) > maxRegressionTestOverlayManifestBytes {
		return regressionTestOverlayBuild{}, false
	}
	return regressionTestOverlayBuild{manifest: manifest, files: files, digest: hex.EncodeToString(digest[:]), bytes: manifestJSON}, true
}

func validRegressionTestFilename(value string) bool {
	return value != "" && filepath.Base(value) == value && strings.HasSuffix(value, "_test.go") &&
		!strings.ContainsAny(value, "/\\\x00") && value != "." && value != ".."
}

func validRegressionTestRelativePath(value string) bool {
	clean := filepath.Clean(value)
	return value != "" && !filepath.IsAbs(value) && clean != "." && clean != ".." &&
		!strings.HasPrefix(clean, ".."+string(filepath.Separator)) && !strings.ContainsAny(value, "\\\x00")
}

func regularTaskWorkspaceFile(root *os.Root, relative string) (os.FileInfo, bool) {
	if root == nil || !validRegressionTestRelativePath(relative) {
		return nil, false
	}
	clean := filepath.Clean(relative)
	components := strings.Split(clean, string(filepath.Separator))
	for index := range components {
		current := filepath.Join(components[:index+1]...)
		info, err := root.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, false
		}
		if index < len(components)-1 && !info.IsDir() {
			return nil, false
		}
		if index == len(components)-1 && !info.Mode().IsRegular() {
			return nil, false
		}
		if index == len(components)-1 {
			return info, true
		}
	}
	return nil, false
}

func taskWorkspacePathAbsent(root *os.Root, relative string) bool {
	if root == nil || !validRegressionTestRelativePath(relative) {
		return false
	}
	components := strings.Split(filepath.Clean(relative), string(filepath.Separator))
	for index := range components {
		current := filepath.Join(components[:index+1]...)
		info, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return index == len(components)-1
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || index < len(components)-1 && !info.IsDir() {
			return false
		}
		if index == len(components)-1 {
			return false
		}
	}
	return false
}

func sameRegressionOverlayFiles(left, right []regressionTestOverlayFile) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

func (h *ShellHandler) runTrustedGoStage(ctx context.Context, operationID, stageName string, argv []string,
	workspaceDir *os.File, jailWorkspace, jailCWD string, overlay *regressionTestOverlayMount) (shellGoStageResult, error) {
	stage := newShellGoStageResult(h.outputLimit, maxTrustedGoCaptureBytes)
	if ctx.Err() != nil {
		return stage, ErrShellOperationCancelled
	}
	telemetryMode, err := openTrustedGoTelemetryMode()
	if err != nil {
		return stage, ErrProcessDomainUnavailable
	}
	defer telemetryMode.Close()
	groupPath := h.groupPath(operationID + "-go-" + stageName)
	h.mu.Lock()
	state, exists := h.operations[operationID]
	if !exists || state.phase == operationStopRequested || state.phase == operationStoppedBeforeExecute || state.phase == operationComplete {
		h.mu.Unlock()
		return stage, ErrShellOperationCancelled
	}
	if state.groupPath != "" {
		h.mu.Unlock()
		return stage, ErrProcessDomainUnavailable
	}
	if err := createOperationGroup(groupPath); err != nil {
		h.mu.Unlock()
		return stage, ErrProcessDomainUnavailable
	}
	command := h.goCommandWithRegressionOverlay(argv, workspaceDir, jailWorkspace, jailCWD, overlay, telemetryMode)
	command.Dir = string(filepath.Separator)
	command.Env = []string{"PATH=/usr/bin:/bin"}
	command.Stdout = stage.stdoutWriter()
	command.Stderr = stage.stderrWriter()
	group, err := os.Open(groupPath)
	if err != nil {
		h.mu.Unlock()
		_ = os.Remove(groupPath)
		return stage, ErrProcessDomainUnavailable
	}
	command.SysProcAttr = &syscall.SysProcAttr{Credential: h.credential, UseCgroupFD: true, CgroupFD: int(group.Fd())}
	if err := command.Start(); err != nil {
		_ = group.Close()
		h.mu.Unlock()
		_ = os.Remove(groupPath)
		return stage, ErrProcessDomainUnavailable
	}
	_ = group.Close()
	state.phase = operationRunning
	state.groupPath = groupPath
	h.operations[operationID] = state
	h.mu.Unlock()

	wait := make(chan error, 1)
	go func() { wait <- command.Wait() }()
	var waitErr error
	select {
	case waitErr = <-wait:
	case <-ctx.Done():
		stage.timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		h.killUntilEmpty(groupPath)
		waitErr = <-wait
	}
	if ctx.Err() != nil {
		stage.timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	}
	waitFailure := false
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			stage.exitCode = exitErr.ExitCode()
		} else {
			waitFailure = true
		}
	}
	exitCtx, cancelExit := context.WithTimeout(ctx, maxTrustedGoExitWait)
	empty := !waitFailure && waitForNaturalCgroupExit(exitCtx, filepath.Join(groupPath, "cgroup.events"), h.pollInterval)
	cancelExit()
	stage.clean = empty && ctx.Err() == nil && !waitFailure
	if !stage.clean {
		h.killUntilEmpty(groupPath)
	} else {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), maxStopCleanup)
		cleanupErr := h.killAndWait(cleanupCtx, groupPath)
		cancel()
		if cleanupErr != nil {
			stage.clean = false
			h.killUntilEmpty(groupPath)
		}
	}
	stage.stdoutTruncated = stage.stdout.truncated
	stage.stderrTruncated = stage.stderr.truncated
	h.mu.Lock()
	state = h.operations[operationID]
	if state.phase != operationRunning {
		stage.clean = false
	}
	if state.groupPath == groupPath {
		state.groupPath = ""
		h.operations[operationID] = state
	}
	h.mu.Unlock()
	if waitFailure {
		return stage, ErrProcessDomainUnavailable
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		stage.timedOut = true
	}
	if ctx.Err() != nil && !stage.timedOut {
		return stage, ErrShellOperationCancelled
	}
	return stage, nil
}

// A Go subprocess may close its output and exit just after the Go command.
// Only an observed empty cgroup permits evidence. A timeout or read error
// falls back to kill-and-cleanup and never yields a clean receipt.
func waitForNaturalCgroupExit(ctx context.Context, eventsPath string, interval time.Duration) bool {
	if interval <= 0 || interval > 25*time.Millisecond {
		interval = 25 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return false
		}
		populated, err := cgroupPopulated(eventsPath)
		if err != nil {
			return false
		}
		if !populated {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func openTrustedGoTelemetryMode() (*os.File, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	_, writeErr := io.WriteString(writer, trustedGoTelemetryMode)
	closeErr := writer.Close()
	if writeErr != nil || closeErr != nil {
		_ = reader.Close()
		return nil, ErrProcessDomainUnavailable
	}
	return reader, nil
}

func (h *ShellHandler) groupPath(operationID string) string {
	digest := sha256.Sum256([]byte(operationID))
	return filepath.Join(h.basePath, "op-"+hex.EncodeToString(digest[:]))
}

func (h *ShellHandler) beginOperation(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, exists := h.operations[id]; exists {
		if existing.phase == operationStoppedBeforeExecute {
			// Consume the transient stop tombstone but retain the seen ID so a
			// replay cannot start the same operation later.
			h.operations[id] = operationRecord{phase: operationComplete}
			return ErrShellOperationCancelled
		}
		return runtimecore.ErrOperationConflict
	}
	if len(h.operations) >= maxTrackedOperations {
		// Evicting an ID would allow a direct handler replay. Refuse unseen work
		// once the bounded replay-protection ledger is full.
		return ErrProcessDomainUnavailable
	}
	h.operations[id] = operationRecord{phase: operationPreparing}
	return nil
}

func (h *ShellHandler) completeOperation(id string) {
	h.mu.Lock()
	if _, exists := h.operations[id]; exists {
		h.operations[id] = operationRecord{phase: operationComplete}
	}
	h.mu.Unlock()
}

// operationMayStartLocked is checked while the same mutex protects Stop's
// transition to operationStopRequested, making the launch/stop race atomic.
func (h *ShellHandler) operationMayStartLocked(id string) bool {
	state, exists := h.operations[id]
	return exists && state.phase == operationPreparing
}

// A completed preflight has no running cgroup. Do not undo a concurrent stop
// while restoring the original command's launch state.
func (h *ShellHandler) prepareAfterRegressionPairPreflight(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, exists := h.operations[id]
	if !exists || state.groupPath != "" || (state.phase != operationPreparing && state.phase != operationRunning) {
		return false
	}
	state.phase = operationPreparing
	h.operations[id] = state
	return true
}

func (h *ShellHandler) requestStop(id string) (string, bool) {
	groupPath := h.groupPath(id)
	h.mu.Lock()
	defer h.mu.Unlock()
	state, exists := h.operations[id]
	if !exists {
		if len(h.operations) >= maxTrackedOperations {
			return groupPath, false
		}
		// Keeping this bounded tombstone closes the Stop-before-Execute race.
		h.operations[id] = operationRecord{phase: operationStoppedBeforeExecute}
		return groupPath, true
	}
	switch state.phase {
	case operationPreparing:
		state.phase = operationStopRequested
	case operationRunning, operationStopRequested:
		state.phase = operationStopRequested
		if state.groupPath != "" {
			groupPath = state.groupPath
		}
	case operationStoppedBeforeExecute, operationComplete:
		// A repeated stop is idempotent. Verification below still checks the
		// canonical operation cgroup before reporting success.
	default:
		return groupPath, false
	}
	h.operations[id] = state
	return groupPath, true
}

func shellResultIfTimedOut(ctx context.Context) (json.RawMessage, error) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, ErrShellOperationCancelled
	}
	result, err := json.Marshal(shellResult{ExitCode: -1, TimedOut: true})
	if err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	return result, nil
}

func (h *ShellHandler) probe() error {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	hexRandom := hex.EncodeToString(random[:])
	workspaceID := "w" + hexRandom[:7]
	siblingID := "w" + hexRandom[7:14]
	workspacePath := filepath.Join(h.workDir, workspaceID)
	siblingRoot := filepath.Join(h.workDir, siblingID)
	if err := h.workspaceRoot.Mkdir(workspaceID, 0o700); err != nil {
		return err
	}
	defer h.workspaceRoot.RemoveAll(workspaceID)
	workspaceRoot, err := h.ensureWorkspaceDirectory(workspaceID)
	if err != nil {
		return err
	}
	defer workspaceRoot.Close()
	workspaceDir, err := workspaceRoot.Open(".")
	if err != nil {
		return err
	}
	defer workspaceDir.Close()
	if err := h.workspaceRoot.Mkdir(siblingID, 0o700); err != nil {
		return err
	}
	defer h.workspaceRoot.RemoveAll(siblingID)
	if err := os.Chown(siblingRoot, int(h.credential.Uid), int(h.credential.Gid)); err != nil {
		return err
	}
	if err := writeProbeFile(filepath.Join(workspacePath, "marker"), "workspace-visible", h.credential); err != nil {
		return err
	}
	siblingSecret := filepath.Join(siblingRoot, "secret")
	if err := writeProbeFile(siblingSecret, "sibling-secret", h.credential); err != nil {
		return err
	}
	if err := os.Symlink(siblingSecret, filepath.Join(workspacePath, "escape")); err != nil {
		return err
	}

	groupPath := filepath.Join(h.basePath, "probe-"+hexRandom)
	if err := createOperationGroup(groupPath); err != nil {
		return err
	}
	cleaned := false
	defer func() {
		if !cleaned {
			h.killUntilEmpty(groupPath)
		}
	}()
	group, err := os.Open(groupPath)
	if err != nil {
		return err
	}
	jailWorkspace := filepath.Join("/home/gem/workspace", workspaceID)
	jailSiblingSecret := filepath.Join("/home/gem/workspace", siblingID, "secret")
	script := `set -eu
test "$EUID" -eq "$1"
test "$(cat marker)" = workspace-visible
test -w .
test ! -r "../$2/secret"
test ! -r "$3"
if cat escape >/dev/null 2>&1; then exit 81; fi
test ! -e /run/morde-runtime/credential
test ! -e /var/lib/morde-runtime
test ! -e /root
if touch /usr/.morde-shell-probe-write >/dev/null 2>&1; then rm -f /usr/.morde-shell-probe-write; exit 82; fi
"$4" "$5" 30 >/dev/null 2>&1 &
echo ready`
	command := h.command(shellArguments{Command: script}, workspaceDir, jailWorkspace, jailWorkspace)
	command.Args = append(command.Args, "morde-shell-probe", strconv.FormatUint(uint64(h.credential.Uid), 10), siblingID, jailSiblingSecret, h.setsidPath, "/bin/sleep")
	command.Dir = string(filepath.Separator)
	command.Env = []string{"PATH=/usr/bin:/bin"}
	command.Stderr = io.Discard
	command.SysProcAttr = &syscall.SysProcAttr{Credential: h.credential, UseCgroupFD: true, CgroupFD: int(group.Fd())}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = group.Close()
		return err
	}
	if err := command.Start(); err != nil {
		_ = group.Close()
		return err
	}
	_ = group.Close()
	wait := make(chan error, 1)
	go func() { wait <- command.Wait() }()
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err == nil && line != "ready\n" {
			err = ErrProcessDomainUnavailable
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			return err
		}
	case err := <-wait:
		if err == nil {
			return ErrProcessDomainUnavailable
		}
		return err
	case <-time.After(time.Second):
		return ErrProcessDomainUnavailable
	}
	deadline := time.Now().Add(time.Second)
	for {
		populated, err := cgroupPopulated(filepath.Join(groupPath, "cgroup.events"))
		if err != nil {
			return err
		}
		if populated {
			break
		}
		if time.Now().After(deadline) {
			return ErrProcessDomainUnavailable
		}
		select {
		case err := <-wait:
			if err == nil {
				return ErrProcessDomainUnavailable
			}
			return err
		case <-time.After(h.pollInterval):
		}
	}
	probeContext, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	err = h.killAndWait(probeContext, groupPath)
	cancel()
	if err != nil {
		return err
	}
	cleaned = true
	select {
	case err := <-wait:
		if err != nil && !wasKilledBySIGKILL(err) {
			return ErrProcessDomainUnavailable
		}
	case <-time.After(time.Second):
		_ = command.Process.Kill()
		return ErrProcessDomainUnavailable
	}
	return nil
}

func wasKilledBySIGKILL(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGKILL
}

func writeProbeFile(path, content string, credential *syscall.Credential) error {
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chown(path, int(credential.Uid), int(credential.Gid))
}

func (h *ShellHandler) killUntilEmpty(groupPath string) {
	// This retry has no deadline only on Execute's completion path (and during
	// startup probe cleanup): ActionHandler requires Execute to wait until the
	// entire cgroup is empty, while startup refuses to return a handler unless
	// the probe finishes. Stop does not call this helper; it has a fixed cleanup
	// deadline and returns Pending without asserting VerifiedStopped on failure.
	for {
		if err := h.killAndWait(context.Background(), groupPath); err == nil {
			return
		}
		time.Sleep(h.pollInterval)
	}
}

func (h *ShellHandler) killAndWait(ctx context.Context, groupPath string) error {
	for {
		if err := cgroupMountStillAvailable(h.basePath); err != nil {
			return ErrProcessDomainUnavailable
		}
		info, err := os.Lstat(groupPath)
		if errors.Is(err, os.ErrNotExist) {
			// A cgroup can only be removed when its process population is empty.
			return nil
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return ErrProcessDomainUnavailable
		}
		populated, err := cgroupPopulated(filepath.Join(groupPath, "cgroup.events"))
		if err != nil {
			return ErrProcessDomainUnavailable
		}
		if !populated {
			// Removal is cleanup only. The kernel's populated=0 receipt already
			// proves there are no members in this operation domain.
			_ = os.Remove(groupPath)
			return nil
		}
		if err := writeCgroupFile(filepath.Join(groupPath, "cgroup.kill"), "1"); err != nil {
			return ErrProcessDomainUnavailable
		}
		select {
		case <-ctx.Done():
			return ErrProcessDomainUnavailable
		case <-time.After(h.pollInterval):
		}
	}
}

func makeTrustedCgroupDir(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrProcessDomainUnavailable
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return ErrProcessDomainUnavailable
	}
	if _, err := os.Stat(filepath.Join(path, "cgroup.events")); err != nil {
		return err
	}
	return nil
}

func enableResourceControllers(base string) error {
	if _, err := os.Stat(filepath.Join(base, "cgroup.procs")); err != nil {
		return err
	}
	controllers, err := os.ReadFile(filepath.Join(base, "cgroup.controllers"))
	if err != nil {
		return err
	}
	available := make(map[string]bool)
	for _, name := range strings.Fields(string(controllers)) {
		available[name] = true
	}
	for _, name := range []string{"cpu", "memory", "pids"} {
		if !available[name] {
			return ErrProcessDomainUnavailable
		}
	}
	procs, err := os.ReadFile(filepath.Join(base, "cgroup.procs"))
	if err != nil || strings.TrimSpace(string(procs)) != "" {
		return ErrProcessDomainUnavailable
	}
	if err := writeCgroupFile(filepath.Join(base, "cgroup.subtree_control"), "+cpu +memory +pids"); err != nil {
		return err
	}
	return nil
}

func createOperationGroup(path string) error {
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	for _, name := range []string{"cpu.max", "memory.max", "pids.max", "cgroup.events", "cgroup.kill", "cgroup.procs"} {
		file := filepath.Join(path, name)
		info, err := os.Stat(file)
		if err != nil {
			_ = os.Remove(path)
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 {
			_ = os.Remove(path)
			return ErrProcessDomainUnavailable
		}
	}
	populated, err := cgroupPopulated(filepath.Join(path, "cgroup.events"))
	if err != nil || populated {
		_ = os.Remove(path)
		return ErrProcessDomainUnavailable
	}
	if err := writeCgroupFile(filepath.Join(path, "cpu.max"), cpuQuota); err != nil {
		_ = os.Remove(path)
		return err
	}
	if err := writeCgroupFile(filepath.Join(path, "memory.max"), strconv.Itoa(maxMemoryPerAction)); err != nil {
		_ = os.Remove(path)
		return err
	}
	if err := writeCgroupFile(filepath.Join(path, "pids.max"), strconv.Itoa(maxPIDsPerAction)); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func cgroupPopulated(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "populated" {
			switch fields[1] {
			case "0":
				return false, nil
			case "1":
				return true, nil
			default:
				return false, ErrProcessDomainUnavailable
			}
		}
	}
	return false, ErrProcessDomainUnavailable
}

func writeCgroupFile(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(file, value)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func cgroupMountStillAvailable(base string) error {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(base, &fs); err != nil || uint64(fs.Type) != cgroup2SuperMagic {
		return ErrProcessDomainUnavailable
	}
	return nil
}

func findTrustedSetpriv() (string, error) {
	return findTrustedExecutable([]string{"/usr/bin/setpriv", "/bin/setpriv"})
}

func findTrustedBubblewrap() (string, error) {
	for _, candidate := range []string{"/usr/bin/bwrap", "/bin/bwrap"} {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Mode()&os.ModeSetgid != 0 {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok && stat.Uid == 0 {
			// Bubblewrap's root-owned setuid installation is trusted to create
			// namespaces when unprivileged user namespaces are unavailable. Its
			// flags and effects are still proved by the startup probe.
			return resolved, nil
		}
	}
	return "", ErrProcessDomainUnavailable
}

func bubblewrapBaseArguments() ([]string, error) {
	args := []string{
		"--die-with-parent", "--new-session",
		"--unshare-user", "--unshare-ipc", "--unshare-pid", "--unshare-net", "--unshare-uts",
		"--disable-userns", "--cap-drop", "ALL",
	}
	for _, path := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64"} {
		var err error
		args, err = appendBubblewrapReadonlySystemPath(args, path, path, path != "/sbin" && path != "/lib64")
		if err != nil {
			return nil, err
		}
	}
	args = append(args, "--dir", "/etc")
	for _, path := range []struct {
		path     string
		required bool
	}{
		{path: "/etc/passwd", required: true},
		{path: "/etc/group", required: true},
		{path: "/etc/nsswitch.conf", required: true},
		{path: "/etc/ld.so.cache"},
	} {
		info, err := os.Stat(path.path)
		if errors.Is(err, os.ErrNotExist) && !path.required {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return nil, ErrProcessDomainUnavailable
		}
		args = append(args, "--ro-bind", path.path, path.path)
	}
	return args, nil
}

func appendBubblewrapReadonlySystemPath(args []string, source, destination string, required bool) ([]string, error) {
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) && !required {
		return args, nil
	}
	if err != nil {
		return nil, ErrProcessDomainUnavailable
	}
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil || resolved == string(filepath.Separator) {
		return nil, ErrProcessDomainUnavailable
	}
	resolvedInfo, err := os.Stat(resolved)
	if err != nil || !resolvedInfo.IsDir() {
		return nil, ErrProcessDomainUnavailable
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.Rel(string(filepath.Separator), resolved)
		if err != nil || target == "." || target == ".." || strings.HasPrefix(target, ".."+string(filepath.Separator)) {
			return nil, ErrProcessDomainUnavailable
		}
		return append(args, "--symlink", filepath.ToSlash(target), destination), nil
	}
	return append(args, "--ro-bind", resolved, destination), nil
}

func findTrustedExecutable(candidates []string) (string, error) {
	for _, candidate := range candidates {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok && stat.Uid == 0 {
			return resolved, nil
		}
	}
	return "", ErrProcessDomainUnavailable
}

func gemCredential() (*syscall.Credential, string, error) {
	account, err := user.Lookup("gem")
	if err != nil {
		return nil, "", err
	}
	credential, err := gemCredentialFromIDs(account.Uid, account.Gid)
	if err != nil {
		return nil, "", err
	}
	return credential, account.HomeDir, nil
}

func gemCredentialFromIDs(uidText, gidText string) (*syscall.Credential, error) {
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil || uid == 0 {
		return nil, ErrProcessDomainUnavailable
	}
	gid, err := strconv.ParseUint(gidText, 10, 32)
	if err != nil || gid == 0 {
		return nil, ErrProcessDomainUnavailable
	}
	// A non-nil empty Groups slice makes os/exec call setgroups([]), clearing
	// inherited supplementary groups. NoSetGroups stays false, so lack of
	// permission to clear them makes Start fail closed.
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: make([]uint32, 0)}, nil
}

func shellEnvironment(cwd string) []string {
	return []string{
		"HOME=/home/gem", "USER=gem", "LOGNAME=gem", "SHELL=/bin/bash",
		"PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin",
		"LANG=C.UTF-8", "TERM=xterm-256color", "PWD=" + cwd,
	}
}

var _ runtimecore.ActionHandler = (*ShellHandler)(nil)
