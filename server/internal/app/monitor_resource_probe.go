package app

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
	"strings"
	"time"
	"unicode/utf16"

	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/workspace"
)

const (
	defaultMonitorResourceFileBytes int64 = 1 << 20
	maxMonitorResourceFileBytes     int64 = 4 << 20
	monitorWebReadPageChars               = cloudDSHBuiltinWebReadMaxChars
	monitorWebReadMaxPages                = 12
	monitorWebReadTimeout                 = 20 * time.Second
)

// MonitorResourceHostReader and MonitorResourceWorkspaceReader are owner-bound
// Portal read ports. Implementations must enforce the supplied principal.
type MonitorResourceHostReader interface {
	Get(context.Context, identity.Principal, string) (host.Host, error)
}

type MonitorResourceWorkspaceReader interface {
	GetWorkspace(context.Context, identity.Principal, string) (workspace.Workspace, error)
}

// MonitorResourceWorkspaceDirectory exposes only the existing safe Workspace
// current-directory reads needed by the probe. Production uses the
// workspacecurrent store, which rejects symlinks and path escape.
type MonitorResourceWorkspaceDirectory interface {
	ReadDirectory(string, string, string) ([]workspace.DirectoryEntry, error)
	OpenRegularFile(string, string, string) (*os.File, os.FileInfo, error)
}

// MonitorWebPageReader must use the fixed public-web reader configured by the
// server. Implementations must reject private/internal destinations and
// redirects, bound each response to maxChars, and never follow model-supplied
// resource links.
type MonitorWebPageReader interface {
	ReadPage(context.Context, string, int, int) (string, error)
}

type MonitorResourceProbeOptions struct {
	Hosts            MonitorResourceHostReader
	Workspaces       MonitorResourceWorkspaceReader
	CurrentDirectory MonitorResourceWorkspaceDirectory
	WebReader        MonitorWebPageReader
	MaxFileBytes     int64
}

// MonitorResourceProbe reads deterministic resource state without calling a
// model. It never performs network requests and never persists file contents.
type MonitorResourceProbe struct {
	hosts        MonitorResourceHostReader
	workspaces   MonitorResourceWorkspaceReader
	current      MonitorResourceWorkspaceDirectory
	webReader    MonitorWebPageReader
	maxFileBytes int64
}

func NewMonitorResourceProbe(options MonitorResourceProbeOptions) (*MonitorResourceProbe, error) {
	if options.Hosts == nil || options.Workspaces == nil || options.CurrentDirectory == nil {
		return nil, errors.New("monitor resource probe requires owner-scoped Host, Workspace, and directory readers")
	}
	if options.MaxFileBytes == 0 {
		options.MaxFileBytes = defaultMonitorResourceFileBytes
	}
	if options.MaxFileBytes < 1 || options.MaxFileBytes > maxMonitorResourceFileBytes {
		return nil, errors.New("monitor resource file limit is outside the supported range")
	}
	return &MonitorResourceProbe{
		hosts: options.Hosts, workspaces: options.Workspaces, current: options.CurrentDirectory,
		webReader: options.WebReader, maxFileBytes: options.MaxFileBytes,
	}, nil
}

// Check returns bounded evidence codes only. Missing paths count as absent only
// after the Workspace root is confirmed readable both before and after lookup.
func (probe *MonitorResourceProbe) Check(ctx context.Context, ownerID string, condition monitor.Condition,
	expiresAt, checkedAt time.Time) (monitor.Observation, error) {
	return probe.CheckWithBaseline(ctx, ownerID, condition, expiresAt, checkedAt, false)
}

