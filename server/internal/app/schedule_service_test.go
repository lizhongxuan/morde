package app

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

type scheduleServiceStoreFake struct {
	ScheduleStore
	values              map[string]schedule.Schedule
	createCalls         int
	createRecords       []IdempotencyRecord
	createReplay        map[string]scheduleCreateReplay
	listCalls           int
	listOwner           string
	listHostIDs         []string
	listStatus          schedule.Status
	listPage            PageRequest
	listResult          SchedulePage
	dueCalls            int
	dueNow              time.Time
	dueLimit            int32
	dueErr              error
	dueCommits          []ScheduleOccurrenceCommit
	dueCommitKeys       map[string]struct{}
	dueCommitErr        error
	dueTaskCount        int
	getCalls            int
	getOwner            string
	getID               string
	updateCalls         int
	updateOwner         string
	updateRecord        IdempotencyRecord
	updateRecords       []IdempotencyRecord
	updateReplay        map[string]scheduleUpdateReplay
	updatedValue        schedule.Schedule
	updateExpected      int64
	setStatusCalls      int
	statusRecord        IdempotencyRecord
	statusID            string
	statusTarget        schedule.Status
	statusExpected      int64
	statusAuthorization task.Authorization
	statusReplay        map[string]scheduleStatusReplay
	runsCalls           int
	runsOwner           string
	runsID              string
	runsHostIDs         []string
	runsPage            PageRequest
	runsResult          ScheduleRunPage
	statusExpectedRunID string
	createErr           error
	getErr              error
	updateErr           error
	statusErr           error
	listErr             error
	runsErr             error
}

type scheduleCreateReplay struct {
	hash  []byte
	value schedule.Schedule
}

type scheduleStatusReplay struct {
	hash  []byte
	value schedule.Schedule
}

type scheduleUpdateReplay struct {
	hash  []byte
	value schedule.Schedule
}

type scheduleFollowupServiceStoreFake struct {
	*scheduleServiceStoreFake
	receipts        []schedule.FollowupReceipt
	completed       []ScheduleFollowupReceiptResult
	recordedRequest TaskWaitEventIngressRequest
	recordedEvent   task.TaskWaitEvent
	accepted        bool
	ingressErr      error
}

func (s *scheduleFollowupServiceStoreFake) ClaimDueScheduleFollowupReceipts(_ context.Context, leaseOwner string, _ time.Time, limit int32) ([]schedule.FollowupReceipt, error) {
	if !domain.ValidOperationID(leaseOwner) || limit < 1 {
		return nil, errors.New("invalid claim request")
	}
	claimed := append([]schedule.FollowupReceipt(nil), s.receipts...)
	if len(claimed) > int(limit) {
		claimed = claimed[:int(limit)]
	}
	for i := range claimed {
		claimed[i].Attempt++
	}
	return claimed, nil
}

func (s *scheduleFollowupServiceStoreFake) CompleteScheduleFollowupReceipt(_ context.Context, _ string, _ string, result ScheduleFollowupReceiptResult) error {
	s.completed = append(s.completed, result)
	return nil
}

func (s *scheduleFollowupServiceStoreFake) AuthorizeTaskWaitEvent(_ context.Context, request TaskWaitEventIngressRequest) (int64, error) {
	s.recordedRequest = request
	if s.ingressErr != nil {
		return 0, s.ingressErr
	}
	return 7, nil
}

func (s *scheduleFollowupServiceStoreFake) RecordTaskWaitEvent(_ context.Context, event task.TaskWaitEvent) (bool, error) {
	s.recordedEvent = event
	return s.accepted, s.ingressErr
}

func newScheduleServiceStoreFake() *scheduleServiceStoreFake {
	return &scheduleServiceStoreFake{
		values:       make(map[string]schedule.Schedule),
		createReplay: make(map[string]scheduleCreateReplay),
		updateReplay: make(map[string]scheduleUpdateReplay),
		statusReplay: make(map[string]scheduleStatusReplay),
	}
}

func (s *scheduleServiceStoreFake) CreateSchedule(_ context.Context, value schedule.Schedule, record IdempotencyRecord) (schedule.Schedule, bool, error) {
	s.createCalls++
	s.createRecords = append(s.createRecords, record)
	if s.createErr != nil {
		return schedule.Schedule{}, false, s.createErr
	}
	key := scheduleServiceIdempotencyMapKey(record)
	if prior, ok := s.createReplay[key]; ok {
		if !bytes.Equal(prior.hash, record.RequestHash) {
			return schedule.Schedule{}, false, domain.NewError(domain.CodeIdempotencyConflict, "idempotency key reused")
		}
		return prior.value, true, nil
	}
	s.values[value.ID] = value
	s.createReplay[key] = scheduleCreateReplay{hash: append([]byte(nil), record.RequestHash...), value: value}
	return value, false, nil
}

func (s *scheduleServiceStoreFake) ListSchedules(_ context.Context, ownerID string, hostIDs []string, status schedule.Status, page PageRequest) (SchedulePage, error) {
	s.listCalls++
	s.listOwner, s.listHostIDs, s.listStatus, s.listPage = ownerID, hostIDs, status, page
	return s.listResult, s.listErr
}

func (s *scheduleServiceStoreFake) ListDueSchedules(_ context.Context, now time.Time, limit int32) ([]schedule.Schedule, error) {
	s.dueCalls++
	s.dueNow, s.dueLimit = now, limit
	if s.dueErr != nil {
		return nil, s.dueErr
	}
	values := make([]schedule.Schedule, 0)
	for _, value := range s.values {
		if value.Status == schedule.StatusEnabled && value.NextCheckAt != nil && !value.NextCheckAt.After(now) {
			values = append(values, value)
		}
	}
	sort.Slice(values, func(i, j int) bool {
		if values[i].NextCheckAt.Equal(*values[j].NextCheckAt) {
			return values[i].ID < values[j].ID
		}
		return values[i].NextCheckAt.Before(*values[j].NextCheckAt)
	})
	if len(values) > int(limit) {
		values = values[:limit]
	}
	return values, nil
}

func (s *scheduleServiceStoreFake) CommitScheduleOccurrence(_ context.Context, commit ScheduleOccurrenceCommit) (schedule.Run, bool, error) {
	s.dueCommits = append(s.dueCommits, commit)
	if s.dueCommitErr != nil {
		return schedule.Run{}, false, s.dueCommitErr
	}
	if s.dueCommitKeys == nil {
		s.dueCommitKeys = make(map[string]struct{})
	}
	key := commit.ScheduleID + "\x00" + commit.Occurrence.Key
	if _, exists := s.dueCommitKeys[key]; exists {
		return schedule.Run{}, false, nil
	}
	value, ok := s.values[commit.ScheduleID]
	if !ok || value.OwnerID != commit.OwnerID || value.Status != schedule.StatusEnabled ||
		value.Version != commit.ExpectedVersion || value.ExecutionEpoch != commit.ExpectedEpoch || value.NextCheckAt == nil ||
		value.NextOccurrenceKey != commit.Occurrence.Key || !commit.Occurrence.CheckAt.Equal(*value.NextCheckAt) {
		return schedule.Run{}, false, nil
	}
	if value.Timing.Kind == schedule.TimingOnce {
		if commit.NextOccurrence != nil {
			return schedule.Run{}, false, errors.New("one-time schedule commit cannot have next occurrence")
		}
		value.Status = schedule.StatusCompleted
		value.Version++
		value.NextOccurrenceKey, value.NextRunAt, value.NextCheckAt = "", nil, nil
	} else {
		if commit.NextOccurrence == nil {
			return schedule.Run{}, false, errors.New("recurring schedule commit needs next occurrence")
		}
		expectedNext, err := schedule.NextOccurrence(value.Timing, value.NextOccurrenceKey)
		if err != nil {
			return schedule.Run{}, false, err
		}
		if expectedNext.Key != commit.NextOccurrence.Key || !expectedNext.CheckAt.Equal(commit.NextOccurrence.CheckAt) {
			return schedule.Run{}, false, errors.New("recurring schedule commit must advance one occurrence")
		}
		value.NextOccurrenceKey = commit.NextOccurrence.Key
		value.NextRunAt = commit.NextOccurrence.ScheduledAt
		nextCheckAt := commit.NextOccurrence.CheckAt
		value.NextCheckAt = &nextCheckAt
	}
	s.values[value.ID] = value
	s.dueCommitKeys[key] = struct{}{}
	if commit.Occurrence.Status == schedule.RunQueued {
		s.dueTaskCount++
	}
	return schedule.Run{ScheduleID: value.ID, ScheduleVersion: commit.ExpectedVersion,
		OccurrenceKey: commit.Occurrence.Key, ScheduledAt: commit.Occurrence.ScheduledAt,
		CoalescedCount: commit.Occurrence.CoalescedCount, Status: commit.Occurrence.Status,
		SkipReason: commit.Occurrence.SkipReason}, true, nil
}

