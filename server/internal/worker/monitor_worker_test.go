package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type monitorWorkerStoreStub struct {
	claims       []monitor.Record
	current      map[string]monitor.Record
	claimLimit   int32
	claimCalls   int
	commitCalls  int
	committed    []monitor.Observation
	commitErr    error
	replaceLease bool
}

func (store *monitorWorkerStoreStub) CreateMonitor(_ context.Context, value monitor.Record, _ app.IdempotencyRecord) (monitor.Record, bool, error) {
	return value, false, nil
}

func (*monitorWorkerStoreStub) FindMonitorCreateReplay(context.Context, app.IdempotencyRecord) (monitor.Record, bool, error) {
	return monitor.Record{}, false, nil
}

func (store *monitorWorkerStoreStub) GetMonitor(_ context.Context, ownerID, id string) (monitor.Record, error) {
	value, ok := store.current[id]
	if !ok || value.OwnerID != ownerID {
		return monitor.Record{}, domain.NewError(domain.CodeNotFound, "monitor not found")
	}
	return value, nil
}

func (*monitorWorkerStoreStub) ListMonitors(context.Context, string, monitor.Status, app.PageRequest) (app.MonitorPage, error) {
	return app.MonitorPage{Items: []monitor.Record{}}, nil
}

func (store *monitorWorkerStoreStub) ControlMonitor(_ context.Context, _, _ string, _ monitor.ControlAction, _ int64,
	_ app.IdempotencyRecord) (monitor.Record, error) {
	return monitor.Record{}, errors.New("unexpected ControlMonitor")
}

func (store *monitorWorkerStoreStub) ClaimDueMonitors(_ context.Context, limit int32, _ string, _ time.Duration) ([]monitor.Record, error) {
	store.claimCalls++
	store.claimLimit = limit
	count := len(store.claims)
	if count > int(limit) {
		count = int(limit)
	}
	return append([]monitor.Record(nil), store.claims[:count]...), nil
}

func (store *monitorWorkerStoreStub) CommitMonitorObservation(_ context.Context, id, ownerID string, lease monitor.Lease,
	observation monitor.Observation, _ time.Duration) (monitor.Record, bool, error) {
	store.commitCalls++
	if store.commitErr != nil {
		return monitor.Record{}, false, store.commitErr
	}
	current, ok := store.current[id]
	if !ok || current.OwnerID != ownerID || !monitorWorkerLeaseMatches(current.Lease, lease) {
		return monitor.Record{}, false, domain.NewError(domain.CodeConflict, "monitor lease is stale")
	}
	if store.replaceLease {
		current.LeaseVersion++
		current.Lease.Version = current.LeaseVersion
		store.current[id] = current
		return monitor.Record{}, false, domain.NewError(domain.CodeConflict, "monitor lease changed during commit")
	}
	store.committed = append(store.committed, observation)
	current.LastObservation = &observation
	store.current[id] = current
	return current, false, nil
}

func monitorWorkerLeaseMatches(current *monitor.Lease, expected monitor.Lease) bool {
	return current != nil && current.Owner == expected.Owner && current.Version == expected.Version &&
		current.Generation == expected.Generation && current.AuthorizationVersion == expected.AuthorizationVersion &&
		current.ExpiresAt.Equal(expected.ExpiresAt)
}

type monitorWorkerAuthorizationStub struct {
	versions []int64
	err      error
	calls    int
}

func (stub *monitorWorkerAuthorizationStub) AuthorizeMonitor(context.Context, string, monitor.Monitor) (int64, error) {
	stub.calls++
	if stub.err != nil {
		return 0, stub.err
	}
	if len(stub.versions) == 0 {
		return 1, nil
	}
	index := stub.calls - 1
	if index >= len(stub.versions) {
		index = len(stub.versions) - 1
	}
	return stub.versions[index], nil
}

type monitorWorkerTaskReaderStub struct {
	details TaskDetailsForMonitorWorker
	err     error
	calls   int
	read    func(context.Context)
}

type monitorWorkerWorkspaceReaderStub struct {
	value workspace.Workspace
	err   error
}