// CaptureFileBaseline reads an existing Workspace file under the supplied
// owner's current Portal authorization and returns only its server-computed
// digest. The request's Baseline field is intentionally ignored.
func (probe *MonitorResourceProbe) CaptureFileBaseline(ctx context.Context, ownerID string,
	condition monitor.FileCondition) (monitor.FileBaseline, error) {
	if ctx == nil || !domain.ValidUserID(ownerID) || condition.Root.Validate() != nil ||
		workspace.ValidateRelativePath(condition.Path) != nil ||
		(condition.Predicate != monitor.FileAppears && condition.Predicate != monitor.FileDisappears && condition.Predicate != monitor.FileChanges) {
		return monitor.FileBaseline{}, domain.InvalidArgument("file_baseline", "Workspace file baseline request is invalid")
	}
	if probe == nil || probe.workspaces == nil || probe.current == nil {
		return monitor.FileBaseline{}, domain.NewError(domain.CodeUnsupported, "Workspace file baseline capture is unavailable")
	}
	if condition.Root.Kind != monitor.ResourceWorkspace {
		return monitor.FileBaseline{}, domain.NewError(domain.CodeUnsupported, "only Workspace file baselines are supported")
	}
	principal := monitorOwnerSessionPrincipal(ownerID)
	value, err := probe.workspaces.GetWorkspace(ctx, principal, condition.Root.ID)
	if err != nil {
		return monitor.FileBaseline{}, err
	}
	if value.ID != condition.Root.ID || value.OwnerID != ownerID || value.State != workspace.StateReady || value.DeletedAt != nil {
		return monitor.FileBaseline{}, domain.NewError(domain.CodeNotFound, "Workspace not found")
	}
	if _, err := probe.current.ReadDirectory(ownerID, value.ID, ""); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return monitor.FileBaseline{}, ctxErr
		}
		return monitor.FileBaseline{}, domain.NewError(domain.CodeWorkspaceUnavailable, "Workspace root is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return monitor.FileBaseline{}, err
	}
	file, openedInfo, err := probe.current.OpenRegularFile(ownerID, value.ID, condition.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, rootErr := probe.current.ReadDirectory(ownerID, value.ID, ""); rootErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return monitor.FileBaseline{}, ctxErr
				}
				return monitor.FileBaseline{}, domain.NewError(domain.CodeWorkspaceUnavailable, "Workspace root is unavailable")
			}
			return monitor.FileBaseline{}, domain.NewError(domain.CodeNotFound, "Workspace file not found")
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return monitor.FileBaseline{}, ctxErr
		}
		return monitor.FileBaseline{}, domain.NewError(domain.CodeWorkspaceUnavailable, "Workspace file cannot be read safely")
	}
	if file == nil || openedInfo == nil {
		if file != nil {
			_ = file.Close()
		}
		return monitor.FileBaseline{}, domain.NewError(domain.CodeWorkspaceUnavailable, "Workspace file identity is unavailable")
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	beforeInfo, err := file.Stat()
	if err != nil {
		return monitor.FileBaseline{}, domain.NewError(domain.CodeWorkspaceUnavailable, "Workspace file metadata is unavailable")
	}
	if !monitorResourceFileMetadataEqual(openedInfo, beforeInfo) || !beforeInfo.Mode().IsRegular() ||
		beforeInfo.Size() < 0 || beforeInfo.Size() > probe.maxFileBytes {
		return monitor.FileBaseline{}, domain.NewError(domain.CodeWorkspaceUnavailable, "Workspace file is not stable or exceeds the read limit")
	}
	content, readErr := io.ReadAll(io.LimitReader(file, probe.maxFileBytes+1))
	afterInfo, statErr := file.Stat()
	closeErr := file.Close()
	closed = true
	if err := ctx.Err(); err != nil {
		return monitor.FileBaseline{}, err
	}
	if readErr != nil || statErr != nil || closeErr != nil || len(content) > int(probe.maxFileBytes) ||
		int64(len(content)) != beforeInfo.Size() || !monitorResourceFileMetadataEqual(beforeInfo, afterInfo) {
		return monitor.FileBaseline{}, domain.NewError(domain.CodeWorkspaceUnavailable, "Workspace file changed or could not be read completely")
	}
	digest := sha256.Sum256(content)
	return monitor.FileBaseline{Exists: true, SHA256Hex: hex.EncodeToString(digest[:]), ServerObserved: true}, nil
}

// CheckWithBaseline lets the worker carry forward only a prior server-side
// observation code. Client-provided digests are not treated as an observed
// baseline until this probe reads the file and confirms the digest.
func (probe *MonitorResourceProbe) CheckWithBaseline(ctx context.Context, ownerID string, condition monitor.Condition,
	expiresAt, checkedAt time.Time, baselineConfirmed bool) (monitor.Observation, error) {
	started := time.Now()
	if ctx == nil || !domain.ValidUserID(ownerID) || expiresAt.IsZero() || checkedAt.IsZero() {
		return monitor.Observation{}, domain.InvalidArgument("monitor_probe", "resource probe request is invalid")
	}
	if probe == nil {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "resource_probe_unavailable", "", checkedAt, started), nil
	}
	if !checkedAt.Before(expiresAt) {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "expired", "", checkedAt, started), nil
	}
	if condition.Kind == monitor.ConditionFile && condition.File != nil &&
		(condition.File.Predicate == monitor.FileDisappears || condition.File.Predicate == monitor.FileChanges) &&
		(condition.File.Baseline == nil || !condition.File.Baseline.Exists) {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "baseline_missing", "", checkedAt, started), nil
	}
	if err := condition.Validate(); err != nil {
		return monitor.Observation{}, domain.InvalidArgument("condition", "monitor resource condition is invalid")
	}
	if err := ctx.Err(); err != nil {
		return monitor.Observation{}, err
	}

	switch condition.Kind {
	case monitor.ConditionFile:
		return probe.checkFile(ctx, ownerID, *condition.File, checkedAt, started, baselineConfirmed)
	case monitor.ConditionProcess:
		return probe.checkProcess(ctx, ownerID, *condition.Process, checkedAt, started)
	case monitor.ConditionWeb:
		return probe.checkWeb(ctx, *condition.Web, checkedAt, started)
	default:
		return monitorResourceObservation(monitor.OutcomeUncheckable, "condition_unsupported", "", checkedAt, started), nil
	}
}