func (s *scheduleServiceStoreFake) GetSchedule(_ context.Context, ownerID, id string) (schedule.Schedule, error) {
	s.getCalls++
	s.getOwner, s.getID = ownerID, id
	if s.getErr != nil {
		return schedule.Schedule{}, s.getErr
	}
	value, ok := s.values[id]
	if !ok || value.OwnerID != ownerID {
		return schedule.Schedule{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	return value, nil
}

func (s *scheduleServiceStoreFake) UpdateSchedule(_ context.Context, ownerID string, record IdempotencyRecord, value schedule.Schedule, expectedVersion int64) (schedule.Schedule, error) {
	s.updateCalls++
	s.updateOwner, s.updateRecord, s.updatedValue, s.updateExpected = ownerID, record, value, expectedVersion
	s.updateRecords = append(s.updateRecords, record)
	if s.updateErr != nil {
		return schedule.Schedule{}, s.updateErr
	}
	key := scheduleServiceIdempotencyMapKey(record)
	if prior, ok := s.updateReplay[key]; ok {
		if !bytes.Equal(prior.hash, record.RequestHash) {
			return schedule.Schedule{}, domain.NewError(domain.CodeIdempotencyConflict, "idempotency key reused")
		}
		return prior.value, nil
	}
	current, ok := s.values[value.ID]
	if !ok || current.OwnerID != ownerID {
		return schedule.Schedule{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	if current.Version != expectedVersion {
		return schedule.Schedule{}, domain.NewError(domain.CodeConflict, "schedule version changed")
	}
	value.Version = current.Version + 1
	s.values[value.ID] = value
	s.updatedValue = value
	s.updateReplay[key] = scheduleUpdateReplay{hash: append([]byte(nil), record.RequestHash...), value: value}
	return value, nil
}

func (s *scheduleServiceStoreFake) SetScheduleStatus(_ context.Context, record IdempotencyRecord, id string, target schedule.Status, expectedVersion int64, authorization task.Authorization, expectedRunID string) (schedule.Schedule, error) {
	s.setStatusCalls++
	s.statusRecord, s.statusID, s.statusTarget = record, id, target
	s.statusExpected, s.statusAuthorization, s.statusExpectedRunID = expectedVersion, authorization, expectedRunID
	if s.statusErr != nil {
		return schedule.Schedule{}, s.statusErr
	}
	key := scheduleServiceIdempotencyMapKey(record)
	if prior, ok := s.statusReplay[key]; ok {
		if !bytes.Equal(prior.hash, record.RequestHash) {
			return schedule.Schedule{}, domain.NewError(domain.CodeIdempotencyConflict, "idempotency key reused")
		}
		return prior.value, nil
	}
	current, ok := s.values[id]
	if !ok || current.OwnerID != record.OwnerID {
		return schedule.Schedule{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	if current.Version != expectedVersion {
		return schedule.Schedule{}, domain.NewError(domain.CodeConflict, "schedule version changed")
	}
	current.Status = target
	current.Version++
	current.Authorization = authorization
	s.values[id] = current
	s.statusReplay[key] = scheduleStatusReplay{hash: append([]byte(nil), record.RequestHash...), value: current}
	return current, nil
}

func (s *scheduleServiceStoreFake) ListScheduleRuns(_ context.Context, ownerID, id string, hostIDs []string, page PageRequest) (ScheduleRunPage, error) {
	s.runsCalls++
	s.runsOwner, s.runsID, s.runsHostIDs, s.runsPage = ownerID, id, hostIDs, page
	if value, ok := s.values[id]; !ok || value.OwnerID != ownerID {
		return ScheduleRunPage{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	return s.runsResult, s.runsErr
}

func scheduleServiceIdempotencyMapKey(record IdempotencyRecord) string {
	return record.OwnerID + "\x00" + record.Operation + "\x00" + record.Key
}

type scheduleServiceAuthorizerFake struct {
	actionCalls       int
	ownerID           string
	kind              identity.Kind
	tokenID           string
	hostID            string
	scopes            []identity.Scope
	requiredScope     identity.Scope
	actionErr         error
	hostErrors        map[string]error
	validateCalls     int
	validateOwnerID   string
	validateAuth      task.Authorization
	validateAuthError error
}

type scheduleTaskActionOnlyFake struct{}

func (scheduleTaskActionOnlyFake) AuthorizeTaskAction(context.Context, string, identity.Kind, string, string, []identity.Scope, identity.Scope) error {
	return nil
}

func (s *scheduleServiceAuthorizerFake) AuthorizeTaskAction(_ context.Context, ownerID string, kind identity.Kind, tokenID, hostID string, scopes []identity.Scope, required identity.Scope) error {
	s.actionCalls++
	s.ownerID, s.kind, s.tokenID, s.hostID, s.requiredScope = ownerID, kind, tokenID, hostID, required
	s.scopes = append([]identity.Scope(nil), scopes...)
	if err, ok := s.hostErrors[hostID]; ok {
		return err
	}
	return s.actionErr
}

func (s *scheduleServiceAuthorizerFake) ValidateScheduleAuthorization(_ context.Context, ownerID string, authorization task.Authorization) error {
	s.validateCalls++
	s.validateOwnerID, s.validateAuth = ownerID, authorization
	return s.validateAuthError
}

type scheduleServiceModelCatalogFake struct {
	configured bool
	err        error
	calls      int
	ownerID    string
	modelID    string
}

func (s *scheduleServiceModelCatalogFake) IsConfiguredModel(_ context.Context, ownerID, modelID string) (bool, error) {
	s.calls++
	s.ownerID, s.modelID = ownerID, modelID
	return s.configured, s.err
}

func newTestScheduleService(t *testing.T, store ScheduleStore, authorizer *scheduleServiceAuthorizerFake, models *scheduleServiceModelCatalogFake) *ScheduleService {
	t.Helper()
	service, err := NewScheduleService(store, authorizer, models)
	if err != nil {
		t.Fatalf("NewScheduleService(): %v", err)
	}
	return service
}

func validScheduleCommand() CreateScheduleCommand {
	return CreateScheduleCommand{
		HostID: "h1234567", ModelID: "model-a", Objective: "  check the weekly goal  ",
		Timing: validOnceScheduleTiming(),
		Budget: task.Budget{ActiveSeconds: 300, ToolCalls: 12, ModelTokens: 9000},
	}
}

func validOnceScheduleTiming() schedule.Timing {
	runAt := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	return schedule.Timing{Kind: schedule.TimingOnce, RunAt: runAt.Format(time.RFC3339), TimeZone: "UTC"}
}

func scheduleServicePrincipal() identity.Principal {
	return identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567",
	}
}

func clientSchedulePrincipal(scopes ...identity.Scope) identity.Principal {
	return identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindClient,
		TokenID: "t1234567", ClientInstallationID: "i1234567", Scopes: scopes,
	}
}

func validStoredSchedule(t *testing.T, status schedule.Status) schedule.Schedule {
	t.Helper()
	timing := validOnceScheduleTiming()
	first, err := schedule.FirstOccurrence(timing, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return schedule.Schedule{
		ID: "j1234567", OwnerID: "u1234567", Version: 4, Status: status, ExecutionEpoch: 1,
		HostID: "h1234567", ModelID: "model-a", Title: "Weekly goal", Objective: "check the weekly goal", Timing: timing,
		FileDeliveryIntent: task.FileDeliveryNone,
		Budget:             task.Budget{ActiveSeconds: 300, ToolCalls: 12, ModelTokens: 9000},
		Authorization:      task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567"},
		MisfirePolicy:      schedule.MisfireSkip,
		NotificationEvents: []schedule.NotificationEvent{schedule.NotifyCompleted, schedule.NotifyFailed, schedule.NotifyWaitingUser},
		NextOccurrenceKey:  first.Key, NextRunAt: first.ScheduledAt, NextCheckAt: &first.CheckAt,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
}

func TestScheduleFollowupCreateBindsOneTimePrivateWait(t *testing.T) {
	store := newScheduleServiceStoreFake()
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	followup := schedule.FollowupSpec{ConversationID: "c1234567", TaskID: "q1234567", TaskRevision: 4,
		WaitSequence: 2, EventType: "workspace_changed"}
	created, err := service.CreateFollowup(context.Background(), scheduleServicePrincipal(), validScheduleCommand(), followup, "schedule-followup-1")
	if err != nil {
		t.Fatalf("CreateFollowup() error: %v", err)
	}
	if created.Followup == nil || created.Followup.FollowupSpec != followup ||
		created.OriginConversationID != "" || store.createCalls != 1 {
		t.Fatalf("created follow-up Schedule = %#v; create calls = %d", created.Followup, store.createCalls)
	}
}

func TestScheduleFollowupReceiptDispatchIsStableAndFailsClosed(t *testing.T) {
	now := time.Date(2026, time.December, 8, 9, 0, 0, 0, time.UTC)
	baseReceipt := schedule.FollowupReceipt{ID: "o1234567", ScheduleID: "j1234567", OwnerID: "u1234567",
		ConversationID: "c1234567", TaskID: "q1234567", TaskRevision: 4, WaitSequence: 2,
		EventType: "workspace_changed", SourceAuthorizationVersion: 3, ConfigurationCurrent: true,
		OccurrenceKey: "once:2026-12-08T09:00:00Z", Status: schedule.FollowupReceiptPending}
	tests := []struct {
		name            string
		configurationOK bool
		accepted        bool
		ingressErr      error
		wantStatus      schedule.FollowupReceiptStatus
		wantFailure     string
		attempt         int
	}{
		{name: "dispatch existing exact wait", configurationOK: true, accepted: true, wantStatus: schedule.FollowupReceiptDispatched},
		{name: "stale wait is paused", configurationOK: true, accepted: false, wantStatus: schedule.FollowupReceiptPaused, wantFailure: "wait_not_current"},
		{name: "revoked config is paused", configurationOK: false, accepted: true, wantStatus: schedule.FollowupReceiptPaused, wantFailure: "authorization_changed"},
		{name: "transient failure retries", configurationOK: true, ingressErr: errors.New("temporary store outage"), wantStatus: schedule.FollowupReceiptPending, wantFailure: "temporarily_unavailable"},
		{name: "unknown after bounded attempts", configurationOK: true, ingressErr: errors.New("temporary store outage"), wantStatus: schedule.FollowupReceiptUnknown, wantFailure: "dispatch_outcome_unknown", attempt: 4},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			receipt := baseReceipt
			receipt.ConfigurationCurrent = test.configurationOK
			receipt.Attempt = test.attempt
			store := &scheduleFollowupServiceStoreFake{scheduleServiceStoreFake: newScheduleServiceStoreFake(),
				receipts: []schedule.FollowupReceipt{receipt}, accepted: test.accepted, ingressErr: test.ingressErr}
			service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
			processed, err := service.ProcessDue(context.Background(), now, 1)
			if err != nil || processed != 1 || len(store.completed) != 1 {
				t.Fatalf("ProcessDue() = processed %d, results %#v, err %v", processed, store.completed, err)
			}
			result := store.completed[0]
			if result.Status != test.wantStatus || result.FailureCode != test.wantFailure {
				t.Fatalf("completion = %#v, want status %q failure %q", result, test.wantStatus, test.wantFailure)
			}
			if test.wantStatus == schedule.FollowupReceiptPending && (result.NextAttemptAt == nil || !result.NextAttemptAt.After(now)) {
				t.Fatalf("retry result has no future retry: %#v", result)
			}
			if test.configurationOK && test.ingressErr == nil {
				if store.recordedRequest.EventID != baseReceipt.ID || store.recordedRequest.SourceID != baseReceipt.ScheduleID ||
					store.recordedRequest.SourceKind != task.TaskWaitEventSourceSchedule || store.recordedRequest.EventType != baseReceipt.EventType ||
					store.recordedRequest.TaskID != baseReceipt.TaskID || store.recordedRequest.TaskRevision != baseReceipt.TaskRevision ||
					store.recordedRequest.WaitSequence != baseReceipt.WaitSequence || store.recordedRequest.SourceAuthorizationVersion != baseReceipt.SourceAuthorizationVersion {
					t.Fatalf("ingress request was not bound to the receipt: %#v", store.recordedRequest)
				}
				if store.recordedEvent.EventID != baseReceipt.ID || store.recordedEvent.SourceKind != task.TaskWaitEventSourceSchedule {
					t.Fatalf("Task wait event did not retain stable receipt identity: %#v", store.recordedEvent)
				}
			}
		})
	}
}

func storedDailyScheduleForProcessing(t *testing.T, policy schedule.MisfirePolicy) schedule.Schedule {
	t.Helper()
	timing := schedule.Timing{Kind: schedule.TimingDaily, StartsOn: "2030-01-01", LocalTime: "09:00", TimeZone: "UTC"}
	createdAt := time.Date(2030, time.January, 1, 8, 0, 0, 0, time.UTC)
	first, err := schedule.FirstOccurrence(timing, createdAt)
	if err != nil {
		t.Fatalf("FirstOccurrence() = %v", err)
	}
	return schedule.Schedule{
		ID: "j1234567", OwnerID: "u1234567", Version: 2, Status: schedule.StatusEnabled, ExecutionEpoch: 3,
		HostID: "h1234567", ModelID: "model-a", Title: "Weekly goal", Objective: "check the weekly goal", Timing: timing,
		FileDeliveryIntent: task.FileDeliveryNone,
		Budget:             task.Budget{ActiveSeconds: 300, ToolCalls: 12, ModelTokens: 9000},
		Authorization:      task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567"},
		MisfirePolicy:      policy,
		NotificationEvents: []schedule.NotificationEvent{schedule.NotifyCompleted, schedule.NotifyFailed, schedule.NotifyWaitingUser},
		NextOccurrenceKey:  first.Key, NextRunAt: first.ScheduledAt, NextCheckAt: &first.CheckAt,
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
}

func TestScheduleProcessDueRecoversAfterServiceReconstructionWithoutDuplicateRun(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := storedDailyScheduleForProcessing(t, schedule.MisfireSkip)
	store.values[value.ID] = value
	now := *value.NextCheckAt

	// A transient authorization-store failure must leave the durable occurrence
	// due. A newly constructed service can retry it after the dependency recovers.
	unavailable := &scheduleServiceAuthorizerFake{
		validateAuthError: domain.NewError(domain.CodeInternal, "authorization store unavailable"),
	}
	firstService := newTestScheduleService(t, store, unavailable, &scheduleServiceModelCatalogFake{configured: true})
	processed, err := firstService.ProcessDue(context.Background(), now, 0)
	if processed != 0 || domain.CodeOf(err) != domain.CodeInternal || len(store.dueCommits) != 0 {
		t.Fatalf("ProcessDue() during authorization outage = processed %d commits %d err %v", processed, len(store.dueCommits), err)
	}
	if got := store.values[value.ID]; got.NextOccurrenceKey != value.NextOccurrenceKey || got.NextCheckAt == nil || !got.NextCheckAt.Equal(*value.NextCheckAt) {
		t.Fatalf("authorization outage advanced persisted schedule = %#v", got)
	}

	recoveredAuthorizer := &scheduleServiceAuthorizerFake{}
	restartedService := newTestScheduleService(t, store, recoveredAuthorizer, &scheduleServiceModelCatalogFake{configured: true})
	processed, err = restartedService.ProcessDue(context.Background(), now, 0)
	if err != nil || processed != 1 || len(store.dueCommits) != 1 || store.dueTaskCount != 1 {
		t.Fatalf("ProcessDue() after service reconstruction = processed %d commits %d tasks %d err %v", processed, len(store.dueCommits), store.dueTaskCount, err)
	}
	commit := store.dueCommits[0]
	if commit.ScheduleID != value.ID || commit.OwnerID != value.OwnerID || commit.ExpectedVersion != value.Version ||
		commit.ExpectedEpoch != value.ExecutionEpoch || commit.Occurrence.Key != value.NextOccurrenceKey || commit.Occurrence.Status != schedule.RunQueued {
		t.Fatalf("recovered occurrence commit = %#v", commit)
	}
	if recoveredAuthorizer.validateCalls != 1 || recoveredAuthorizer.validateOwnerID != value.OwnerID ||
		!reflect.DeepEqual(recoveredAuthorizer.validateAuth, value.Authorization) {
		t.Fatalf("recovered authorization check = owner %q auth %#v calls %d; want persisted owner/auth", recoveredAuthorizer.validateOwnerID, recoveredAuthorizer.validateAuth, recoveredAuthorizer.validateCalls)
	}

	// Polling again at the same instant must not enqueue the committed occurrence
	// a second time. The store is the durable boundary across service restarts.
	secondRestart := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	processed, err = secondRestart.ProcessDue(context.Background(), now, 0)
	if err != nil || processed != 0 || len(store.dueCommits) != 1 || store.dueTaskCount != 1 {
		t.Fatalf("repeated poll after service reconstruction = processed %d commits %d tasks %d err %v", processed, len(store.dueCommits), store.dueTaskCount, err)
	}
}

func TestScheduleProcessDuePersistsAuthorizationRevocationAsSkippedRun(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := storedDailyScheduleForProcessing(t, schedule.MisfireSkip)
	store.values[value.ID] = value
	authorizer := &scheduleServiceAuthorizerFake{
		validateAuthError: domain.NewError(domain.CodeForbidden, "schedule grant revoked"),
	}
	service := newTestScheduleService(t, store, authorizer, &scheduleServiceModelCatalogFake{configured: true})

	processed, err := service.ProcessDue(context.Background(), *value.NextCheckAt, 0)
	if err != nil || processed != 1 || len(store.dueCommits) != 1 || store.dueTaskCount != 0 {
		t.Fatalf("ProcessDue() after schedule authorization revocation = processed %d commits %d tasks %d err %v", processed, len(store.dueCommits), store.dueTaskCount, err)
	}
	commit := store.dueCommits[0]
	if commit.Occurrence.Status != schedule.RunSkipped || commit.Occurrence.SkipReason == nil ||
		*commit.Occurrence.SkipReason != schedule.SkipAuthorizationEnded || commit.ExpectedEpoch != value.ExecutionEpoch {
		t.Fatalf("revoked schedule occurrence = %#v, want authorization-ended skipped record", commit.Occurrence)
	}
	if authorizer.validateCalls != 1 || authorizer.validateOwnerID != value.OwnerID || !reflect.DeepEqual(authorizer.validateAuth, value.Authorization) {
		t.Fatalf("revocation check = owner %q auth %#v calls %d; want persisted schedule authorization", authorizer.validateOwnerID, authorizer.validateAuth, authorizer.validateCalls)
	}
}

func TestScheduleProcessDueSkipsEveryElapsedSlotAfterOutage(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := storedDailyScheduleForProcessing(t, schedule.MisfireSkip)
	store.values[value.ID] = value
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	now := time.Date(2030, time.January, 5, 10, 0, 0, 0, time.UTC)

	processed, err := service.ProcessDue(context.Background(), now, 0)
	if err != nil || processed != 5 || len(store.dueCommits) != 5 || store.dueTaskCount != 0 {
		t.Fatalf("ProcessDue() = processed %d commits %d tasks %d err %v", processed, len(store.dueCommits), store.dueTaskCount, err)
	}
	for index, commit := range store.dueCommits {
		wantKey := time.Date(2030, time.January, index+1, 9, 0, 0, 0, time.UTC).Format("2006-01-02T15:04")
		if commit.Occurrence.Key != wantKey || commit.Occurrence.Status != schedule.RunMissed || commit.Occurrence.SkipReason != nil {
			t.Fatalf("missed occurrence %d = %#v, want %s missed", index, commit.Occurrence, wantKey)
		}
	}
	latest := store.values[value.ID]
	if latest.NextOccurrenceKey != "2030-01-06T09:00" || latest.NextCheckAt == nil ||
		!latest.NextCheckAt.Equal(time.Date(2030, time.January, 6, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("schedule after missed slots = %#v, want next future occurrence", latest)
	}
}

func TestScheduleProcessDueRunsAtMostOneCatchUpAfterOutage(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := storedDailyScheduleForProcessing(t, schedule.MisfireRunOnce)
	store.values[value.ID] = value
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	now := time.Date(2030, time.January, 5, 10, 0, 0, 0, time.UTC)

	processed, err := service.ProcessDue(context.Background(), now, 0)
	if err != nil || processed != 5 || len(store.dueCommits) != 5 || store.dueTaskCount != 1 {
		t.Fatalf("ProcessDue() = processed %d commits %d tasks %d err %v", processed, len(store.dueCommits), store.dueTaskCount, err)
	}
	for index, commit := range store.dueCommits[:len(store.dueCommits)-1] {
		if commit.Occurrence.Status != schedule.RunMissed || commit.Occurrence.Key != time.Date(2030, time.January, index+1, 9, 0, 0, 0, time.UTC).Format("2006-01-02T15:04") {
			t.Fatalf("prior coalesced occurrence %d = %#v, want missed", index, commit.Occurrence)
		}
	}
	last := store.dueCommits[len(store.dueCommits)-1]
	if last.Occurrence.Key != "2030-01-05T09:00" || last.Occurrence.Status != schedule.RunQueued || last.Occurrence.CoalescedCount != 4 ||
		last.NextOccurrence == nil || last.NextOccurrence.Key != "2030-01-06T09:00" {
		t.Fatalf("catch-up occurrence = %#v next=%#v, want one latest run coalescing four missed slots", last.Occurrence, last.NextOccurrence)
	}
}

func TestScheduleProcessDueCoalescesEveryNHoursByElapsedTime(t *testing.T) {
	store := newScheduleServiceStoreFake()
	createdAt := time.Date(2030, time.March, 10, 6, 59, 30, 0, time.UTC)
	timing := schedule.Timing{Kind: schedule.TimingEveryNHours, IntervalHours: 1, TimeZone: "America/New_York"}
	first, err := schedule.FirstOccurrence(timing, createdAt)
	if err != nil {
		t.Fatalf("FirstOccurrence() = %v", err)
	}
	value := storedDailyScheduleForProcessing(t, schedule.MisfireRunOnce)
	value.Timing = timing
	value.NextOccurrenceKey, value.NextRunAt, value.NextCheckAt = first.Key, first.ScheduledAt, &first.CheckAt
	value.CreatedAt, value.UpdatedAt = createdAt, createdAt
	store.values[value.ID] = value
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	now := first.CheckAt.Add(4*time.Hour + 20*time.Minute)

	processed, err := service.ProcessDue(context.Background(), now, 0)
	if err != nil || processed != 5 || len(store.dueCommits) != 5 || store.dueTaskCount != 1 {
		t.Fatalf("ProcessDue() = processed %d commits %d tasks %d err %v", processed, len(store.dueCommits), store.dueTaskCount, err)
	}
	latest := store.dueCommits[len(store.dueCommits)-1]
	if latest.Occurrence.Key != "every_n_hours:2030-03-10T11:00:30Z" || latest.Occurrence.Status != schedule.RunQueued ||
		latest.Occurrence.CoalescedCount != 4 || latest.NextOccurrence == nil ||
		latest.NextOccurrence.Key != "every_n_hours:2030-03-10T12:00:30Z" {
		t.Fatalf("catch-up occurrence = %#v next=%#v", latest.Occurrence, latest.NextOccurrence)
	}
}

func TestScheduleProcessDueHonorsOneMinuteMisfireGrace(t *testing.T) {
	for _, test := range []struct {
		name       string
		delay      time.Duration
		wantStatus schedule.RunStatus
		wantTasks  int
	}{
		{name: "at grace boundary", delay: schedule.MisfireGrace, wantStatus: schedule.RunQueued, wantTasks: 1},
		{name: "past grace boundary", delay: schedule.MisfireGrace + time.Nanosecond, wantStatus: schedule.RunMissed},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newScheduleServiceStoreFake()
			value := storedDailyScheduleForProcessing(t, schedule.MisfireSkip)
			store.values[value.ID] = value
			service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
			now := value.NextCheckAt.Add(test.delay)

			processed, err := service.ProcessDue(context.Background(), now, 0)
			if err != nil || processed != 1 || len(store.dueCommits) != 1 || store.dueCommits[0].Occurrence.Status != test.wantStatus || store.dueTaskCount != test.wantTasks {
				t.Fatalf("ProcessDue() = processed %d commits %#v tasks %d err %v", processed, store.dueCommits, store.dueTaskCount, err)
			}
		})
	}
}

func TestScheduleProcessDueRejectsBatchLargerThanStoreLimit(t *testing.T) {
	store := newScheduleServiceStoreFake()
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	processed, err := service.ProcessDue(context.Background(), time.Now().UTC(), 101)
	if processed != 0 || domain.CodeOf(err) != domain.CodeInvalidArgument || store.dueCalls != 0 {
		t.Fatalf("ProcessDue(limit=101) = processed %d err=%v store calls=%d", processed, err, store.dueCalls)
	}
}

func TestNewScheduleServiceRequiresStoreAuthorizerValidatorAndModelCatalog(t *testing.T) {
	authorizer := &scheduleServiceAuthorizerFake{}
	models := &scheduleServiceModelCatalogFake{configured: true}
	if _, err := NewScheduleService(nil, authorizer, models); err == nil {
		t.Fatal("NewScheduleService accepted nil store")
	}
	if _, err := NewScheduleService(newScheduleServiceStoreFake(), nil, models); err == nil {
		t.Fatal("NewScheduleService accepted nil authorizer")
	}
	if _, err := NewScheduleService(newScheduleServiceStoreFake(), authorizer, nil); err == nil {
		t.Fatal("NewScheduleService accepted nil model catalog")
	}
	if _, err := NewScheduleService(newScheduleServiceStoreFake(), scheduleTaskActionOnlyFake{}, models); err == nil {
		t.Fatal("NewScheduleService accepted an authorizer without schedule authorization validation")
	}
}

func TestScheduleCreateAppliesDefaultsAndUsesIdempotencyRecord(t *testing.T) {
	store := newScheduleServiceStoreFake()
	authorizer := &scheduleServiceAuthorizerFake{}
	models := &scheduleServiceModelCatalogFake{configured: true}
	service := newTestScheduleService(t, store, authorizer, models)
	principal := scheduleServicePrincipal()
	command := validScheduleCommand()

	created, err := service.Create(context.Background(), principal, command, "schedule-create-001")
	if err != nil {
		t.Fatalf("Create() = %#v, %v", created, err)
	}
	if !schedule.ValidID(created.ID) || created.OwnerID != principal.UserID || created.Status != schedule.StatusEnabled ||
		created.Version != 1 || created.MisfirePolicy != schedule.MisfireSkip ||
		created.BudgetPolicyVersion != schedule.BudgetPolicyLegacyFixed || created.BudgetProtection != nil ||
		created.FileDeliveryIntent != task.FileDeliveryNone ||
		!reflect.DeepEqual(created.NotificationEvents, []schedule.NotificationEvent{schedule.NotifyCompleted, schedule.NotifyFailed, schedule.NotifyWaitingUser}) ||
		created.NextOccurrenceKey == "" || created.NextCheckAt == nil || created.ExecutionEpoch < 1 {
		t.Fatalf("created Schedule missing normalized state/defaults: %#v", created)
	}
	if created.Title != strings.TrimSpace(command.Objective) || created.Objective != strings.TrimSpace(command.Objective) || store.createCalls != 1 || len(store.createRecords) != 1 {
		t.Fatalf("Create() did not default title, normalize objective, or persist: title=%q objective=%q calls=%d records=%#v", created.Title, created.Objective, store.createCalls, store.createRecords)
	}
	record := store.createRecords[0]
	if record.OwnerID != principal.UserID || record.Operation != "schedule.create" || record.Key != "schedule-create-001" ||
		record.ResourceID != created.ID || len(record.RequestHash) != 32 || store.values[created.ID].ID != created.ID {
		t.Fatalf("schedule create idempotency record = %#v", record)
	}
	if authorizer.actionCalls != 1 || authorizer.ownerID != principal.UserID || authorizer.hostID != command.HostID ||
		authorizer.requiredScope != identity.ScopeScheduleManage || models.ownerID != principal.UserID || models.modelID != command.ModelID {
		t.Fatalf("create authorization/model checks not applied: auth=%+v models=%+v", authorizer, models)
	}

	replayed, err := service.Create(context.Background(), principal, command, "schedule-create-001")
	if err != nil || replayed.ID != created.ID || store.createCalls != 2 || !bytes.Equal(store.createRecords[0].RequestHash, store.createRecords[1].RequestHash) {
		t.Fatalf("idempotent Create() = %#v, %v calls=%d records=%#v", replayed, err, store.createCalls, store.createRecords)
	}
	changed := command
	changed.Objective = "different request"
	if _, err := service.Create(context.Background(), principal, changed, "schedule-create-001"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Create() reused key with changed request error = %v", err)
	}
}

func TestScheduleCreateRejectsUncalibratedBudgetProtection(t *testing.T) {
	store := newScheduleServiceStoreFake()
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	command := validScheduleCommand()
	command.BudgetPolicyVersion = schedule.BudgetPolicyAutoRenew
	command.BudgetProtection = &schedule.BudgetProtection{CalibrationVersion: "candidate", WindowSeconds: 3600,
		MaxActiveSeconds: 1800, MaxToolCalls: 100, MaxModelTokens: 50000}
	if _, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-create-uncalibrated"); domain.CodeOf(err) != domain.CodeInvalidState || store.createCalls != 0 {
		t.Fatalf("uncalibrated schedule budget protection error=%v create calls=%d; want rejection before persistence", err, store.createCalls)
	}
}

func TestScheduleCreateRequiresExplicitPersonalRuleSelectionAndHashesIt(t *testing.T) {
	store := newScheduleServiceStoreFake()
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	principal := scheduleServicePrincipal()

	plain := validScheduleCommand()
	createdPlain, err := service.Create(context.Background(), principal, plain, "schedule-rule-opt-in-plain")
	if err != nil || createdPlain.PersonalRule != nil || store.values[createdPlain.ID].PersonalRule != nil {
		t.Fatalf("schedule without explicit rule selection = %#v, %v; want no binding", createdPlain.PersonalRule, err)
	}

	selected := validScheduleCommand()
	selected.PersonalRule = &schedule.PersonalRuleSelection{CandidateID: "r_00000001", CandidateRevision: 3}
	created, err := service.Create(context.Background(), principal, selected, "schedule-rule-opt-in-selected")
	if err != nil || created.PersonalRule == nil || created.PersonalRule.CandidateID != selected.PersonalRule.CandidateID ||
		created.PersonalRule.CandidateRevision != selected.PersonalRule.CandidateRevision ||
		created.PersonalRule.SourceMemoryID != "" || created.PersonalRule.SourceMemoryRevision != 0 {
		t.Fatalf("explicit schedule rule selection = %#v, %v; want only caller-selected candidate identity", created.PersonalRule, err)
	}
	if stored := store.values[created.ID].PersonalRule; stored == nil || *stored != *created.PersonalRule {
		t.Fatalf("schedule store input personal rule = %#v, want %#v", stored, created.PersonalRule)
	}

	changed := selected
	changed.PersonalRule = &schedule.PersonalRuleSelection{CandidateID: "r_00000001", CandidateRevision: 4}
	if _, err := service.Create(context.Background(), principal, changed, "schedule-rule-opt-in-selected"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("reusing schedule idempotency key with changed rule revision error = %v, want idempotency_conflict", err)
	}
}

func TestScheduleCreateKeepsDisplayTitleSeparateAndHashesIt(t *testing.T) {
	store := newScheduleServiceStoreFake()
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	command := validScheduleCommand()
	command.Objective = "  send the exact model instruction  "
	title := "  Weekly summary  "
	command.Title = &title

	created, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-title-create-01")
	if err != nil || created.Title != "Weekly summary" || created.Objective != "send the exact model instruction" {
		t.Fatalf("Create() title/objective = %q/%q, %v", created.Title, created.Objective, err)
	}
	changed := command
	changedTitle := "Different display name"
	changed.Title = &changedTitle
	if _, err := service.Create(context.Background(), scheduleServicePrincipal(), changed, "schedule-title-create-01"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Create() reused key after title changed: %v", err)
	}
}

func TestScheduleCreateKeepsEveryNHoursAnchorAndHashesIt(t *testing.T) {
	store := newScheduleServiceStoreFake()
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	command := validScheduleCommand()
	anchor := "2030-03-10T06:00:30.123456Z"
	command.Timing = schedule.Timing{Kind: schedule.TimingEveryNHours, IntervalHours: 6, TimeZone: "UTC", AnchorAt: anchor}

	created, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-anchor-create-01")
	if err != nil || created.Timing.AnchorAt != anchor {
		t.Fatalf("Create() anchor = %q, %v", created.Timing.AnchorAt, err)
	}
	changed := command
	changed.Timing.AnchorAt = "2030-03-10T07:00:30.123456Z"
	if _, err := service.Create(context.Background(), scheduleServicePrincipal(), changed, "schedule-anchor-create-01"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Create() reused key after anchor changed: %v", err)
	}
}

func TestScheduleCreateRejectsInvalidTimingAnchor(t *testing.T) {
	for _, timing := range []schedule.Timing{
		{Kind: schedule.TimingEveryNHours, IntervalHours: 1, TimeZone: "UTC", AnchorAt: "2030-03-10T06:00:30"},
		{Kind: schedule.TimingDaily, StartsOn: "2030-03-10", LocalTime: "06:00", TimeZone: "UTC", AnchorAt: "2030-03-10T06:00:30Z"},
	} {
		store := newScheduleServiceStoreFake()
		service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
		command := validScheduleCommand()
		command.Timing = timing
		if _, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-anchor-invalid-01"); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Fatalf("Create() accepted invalid timing %#v: %v", timing, err)
		}
		if store.createCalls != 0 {
			t.Fatalf("invalid timing reached storage: %#v", timing)
		}
	}
}

func TestScheduleCreateRejectsInvalidTitleBeforeCollaborators(t *testing.T) {
	for _, title := range []string{" \t ", strings.Repeat("t", 32769)} {
		store := newScheduleServiceStoreFake()
		authorizer := &scheduleServiceAuthorizerFake{}
		service := newTestScheduleService(t, store, authorizer, &scheduleServiceModelCatalogFake{configured: true})
		command := validScheduleCommand()
		command.Title = &title
		if _, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-title-invalid-01"); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Fatalf("Create() title length %d error = %v", len(title), err)
		}
		if store.createCalls != 0 || authorizer.actionCalls != 0 {
			t.Fatalf("invalid title reached collaborators: store=%d authorization=%d", store.createCalls, authorizer.actionCalls)
		}
	}
}

func TestScheduleCreateAcceptsHostlessModelOnlyAndRejectsHostCapabilities(t *testing.T) {
	store := newScheduleServiceStoreFake()
	authorizer := &scheduleServiceAuthorizerFake{}
	models := &scheduleServiceModelCatalogFake{configured: true}
	service := newTestScheduleService(t, store, authorizer, models)
	command := validScheduleCommand()
	command.HostID = ""
	command.Objective = "Check the goal and answer in chat"

	created, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-hostless-create-001")
	if err != nil || created.HostID != "" || store.createCalls != 1 || authorizer.actionCalls != 0 {
		t.Fatalf("hostless model schedule create = %#v, %v; store calls=%d authorizer calls=%d", created, err, store.createCalls, authorizer.actionCalls)
	}

	for _, test := range []struct {
		name   string
		mutate func(*CreateScheduleCommand)
	}{
		{
			name: "computer observation",
			mutate: func(value *CreateScheduleCommand) {
				value.Observation = &schedule.ObservationSpec{URL: "https://example.test/status", Selector: "#status", Field: schedule.ObservationText}
			},
		},
		{
			name: "workspace file request",
			mutate: func(value *CreateScheduleCommand) {
				value.FileDeliveryIntent = task.FileDeliveryRequired
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			caseStore := newScheduleServiceStoreFake()
			caseAuthorizer := &scheduleServiceAuthorizerFake{}
			caseService := newTestScheduleService(t, caseStore, caseAuthorizer, &scheduleServiceModelCatalogFake{configured: true})
			invalid := validScheduleCommand()
			invalid.HostID = ""
			invalid.Objective = "Check the goal and answer in chat"
			test.mutate(&invalid)
			if _, err := caseService.Create(context.Background(), scheduleServicePrincipal(), invalid, "schedule-hostless-create-002"); domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("Create() error = %v, want invalid_argument", err)
			}
			if caseStore.createCalls != 0 || caseAuthorizer.actionCalls != 0 {
				t.Fatalf("unsupported hostless schedule reached collaborators: store=%d host authorization=%d", caseStore.createCalls, caseAuthorizer.actionCalls)
			}
		})
	}
}

func TestScheduleFileDeliveryIntentDoesNotUseObjectiveText(t *testing.T) {
	store := newScheduleServiceStoreFake()
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	command := validScheduleCommand()
	command.Objective = "Create a PDF report in the Workspace"

	created, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-intent-no-text-classify")
	if err != nil || created.FileDeliveryIntent != task.FileDeliveryNone || store.createCalls != 1 {
		t.Fatalf("objective text changed structured intent: schedule=%#v calls=%d err=%v", created, store.createCalls, err)
	}
}

func TestScheduleCreateRejectsUnresolvedOrUnsupportedFileDeliveryIntent(t *testing.T) {
	for _, intent := range []task.FileDeliveryIntent{task.FileDeliveryRequired, task.FileDeliveryUnclear} {
		t.Run(string(intent), func(t *testing.T) {
			store := newScheduleServiceStoreFake()
			service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
			command := validScheduleCommand()
			command.FileDeliveryIntent = intent
			if _, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-intent-unsupported"); domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("Create() intent %q error = %v, want invalid_argument", intent, err)
			}
			if store.createCalls != 0 {
				t.Fatalf("unsupported intent reached store %d times", store.createCalls)
			}
		})
	}
}

func TestScheduleUpdateCanUnbindOnlyWithoutHostCapabilities(t *testing.T) {
	store := newScheduleServiceStoreFake()
	original := validStoredSchedule(t, schedule.StatusEnabled)
	store.values[original.ID] = original
	authorizer := &scheduleServiceAuthorizerFake{}
	service := newTestScheduleService(t, store, authorizer, &scheduleServiceModelCatalogFake{configured: true})
	noHost := ""
	fileIntent := task.FileDeliveryRequired
	command := UpdateScheduleCommand{ExpectedVersion: original.Version, HostID: &noHost, FileDeliveryIntent: &fileIntent}
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), original.ID, command, "schedule-hostless-update-001"); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("Update() unbound workspace request error = %v, want invalid_argument", err)
	}
	if store.updateCalls != 0 || authorizer.actionCalls != 0 {
		t.Fatalf("rejected unbind reached collaborators: store=%d host authorization=%d", store.updateCalls, authorizer.actionCalls)
	}

	objective := "Check the goal and answer in chat"
	command.Objective = &objective
	command.FileDeliveryIntent = nil
	updated, err := service.Update(context.Background(), scheduleServicePrincipal(), original.ID, command, "schedule-hostless-update-002")
	if err != nil || updated.HostID != "" || updated.Objective != objective || authorizer.actionCalls != 0 {
		t.Fatalf("Update() hostless model schedule = %#v, %v; host authorization=%d", updated, err, authorizer.actionCalls)
	}

	observationStore := newScheduleServiceStoreFake()
	observing := validStoredSchedule(t, schedule.StatusEnabled)
	observation := schedule.ObservationSpec{URL: "https://example.test/status", Selector: "#status", Field: schedule.ObservationText}
	observing.Observation = &observation
	observing.ObservationConfigHash = observation.ConfigHash()
	observationStore.values[observing.ID] = observing
	observationAuthorizer := &scheduleServiceAuthorizerFake{}
	observationService := newTestScheduleService(t, observationStore, observationAuthorizer, &scheduleServiceModelCatalogFake{configured: true})
	if _, err := observationService.Update(context.Background(), scheduleServicePrincipal(), observing.ID,
		UpdateScheduleCommand{ExpectedVersion: observing.Version, HostID: &noHost}, "schedule-hostless-update-003"); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("Update() unbound observation error = %v, want invalid_argument", err)
	}
	if observationStore.updateCalls != 0 || observationAuthorizer.actionCalls != 0 {
		t.Fatalf("unbound observation reached collaborators: store=%d host authorization=%d", observationStore.updateCalls, observationAuthorizer.actionCalls)
	}
}

