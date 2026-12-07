package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/workspace"
)

type monitorResourceWorkspaceReaderStub struct {
	value     workspace.Workspace
	err       error
	principal identity.Principal
	id        string
	calls     int
}

func (stub *monitorResourceWorkspaceReaderStub) GetWorkspace(_ context.Context, principal identity.Principal,
	id string) (workspace.Workspace, error) {
	stub.calls++
	stub.principal, stub.id = principal, id
	return stub.value, stub.err
}

type monitorResourceHostReaderStub struct {
	value     host.Host
	err       error
	principal identity.Principal
	id        string
	calls     int
}

func (stub *monitorResourceHostReaderStub) Get(_ context.Context, principal identity.Principal, id string) (host.Host, error) {
	stub.calls++
	stub.principal, stub.id = principal, id
	return stub.value, stub.err
}

type monitorResourceCurrentDirectoryStub struct {
	root        string
	rootErr     error
	rootErrors  map[int]error
	openErr     error
	rootCalls   int
	openCalls   int
	ownerID     string
	workspaceID string
	openPath    string
	afterOpen   func(*os.File, os.FileInfo)
}

func (stub *monitorResourceCurrentDirectoryStub) ReadDirectory(ownerID, workspaceID, relativePath string) ([]workspace.DirectoryEntry, error) {
	if relativePath != "" {
		return nil, errors.New("unexpected non-root directory read")
	}
	stub.rootCalls++
	stub.ownerID, stub.workspaceID = ownerID, workspaceID
	if err, ok := stub.rootErrors[stub.rootCalls]; ok {
		return nil, err
	}
	return nil, stub.rootErr
}

func (stub *monitorResourceCurrentDirectoryStub) OpenRegularFile(ownerID, workspaceID, relativePath string) (*os.File, os.FileInfo, error) {
	stub.openCalls++
	stub.ownerID, stub.workspaceID, stub.openPath = ownerID, workspaceID, relativePath
	if stub.openErr != nil {
		return nil, nil, stub.openErr
	}
	file, err := os.Open(filepath.Join(stub.root, filepath.FromSlash(relativePath)))
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if stub.afterOpen != nil {
		stub.afterOpen(file, info)
	}
	return file, info, nil
}

type monitorResourceProbeFixture struct {
	probe      *MonitorResourceProbe
	workspaces *monitorResourceWorkspaceReaderStub
	hosts      *monitorResourceHostReaderStub
	current    *monitorResourceCurrentDirectoryStub
	root       string
}

type monitorWebPageReaderStub struct {
	content string
	err     error
	urls    []string
	offsets []int
	limits  []int
}

func (stub *monitorWebPageReaderStub) ReadPage(_ context.Context, url string, startChar, maxChars int) (string, error) {
	stub.urls = append(stub.urls, url)
	stub.offsets = append(stub.offsets, startChar)
	stub.limits = append(stub.limits, maxChars)
	if stub.err != nil {
		return "", stub.err
	}
	chars := utf16.Encode([]rune(stub.content))
	if startChar >= len(chars) {
		return "", nil
	}
	end := min(startChar+maxChars, len(chars))
	return string(utf16.Decode(chars[startChar:end])), nil
}

func newMonitorResourceProbeFixture(t *testing.T) monitorResourceProbeFixture {
	t.Helper()
	root := t.TempDir()
	workspaces := &monitorResourceWorkspaceReaderStub{value: workspace.Workspace{
		ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady,
	}}
	hosts := &monitorResourceHostReaderStub{value: host.Host{
		ID: "h1234567", OwnerID: "u1234567", State: host.StateRunning,
	}}
	current := &monitorResourceCurrentDirectoryStub{root: root}
	probe, err := NewMonitorResourceProbe(MonitorResourceProbeOptions{
		Hosts: hosts, Workspaces: workspaces, CurrentDirectory: current,
	})
	if err != nil {
		t.Fatalf("NewMonitorResourceProbe() error = %v", err)
	}
	return monitorResourceProbeFixture{probe: probe, workspaces: workspaces, hosts: hosts, current: current, root: root}
}

func monitorResourceFileCondition(predicate monitor.FilePredicate, baseline *monitor.FileBaseline) monitor.Condition {
	return monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
		Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
		Path: "reports/status.txt", Predicate: predicate, Baseline: baseline,
	}}
}