func (probe *MonitorResourceProbe) checkWeb(ctx context.Context, condition monitor.WebCondition,
	checkedAt, started time.Time) (monitor.Observation, error) {
	if probe.webReader == nil {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "web_probe_unavailable", "", checkedAt, started), nil
	}
	// Validate the URL through the same policy boundary used by the built-in
	// public web reader (HTTPS only; credential-bearing URLs are rejected).
	urlArguments, err := json.Marshal(map[string]string{"url": condition.URL})
	if err != nil {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "web_url_rejected", "", checkedAt, started), nil
	}
	arguments, _, err := builtinSearchArguments(cloudDSHWebReadToolName, string(urlArguments))
	if err != nil || len(arguments) == 0 {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "web_url_rejected", "", checkedAt, started), nil
	}
	readCtx, cancel := context.WithTimeout(ctx, monitorWebReadTimeout)
	defer cancel()

	content := make([]byte, 0, monitorWebReadPageChars*monitorWebReadMaxPages)
	offset := 0
	complete := false
	for pageIndex := 0; pageIndex < monitorWebReadMaxPages; pageIndex++ {
		if err := readCtx.Err(); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return monitor.Observation{}, ctxErr
			}
			return monitorResourceObservation(monitor.OutcomeUncheckable, "web_read_timeout", "", checkedAt, started), nil
		}
		page, readErr := probe.webReader.ReadPage(readCtx, condition.URL, offset, monitorWebReadPageChars)
		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return monitor.Observation{}, ctxErr
			}
			if errors.Is(readErr, context.DeadlineExceeded) {
				return monitorResourceObservation(monitor.OutcomeUncheckable, "web_read_timeout", "", checkedAt, started), nil
			}
			return monitorResourceObservation(monitor.OutcomeUncheckable, "web_read_failed", "", checkedAt, started), nil
		}
		pageLength := len(utf16.Encode([]rune(page)))
		if pageLength > monitorWebReadPageChars {
			return monitorResourceObservation(monitor.OutcomeUncheckable, "web_read_invalid", "", checkedAt, started), nil
		}
		content = append(content, page...)
		found := strings.Contains(string(content), condition.Text)
		if found {
			if condition.Predicate == monitor.WebContains {
				return monitorResourceObservation(monitor.OutcomeSatisfied, "web_text_found", "present", checkedAt, started), nil
			}
			return monitorResourceObservation(monitor.OutcomeUnsatisfied, "web_text_found", "present", checkedAt, started), nil
		}
		if pageLength < monitorWebReadPageChars {
			complete = true
			break
		}
		offset += pageLength
	}
	if !complete {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "web_content_truncated", "", checkedAt, started), nil
	}
	if condition.Predicate == monitor.WebNotContains {
		return monitorResourceObservation(monitor.OutcomeSatisfied, "web_text_absent", "absent", checkedAt, started), nil
	}
	return monitorResourceObservation(monitor.OutcomeUnsatisfied, "web_text_absent", "absent", checkedAt, started), nil
}