func TestScheduleActionAllowsHostlessModelOnlySchedule(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := validStoredSchedule(t, schedule.StatusDisabled)
	value.HostID = ""
	value.Objective = "Check the goal and answer in chat"
	store.values[value.ID] = value
	authorizer := &scheduleServiceAuthorizerFake{}
	service := newTestScheduleService(t, store, authorizer, &scheduleServiceModelCatalogFake{configured: true})

	result, err := service.Action(context.Background(), scheduleServicePrincipal(), value.ID, ScheduleActionCommand{
		Action: schedule.ActionEnable, ExpectedVersion: value.Version,
	}, "schedule-hostless-action-001")
	if err != nil || result.Schedule.Status != schedule.StatusEnabled || authorizer.actionCalls != 0 {
		t.Fatalf("Action() hostless schedule = %#v, %v; host authorization=%d", result, err, authorizer.actionCalls)
	}
}

func TestScheduleProcessDueProcessesHostlessModelSchedule(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := storedDailyScheduleForProcessing(t, schedule.MisfireSkip)
	value.HostID = ""
	value.Objective = "Check the goal and answer in chat"
	store.values[value.ID] = value
	authorizer := &scheduleServiceAuthorizerFake{}
	service := newTestScheduleService(t, store, authorizer, &scheduleServiceModelCatalogFake{configured: true})

	processed, err := service.ProcessDue(context.Background(), *value.NextCheckAt, 1)
	if err != nil || processed != 1 || store.dueTaskCount != 1 || authorizer.validateCalls != 1 {
		t.Fatalf("ProcessDue() hostless = processed %d, task count %d, authorization checks %d, err %v",
			processed, store.dueTaskCount, authorizer.validateCalls, err)
	}
}