func (stub *monitorWorkerWorkspaceReaderStub) GetWorkspace(context.Context, identity.Principal, string) (workspace.Workspace, error) {
	return stub.value, stub.err
}

type monitorWorkerHostReaderStub struct {
	value host.Host
	err   error
}

func (stub *monitorWorkerHostReaderStub) Get(context.Context, identity.Principal, string) (host.Host, error) {
	return stub.value, stub.err
}

type monitorWorkerCurrentDirectoryStub struct {
	root    string
	rootErr error
	openErr error
	read    func(context.Context)
}

func (stub *monitorWorkerCurrentDirectoryStub) ReadDirectory(_, _, _ string) ([]workspace.DirectoryEntry, error) {
	if stub.read != nil {
		stub.read(context.Background())
	}
	return nil, stub.rootErr
}

func (stub *monitorWorkerCurrentDirectoryStub) OpenRegularFile(_, _, relativePath string) (*os.File, os.FileInfo, error) {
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
	return file, info, nil
}

type TaskDetailsForMonitorWorker struct {
	Task  task.Task
	Steps []task.Step
}

func (stub *monitorWorkerTaskReaderStub) GetTask(ctx context.Context, _, _ string) (app.TaskDetails, error) {
	stub.calls++
	if stub.read != nil {
		stub.read(ctx)
		if err := ctx.Err(); err != nil {
			return app.TaskDetails{}, err
		}
	}
	if stub.err != nil {
		return app.TaskDetails{}, stub.err
	}
	if stub.details.Task.ID == "panic" {
		panic("synthetic probe panic")
	}
	return app.TaskDetails{Task: stub.details.Task, Steps: stub.details.Steps}, nil
}

type monitorWorkerFixture struct {
	worker        *MonitorWorker
	service       *app.MonitorService
	store         *monitorWorkerStoreStub
	author        *monitorWorkerAuthorizationStub
	reader        *monitorWorkerTaskReaderStub
	resourceProbe *app.MonitorResourceProbe
	current       *monitorWorkerCurrentDirectoryStub
	record        monitor.Record
}

func newMonitorWorkerFixture(t *testing.T, condition monitor.Condition) monitorWorkerFixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	revision := int64(3)
	record := monitor.Record{
		Monitor: monitor.Monitor{
			OwnerID: "u1234567", ConversationID: "c1234567", Status: monitor.StatusEnabled,
			Condition:            condition,
			Policy:               monitor.Policy{Mode: monitor.ModeOnce, ExpiresAt: now.Add(time.Hour)},
			Action:               monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"},
			Version:              1,
			AuthorizationVersion: 1,
		},
		ID: "n1234567", Generation: 1, LeaseVersion: 1,
		NextCheckAt: timePtr(now), CreatedAt: now.Add(-time.Minute), UpdatedAt: now,
		Lease: &monitor.Lease{Owner: "monitor-worker", Version: 1, Generation: 1,
			AuthorizationVersion: 1, ExpiresAt: now.Add(time.Minute)},
	}
	store := &monitorWorkerStoreStub{claims: []monitor.Record{record}, current: map[string]monitor.Record{record.ID: record}}
	author := &monitorWorkerAuthorizationStub{}
	service, err := app.NewMonitorService(store, author, app.MonitorOptions{
		DefaultInterval: 10 * time.Second, LeaseDuration: time.Minute, MaxLifetime: 90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewMonitorService() error = %v", err)
	}
	details := TaskDetailsForMonitorWorker{Task: task.Task{
		ID: "q1234567", OwnerID: record.OwnerID, ConversationID: record.ConversationID,
		CurrentRevision: &revision, DesiredRevision: &revision, Status: task.StatusCompleted,
		Authorization: task.Authorization{Version: 1},
	}}
	reader := &monitorWorkerTaskReaderStub{details: details}
	probe, err := app.NewTaskMonitorProbe(reader)
	if err != nil {
		t.Fatalf("NewTaskMonitorProbe() error = %v", err)
	}
	current := &monitorWorkerCurrentDirectoryStub{root: t.TempDir()}
	resourceProbe, err := app.NewMonitorResourceProbe(app.MonitorResourceProbeOptions{
		Hosts: &monitorWorkerHostReaderStub{value: host.Host{ID: "h1234567", OwnerID: record.OwnerID, State: host.StateRunning}},
		Workspaces: &monitorWorkerWorkspaceReaderStub{value: workspace.Workspace{ID: "w1234567", OwnerID: record.OwnerID,
			State: workspace.StateReady}},
		CurrentDirectory: current,
	})
	if err != nil {
		t.Fatalf("NewMonitorResourceProbe() error = %v", err)
	}
	worker, err := NewMonitorWorker(MonitorWorkerOptions{
		Service: service, TaskProbe: probe, ResourceProbe: resourceProbe,
		WorkerID: "monitor-worker", PollInterval: time.Second, BatchSize: 4,
		Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("NewMonitorWorker() error = %v", err)
	}
	return monitorWorkerFixture{worker: worker, service: service, store: store, author: author, reader: reader,
		resourceProbe: resourceProbe, current: current, record: record}
}

func monitorWorkerTaskCondition() monitor.Condition {
	return monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{
		TaskID: "q1234567", TaskRevision: 3, Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted,
	}}
}

