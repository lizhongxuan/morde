package app

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

type monitorAuthorizationStub struct {
	version int64
	err     error
	ownerID string
	value   monitor.Monitor
	calls   int
}

func (stub *monitorAuthorizationStub) AuthorizeMonitor(_ context.Context, ownerID string, value monitor.Monitor) (int64, error) {
	stub.calls++
	stub.ownerID = ownerID
	stub.value = value
	return stub.version, stub.err
}

type monitorStoreStub struct {
	replay               monitor.Record
	replayFound          bool
	replayErr            error
	created              monitor.Record
	createReplayed       bool
	createErr            error
	stored               monitor.Record
	getErr               error
	list                 MonitorPage
	listErr              error
	control              monitor.Record
	controlErr           error
	claim                []monitor.Record
	claimErr             error
	commit               monitor.Record
	commitAccepted       bool
	commitErr            error
	history              []monitor.Observation
	historyErr           error
	historyLimit         int32
	createCalls          int
	getCalls             int
	listCalls            int
	controlCalls         int
	claimCalls           int
	commitCalls          int
	requestedOwner       string
	requestedID          string
	requestedControl     monitor.ControlAction
	requestedExpectedVer int64
	requestedLease       monitor.Lease
	requestedObservation monitor.Observation
	requestedLimit       int32
	requestedWorker      string
}

func (stub *monitorStoreStub) FindMonitorCreateReplay(_ context.Context, _ IdempotencyRecord) (monitor.Record, bool, error) {
	return stub.replay, stub.replayFound, stub.replayErr
}

type monitorFileBaselineProviderStub struct {
	baseline  monitor.FileBaseline
	err       error
	calls     int
	ownerID   string
	condition monitor.FileCondition
}

func (stub *monitorFileBaselineProviderStub) CaptureFileBaseline(_ context.Context, ownerID string,
	condition monitor.FileCondition) (monitor.FileBaseline, error) {
	stub.calls++
	stub.ownerID = ownerID
	stub.condition = condition
	return stub.baseline, stub.err
}

func (stub *monitorStoreStub) CreateMonitor(_ context.Context, value monitor.Record, _ IdempotencyRecord) (monitor.Record, bool, error) {
	stub.createCalls++
	stub.created = value
	return value, stub.createReplayed, stub.createErr
}

func (stub *monitorStoreStub) GetMonitor(_ context.Context, ownerID, id string) (monitor.Record, error) {
	stub.getCalls++
	stub.requestedOwner, stub.requestedID = ownerID, id
	return stub.stored, stub.getErr
}

func (stub *monitorStoreStub) ListMonitors(_ context.Context, ownerID string, _ monitor.Status, _ PageRequest) (MonitorPage, error) {
	stub.listCalls++
	stub.requestedOwner = ownerID
	return stub.list, stub.listErr
}

func (stub *monitorStoreStub) ControlMonitor(_ context.Context, ownerID, id string, action monitor.ControlAction,
	expectedVersion int64, _ IdempotencyRecord) (monitor.Record, error) {
	stub.controlCalls++
	stub.requestedOwner, stub.requestedID = ownerID, id
	stub.requestedControl, stub.requestedExpectedVer = action, expectedVersion
	return stub.control, stub.controlErr
}

func (stub *monitorStoreStub) ClaimDueMonitors(_ context.Context, limit int32, workerID string, _ time.Duration) ([]monitor.Record, error) {
	stub.claimCalls++
	stub.requestedLimit, stub.requestedWorker = limit, workerID
	return stub.claim, stub.claimErr
}

func (stub *monitorStoreStub) CommitMonitorObservation(_ context.Context, id, ownerID string, lease monitor.Lease,
	observation monitor.Observation, _ time.Duration) (monitor.Record, bool, error) {
	stub.commitCalls++
	stub.requestedID, stub.requestedOwner = id, ownerID
	stub.requestedLease, stub.requestedObservation = lease, observation
	return stub.commit, stub.commitAccepted, stub.commitErr
}

func (stub *monitorStoreStub) GetMonitorObservationHistory(_ context.Context, _ string, _ string, limit int32) ([]monitor.Observation, error) {
	stub.historyLimit = limit
	return stub.history, stub.historyErr
}