func TestScheduleCreateValidatesIANAZoneAndScheduleRule(t *testing.T) {
	for _, test := range []struct {
		name   string
		timing schedule.Timing
	}{
		{name: "unknown timezone", timing: schedule.Timing{Kind: schedule.TimingOnce, RunAt: "2030-01-01T09:00:00Z", TimeZone: "Mars/Olympus"}},
		{name: "duplicate weekdays", timing: schedule.Timing{Kind: schedule.TimingWeekly, StartsOn: "2030-01-01", LocalTime: "09:00", TimeZone: "UTC", Weekdays: []int{1, 1}}},
		{name: "weekday outside ISO range", timing: schedule.Timing{Kind: schedule.TimingWeekly, StartsOn: "2030-01-01", LocalTime: "09:00", TimeZone: "UTC", Weekdays: []int{8}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newScheduleServiceStoreFake()
			authorizer := &scheduleServiceAuthorizerFake{}
			models := &scheduleServiceModelCatalogFake{configured: true}
			service := newTestScheduleService(t, store, authorizer, models)
			command := validScheduleCommand()
			command.Timing = test.timing
			if _, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-create-002"); domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("Create() error = %v, want invalid_argument", err)
			}
			if store.createCalls != 0 {
				t.Fatalf("invalid rule reached storage: CreateSchedule calls=%d", store.createCalls)
			}
		})
	}
}