func monitorResourceBaseline(content string) *monitor.FileBaseline {
	digest := sha256.Sum256([]byte(content))
	return &monitor.FileBaseline{Exists: true, SHA256Hex: hex.EncodeToString(digest[:])}
}

func monitorResourceCheck(t *testing.T, fixture monitorResourceProbeFixture, condition monitor.Condition) monitor.Observation {
	t.Helper()
	return monitorResourceCheckWithBaseline(t, fixture, condition, false)
}

func monitorResourceCheckWithBaseline(t *testing.T, fixture monitorResourceProbeFixture, condition monitor.Condition,
	baselineConfirmed bool) monitor.Observation {
	t.Helper()
	now := time.Now().UTC()
	observation, err := fixture.probe.CheckWithBaseline(context.Background(), "u1234567", condition,
		now.Add(time.Hour), now, baselineConfirmed)
	if err != nil {
		t.Fatalf("MonitorResourceProbe.Check() error = %v", err)
	}
	return observation
}

func TestMonitorResourceProbeWorkspaceFilePredicates(t *testing.T) {
	fixture := newMonitorResourceProbeFixture(t)
	if err := os.Mkdir(filepath.Join(fixture.root, "reports"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(fixture.root, "reports", "status.txt")
	const original = "private build output"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}

	appears := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileAppears, nil))
	if appears.Outcome != monitor.OutcomeSatisfied || appears.Reason != "file_appeared" || appears.Evidence.StateCode != "present" {
		t.Fatalf("file appears observation = %#v", appears)
	}
	if strings.Contains(appears.Reason+appears.Evidence.StateCode, original) ||
		strings.Contains(appears.Reason+appears.Evidence.StateCode, "status.txt") {
		t.Fatalf("file observation exposed source content or path: %#v", appears)
	}
	if fixture.workspaces.id != "w1234567" || fixture.workspaces.principal.UserID != "u1234567" ||
		fixture.workspaces.principal.Kind != identity.KindSession || fixture.current.ownerID != "u1234567" ||
		fixture.current.workspaceID != "w1234567" || fixture.current.openPath != "reports/status.txt" {
		t.Fatalf("probe did not use the owner-bound Workspace path: workspace=%+v current=%+v", fixture.workspaces, fixture.current)
	}

	baseline := monitorResourceBaseline(original)
	unchanged := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileChanges, baseline))
	if unchanged.Outcome != monitor.OutcomeUnsatisfied || unchanged.Reason != "file_unchanged" {
		t.Fatalf("unchanged file observation = %#v", unchanged)
	}
	disappearsPresent := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileDisappears, baseline))
	if disappearsPresent.Outcome != monitor.OutcomeUnsatisfied || disappearsPresent.Reason != "file_present" {
		t.Fatalf("present file disappearance observation = %#v", disappearsPresent)
	}
	if err := os.WriteFile(path, []byte("different private content"), 0600); err != nil {
		t.Fatal(err)
	}
	changed := monitorResourceCheckWithBaseline(t, fixture, monitorResourceFileCondition(monitor.FileChanges, baseline), true)
	if changed.Outcome != monitor.OutcomeSatisfied || changed.Reason != "file_changed" || changed.Evidence.StateCode != "changed" {
		t.Fatalf("changed file observation = %#v", changed)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	disappearsAbsent := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileDisappears, baseline))
	if disappearsAbsent.Outcome != monitor.OutcomeUncheckable || disappearsAbsent.Reason != "baseline_unconfirmed" {
		t.Fatalf("first missing file observation was not held for baseline = %#v", disappearsAbsent)
	}
	disappearsConfirmed := monitorResourceCheckWithBaseline(t, fixture, monitorResourceFileCondition(monitor.FileDisappears, baseline), true)
	if disappearsConfirmed.Outcome != monitor.OutcomeSatisfied || disappearsConfirmed.Reason != "file_disappeared" {
		t.Fatalf("confirmed missing file disappearance observation = %#v", disappearsConfirmed)
	}
	changesAbsent := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileChanges, baseline))
	if changesAbsent.Outcome != monitor.OutcomeUncheckable || changesAbsent.Reason != "file_absent" {
		t.Fatalf("missing file content-change observation = %#v", changesAbsent)
	}
}