func TestMonitorServiceCreateDefaultsToOnceAndNormalizesTimes(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 123456789, time.FixedZone("test", 8*60*60))
	store := &monitorStoreStub{}
	authorizer := &monitorAuthorizationStub{version: 7}
	service := newTestMonitorService(t, store, authorizer, now)
	command := validCreateMonitorCommand(now.Add(time.Hour))
	command.Policy.Mode = ""
	created, replayed, err := service.Create(context.Background(), "u1234567", command, "monitor-create-001")
	if err != nil || replayed || created.Status != monitor.StatusEnabled || created.Policy.Mode != monitor.ModeOnce ||
		created.AuthorizationVersion != 7 || created.NextCheckAt == nil || created.Lease != nil {
		t.Fatalf("Create() = %#v, replay=%t, err=%v", created, replayed, err)
	}
	if authorizer.calls != 1 || authorizer.ownerID != "u1234567" || authorizer.value.Condition.Kind != monitor.ConditionTask {
		t.Fatalf("authorization call = %#v", authorizer)
	}
	wantExpiry := command.Policy.ExpiresAt.UTC().Truncate(time.Microsecond)
	if !created.Policy.ExpiresAt.Equal(wantExpiry) || !created.CreatedAt.Equal(now.UTC().Truncate(time.Microsecond)) ||
		!created.NextCheckAt.Equal(now.UTC().Truncate(time.Microsecond)) {
		t.Fatalf("created times were not normalized: %#v", created)
	}
}

func TestMonitorServiceCapturesFileBaselineAndReplaysBeforeRecapture(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store := &monitorStoreStub{}
	authorizer := &monitorAuthorizationStub{version: 3}
	provider := &monitorFileBaselineProviderStub{baseline: monitor.FileBaseline{Exists: true, ServerObserved: true,
		SHA256Hex: "abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"}}
	service := newTestMonitorService(t, store, authorizer, now)
	if err := service.SetFileBaselineProvider(provider); err != nil {
		t.Fatal(err)
	}
	command := validCreateMonitorCommand(now.Add(time.Hour))
	command.Condition = monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
		Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
		Path: "reports/status.txt", Predicate: monitor.FileChanges,
	}}
	created, replayed, err := service.Create(context.Background(), "u1234567", command, "monitor-file-change-01")
	if err != nil || replayed || provider.calls != 1 || created.Condition.File == nil || created.Condition.File.Baseline == nil ||
		created.Condition.File.Baseline.SHA256Hex != provider.baseline.SHA256Hex || provider.ownerID != "u1234567" ||
		provider.condition.Baseline != nil || authorizer.calls != 2 || authorizer.value.Condition.File.Baseline == nil ||
		authorizer.value.Condition.File.Baseline.SHA256Hex != provider.baseline.SHA256Hex {
		t.Fatalf("Create() = %#v replay=%t provider=%#v auth=%#v err=%v", created, replayed, provider, authorizer.value, err)
	}

	store.replay, store.replayFound = created, true
	replayedRecord, replayed, err := service.Create(context.Background(), "u1234567", command, "monitor-file-change-01")
	if err != nil || !replayed || replayedRecord.ID != created.ID || provider.calls != 1 {
		t.Fatalf("Create() replay = %#v replay=%t provider calls=%d err=%v", replayedRecord, replayed, provider.calls, err)
	}
}

func TestMonitorServiceRejectsCallerSuppliedFileBaseline(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store := &monitorStoreStub{}
	service := newTestMonitorService(t, store, &monitorAuthorizationStub{version: 1}, now)
	command := validCreateMonitorCommand(now.Add(time.Hour))
	command.Condition = monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
		Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"},
		Path: "reports/status.txt", Predicate: monitor.FileChanges,
		Baseline: &monitor.FileBaseline{Exists: true,
			SHA256Hex: "abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"},
	}}
	if _, _, err := service.Create(context.Background(), "u1234567", command, "monitor-file-change-02"); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("caller supplied file baseline was accepted: %v", err)
	}
	if store.createCalls != 0 {
		t.Fatalf("monitor was persisted with a caller supplied baseline: create calls=%d", store.createCalls)
	}
}