func TestScheduleCreateRequiresSessionOrScheduleGrantAndHostAuthorization(t *testing.T) {
	store := newScheduleServiceStoreFake()
	authorizer := &scheduleServiceAuthorizerFake{}
	models := &scheduleServiceModelCatalogFake{configured: true}
	service := newTestScheduleService(t, store, authorizer, models)
	command := validScheduleCommand()

	readOnlyClient := clientSchedulePrincipal(identity.ScopeScheduleRead)
	if _, err := service.Create(context.Background(), readOnlyClient, command, "schedule-create-003"); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("Create() with read-only client error = %v", err)
	}
	apiKey := identity.Principal{UserID: "u1234567", Kind: identity.KindAPIKey, TokenID: "t1234567", Scopes: []identity.Scope{identity.ScopeScheduleRead, identity.ScopeScheduleManage}}
	if _, err := service.Create(context.Background(), apiKey, command, "schedule-create-004"); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("Create() with API key error = %v", err)
	}
	if store.createCalls != 0 || authorizer.actionCalls != 0 || models.calls != 0 {
		t.Fatalf("unauthorized create reached collaborators: store=%d authorizer=%d models=%d", store.createCalls, authorizer.actionCalls, models.calls)
	}

	authorizer.actionErr = domain.NewError(domain.CodeForbidden, "host permission denied")
	if _, err := service.Create(context.Background(), scheduleServicePrincipal(), command, "schedule-create-005"); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Create() without host authorization error = %v, want not_found", err)
	}
	if authorizer.requiredScope != identity.ScopeScheduleManage || models.calls != 0 || store.createCalls != 0 {
		t.Fatalf("host authorization was bypassed or model checked early: auth=%+v models=%d store=%d", authorizer, models.calls, store.createCalls)
	}
}