func (probe *MonitorResourceProbe) checkFile(ctx context.Context, ownerID string, condition monitor.FileCondition,
	checkedAt, started time.Time, baselineConfirmed bool) (monitor.Observation, error) {
	principal := monitorOwnerSessionPrincipal(ownerID)
	switch condition.Root.Kind {
	case monitor.ResourceWorkspace:
		value, err := probe.workspaces.GetWorkspace(ctx, principal, condition.Root.ID)
		if err != nil {
			return monitorResourceTargetReadFailure(ctx, err, checkedAt, started)
		}
		if value.ID != condition.Root.ID || value.OwnerID != ownerID || value.State != workspace.StateReady || value.DeletedAt != nil {
			return monitorResourceObservation(monitor.OutcomeUncheckable, "target_unavailable", "", checkedAt, started), nil
		}
		return probe.checkWorkspaceFile(ctx, ownerID, value.ID, condition, checkedAt, started, baselineConfirmed)
	case monitor.ResourceHost:
		value, err := probe.hosts.Get(ctx, principal, condition.Root.ID)
		if err != nil {
			return monitorResourceTargetReadFailure(ctx, err, checkedAt, started)
		}
		if value.ID != condition.Root.ID || value.OwnerID != ownerID || value.State != host.StateRunning || value.DeletedAt != nil {
			return monitorResourceObservation(monitor.OutcomeUncheckable, "target_unavailable", "", checkedAt, started), nil
		}
		// Host authorization exists, but no owner-scoped Host filesystem reader
		// is currently available. Do not reinterpret a Workspace root as a Host root.
		return monitorResourceObservation(monitor.OutcomeUncheckable, "host_file_root_unavailable", "", checkedAt, started), nil
	default:
		return monitorResourceObservation(monitor.OutcomeUncheckable, "target_kind_unsupported", "", checkedAt, started), nil
	}
}

func (probe *MonitorResourceProbe) checkWorkspaceFile(ctx context.Context, ownerID, workspaceID string,
	condition monitor.FileCondition, checkedAt, started time.Time, baselineConfirmed bool) (monitor.Observation, error) {
	if _, err := probe.current.ReadDirectory(ownerID, workspaceID, ""); err != nil {
		if err := ctx.Err(); err != nil {
			return monitor.Observation{}, err
		}
		return monitorResourceObservation(monitor.OutcomeUncheckable, "root_unavailable", "", checkedAt, started), nil
	}
	if err := ctx.Err(); err != nil {
		return monitor.Observation{}, err
	}

	file, initialInfo, err := probe.current.OpenRegularFile(ownerID, workspaceID, condition.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// A root that vanished after the first check is unavailable, not an
			// absent target. Revalidate it before deriving absence.
			if _, rootErr := probe.current.ReadDirectory(ownerID, workspaceID, ""); rootErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return monitor.Observation{}, ctxErr
				}
				return monitorResourceObservation(monitor.OutcomeUncheckable, "root_unavailable", "", checkedAt, started), nil
			}
			return monitorResourceFileAbsent(condition, checkedAt, started, baselineConfirmed), nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return monitor.Observation{}, ctxErr
		}
		return monitorResourceObservation(monitor.OutcomeUncheckable, "file_unavailable", "", checkedAt, started), nil
	}
	if file == nil || initialInfo == nil {
		if file != nil {
			_ = file.Close()
		}
		return monitorResourceObservation(monitor.OutcomeUncheckable, "file_identity_unavailable", "", checkedAt, started), nil
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	if !initialInfo.Mode().IsRegular() {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "file_identity_unavailable", "", checkedAt, started), nil
	}
	if initialInfo.Size() < 0 || initialInfo.Size() > probe.maxFileBytes {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "file_too_large", "", checkedAt, started), nil
	}

	content, readErr := io.ReadAll(io.LimitReader(file, probe.maxFileBytes+1))
	afterInfo, statErr := file.Stat()
	closeErr := file.Close()
	closed = true
	if readErr != nil || statErr != nil || closeErr != nil {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "file_read_failed", "", checkedAt, started), nil
	}
	if len(content) > int(probe.maxFileBytes) || !afterInfo.Mode().IsRegular() || !os.SameFile(initialInfo, afterInfo) ||
		afterInfo.Size() != initialInfo.Size() || !afterInfo.ModTime().Equal(initialInfo.ModTime()) || int64(len(content)) != initialInfo.Size() {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "file_changed_during_read", "", checkedAt, started), nil
	}
	if err := ctx.Err(); err != nil {
		return monitor.Observation{}, err
	}
	digest := sha256.Sum256(content)
	return monitorResourceFilePresent(condition, hex.EncodeToString(digest[:]), checkedAt, started, baselineConfirmed), nil
}

func monitorResourceFileAbsent(condition monitor.FileCondition, checkedAt, started time.Time,
	baselineConfirmed bool) monitor.Observation {
	switch condition.Predicate {
	case monitor.FileAppears:
		return monitorResourceObservation(monitor.OutcomeUnsatisfied, "file_absent", "absent", checkedAt, started)
	case monitor.FileDisappears:
		if !baselineConfirmed {
			return monitorResourceObservation(monitor.OutcomeUncheckable, "baseline_unconfirmed", "absent", checkedAt, started)
		}
		return monitorResourceObservation(monitor.OutcomeSatisfied, "file_disappeared", "absent", checkedAt, started)
	case monitor.FileChanges:
		// Absence is not a content comparison; callers that want disappearance
		// should select that predicate explicitly.
		return monitorResourceObservation(monitor.OutcomeUncheckable, "file_absent", "absent", checkedAt, started)
	default:
		return monitorResourceObservation(monitor.OutcomeUncheckable, "predicate_unsupported", "", checkedAt, started)
	}
}