func TestMonitorResourceProbeDoesNotTrustUnobservedClientBaseline(t *testing.T) {
	fixture := newMonitorResourceProbeFixture(t)
	const changedBeforeFirstProbe = "already changed before probe"
	if err := os.MkdirAll(filepath.Join(fixture.root, "reports"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "reports", "status.txt"), []byte(changedBeforeFirstProbe), 0600); err != nil {
		t.Fatal(err)
	}
	claimedBaseline := monitorResourceBaseline("original client-provided contents")
	for _, predicate := range []monitor.FilePredicate{monitor.FileChanges, monitor.FileDisappears} {
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(predicate, claimedBaseline))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "baseline_mismatch" {
			t.Fatalf("unobserved client baseline for %s was trusted: %#v", predicate, observation)
		}
	}
	if err := os.Remove(filepath.Join(fixture.root, "reports", "status.txt")); err != nil {
		t.Fatal(err)
	}
	disappearsFirstCheck := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileDisappears, claimedBaseline))
	if disappearsFirstCheck.Outcome != monitor.OutcomeUncheckable || disappearsFirstCheck.Reason != "baseline_unconfirmed" {
		t.Fatalf("client-supplied baseline plus initially absent path became a match: %#v", disappearsFirstCheck)
	}
}

func TestMonitorResourceProbeCaptureFileBaselineUsesCurrentOwnerAndServerContent(t *testing.T) {
	fixture := newMonitorResourceProbeFixture(t)
	if err := os.MkdirAll(filepath.Join(fixture.root, "reports"), 0700); err != nil {
		t.Fatal(err)
	}
	const content = "server observed file contents"
	if err := os.WriteFile(filepath.Join(fixture.root, "reports", "status.txt"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	forged := monitorResourceBaseline("client claimed contents")
	condition := *monitorResourceFileCondition(monitor.FileChanges, forged).File
	baseline, err := fixture.probe.CaptureFileBaseline(context.Background(), "u1234567", condition)
	if err != nil {
		t.Fatalf("CaptureFileBaseline() error = %v", err)
	}
	expected := monitorResourceBaseline(content)
	expected.ServerObserved = true
	if baseline != *expected || baseline == *forged {
		t.Fatalf("captured baseline = %#v, want server digest %#v (not %#v)", baseline, expected, forged)
	}
	if fixture.workspaces.calls != 1 || fixture.workspaces.id != "w1234567" ||
		fixture.workspaces.principal.UserID != "u1234567" || fixture.workspaces.principal.Kind != identity.KindSession ||
		fixture.current.rootCalls != 1 || fixture.current.openCalls != 1 || fixture.current.ownerID != "u1234567" ||
		fixture.current.workspaceID != "w1234567" || fixture.current.openPath != "reports/status.txt" {
		t.Fatalf("capture did not revalidate the owner-bound Workspace and path: workspace=%+v current=%+v",
			fixture.workspaces, fixture.current)
	}
}

func TestMonitorResourceProbeCaptureRejectsUnverifiableFileBaselines(t *testing.T) {
	validCondition := func() monitor.FileCondition {
		return monitor.FileCondition{Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
			Path: "reports/status.txt", Predicate: monitor.FileChanges,
			Baseline: &monitor.FileBaseline{Exists: true, SHA256Hex: strings.Repeat("a", 64)}}
	}
	tests := []struct {
		name      string
		configure func(monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition)
		wantCode  domain.ErrorCode
	}{
		{name: "foreign Workspace", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			f.workspaces.value.OwnerID = "u7654321"
			return f, validCondition()
		}, wantCode: domain.CodeNotFound},
		{name: "unready Workspace", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			f.workspaces.value.State = workspace.StateCopying
			return f, validCondition()
		}, wantCode: domain.CodeNotFound},
		{name: "non Workspace root", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			condition := validCondition()
			condition.Root = monitor.ResourceTarget{Kind: monitor.ResourceHost, ID: "h1234567"}
			return f, condition
		}, wantCode: domain.CodeUnsupported},
		{name: "unsafe relative path", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			condition := validCondition()
			condition.Path = "../outside.txt"
			return f, condition
		}, wantCode: domain.CodeInvalidArgument},
		{name: "missing file", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			return f, validCondition()
		}, wantCode: domain.CodeNotFound},
		{name: "inaccessible root", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			f.current.rootErr = os.ErrPermission
			return f, validCondition()
		}, wantCode: domain.CodeWorkspaceUnavailable},
		{name: "unreadable file", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			f.current.openErr = os.ErrPermission
			return f, validCondition()
		}, wantCode: domain.CodeWorkspaceUnavailable},
		{name: "oversized file", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			if err := os.MkdirAll(filepath.Join(f.root, "reports"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.root, "reports", "status.txt"), []byte("too large"), 0600); err != nil {
				t.Fatal(err)
			}
			probe, err := NewMonitorResourceProbe(MonitorResourceProbeOptions{
				Hosts: f.hosts, Workspaces: f.workspaces, CurrentDirectory: f.current, MaxFileBytes: 4,
			})
			if err != nil {
				t.Fatal(err)
			}
			f.probe = probe
			return f, validCondition()
		}, wantCode: domain.CodeWorkspaceUnavailable},
		{name: "unstable file", configure: func(f monitorResourceProbeFixture) (monitorResourceProbeFixture, monitor.FileCondition) {
			if err := os.MkdirAll(filepath.Join(f.root, "reports"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.root, "reports", "status.txt"), []byte("stable before truncate"), 0600); err != nil {
				t.Fatal(err)
			}
			f.current.afterOpen = func(file *os.File, _ os.FileInfo) { _ = os.Truncate(file.Name(), 0) }
			return f, validCondition()
		}, wantCode: domain.CodeWorkspaceUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, condition := test.configure(newMonitorResourceProbeFixture(t))
			_, err := fixture.probe.CaptureFileBaseline(context.Background(), "u1234567", condition)
			if err == nil || domain.CodeOf(err) != test.wantCode {
				t.Fatalf("CaptureFileBaseline() error = %v, want code %q", err, test.wantCode)
			}
		})
	}
}