func TestScheduleGetIsOwnerScopedAndRequiresReadCredential(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := validStoredSchedule(t, schedule.StatusEnabled)
	store.values[value.ID] = value
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})

	owner := scheduleServicePrincipal()
	if got, err := service.Get(context.Background(), owner, value.ID); err != nil || got.ID != value.ID || store.getOwner != owner.UserID {
		t.Fatalf("owner Get() = %#v, %v owner=%q", got, err, store.getOwner)
	}
	otherOwner := owner
	otherOwner.UserID = "u7654321"
	if _, err := service.Get(context.Background(), otherOwner, value.ID); domain.CodeOf(err) != domain.CodeNotFound || store.getOwner != otherOwner.UserID {
		t.Fatalf("cross-owner Get() error=%v owner=%q, want owner-scoped not_found", err, store.getOwner)
	}
	readlessClient := clientSchedulePrincipal(identity.ScopeScheduleManage)
	before := store.getCalls
	if _, err := service.Get(context.Background(), readlessClient, value.ID); domain.CodeOf(err) != domain.CodeForbidden || store.getCalls != before {
		t.Fatalf("client without read scope Get() error=%v store calls=%d", err, store.getCalls)
	}
	invalidToken := owner
	invalidToken.TokenID = ""
	if _, err := service.Get(context.Background(), invalidToken, value.ID); domain.CodeOf(err) != domain.CodeUnauthenticated || store.getCalls != before {
		t.Fatalf("invalid credential Get() error=%v store calls=%d", err, store.getCalls)
	}
}