func TestMonitorWorkerCommitsDeterministicTaskAndAgentObservations(t *testing.T) {
	t.Run("task match", func(t *testing.T) {
		fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
		worked, err := fixture.worker.RunOnce(context.Background())
		if err != nil || !worked || fixture.store.commitCalls != 1 || len(fixture.store.committed) != 1 {
			t.Fatalf("RunOnce() = (%v, %v), commits=%d", worked, err, fixture.store.commitCalls)
		}
		observation := fixture.store.committed[0]
		if observation.Outcome != monitor.OutcomeSatisfied || observation.Reason != string(app.TaskMonitorProbeMatched) ||
			observation.Evidence.TargetRevision != 3 || observation.Evidence.StateCode != string(task.StatusCompleted) {
			t.Fatalf("Task observation = %#v", observation)
		}
		if fixture.author.calls != 2 || fixture.reader.calls != 1 {
			t.Fatalf("authorization checks=%d Task reads=%d", fixture.author.calls, fixture.reader.calls)
		}
	})

	t.Run("Agent state match", func(t *testing.T) {
		condition := monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{
			TaskID: "q1234567", TaskRevision: 3, Subject: monitor.TaskSubjectAgent,
			AgentSessionID: "agent.child.1", ExpectedAgentState: task.StepSucceeded,
		}}
		fixture := newMonitorWorkerFixture(t, condition)
		fixture.reader.details.Steps = []task.Step{{AgentSessionID: "agent.child.1", TaskRevision: timeInt64Ptr(3), Status: task.StepSucceeded}}
		worked, err := fixture.worker.RunOnce(context.Background())
		if err != nil || !worked || len(fixture.store.committed) != 1 {
			t.Fatalf("RunOnce() = (%v, %v), committed=%d", worked, err, len(fixture.store.committed))
		}
		observation := fixture.store.committed[0]
		if observation.Outcome != monitor.OutcomeSatisfied || observation.Evidence.StateCode != string(task.StepSucceeded) {
			t.Fatalf("Agent observation = %#v", observation)
		}
	})

	t.Run("Task state mismatch is unsatisfied", func(t *testing.T) {
		fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
		fixture.reader.details.Task.Status = task.StatusFailed
		if _, err := fixture.worker.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := fixture.store.committed[0].Outcome; got != monitor.OutcomeUnsatisfied {
			t.Fatalf("mismatch outcome = %q, want unsatisfied", got)
		}
	})
}

