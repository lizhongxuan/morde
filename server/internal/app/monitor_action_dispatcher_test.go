package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

type monitorActionStoreFake struct {
	claims          []MonitorActionClaim
	claimErr        error
	current         bool
	currentErr      error
	accepted        bool
	acceptedErr     error
	notificationN   int
	notificationErr error
	completedN      int
	completeErr     error
	cancelled       []string
	cancelErr       error
	retried         []string
	retryDelays     []time.Duration
	retryErr        error
}

func (store *monitorActionStoreFake) ClaimMonitorActions(_ context.Context, _ string, _ int32, _ time.Duration) ([]MonitorActionClaim, error) {
	return append([]MonitorActionClaim(nil), store.claims...), store.claimErr
}

func (store *monitorActionStoreFake) IsCurrentMonitorAction(_ context.Context, _ MonitorActionClaim) (bool, error) {
	return store.current, store.currentErr
}

func (store *monitorActionStoreFake) HasAcceptedMonitorWaitEvent(_ context.Context, _ MonitorActionClaim) (bool, error) {
	return store.accepted, store.acceptedErr
}

func (store *monitorActionStoreFake) EnqueueMonitorNotification(_ context.Context, _ MonitorActionClaim) error {
	store.notificationN++
	return store.notificationErr
}

func (store *monitorActionStoreFake) CompleteMonitorAction(_ context.Context, _ MonitorActionClaim) error {
	store.completedN++
	return store.completeErr
}

func (store *monitorActionStoreFake) CancelMonitorAction(_ context.Context, _ MonitorActionClaim, code string) error {
	store.cancelled = append(store.cancelled, code)
	return store.cancelErr
}

func (store *monitorActionStoreFake) RetryMonitorAction(_ context.Context, _ MonitorActionClaim, code string, delay time.Duration) error {
	store.retried = append(store.retried, code)
	store.retryDelays = append(store.retryDelays, delay)
	return store.retryErr
}

type monitorActionReaderFake struct {
	record monitor.Record
	err    error
}

func (reader monitorActionReaderFake) Get(context.Context, string, string) (monitor.Record, error) {
	return reader.record, reader.err
}

func newMonitorActionDispatcherTest(t *testing.T, action monitor.Action) (*MonitorActionDispatcher, *monitorActionStoreFake,
	*monitorActionReaderFake, *monitorAuthorizationStub, *taskWaitEventIngressAuthorizerStub, *taskWaitEventIngressStoreStub) {
	t.Helper()
	now := time.Now().UTC()
	record := monitor.Record{
		Monitor: monitor.Monitor{
			OwnerID: "u1234567", ConversationID: "c1234567", Status: monitor.StatusSatisfied,
			Condition: monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{
				TaskID: "q1234567", TaskRevision: 4, Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted,
			}},
			Policy: monitor.Policy{Mode: monitor.ModeOnce, ExpiresAt: now.Add(time.Hour)},
			Action: action, Version: 1, AuthorizationVersion: 8,
		},
		ID: "n1234567", Generation: 2, LeaseVersion: 3,
		LastObservation: &monitor.Observation{Outcome: monitor.OutcomeSatisfied, CheckedAt: now},
		CreatedAt:       now, UpdatedAt: now,
	}
	claim := MonitorActionClaim{
		ID: "o1234567", OwnerID: record.OwnerID, MonitorID: record.ID, Generation: record.Generation,
		MonitorVersion: record.Version, AuthorizationVersion: record.AuthorizationVersion, ObservationLease: 3,
		ActionKind: action.Kind, ClaimOwner: "monitor-action-worker", ClaimVersion: 1, Attempts: 1,
		ConfigDigest: MonitorActionConfigDigest(record.Monitor), ClaimExpiresAt: now.Add(time.Minute),
	}
	if action.Kind == monitor.ActionResume {
		claim.TaskID, claim.TaskRevision, claim.WaitSequence, claim.EventType = action.TaskID,
			action.TaskRevision, action.WaitSequence, action.EventType
	}
	store := &monitorActionStoreFake{claims: []MonitorActionClaim{claim}, current: true}
	reader := &monitorActionReaderFake{record: record}
	authorizer := &monitorAuthorizationStub{version: record.AuthorizationVersion}
	waitAuthorizer := &taskWaitEventIngressAuthorizerStub{version: 9}
	waitStore := &taskWaitEventIngressStoreStub{accepted: true}
	ingress, err := NewTaskWaitEventIngress(waitAuthorizer, waitStore)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewMonitorActionDispatcher(MonitorActionDispatcherOptions{
		Monitors: reader, Store: store, Authorizer: authorizer, WaitIngress: ingress,
	})
	if err != nil {
		t.Fatal(err)
	}
	return dispatcher, store, reader, authorizer, waitAuthorizer, waitStore
}