func monitorResourceFilePresent(condition monitor.FileCondition, digest string, checkedAt, started time.Time,
	baselineConfirmed bool) monitor.Observation {
	switch condition.Predicate {
	case monitor.FileAppears:
		return monitorResourceObservation(monitor.OutcomeSatisfied, "file_appeared", "present", checkedAt, started)
	case monitor.FileDisappears:
		if !baselineConfirmed && (condition.Baseline == nil || digest != condition.Baseline.SHA256Hex) {
			return monitorResourceObservation(monitor.OutcomeUncheckable, "baseline_mismatch", "", checkedAt, started)
		}
		return monitorResourceObservation(monitor.OutcomeUnsatisfied, "file_present", "baseline_present", checkedAt, started)
	case monitor.FileChanges:
		if condition.Baseline == nil || !condition.Baseline.Exists {
			return monitorResourceObservation(monitor.OutcomeUncheckable, "baseline_missing", "", checkedAt, started)
		}
		if digest == condition.Baseline.SHA256Hex {
			return monitorResourceObservation(monitor.OutcomeUnsatisfied, "file_unchanged", "baseline_present", checkedAt, started)
		}
		if !baselineConfirmed {
			return monitorResourceObservation(monitor.OutcomeUncheckable, "baseline_mismatch", "", checkedAt, started)
		}
		return monitorResourceObservation(monitor.OutcomeSatisfied, "file_changed", "changed", checkedAt, started)
	default:
		return monitorResourceObservation(monitor.OutcomeUncheckable, "predicate_unsupported", "", checkedAt, started)
	}
}

func (probe *MonitorResourceProbe) checkProcess(ctx context.Context, ownerID string, condition monitor.ProcessCondition,
	checkedAt, started time.Time) (monitor.Observation, error) {
	if condition.Target.Kind != monitor.ResourceHost {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "target_kind_unsupported", "", checkedAt, started), nil
	}
	value, err := probe.hosts.Get(ctx, monitorOwnerSessionPrincipal(ownerID), condition.Target.ID)
	if err != nil {
		return monitorResourceTargetReadFailure(ctx, err, checkedAt, started)
	}
	if value.ID != condition.Target.ID || value.OwnerID != ownerID || value.State != host.StateRunning || value.DeletedAt != nil {
		return monitorResourceObservation(monitor.OutcomeUncheckable, "target_unavailable", "", checkedAt, started), nil
	}
	// DSH guardian snapshots are scoped to a Task cgroup, not arbitrary Host
	// process identities. PID/start identity therefore stays uncheckable here.
	return monitorResourceObservation(monitor.OutcomeUncheckable, "process_probe_unavailable", "", checkedAt, started), nil
}

func monitorResourceTargetReadFailure(ctx context.Context, err error, checkedAt, started time.Time) (monitor.Observation, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return monitor.Observation{}, ctxErr
	}
	switch domain.CodeOf(err) {
	case domain.CodeNotFound:
		return monitorResourceObservation(monitor.OutcomeUncheckable, "target_unavailable", "", checkedAt, started), nil
	case domain.CodeUnauthenticated, domain.CodeForbidden, domain.CodeAccountDisabled,
		domain.CodeAccountPending, domain.CodeAccountRejected:
		return monitorResourceObservation(monitor.OutcomeUncheckable, "authorization_unavailable", "", checkedAt, started), nil
	default:
		return monitor.Observation{}, fmt.Errorf("read monitor resource authorization target: %w", err)
	}
}

func monitorResourceObservation(outcome monitor.ProbeOutcome, reason, stateCode string,
	checkedAt, started time.Time) monitor.Observation {
	elapsed := time.Since(started).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > monitor.MaxProbeDuration.Milliseconds() {
		elapsed = monitor.MaxProbeDuration.Milliseconds()
	}
	return (monitor.Observation{
		Outcome: outcome, Reason: reason, CheckedAt: checkedAt,
		Evidence: monitor.Evidence{StateCode: stateCode, ElapsedMillis: elapsed},
	}).Normalize()
}

func monitorResourceFileMetadataEqual(before, after os.FileInfo) bool {
	return before != nil && after != nil && os.SameFile(before, after) && before.Size() == after.Size() &&
		before.Mode() == after.Mode() && before.ModTime().Equal(after.ModTime())
}