func TestMonitorWorkerProbesWorkspaceFilesAndLeavesUnsupportedResourcesUncheckable(t *testing.T) {
	tests := []struct {
		name      string
		condition monitor.Condition
		outcome   monitor.ProbeOutcome
		reason    string
	}{
		{name: "workspace file absent", condition: monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
			Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
			Path: "reports/status.json", Predicate: monitor.FileAppears,
		}}, outcome: monitor.OutcomeUnsatisfied, reason: "file_absent"},
		{name: "Host file root unsupported", condition: monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
			Root: monitor.ResourceTarget{Kind: monitor.ResourceHost, ID: "h1234567"},
			Path: "reports/status.json", Predicate: monitor.FileAppears,
		}}, outcome: monitor.OutcomeUncheckable, reason: "host_file_root_unavailable"},
		{name: "process", condition: monitor.Condition{Kind: monitor.ConditionProcess, Process: &monitor.ProcessCondition{
			Target:        monitor.ResourceTarget{Kind: monitor.ResourceHost, ID: "h1234567"},
			PID:           123,
			StartIdentity: "start-token-1",
			Predicate:     monitor.ProcessRuns,
		}}, outcome: monitor.OutcomeUncheckable, reason: "process_probe_unavailable"},
		{name: "web", condition: monitor.Condition{Kind: monitor.ConditionWeb, Web: &monitor.WebCondition{
			URL: "https://example.com", Text: "ready", Predicate: monitor.WebContains,
		}}, outcome: monitor.OutcomeUncheckable, reason: "web_probe_unavailable"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMonitorWorkerFixture(t, test.condition)
			worked, err := fixture.worker.RunOnce(context.Background())
			if err != nil || !worked || fixture.reader.calls != 0 || len(fixture.store.committed) != 1 {
				t.Fatalf("RunOnce() = (%v, %v), Task reads=%d commits=%d", worked, err, fixture.reader.calls, len(fixture.store.committed))
			}
			observation := fixture.store.committed[0]
			if observation.Outcome != test.outcome || observation.Reason != test.reason {
				t.Fatalf("resource probe observation = %#v, want %s/%s", observation, test.outcome, test.reason)
			}
		})
	}
}

func TestMonitorWorkerTurnsStaleAuthorizationIntoUncheckable(t *testing.T) {
	fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
	fixture.author.versions = []int64{1, 2}
	worked, err := fixture.worker.RunOnce(context.Background())
	if err != nil || !worked || len(fixture.store.committed) != 1 {
		t.Fatalf("RunOnce() = (%v, %v), commits=%d", worked, err, len(fixture.store.committed))
	}
	observation := fixture.store.committed[0]
	if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "authorization_changed" {
		t.Fatalf("stale authorization observation = %#v", observation)
	}
}

func TestMonitorWorkerResourceProbeIsFencedByAuthorizationAtCommit(t *testing.T) {
	condition := monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
		Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
		Path: "missing.txt", Predicate: monitor.FileAppears,
	}}
	fixture := newMonitorWorkerFixture(t, condition)
	fixture.author.versions = []int64{1, 2}
	worked, err := fixture.worker.RunOnce(context.Background())
	if err != nil || !worked || fixture.current == nil || len(fixture.store.committed) != 1 {
		t.Fatalf("RunOnce() = (%v, %v), commits=%d", worked, err, len(fixture.store.committed))
	}
	observation := fixture.store.committed[0]
	if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "authorization_changed" {
		t.Fatalf("revoked authorization observation = %#v", observation)
	}
}