func TestMonitorActionDispatcherEnqueuesOwnerScopedNotification(t *testing.T) {
	dispatcher, store, _, authorizer, _, _ := newMonitorActionDispatcherTest(t,
		monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"})
	processed, err := dispatcher.ProcessPending(context.Background(), "worker-a", 10)
	if err != nil || processed != 1 || store.notificationN != 1 || len(store.cancelled) != 0 ||
		authorizer.calls != 1 || authorizer.ownerID != "u1234567" {
		t.Fatalf("ProcessPending() = %d, %v; notifications=%d cancels=%v authorization=%#v",
			processed, err, store.notificationN, store.cancelled, authorizer)
	}
}

func TestMonitorActionDispatcherBindsResumeToStableExactWait(t *testing.T) {
	action := monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 4,
		WaitSequence: 7, EventType: "workspace_changed"}
	dispatcher, store, _, _, waitAuthorizer, waitStore := newMonitorActionDispatcherTest(t, action)
	processed, err := dispatcher.ProcessPending(context.Background(), "worker-a", 10)
	if err != nil || processed != 1 || store.completedN != 1 || len(waitAuthorizer.request.EventID) == 0 || waitStore.calls != 1 {
		t.Fatalf("ProcessPending() = %d, %v; completed=%d wait=%#v store calls=%d",
			processed, err, store.completedN, waitAuthorizer.request, waitStore.calls)
	}
	claim := store.claims[0]
	request := waitAuthorizer.request
	if request.TaskID != action.TaskID || request.OwnerID != "u1234567" || request.TaskRevision != 4 ||
		request.WaitSequence != 7 || request.EventID != claim.ID || request.EventType != action.EventType ||
		request.SourceKind != task.TaskWaitEventSourceMonitor || request.SourceID != claim.MonitorID ||
		request.SourceAuthorizationVersion != claim.Generation {
		t.Fatalf("TaskWaitEventIngress request = %#v", request)
	}
}

func TestMonitorActionDispatcherAllowsZeroTaskRevision(t *testing.T) {
	action := monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 0,
		WaitSequence: 7, EventType: "workspace_changed"}
	dispatcher, store, _, _, waitAuthorizer, waitStore := newMonitorActionDispatcherTest(t, action)
	processed, err := dispatcher.ProcessPending(context.Background(), "worker-zero-revision", 10)
	if err != nil || processed != 1 || store.completedN != 1 || waitStore.calls != 1 ||
		waitAuthorizer.request.TaskRevision != 0 || waitStore.event.TaskRevision != 0 {
		t.Fatalf("zero-revision resume = processed %d err=%v completed=%d ingress=%#v event=%#v",
			processed, err, store.completedN, waitAuthorizer.request, waitStore.event)
	}
}

func TestMonitorActionDispatcherRecoversWaitReceiptAfterRestart(t *testing.T) {
	action := monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 4,
		WaitSequence: 7, EventType: "workspace_changed"}
	dispatcher, store, _, authorizer, waitAuthorizer, waitStore := newMonitorActionDispatcherTest(t, action)
	store.accepted = true // The event was committed before the previous worker crashed.
	processed, err := dispatcher.ProcessPending(context.Background(), "monitor-action-restarted", 10)
	if err != nil || processed != 1 || store.completedN != 1 || waitStore.calls != 0 ||
		authorizer.calls != 0 || waitAuthorizer.called {
		t.Fatalf("replayed wait receipt = processed %d err=%v complete=%d ingress=%d monitor auth=%d wait auth=%t",
			processed, err, store.completedN, waitStore.calls, authorizer.calls, waitAuthorizer.called)
	}
}