func TestMonitorServiceCreateRejectsBadPolicyAndAuthorization(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		edit       func(*CreateMonitorCommand)
		authorizer *monitorAuthorizationStub
		wantCode   domain.ErrorCode
	}{
		{name: "repeat needs an interval", edit: func(command *CreateMonitorCommand) { command.Policy.Mode = monitor.ModeRepeat }},
		{name: "repeat interval is bounded", edit: func(command *CreateMonitorCommand) {
			command.Policy.Mode = monitor.ModeRepeat
			command.Policy.CheckInterval = 25 * time.Hour
		}},
		{name: "once cannot configure repeat interval", edit: func(command *CreateMonitorCommand) { command.Policy.CheckInterval = time.Minute }},
		{name: "expiry must be future", edit: func(command *CreateMonitorCommand) { command.Policy.ExpiresAt = now }},
		{name: "authorization failure", authorizer: &monitorAuthorizationStub{err: domain.NewError(domain.CodeForbidden, "monitor target is unavailable")}, wantCode: domain.CodeForbidden},
		{name: "authorization version required", authorizer: &monitorAuthorizationStub{version: 0}, wantCode: domain.CodeConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &monitorStoreStub{}
			authorizer := test.authorizer
			if authorizer == nil {
				authorizer = &monitorAuthorizationStub{version: 1}
			}
			service := newTestMonitorService(t, store, authorizer, now)
			command := validCreateMonitorCommand(now.Add(time.Hour))
			if test.edit != nil {
				test.edit(&command)
			}
			_, _, err := service.Create(context.Background(), "u1234567", command, "monitor-create-001")
			wantCode := test.wantCode
			if wantCode == "" {
				wantCode = domain.CodeInvalidArgument
			}
			if err == nil || domain.CodeOf(err) != wantCode {
				t.Fatalf("Create() error = %v, want %q", err, wantCode)
			}
			if store.createCalls != 0 {
				t.Fatalf("invalid monitor reached Store %d times", store.createCalls)
			}
		})
	}
}

func TestMonitorServiceOwnerBoundReadAndEmptyList(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	store := &monitorStoreStub{list: MonitorPage{Items: nil}}
	service := newTestMonitorService(t, store, &monitorAuthorizationStub{version: 1}, now)
	if _, err := service.Get(context.Background(), "u1234567", "n1234567"); err != nil {
		t.Fatal(err)
	}
	page, err := service.List(context.Background(), "u1234567", "", PageRequest{})
	if err != nil || page.Items == nil || len(page.Items) != 0 || store.requestedOwner != "u1234567" {
		t.Fatalf("List() = %#v, err=%v owner=%q", page, err, store.requestedOwner)
	}
	if _, err := service.Get(context.Background(), "u7654321", "n1234567"); err != nil {
		t.Fatalf("owner-bound lookup should delegate owner filter to Store: %v", err)
	}
	if store.requestedOwner != "u7654321" {
		t.Fatalf("lookup owner = %q", store.requestedOwner)
	}
	if _, err := service.List(context.Background(), "u1234567", "", PageRequest{Search: "raw condition"}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("unsupported search error = %v", err)
	}
}

func TestMonitorServiceResumeRequiresCurrentAuthorizationButStopDoesNot(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	current := validRecordForService(now)
	store := &monitorStoreStub{stored: current}
	authorizer := &monitorAuthorizationStub{version: current.AuthorizationVersion + 1}
	service := newTestMonitorService(t, store, authorizer, now)
	if _, err := service.Control(context.Background(), current.OwnerID, current.ID, monitor.ControlResume,
		current.Version, "monitor-resume-001"); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("resume with revoked authorization error = %v", err)
	}
	if store.controlCalls != 0 {
		t.Fatal("resume reached Store after authorization changed")
	}
	if _, err := service.Control(context.Background(), current.OwnerID, current.ID, monitor.ControlStop,
		current.Version, "monitor-stop-001"); err != nil {
		t.Fatalf("stop after target permission revocation should remain available: %v", err)
	}
	if store.controlCalls != 1 || store.requestedControl != monitor.ControlStop {
		t.Fatalf("stop call was not forwarded: calls=%d action=%q", store.controlCalls, store.requestedControl)
	}
}