func TestMonitorWorkerRequiresServerObservedBaselineBeforeFileDisappearMatch(t *testing.T) {
	condition := monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
		Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
		Path: "baseline.txt", Predicate: monitor.FileDisappears,
		Baseline: monitorWorkerFileBaseline("original contents"),
	}}

	t.Run("initially missing path stays uncheckable", func(t *testing.T) {
		fixture := newMonitorWorkerFixture(t, condition)
		worked, err := fixture.worker.RunOnce(context.Background())
		if err != nil || !worked || len(fixture.store.committed) != 1 {
			t.Fatalf("RunOnce() = (%v, %v), commits=%d", worked, err, len(fixture.store.committed))
		}
		observation := fixture.store.committed[0]
		if observation.Outcome != monitor.OutcomeUncheckable || observation.Reason != "baseline_unconfirmed" {
			t.Fatalf("initially missing file observation = %#v", observation)
		}
	})

	t.Run("new server-observed baseline permits immediate disappearance", func(t *testing.T) {
		serverBaseline := monitorWorkerFileBaseline("original contents")
		serverBaseline.ServerObserved = true
		serverCondition := condition
		fileCondition := *condition.File
		fileCondition.Baseline = serverBaseline
		serverCondition.File = &fileCondition
		fixture := newMonitorWorkerFixture(t, serverCondition)
		worked, err := fixture.worker.RunOnce(context.Background())
		if err != nil || !worked || len(fixture.store.committed) != 1 ||
			fixture.store.committed[0].Outcome != monitor.OutcomeSatisfied || fixture.store.committed[0].Reason != "file_disappeared" {
			t.Fatalf("server-captured baseline disappearance = (%v, %v), observations=%#v", worked, err, fixture.store.committed)
		}
	})

	t.Run("observed then removed", func(t *testing.T) {
		fixture := newMonitorWorkerFixture(t, condition)
		path := filepath.Join(fixture.current.root, "baseline.txt")
		if err := os.WriteFile(path, []byte("original contents"), 0600); err != nil {
			t.Fatal(err)
		}
		worked, err := fixture.worker.RunOnce(context.Background())
		if err != nil || !worked || len(fixture.store.committed) != 1 ||
			fixture.store.committed[0].Outcome != monitor.OutcomeUnsatisfied || fixture.store.committed[0].Reason != "file_present" {
			t.Fatalf("baseline establishment = (%v, %v), observations=%#v", worked, err, fixture.store.committed)
		}
		baselineObservation := fixture.store.committed[0]
		claim := fixture.record
		claim.LastObservation = &baselineObservation
		fixture.store.claims = []monitor.Record{claim}
		current := fixture.store.current[claim.ID]
		current.LastObservation = &baselineObservation
		fixture.store.current[claim.ID] = current
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		fixture.store.committed = nil
		worked, err = fixture.worker.RunOnce(context.Background())
		if err != nil || !worked || len(fixture.store.committed) != 1 ||
			fixture.store.committed[0].Outcome != monitor.OutcomeSatisfied || fixture.store.committed[0].Reason != "file_disappeared" {
			t.Fatalf("confirmed disappearance = (%v, %v), observations=%#v", worked, err, fixture.store.committed)
		}
	})

	t.Run("changed before first observation", func(t *testing.T) {
		fixture := newMonitorWorkerFixture(t, condition)
		if err := os.WriteFile(filepath.Join(fixture.current.root, "baseline.txt"), []byte("changed before first probe"), 0600); err != nil {
			t.Fatal(err)
		}
		worked, err := fixture.worker.RunOnce(context.Background())
		if err != nil || !worked || len(fixture.store.committed) != 1 ||
			fixture.store.committed[0].Outcome != monitor.OutcomeUncheckable || fixture.store.committed[0].Reason != "baseline_mismatch" {
			t.Fatalf("pre-probe file change = (%v, %v), observations=%#v", worked, err, fixture.store.committed)
		}
	})
}

func monitorWorkerFileBaseline(content string) *monitor.FileBaseline {
	digest := sha256.Sum256([]byte(content))
	return &monitor.FileBaseline{Exists: true, SHA256Hex: hex.EncodeToString(digest[:])}
}

func TestMonitorWorkerStopsResourceProbeOnCancellation(t *testing.T) {
	condition := monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
		Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
		Path: "missing.txt", Predicate: monitor.FileAppears,
	}}
	fixture := newMonitorWorkerFixture(t, condition)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture.current.read = func(context.Context) { cancel() }
	worked, err := fixture.worker.RunOnce(ctx)
	if !worked || !errors.Is(err, context.Canceled) || fixture.store.commitCalls != 0 {
		t.Fatalf("canceled resource probe = (%v, %v), commits=%d", worked, err, fixture.store.commitCalls)
	}
}

func TestMonitorWorkerRejectsStaleLeaseAtCommitFence(t *testing.T) {
	fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
	current := fixture.store.current[fixture.record.ID]
	current.Lease = cloneMonitorWorkerLease(current.Lease)
	current.LeaseVersion++
	current.Lease.Version = current.LeaseVersion
	fixture.store.current[fixture.record.ID] = current
	worked, err := fixture.worker.RunOnce(context.Background())
	if !worked || domain.CodeOf(err) != domain.CodeConflict || fixture.store.commitCalls != 0 {
		t.Fatalf("stale precommit lease = (%v, %v), store commits=%d", worked, err, fixture.store.commitCalls)
	}
}