func TestScheduleCreateRequiresConfiguredModel(t *testing.T) {
	store := newScheduleServiceStoreFake()
	authorizer := &scheduleServiceAuthorizerFake{}
	models := &scheduleServiceModelCatalogFake{configured: false}
	service := newTestScheduleService(t, store, authorizer, models)
	if _, err := service.Create(context.Background(), scheduleServicePrincipal(), validScheduleCommand(), "schedule-create-006"); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Create() with unconfigured model error = %v, want not_found", err)
	}
	if models.ownerID != "u1234567" || models.modelID != "model-a" || store.createCalls != 0 {
		t.Fatalf("configured model check = %+v, storage calls=%d", models, store.createCalls)
	}
}

func TestScheduleUpdateUsesExpectedVersionAndRevalidatesHostAndModel(t *testing.T) {
	store := newScheduleServiceStoreFake()
	original := validStoredSchedule(t, schedule.StatusEnabled)
	store.values[original.ID] = original
	authorizer := &scheduleServiceAuthorizerFake{}
	models := &scheduleServiceModelCatalogFake{configured: true}
	service := newTestScheduleService(t, store, authorizer, models)
	newObjective := "Create a PDF report in the Workspace"
	command := UpdateScheduleCommand{
		ExpectedVersion: original.Version, Objective: &newObjective,
	}
	updated, err := service.Update(context.Background(), scheduleServicePrincipal(), original.ID, command, "schedule-update-001")
	if err != nil || updated.Objective != newObjective || updated.Version != original.Version+1 || updated.FileDeliveryIntent != task.FileDeliveryNone {
		t.Fatalf("Update() = %#v, %v", updated, err)
	}
	if store.getOwner != original.OwnerID || store.updateOwner != original.OwnerID || store.updateExpected != original.Version ||
		store.updateRecord.OwnerID != original.OwnerID || store.updateRecord.Operation != "schedule.update" ||
		store.updateRecord.ResourceID != original.ID || store.updateRecord.Key != "schedule-update-001" || len(store.updateRecord.RequestHash) != 32 ||
		store.updatedValue.Objective != newObjective || store.updatedValue.Authorization.Kind != string(identity.KindSession) ||
		authorizer.requiredScope != identity.ScopeScheduleManage || models.ownerID != original.OwnerID || models.modelID != original.ModelID {
		t.Fatalf("Update() skipped owner/version/host/model validation: store=%+v auth=%+v models=%+v", store, authorizer, models)
	}
	replay, err := service.Update(context.Background(), scheduleServicePrincipal(), original.ID, command, "schedule-update-001")
	if err != nil || replay.Version != updated.Version || store.updateCalls != 2 ||
		!bytes.Equal(store.updateRecords[0].RequestHash, store.updateRecords[1].RequestHash) {
		t.Fatalf("idempotent Update() = %#v, %v calls=%d records=%#v", replay, err, store.updateCalls, store.updateRecords)
	}
	changedObjective := "different request"
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), original.ID, UpdateScheduleCommand{
		ExpectedVersion: original.Version, Objective: &changedObjective,
	}, "schedule-update-001"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Update() reused key for changed request error = %v, want idempotency conflict", err)
	}

	before := store.updateCalls
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), original.ID, UpdateScheduleCommand{ExpectedVersion: 0}, "schedule-update-002"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.updateCalls != before {
		t.Fatalf("Update() accepted missing version: err=%v calls=%d", err, store.updateCalls)
	}
	stale := original.Version - 1
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), original.ID, UpdateScheduleCommand{ExpectedVersion: stale}, "schedule-update-stale-01"); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("Update() stale expected_version error = %v, want conflict", err)
	}

	completed := validStoredSchedule(t, schedule.StatusCompleted)
	store.values[completed.ID] = completed
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), completed.ID, UpdateScheduleCommand{ExpectedVersion: completed.Version}, "schedule-update-done-01"); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("Update() completed schedule error = %v, want invalid_state", err)
	}
}

func TestScheduleUpdatePreservesOrChangesTitleWithoutChangingObjective(t *testing.T) {
	store := newScheduleServiceStoreFake()
	original := validStoredSchedule(t, schedule.StatusEnabled)
	original.Title = "Original display name"
	original.Objective = "original model instruction"
	store.values[original.ID] = original
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	principal := scheduleServicePrincipal()

	preserved, err := service.Update(context.Background(), principal, original.ID,
		UpdateScheduleCommand{ExpectedVersion: original.Version}, "schedule-title-update-01")
	if err != nil || preserved.Title != original.Title || preserved.Objective != original.Objective {
		t.Fatalf("Update() without title changed schedule text: title=%q objective=%q err=%v", preserved.Title, preserved.Objective, err)
	}

	requestedTitle := "  Updated display name  "
	updated, err := service.Update(context.Background(), principal, original.ID,
		UpdateScheduleCommand{ExpectedVersion: preserved.Version, Title: &requestedTitle}, "schedule-title-update-02")
	if err != nil || updated.Title != "Updated display name" || updated.Objective != original.Objective {
		t.Fatalf("Update() changed objective with title: title=%q objective=%q err=%v", updated.Title, updated.Objective, err)
	}
	updateCommand := UpdateScheduleCommand{ExpectedVersion: preserved.Version, Title: &requestedTitle}
	if _, err := service.Update(context.Background(), principal, original.ID, updateCommand, "schedule-title-update-02"); err != nil {
		t.Fatalf("replay same title update: %v", err)
	}
	differentTitle := "Different title"
	if _, err := service.Update(context.Background(), principal, original.ID,
		UpdateScheduleCommand{ExpectedVersion: preserved.Version, Title: &differentTitle}, "schedule-title-update-02"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Update() reused key after title changed: %v", err)
	}
	blankTitle := " \t "
	before := store.updateCalls
	if _, err := service.Update(context.Background(), principal, original.ID,
		UpdateScheduleCommand{ExpectedVersion: updated.Version, Title: &blankTitle}, "schedule-title-update-04"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.updateCalls != before {
		t.Fatalf("Update() accepted blank title: err=%v calls=%d", err, store.updateCalls)
	}
}

func TestScheduleActionsEnableDisableAndReplayIdempotently(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := validStoredSchedule(t, schedule.StatusDisabled)
	store.values[value.ID] = value
	authorizer := &scheduleServiceAuthorizerFake{}
	models := &scheduleServiceModelCatalogFake{configured: true}
	service := newTestScheduleService(t, store, authorizer, models)
	principal := scheduleServicePrincipal()

	enable := ScheduleActionCommand{Action: schedule.ActionEnable, ExpectedVersion: value.Version}
	first, err := service.Action(context.Background(), principal, value.ID, enable, "schedule-enable-001")
	if err != nil || first.Schedule.Status != schedule.StatusEnabled || first.Schedule.Version != value.Version+1 {
		t.Fatalf("enable Action() = %#v, %v", first, err)
	}
	if store.statusTarget != schedule.StatusEnabled || store.statusExpected != value.Version ||
		store.statusRecord.Operation != "schedule.action" || store.statusRecord.OwnerID != principal.UserID ||
		store.statusRecord.ResourceID != value.ID || store.statusRecord.Key != "schedule-enable-001" || len(store.statusRecord.RequestHash) != 32 {
		t.Fatalf("enable status write/idempotency = %+v", store)
	}

	replay, err := service.Action(context.Background(), principal, value.ID, enable, "schedule-enable-001")
	if err != nil || replay.Schedule.Version != first.Schedule.Version || replay.Schedule.Status != schedule.StatusEnabled || store.setStatusCalls != 2 ||
		!bytes.Equal(store.statusReplay[scheduleServiceIdempotencyMapKey(store.statusRecord)].hash, store.statusRecord.RequestHash) {
		t.Fatalf("enable replay = %#v, %v calls=%d", replay, err, store.setStatusCalls)
	}

	if _, err := service.Action(context.Background(), principal, value.ID, ScheduleActionCommand{
		Action: schedule.ActionDisable, ExpectedVersion: value.Version,
	}, "schedule-enable-001"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("reusing enable key for disable error = %v, want idempotency conflict", err)
	}

	disable := ScheduleActionCommand{Action: schedule.ActionDisable, ExpectedVersion: first.Schedule.Version}
	second, err := service.Action(context.Background(), principal, value.ID, disable, "schedule-disable-001")
	if err != nil || second.Schedule.Status != schedule.StatusDisabled || second.Schedule.Version != first.Schedule.Version+1 ||
		store.statusTarget != schedule.StatusDisabled || store.statusExpected != first.Schedule.Version {
		t.Fatalf("disable Action() = %#v, %v status=%+v", second, err, store)
	}
	if authorizer.actionCalls != 4 || authorizer.requiredScope != identity.ScopeScheduleManage {
		t.Fatalf("schedule host authorization calls=%d last scope=%q", authorizer.actionCalls, authorizer.requiredScope)
	}
}

func TestScheduleClientGrantCanReadAndManageButReadOnlyCannotManage(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := validStoredSchedule(t, schedule.StatusEnabled)
	store.values[value.ID] = value
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	readOnly := clientSchedulePrincipal(identity.ScopeScheduleRead)
	page, err := service.List(context.Background(), readOnly, schedule.StatusEnabled, PageRequest{})
	if err != nil || page.Items == nil || store.listOwner != readOnly.UserID {
		t.Fatalf("client schedule read = %#v, %v", page, err)
	}
	if _, err := service.Action(context.Background(), readOnly, value.ID, ScheduleActionCommand{
		Action: schedule.ActionDisable, ExpectedVersion: value.Version,
	}, "schedule-client-deny-01"); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("read-only client Action() error = %v, want forbidden", err)
	}
	if store.setStatusCalls != 0 {
		t.Fatalf("read-only client reached status storage %d times", store.setStatusCalls)
	}

	grant := clientSchedulePrincipal(identity.ScopeScheduleRead, identity.ScopeScheduleManage)
	result, err := service.Action(context.Background(), grant, value.ID, ScheduleActionCommand{
		Action: schedule.ActionDisable, ExpectedVersion: value.Version,
	}, "schedule-client-disable-01")
	if err != nil || result.Schedule.Status != schedule.StatusDisabled || store.statusAuthorization.Kind != string(identity.KindClient) ||
		!reflect.DeepEqual(store.statusAuthorization.Scopes, []string{string(identity.ScopeScheduleRead), string(identity.ScopeScheduleManage)}) {
		t.Fatalf("granted client action = %#v, %v auth=%+v", result, err, store.statusAuthorization)
	}

	extraScope := clientSchedulePrincipal(identity.ScopeScheduleRead, identity.ScopeScheduleManage, identity.ScopeTaskRead)
	if _, err := service.Action(context.Background(), extraScope, value.ID, ScheduleActionCommand{
		Action: schedule.ActionDisable, ExpectedVersion: value.Version,
	}, "schedule-client-extra-01"); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("client grant with extra scope error = %v, want forbidden", err)
	}
}