func TestMonitorResourceProbeFailsClosedForMissingBaselineAndUnavailableRoot(t *testing.T) {
	t.Run("missing baseline", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileChanges, nil))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "baseline_missing" ||
			fixture.workspaces.calls != 0 || fixture.current.rootCalls != 0 || fixture.current.openCalls != 0 {
			t.Fatalf("missing baseline was probed or satisfied: observation=%#v workspace=%d root=%d open=%d",
				observation, fixture.workspaces.calls, fixture.current.rootCalls, fixture.current.openCalls)
		}
	})

	t.Run("inaccessible root is not absence", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.current.rootErr = os.ErrPermission
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileDisappears,
			monitorResourceBaseline("baseline")))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "root_unavailable" || fixture.current.openCalls != 0 {
			t.Fatalf("unavailable Workspace root became a match: observation=%#v opens=%d", observation, fixture.current.openCalls)
		}
	})

	t.Run("root lost while target absent", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.current.openErr = os.ErrNotExist
		fixture.current.rootErrors = map[int]error{2: os.ErrPermission}
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileDisappears,
			monitorResourceBaseline("baseline")))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "root_unavailable" || fixture.current.rootCalls != 2 {
			t.Fatalf("vanished root became a target-absence match: %#v root reads=%d", observation, fixture.current.rootCalls)
		}
	})

	t.Run("expired monitor", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		now := time.Now().UTC()
		observation, err := fixture.probe.Check(context.Background(), "u1234567", monitorResourceFileCondition(monitor.FileAppears, nil),
			now, now.Add(time.Second))
		if err != nil || observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "expired" || fixture.current.rootCalls != 0 {
			t.Fatalf("expired monitor probe = (%#v, %v), root reads=%d", observation, err, fixture.current.rootCalls)
		}
	})
}