func TestMonitorWorkerRejectsLeaseChangedDuringAtomicStoreCommit(t *testing.T) {
	fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
	fixture.store.replaceLease = true
	worked, err := fixture.worker.RunOnce(context.Background())
	if !worked || domain.CodeOf(err) != domain.CodeConflict || fixture.store.commitCalls != 1 || len(fixture.store.committed) != 0 {
		t.Fatalf("stale commit CAS = (%v, %v), calls=%d committed=%d", worked, err, fixture.store.commitCalls, len(fixture.store.committed))
	}
}

func TestMonitorWorkerBoundsBatchAndStopsOnCancellation(t *testing.T) {
	fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
	second := fixture.record
	second.ID = "n7654321"
	second.Lease = cloneMonitorWorkerLease(fixture.record.Lease)
	second.Lease.Owner = "monitor-worker"
	third := second
	third.ID = "n2345678"
	fixture.store.claims = []monitor.Record{fixture.record, second, third}
	fixture.store.current[second.ID], fixture.store.current[third.ID] = second, third
	fixture.worker.batchSize = 2
	if worked, err := fixture.worker.RunOnce(context.Background()); err != nil || !worked {
		t.Fatalf("bounded RunOnce() = (%v, %v)", worked, err)
	}
	if fixture.store.claimLimit != 2 || fixture.store.commitCalls != 2 {
		t.Fatalf("claim limit=%d commits=%d, want 2 each", fixture.store.claimLimit, fixture.store.commitCalls)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	before := fixture.store.claimCalls
	if err := fixture.worker.Run(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(cancelled) error = %v, want context canceled", err)
	}
	if fixture.store.claimCalls != before {
		t.Fatalf("cancelled Run claimed work: calls %d -> %d", before, fixture.store.claimCalls)
	}
}

func TestMonitorWorkerRecoversProbePanicWithoutCommitting(t *testing.T) {
	fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
	fixture.reader.details.Task.ID = "panic"
	worked, err := fixture.worker.RunOnce(context.Background())
	if !worked || err == nil || fixture.store.commitCalls != 0 {
		t.Fatalf("panic recovery = (%v, %v), commits=%d", worked, err, fixture.store.commitCalls)
	}
}

func TestMonitorWorkerDoesNotCommitAfterCancellationDuringProbe(t *testing.T) {
	fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture.reader.read = func(context.Context) { cancel() }
	worked, err := fixture.worker.RunOnce(ctx)
	if !worked || !errors.Is(err, context.Canceled) || fixture.store.commitCalls != 0 {
		t.Fatalf("canceled probe = (%v, %v), commits=%d", worked, err, fixture.store.commitCalls)
	}
}

func TestNewMonitorWorkerRejectsUnboundedOptions(t *testing.T) {
	fixture := newMonitorWorkerFixture(t, monitorWorkerTaskCondition())
	probe, err := app.NewTaskMonitorProbe(fixture.reader)
	if err != nil {
		t.Fatal(err)
	}
	base := MonitorWorkerOptions{Service: fixture.service, TaskProbe: probe, ResourceProbe: fixture.resourceProbe,
		WorkerID: "worker", PollInterval: time.Second,
		BatchSize: 1, Logger: zap.NewNop()}
	for name, mutate := range map[string]func(*MonitorWorkerOptions){
		"batch too large": func(value *MonitorWorkerOptions) { value.BatchSize = maxMonitorWorkerBatchSize + 1 },
		"poll too long":   func(value *MonitorWorkerOptions) { value.PollInterval = maxMonitorWorkerPollInterval + time.Second },
		"empty worker id": func(value *MonitorWorkerOptions) { value.WorkerID = " " },
	} {
		t.Run(name, func(t *testing.T) {
			options := base
			mutate(&options)
			if _, err := NewMonitorWorker(options); err == nil {
				t.Fatal("NewMonitorWorker accepted unbounded options")
			}
		})
	}
}

func timePtr(value time.Time) *time.Time { return &value }

func timeInt64Ptr(value int64) *int64 { return &value }

func cloneMonitorWorkerLease(value *monitor.Lease) *monitor.Lease {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}