func TestMonitorActionDispatcherCancelsRevokedAndSupersededOccurrences(t *testing.T) {
	t.Run("authorization revoked", func(t *testing.T) {
		dispatcher, store, _, authorizer, _, _ := newMonitorActionDispatcherTest(t,
			monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"})
		authorizer.version++
		processed, err := dispatcher.ProcessPending(context.Background(), "worker-a", 10)
		if err != nil || processed != 1 || store.notificationN != 0 || len(store.cancelled) != 1 || store.cancelled[0] != "authorization_changed" {
			t.Fatalf("revoked action processing = %d, %v; notifications=%d canceled=%v", processed, err, store.notificationN, store.cancelled)
		}
	})
	t.Run("observation superseded", func(t *testing.T) {
		dispatcher, store, _, authorizer, _, _ := newMonitorActionDispatcherTest(t,
			monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"})
		store.current = false
		processed, err := dispatcher.ProcessPending(context.Background(), "worker-a", 10)
		if err != nil || processed != 1 || store.notificationN != 0 || len(store.cancelled) != 1 || store.cancelled[0] != "observation_superseded" || authorizer.calls != 0 {
			t.Fatalf("superseded action processing = %d, %v; notifications=%d canceled=%v authorizer calls=%d",
				processed, err, store.notificationN, store.cancelled, authorizer.calls)
		}
	})
}

func TestMonitorActionDispatcherCancelsStaleWaitAndBlocksCreateTaskWithoutContract(t *testing.T) {
	t.Run("stale wait", func(t *testing.T) {
		action := monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 4,
			WaitSequence: 7, EventType: "workspace_changed"}
		dispatcher, store, _, _, waitAuthorizer, waitStore := newMonitorActionDispatcherTest(t, action)
		waitAuthorizer.err = domain.NewError(domain.CodeConflict, "wait is stale")
		processed, err := dispatcher.ProcessPending(context.Background(), "worker-a", 10)
		if err != nil || processed != 1 || store.completedN != 0 || len(store.cancelled) != 1 || store.cancelled[0] != "wait_not_current" || waitStore.calls != 0 {
			t.Fatalf("stale wait processing = %d, %v; completed=%d canceled=%v store calls=%d",
				processed, err, store.completedN, store.cancelled, waitStore.calls)
		}
	})
	t.Run("create task contract missing", func(t *testing.T) {
		dispatcher, store, _, _, _, _ := newMonitorActionDispatcherTest(t,
			monitor.Action{Kind: monitor.ActionCreateTask, ConversationID: "c1234567", Objective: "follow up"})
		processed, err := dispatcher.ProcessPending(context.Background(), "worker-a", 10)
		if err != nil || processed != 1 || store.notificationN != 0 || store.completedN != 0 ||
			len(store.cancelled) != 1 || store.cancelled[0] != "create_task_contract_missing" {
			t.Fatalf("create_task processing = %d, %v; notifications=%d completed=%d canceled=%v",
				processed, err, store.notificationN, store.completedN, store.cancelled)
		}
	})
}

func TestMonitorActionDispatcherSchedulesTransientRetryWithoutSensitiveErrorText(t *testing.T) {
	dispatcher, store, _, authorizer, _, _ := newMonitorActionDispatcherTest(t,
		monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"})
	authorizer.err = errors.New("private workspace path in lower-level error")
	processed, err := dispatcher.ProcessPending(context.Background(), "worker-a", 10)
	if err != nil || processed != 1 || len(store.retried) != 1 || store.retried[0] != "authorization_check_failed" ||
		len(store.cancelled) != 0 || len(store.retryDelays) != 1 || store.retryDelays[0] != time.Second {
		t.Fatalf("transient retry = %d, %v; retried=%v delays=%v cancelled=%v", processed, err, store.retried, store.retryDelays, store.cancelled)
	}
}