func TestMonitorResourceProbeRejectsOversizedUnstableAndUnsafeFiles(t *testing.T) {
	t.Run("oversized", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		if err := os.WriteFile(filepath.Join(fixture.root, "large.txt"), []byte("too large"), 0600); err != nil {
			t.Fatal(err)
		}
		probe, err := NewMonitorResourceProbe(MonitorResourceProbeOptions{
			Hosts: fixture.hosts, Workspaces: fixture.workspaces, CurrentDirectory: fixture.current, MaxFileBytes: 4,
		})
		if err != nil {
			t.Fatal(err)
		}
		condition := monitorResourceFileCondition(monitor.FileAppears, nil)
		condition.File.Path = "large.txt"
		now := time.Now().UTC()
		observation, err := probe.Check(context.Background(), "u1234567", condition, now.Add(time.Hour), now)
		if err != nil || observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "file_too_large" {
			t.Fatalf("oversized file probe = (%#v, %v)", observation, err)
		}
	})

	t.Run("truncated during read", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		if err := os.WriteFile(filepath.Join(fixture.root, "reports.txt"), []byte("before truncation"), 0600); err != nil {
			t.Fatal(err)
		}
		fixture.current.afterOpen = func(file *os.File, _ os.FileInfo) { _ = os.Truncate(file.Name(), 0) }
		condition := monitorResourceFileCondition(monitor.FileAppears, nil)
		condition.File.Path = "reports.txt"
		observation := monitorResourceCheck(t, fixture, condition)
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "file_changed_during_read" {
			t.Fatalf("truncated file was treated as complete: %#v", observation)
		}
	})

	t.Run("unsafe path reader failure", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.current.openErr = errors.New("symlink rejected by safe reader")
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileAppears, nil))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "file_unavailable" {
			t.Fatalf("unsafe target was treated as absence: %#v", observation)
		}
	})
}

func TestMonitorResourceProbeRequiresCurrentOwnerReadabilityAndLeavesUnsupportedChecksOpen(t *testing.T) {
	t.Run("foreign Workspace", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.workspaces.value.OwnerID = "u7654321"
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileAppears, nil))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "target_unavailable" || fixture.current.rootCalls != 0 {
			t.Fatalf("foreign Workspace was probed: observation=%#v root reads=%d", observation, fixture.current.rootCalls)
		}
	})

	t.Run("permission denial", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.workspaces.err = domain.NewError(domain.CodeForbidden, "denied")
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileAppears, nil))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "authorization_unavailable" || fixture.current.rootCalls != 0 {
			t.Fatalf("permission denial observation = %#v, root reads=%d", observation, fixture.current.rootCalls)
		}
	})

	t.Run("unready Workspace", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.workspaces.value.State = workspace.StateCopying
		observation := monitorResourceCheck(t, fixture, monitorResourceFileCondition(monitor.FileAppears, nil))
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "target_unavailable" || fixture.current.rootCalls != 0 {
			t.Fatalf("unready Workspace was probed: observation=%#v root reads=%d", observation, fixture.current.rootCalls)
		}
	})

	t.Run("Host file root remains unavailable", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		condition := monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
			Root: monitor.ResourceTarget{Kind: monitor.ResourceHost, ID: "h1234567"},
			Path: "reports/status.txt", Predicate: monitor.FileAppears,
		}}
		observation := monitorResourceCheck(t, fixture, condition)
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "host_file_root_unavailable" ||
			fixture.hosts.calls != 1 || fixture.current.rootCalls != 0 {
			t.Fatalf("Host file probe = %#v, Host reads=%d Workspace reads=%d", observation, fixture.hosts.calls, fixture.current.rootCalls)
		}
	})

	t.Run("process identity unavailable", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		condition := monitor.Condition{Kind: monitor.ConditionProcess, Process: &monitor.ProcessCondition{
			Target: monitor.ResourceTarget{Kind: monitor.ResourceHost, ID: "h1234567"},
			PID:    123, StartIdentity: "start-token-1", Predicate: monitor.ProcessRuns,
		}}
		observation := monitorResourceCheck(t, fixture, condition)
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "process_probe_unavailable" || fixture.hosts.calls != 1 {
			t.Fatalf("process probe = %#v, Host reads=%d", observation, fixture.hosts.calls)
		}
	})

	t.Run("web remains uncheckable without fixed reader", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		condition := monitor.Condition{Kind: monitor.ConditionWeb, Web: &monitor.WebCondition{
			URL: "https://example.invalid", Text: "ready", Predicate: monitor.WebContains,
		}}
		observation := monitorResourceCheck(t, fixture, condition)
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "web_probe_unavailable" ||
			fixture.hosts.calls != 0 || fixture.workspaces.calls != 0 || fixture.current.rootCalls != 0 {
			t.Fatalf("web probe made an unsupported read or request: %#v", observation)
		}
	})
}