func TestScheduleDisableCanRequestCurrentRunCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		action    schedule.Action
		runAction schedule.CurrentRunAction
		runID     string
		valid     bool
	}{
		{"continue", schedule.ActionDisable, schedule.CurrentRunContinue, "", true},
		{"explicit cancel", schedule.ActionDisable, schedule.CurrentRunCancel, "y1234567", true},
		{"cancel without run ID", schedule.ActionDisable, schedule.CurrentRunCancel, "", false},
		{"invalid run ID", schedule.ActionDisable, schedule.CurrentRunCancel, "q1234567", false},
		{"enable cannot cancel", schedule.ActionEnable, schedule.CurrentRunCancel, "y1234567", false},
		{"run ID cannot be passed to continue", schedule.ActionDisable, schedule.CurrentRunContinue, "y1234567", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newScheduleServiceStoreFake()
			value := validStoredSchedule(t, schedule.StatusEnabled)
			store.values[value.ID] = value
			service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
			result, err := service.Action(context.Background(), scheduleServicePrincipal(), value.ID, ScheduleActionCommand{
				Action: tc.action, ExpectedVersion: value.Version, CurrentRunAction: tc.runAction, ExpectedRunID: tc.runID,
			}, "schedule-cancel-run-001")
			if tc.valid {
				if err != nil || result.Schedule.Status != schedule.StatusDisabled || store.setStatusCalls != 1 ||
					store.statusExpected != value.Version || store.statusExpectedRunID != tc.runID || store.statusRecord.Operation != "schedule.action" {
					t.Fatalf("schedule action = %#v, %v", result, err)
				}
				return
			}
			if domain.CodeOf(err) != domain.CodeInvalidArgument || store.setStatusCalls != 0 {
				t.Fatalf("invalid schedule action = %#v, %v, calls %d", result, err, store.setStatusCalls)
			}
		})
	}
}

func TestScheduleListAndRunsValidateStatusAndPaginationBounds(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := validStoredSchedule(t, schedule.StatusEnabled)
	store.values[value.ID] = value
	store.listResult = SchedulePage{Items: nil, NextCursor: "list-next"}
	store.runsResult = ScheduleRunPage{Items: nil, NextCursor: "runs-next"}
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	principal := scheduleServicePrincipal()

	listed, err := service.List(context.Background(), principal, schedule.StatusDisabled, PageRequest{})
	if err != nil || listed.Items == nil || listed.NextCursor != "list-next" || store.listOwner != principal.UserID ||
		store.listHostIDs != nil || store.listStatus != schedule.StatusDisabled || store.listPage != (PageRequest{Limit: 50}) {
		t.Fatalf("default List() = %#v, %v store=%+v", listed, err, store)
	}
	runs, err := service.Runs(context.Background(), principal, value.ID, PageRequest{Cursor: "run-cursor"})
	if err != nil || runs.Items == nil || runs.NextCursor != "runs-next" || store.runsOwner != principal.UserID ||
		store.runsID != value.ID || store.runsHostIDs != nil || store.runsPage != (PageRequest{Limit: 50, Cursor: "run-cursor"}) {
		t.Fatalf("default Runs() = %#v, %v store=%+v", runs, err, store)
	}

	for _, test := range []struct {
		name   string
		status schedule.Status
		page   PageRequest
	}{
		{name: "invalid status", status: schedule.Status("archived"), page: PageRequest{Limit: 10}},
		{name: "negative limit", status: schedule.StatusEnabled, page: PageRequest{Limit: -1}},
		{name: "limit over maximum", status: schedule.StatusEnabled, page: PageRequest{Limit: 101}},
		{name: "cursor over maximum", status: schedule.StatusEnabled, page: PageRequest{Limit: 10, Cursor: strings.Repeat("x", 1025)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := store.listCalls
			if _, err := service.List(context.Background(), principal, test.status, test.page); domain.CodeOf(err) != domain.CodeInvalidArgument || store.listCalls != before {
				t.Fatalf("List() err=%v calls=%d, want invalid_argument before store", err, store.listCalls)
			}
		})
	}
	for _, page := range []PageRequest{{Limit: -1}, {Limit: 101}, {Limit: 1, Cursor: strings.Repeat("x", 1025)}} {
		before := store.runsCalls
		if _, err := service.Runs(context.Background(), principal, value.ID, page); domain.CodeOf(err) != domain.CodeInvalidArgument || store.runsCalls != before {
			t.Errorf("Runs(%+v) err=%v calls=%d, want invalid_argument before store", page, err, store.runsCalls)
		}
	}
}

func TestScheduleUpdateKeepsEveryNHoursAnchorAndHashesIt(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := validStoredSchedule(t, schedule.StatusEnabled)
	store.values[value.ID] = value
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	anchor := "2030-03-10T06:00:30.123456Z"
	timing := schedule.Timing{Kind: schedule.TimingEveryNHours, IntervalHours: 6, TimeZone: "UTC", AnchorAt: anchor}
	command := UpdateScheduleCommand{ExpectedVersion: value.Version, Timing: &timing}

	updated, err := service.Update(context.Background(), scheduleServicePrincipal(), value.ID, command, "schedule-anchor-update-01")
	if err != nil || updated.Timing.AnchorAt != anchor || updated.Version != value.Version+1 {
		t.Fatalf("Update() anchored timing/version = %#v, %v", updated, err)
	}
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), value.ID, command, "schedule-anchor-update-01"); err != nil {
		t.Fatalf("replay same anchored update: %v", err)
	}
	changed := timing
	changed.AnchorAt = "2030-03-10T07:00:30.123456Z"
	command.Timing = &changed
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), value.ID, command, "schedule-anchor-update-01"); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Update() reused key after anchor changed: %v", err)
	}
}

func TestScheduleUpdateRejectsInvalidTimingBeforeStorage(t *testing.T) {
	store := newScheduleServiceStoreFake()
	value := validStoredSchedule(t, schedule.StatusEnabled)
	store.values[value.ID] = value
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	invalid := schedule.Timing{Kind: schedule.TimingDaily, StartsOn: "2030-02-31", LocalTime: "25:00", TimeZone: "Not/AZone"}
	if _, err := service.Update(context.Background(), scheduleServicePrincipal(), value.ID, UpdateScheduleCommand{
		ExpectedVersion: value.Version, Timing: &invalid,
	}, "schedule-update-invalid-01"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.updateCalls != 0 {
		t.Fatalf("Update() invalid timing error=%v update calls=%d", err, store.updateCalls)
	}
}

func TestScheduleServiceStoreErrorsPropagate(t *testing.T) {
	store := newScheduleServiceStoreFake()
	store.listErr = errors.New("store unavailable")
	service := newTestScheduleService(t, store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	if _, err := service.List(context.Background(), scheduleServicePrincipal(), "", PageRequest{}); err == nil || !strings.Contains(err.Error(), "store unavailable") {
		t.Fatalf("List() store error = %v", err)
	}
}

type scheduleOriginPollStore struct {
	*scheduleServiceStoreFake
	originLimit int32
}

func (s *scheduleOriginPollStore) DeliverScheduleOriginResults(_ context.Context, limit int32) error {
	s.originLimit = limit
	return nil
}

func TestScheduleProcessDuePollsReadyOriginResultsWithNoDueRuns(t *testing.T) {
	store := &scheduleOriginPollStore{scheduleServiceStoreFake: newScheduleServiceStoreFake()}
	service, err := NewScheduleService(store, &scheduleServiceAuthorizerFake{}, &scheduleServiceModelCatalogFake{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	processed, err := service.ProcessDue(context.Background(), time.Now().UTC(), 3)
	if err != nil || processed != 0 || store.originLimit != 3 {
		t.Fatalf("scheduled result polling depends on starting a run: processed=%d limit=%d err=%v", processed, store.originLimit, err)
	}
}