func TestMonitorServiceProbeAuthorizationAndObservationCommit(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	value := validRecordForService(now)
	value.LeaseVersion = 1
	value.Lease = &monitor.Lease{Owner: "worker-1", Version: 1, Generation: value.Generation,
		AuthorizationVersion: value.AuthorizationVersion, ExpiresAt: now.Add(time.Minute)}
	store := &monitorStoreStub{commitAccepted: true, stored: value}
	authorizer := &monitorAuthorizationStub{version: value.AuthorizationVersion}
	service := newTestMonitorService(t, store, authorizer, now)
	if err := service.AuthorizeProbe(context.Background(), value); err != nil {
		t.Fatalf("AuthorizeProbe() error = %v", err)
	}
	observation := monitor.Observation{Outcome: monitor.OutcomeUncheckable, Reason: "target_unavailable",
		CheckedAt: now.Add(9 * time.Nanosecond)}
	_, accepted, err := service.CommitObservation(context.Background(), value.ID, value.OwnerID, *value.Lease, observation)
	if err != nil || !accepted || store.commitCalls != 1 || !store.requestedObservation.CheckedAt.Equal(observation.CheckedAt.UTC().Truncate(time.Microsecond)) {
		t.Fatalf("CommitObservation() accepted=%t calls=%d observation=%#v err=%v", accepted, store.commitCalls, store.requestedObservation, err)
	}
	authorizer.version++
	if err := service.AuthorizeProbe(context.Background(), value); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("probe after authorization change error = %v", err)
	}
	_, accepted, err = service.CommitObservation(context.Background(), value.ID, value.OwnerID, *value.Lease, observation)
	if err != nil || !accepted || store.requestedObservation.Outcome != monitor.OutcomeUncheckable ||
		store.requestedObservation.Reason != "authorization_changed" || store.requestedObservation.Evidence.StateCode != "" {
		t.Fatalf("commit after authorization change = %#v, accepted=%t err=%v", store.requestedObservation, accepted, err)
	}
}

func TestMonitorServiceClaimUsesBoundedDefaults(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	store := &monitorStoreStub{claim: nil}
	service := newTestMonitorService(t, store, &monitorAuthorizationStub{version: 1}, now)
	values, err := service.ClaimDue(context.Background(), "monitor-worker-1", 0)
	if err != nil || values == nil || len(values) != 0 || store.requestedLimit != defaultMonitorBatch {
		t.Fatalf("ClaimDue() = %#v, err=%v, limit=%d", values, err, store.requestedLimit)
	}
	if _, err := service.ClaimDue(context.Background(), "", 1); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("empty worker claim error = %v", err)
	}
}

func newTestMonitorService(t *testing.T, store *monitorStoreStub, authorizer *monitorAuthorizationStub, now time.Time) *MonitorService {
	t.Helper()
	service, err := NewMonitorService(store, authorizer, MonitorOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func validCreateMonitorCommand(expiresAt time.Time) CreateMonitorCommand {
	return CreateMonitorCommand{
		ConversationID: "c1234567",
		Condition:      conditionTaskForMonitorTest(),
		Policy:         monitor.Policy{Mode: monitor.ModeOnce, ExpiresAt: expiresAt},
		Action:         monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"},
	}
}

func conditionTaskForMonitorTest() monitor.Condition {
	return monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{
		TaskID: "q1234567", TaskRevision: 3, Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted,
	}}
}
func validRecordForService(now time.Time) monitor.Record {
	expires := now.Add(time.Hour)
	next := now
	return monitor.Record{
		Monitor: monitor.Monitor{OwnerID: "u1234567", ConversationID: "c1234567", Status: monitor.StatusEnabled,
			Condition: conditionTaskForMonitorTest(), Policy: monitor.Policy{Mode: monitor.ModeOnce, ExpiresAt: expires},
			Action: monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"}, Version: 1, AuthorizationVersion: 4},
		ID: "n1234567", Generation: 1, NextCheckAt: &next, CreatedAt: now, UpdatedAt: now,
	}
}