func TestMonitorResourceProbeUsesBoundedPublicWebReaderWithoutRetainingContent(t *testing.T) {
	const sensitivePageText = "deployment marker: morde-monitor-private-page-9c1"
	t.Run("contains across pages", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		reader := &monitorWebPageReaderStub{content: strings.Repeat("x", monitorWebReadPageChars+30) + sensitivePageText}
		fixture.probe.webReader = reader
		condition := monitor.Condition{Kind: monitor.ConditionWeb, Web: &monitor.WebCondition{
			URL: "https://example.com/status", Text: sensitivePageText, Predicate: monitor.WebContains,
		}}
		observation := monitorResourceCheck(t, fixture, condition)
		if observation.Outcome != monitor.OutcomeSatisfied || observation.Reason != "web_text_found" || observation.Evidence.StateCode != "present" || len(reader.offsets) < 2 {
			t.Fatalf("web contains observation = %#v; offsets=%v", observation, reader.offsets)
		}
		if reader.offsets[0] != 0 || reader.offsets[1] != monitorWebReadPageChars || reader.limits[0] != monitorWebReadPageChars ||
			reader.urls[0] != condition.Web.URL || fixture.hosts.calls != 0 || fixture.workspaces.calls != 0 {
			t.Fatalf("web reader request scope = urls %v offsets %v limits %v", reader.urls, reader.offsets, reader.limits)
		}
		encoded, err := json.Marshal(observation)
		if err != nil || strings.Contains(string(encoded), sensitivePageText) {
			t.Fatalf("web observation retained page text: %s err=%v", encoded, err)
		}
	})

	t.Run("not contains requires a complete read", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.probe.webReader = &monitorWebPageReaderStub{content: "healthy"}
		condition := monitor.Condition{Kind: monitor.ConditionWeb, Web: &monitor.WebCondition{
			URL: "https://example.com/status", Text: "failure", Predicate: monitor.WebNotContains,
		}}
		observation := monitorResourceCheck(t, fixture, condition)
		if observation.Outcome != monitor.OutcomeSatisfied || observation.Reason != "web_text_absent" {
			t.Fatalf("web not-contains observation = %#v", observation)
		}
	})

	t.Run("long page is not reported absent", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		fixture.probe.webReader = &monitorWebPageReaderStub{content: strings.Repeat("x", monitorWebReadPageChars*monitorWebReadMaxPages+1)}
		condition := monitor.Condition{Kind: monitor.ConditionWeb, Web: &monitor.WebCondition{
			URL: "https://example.com/status", Text: "failure", Predicate: monitor.WebNotContains,
		}}
		observation := monitorResourceCheck(t, fixture, condition)
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "web_content_truncated" {
			t.Fatalf("truncated web page observation = %#v", observation)
		}
	})

	t.Run("invalid public URL is rejected before the reader", func(t *testing.T) {
		fixture := newMonitorResourceProbeFixture(t)
		reader := &monitorWebPageReaderStub{content: "ready"}
		fixture.probe.webReader = reader
		condition := monitor.Condition{Kind: monitor.ConditionWeb, Web: &monitor.WebCondition{
			URL: "http://example.com/status", Text: "ready", Predicate: monitor.WebContains,
		}}
		observation, err := fixture.probe.checkWeb(context.Background(), *condition.Web, time.Now().UTC().Add(time.Minute), time.Now().UTC())
		if err != nil || observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "web_url_rejected" || len(reader.offsets) != 0 {
			t.Fatalf("invalid URL probe = %#v; offsets=%v", observation, reader.offsets)
		}
	})
}

func TestNewMonitorResourceProbeBoundsDependenciesAndFileReadSize(t *testing.T) {
	fixture := newMonitorResourceProbeFixture(t)
	for _, test := range []struct {
		name    string
		options MonitorResourceProbeOptions
	}{
		{name: "missing dependencies", options: MonitorResourceProbeOptions{}},
		{name: "too large limit", options: MonitorResourceProbeOptions{Hosts: fixture.hosts, Workspaces: fixture.workspaces,
			CurrentDirectory: fixture.current, MaxFileBytes: maxMonitorResourceFileBytes + 1}},
		{name: "negative limit", options: MonitorResourceProbeOptions{Hosts: fixture.hosts, Workspaces: fixture.workspaces,
			CurrentDirectory: fixture.current, MaxFileBytes: -1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewMonitorResourceProbe(test.options); err == nil {
				t.Fatal("NewMonitorResourceProbe accepted an invalid dependency/limit")
			}
		})
	}
}
