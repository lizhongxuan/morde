package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestTaskLeaseRenewDelayStaysInsideShortenedBudgetLease(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	expiresAt := now.Add(6 * time.Second)
	if got, want := taskLeaseRenewDelay(10*time.Second, &expiresAt, now), 2*time.Second; got != want {
		t.Fatalf("renew delay = %s, want %s", got, want)
	}
	expiresAt = now.Add(3 * time.Millisecond)
	if got, want := taskLeaseRenewDelay(10*time.Second, &expiresAt, now), time.Millisecond; got != want {
		t.Fatalf("near-expiry renew delay = %s, want %s", got, want)
	}
}

func TestTaskExecutionStoppedLogUsesSafeDiagnosticFields(t *testing.T) {
	const rawError = "provider-token=must-not-be-logged"
	err := cloudDSHToolExecutionFailure{
		diagnostic: cloudDSHToolExecutionDiagnostic{
			Stage: "execute", ReasonCode: "tool_execution_failed", ToolName: "mcp_call",
			CallID: "call-local-1", Dispatch: "result_unknown", ErrorType: "*errors.errorString",
		},
		cause: errors.New(rawError),
	}
	core, logs := observer.New(zap.ErrorLevel)
	zap.New(core).Error("task execution stopped", taskExecutionStoppedFields("q1234567", err)...)
	if entries := logs.All(); len(entries) != 1 {
		t.Fatalf("logged task execution failures = %d, want 1", len(entries))
	} else {
		fields := entries[0].ContextMap()
		if fields["task_id"] != "q1234567" || fields["failure_reason"] != "tool_execution_failed" ||
			fields["tool_name"] != "mcp_call" || fields["tool_call_id"] != "call-local-1" ||
			fields["tool_dispatch_status"] != "result_unknown" || fields["tool_error_type"] != "*errors.errorString" {
			t.Fatalf("safe diagnostic fields = %#v", fields)
		}
		if _, exists := fields["error"]; exists || fmt.Sprint(fields) == rawError || containsTaskLogMarker(fields, rawError) {
			t.Fatalf("raw task execution error leaked to log fields: %#v", fields)
		}
	}
}

func TestTaskExecutionStoppedLogAddsOnlyModelBudgetEnvelopeCounts(t *testing.T) {
	err := domain.NewError(domain.CodeQuotaExceeded, "task model token budget exceeded")
	err.Details["reason"] = "task_model_budget_exhausted"
	err.Details["task_budget_tokens"] = int64(50_000)
	err.Details["task_usage_tokens"] = int64(0)
	err.Details["task_pending_reserved_tokens"] = int64(0)
	err.Details["request_input_reserved_tokens"] = int64(49_500)
	err.Details["request_output_cap_tokens"] = int64(2_048)
	err.Details["request_total_reserved_tokens"] = int64(51_548)
	err.Details["private_prompt"] = "must not be logged"
	categorized := cloudDSHModelResultErrorFor(err)
	core, logs := observer.New(zap.ErrorLevel)
	zap.New(core).Error("task execution stopped", taskExecutionStoppedFields("q1234567", categorized)...)
	if entries := logs.All(); len(entries) != 1 {
		t.Fatalf("logged task execution failures = %d, want 1", len(entries))
	} else {
		fields := entries[0].ContextMap()
		if fields["failure_stage"] != "model_call_reservation" || fields["failure_category"] != "task_budget_exhausted" ||
			fields["failure_reason"] != "task_budget_reservation_exceeded" || fields["task_budget_tokens"] != int64(50_000) ||
			fields["request_input_reserved_tokens"] != int64(49_500) || fields["request_output_cap_tokens"] != int64(2_048) ||
			fields["request_total_reserved_tokens"] != int64(51_548) {
			t.Fatalf("safe model budget diagnostics = %#v", fields)
		}
		if _, exists := fields["private_prompt"]; exists || containsTaskLogMarker(fields, "must not be logged") {
			t.Fatalf("private request content leaked to logs: %#v", fields)
		}
	}
}

func TestTaskExecutionStoppedLogAddsSafeOutputSizingCounts(t *testing.T) {
	err := domain.NewError(domain.CodeQuotaExceeded, "available model quota is too small")
	err.Details["reason"] = app.TaskModelBudgetStageMinimumReason
	err.Details["request_input_reserved_tokens"] = int64(31_000)
	err.Details["available_output_tokens"] = int64(0)
	err.Details["minimum_output_tokens"] = int64(2_048)
	err.Details["private_prompt"] = "must not be logged"
	core, logs := observer.New(zap.ErrorLevel)
	zap.New(core).Error("task execution stopped", taskExecutionStoppedFields("q1234567", cloudDSHModelResultErrorFor(err))...)
	fields := logs.All()[0].ContextMap()
	if fields["request_input_reserved_tokens"] != int64(31_000) || fields["available_output_tokens"] != int64(0) ||
		fields["minimum_output_tokens"] != int64(2_048) || containsTaskLogMarker(fields, "must not be logged") {
		t.Fatalf("unsafe or incomplete output sizing diagnostics: %#v", fields)
	}
}

func containsTaskLogMarker(fields map[string]interface{}, marker string) bool {
	for _, value := range fields {
		if fmt.Sprint(value) == marker {
			return true
		}
	}
	return false
}

type taskLeaseStoreStub struct {
	claim               func(context.Context, string, time.Duration) (task.Task, bool, error)
	claimWithOwnerLimit func(context.Context, string, time.Duration, int) (task.Task, bool, error)
	claimDueWait        func(context.Context, app.TaskHarnessWaitClaimRequest) (app.TaskHarnessWaitClaim, bool, error)
	activeAttempt       func(context.Context, task.Task) error
	renew               func(context.Context, string, string, int64, time.Duration) (task.Task, error)
	mu                  sync.Mutex
	claims              int
	dueClaims           int
	renews              int
	claimCalls          chan struct{}
	dueClaimCalls       chan struct{}
	renewCalls          chan struct{}
}

func (s *taskLeaseStoreStub) MarkTaskActiveAttemptStarted(ctx context.Context, value task.Task) error {
	if s.activeAttempt != nil {
		return s.activeAttempt(ctx, value)
	}
	return nil
}

func (s *taskLeaseStoreStub) ClaimDueHarnessWait(ctx context.Context, request app.TaskHarnessWaitClaimRequest) (app.TaskHarnessWaitClaim, bool, error) {
	s.mu.Lock()
	s.dueClaims++
	s.mu.Unlock()
	if s.dueClaimCalls != nil {
		select {
		case s.dueClaimCalls <- struct{}{}:
		default:
		}
	}
	if s.claimDueWait != nil {
		return s.claimDueWait(ctx, request)
	}
	return app.TaskHarnessWaitClaim{}, false, nil
}

func (s *taskLeaseStoreStub) ClaimNextTask(ctx context.Context, workerID string, lease time.Duration) (task.Task, bool, error) {
	s.mu.Lock()
	s.claims++
	s.mu.Unlock()
	if s.claimCalls != nil {
		select {
		case s.claimCalls <- struct{}{}:
		default:
		}
	}
	if s.claim != nil {
		return s.claim(ctx, workerID, lease)
	}
	return task.Task{}, false, nil
}

func (s *taskLeaseStoreStub) ClaimNextTaskWithOwnerLimit(ctx context.Context, workerID string, lease time.Duration, limit int) (task.Task, bool, error) {
	s.mu.Lock()
	s.claims++
	s.mu.Unlock()
	if s.claimCalls != nil {
		select {
		case s.claimCalls <- struct{}{}:
		default:
		}
	}
	if s.claimWithOwnerLimit != nil {
		return s.claimWithOwnerLimit(ctx, workerID, lease, limit)
	}
	if s.claim != nil {
		return s.claim(ctx, workerID, lease)
	}
	return task.Task{}, false, nil
}

func (s *taskLeaseStoreStub) RenewTaskLease(ctx context.Context, taskID, workerID string, version int64, lease time.Duration) (task.Task, error) {
	s.mu.Lock()
	s.renews++
	s.mu.Unlock()
	if s.renewCalls != nil {
		select {
		case s.renewCalls <- struct{}{}:
		default:
		}
	}
	if s.renew != nil {
		return s.renew(ctx, taskID, workerID, version, lease)
	}
	return task.Task{}, errors.New("unexpected renewal")
}

func (s *taskLeaseStoreStub) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claims, s.renews
}

type taskWaitSchedulerStore struct {
	*taskLeaseStoreStub
	due func(context.Context) (bool, error)
}

func (s *taskWaitSchedulerStore) ClaimDueWait(ctx context.Context) (bool, error) {
	return s.due(ctx)
}

type taskExecutorFunc func(context.Context, task.Task) error

func (f taskExecutorFunc) ExecuteTask(ctx context.Context, value task.Task) error {
	return f(ctx, value)
}

type internalToolTaskExecutorStub struct {
	called bool
	claim  task.Task
}

func (s *internalToolTaskExecutorStub) ExecuteInternalToolTask(_ context.Context, claim task.Task) error {
	s.called = true
	s.claim = claim
	return nil
}

func (*internalToolTaskExecutorStub) PublishPendingReplies(context.Context) (bool, error) {
	return false, nil
}

type monitoredTaskLeaseStore struct {
	*taskLeaseStoreStub
	check func(context.Context, task.Task, time.Duration) error
}

func (s *monitoredTaskLeaseStore) CheckTaskAgentStall(ctx context.Context, value task.Task, staleAfter time.Duration) error {
	return s.check(ctx, value, staleAfter)
}

func newTestTaskWorker(t *testing.T, store TaskLeaseStore, executor TaskExecutor, lease, poll time.Duration) *TaskWorker {
	t.Helper()
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store, Executor: executor, WorkerID: "worker-test",
		LeaseDuration: lease, PollInterval: poll,
	})
	if err != nil {
		t.Fatalf("NewTaskWorker() error = %v", err)
	}
	return worker
}

func TestTaskWorkerDispatchesInternalToolWithoutCallingTaskAgent(t *testing.T) {
	internal := &internalToolTaskExecutorStub{}
	dshCalls := 0
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: &taskLeaseStoreStub{}, Executor: taskExecutorFunc(func(context.Context, task.Task) error {
			dshCalls++
			return nil
		}), InternalToolExecutor: internal, WorkerID: "worker-test", LeaseDuration: time.Minute, PollInterval: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	claim := validTaskClaim("worker-test")
	claim.InternalTool = true
	if err := worker.executeSafely(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if !internal.called || internal.claim.ID != claim.ID || dshCalls != 0 {
		t.Fatalf("internal dispatch called=%t internal_task=%q dsh_calls=%d", internal.called, internal.claim.ID, dshCalls)
	}
}

func TestTaskWorkerMarksActiveAttemptBeforeCallingExecutor(t *testing.T) {
	events := make(chan string, 2)
	store := &taskLeaseStoreStub{activeAttempt: func(_ context.Context, value task.Task) error {
		if value.ID != "q1234567" || value.Lease.Owner != "worker-test" || value.Lease.Version != 1 {
			t.Errorf("active attempt identity = %#v", value)
		}
		events <- "marked"
		return nil
	}}
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error {
		events <- "executed"
		return nil
	}), time.Minute, time.Second)
	expiresAt := time.Now().Add(time.Minute)
	claimed := task.Task{ID: "q1234567", Status: task.StatusRunning,
		Lease: task.Lease{Owner: "worker-test", Version: 1, ExpiresAt: &expiresAt}}
	if err := worker.runClaimed(context.Background(), claimed); err != nil {
		t.Fatalf("run claimed Task: %v", err)
	}
	if first, second := <-events, <-events; first != "marked" || second != "executed" {
		t.Fatalf("Task execution events = %q, %q; want marker before executor", first, second)
	}
}

func TestTaskWorkerDoesNotCallExecutorWhenActiveAttemptMarkerFails(t *testing.T) {
	markerErr := errors.New("lease marker rejected")
	store := &taskLeaseStoreStub{activeAttempt: func(context.Context, task.Task) error { return markerErr }}
	executorCalls := 0
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error {
		executorCalls++
		return nil
	}), time.Minute, time.Second)
	expiresAt := time.Now().Add(time.Minute)
	claimed := task.Task{ID: "q1234567", Status: task.StatusRunning,
		Lease: task.Lease{Owner: "worker-test", Version: 1, ExpiresAt: &expiresAt}}
	if err := worker.runClaimed(context.Background(), claimed); !errors.Is(err, markerErr) {
		t.Fatalf("run claimed Task error = %v, want marker rejection", err)
	}
	if executorCalls != 0 {
		t.Fatalf("executor calls after marker rejection = %d, want 0", executorCalls)
	}
}

func validTaskClaim(workerID string) task.Task {
	expiresAt := time.Now().Add(time.Minute)
	return task.Task{
		ID: "task-1", Status: task.StatusRunning,
		Lease: task.Lease{Owner: workerID, Version: 1, ExpiresAt: &expiresAt},
	}
}

func startTaskWorker(ctx context.Context, worker *TaskWorker) <-chan error {
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	return done
}

func waitTaskWorkerSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task worker signal")
	}
}

func waitTaskWorkerResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task worker result")
		return nil
	}
}

func TestTaskWorkerClaimsDueHarnessWaitBeforeGenericClaim(t *testing.T) {
	store := &taskLeaseStoreStub{dueClaimCalls: make(chan struct{}, 8), claimCalls: make(chan struct{}, 8)}
	due := validTaskClaim("worker-test")
	due.ID = "task-wait-1"
	due.HarnessWaitResume = &task.HarnessWaitResume{
		TaskRevision: 0, WaitSeq: 1, Reason: "waiting for the external report job",
		NextCheckAt: time.Now().Add(-time.Minute), OnExpiry: "deliver_partial",
	}
	calls := 0
	store.claimDueWait = func(_ context.Context, request app.TaskHarnessWaitClaimRequest) (app.TaskHarnessWaitClaim, bool, error) {
		calls++
		if request.Worker != "worker-test" {
			t.Errorf("due wait claim worker = %q, want worker-test", request.Worker)
		}
		if calls == 1 {
			return app.TaskHarnessWaitClaim{Task: due}, true, nil
		}
		return app.TaskHarnessWaitClaim{}, false, nil
	}
	genericCalls := 0
	store.claimWithOwnerLimit = func(context.Context, string, time.Duration, int) (task.Task, bool, error) {
		genericCalls++
		return task.Task{}, false, nil
	}
	got := make(chan task.Task, 1)
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(_ context.Context, value task.Task) error {
		got <- value
		return nil
	}), time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	select {
	case value := <-got:
		if value.ID != "task-wait-1" || value.HarnessWaitResume == nil || value.HarnessWaitResume.WaitSeq != 1 {
			t.Fatalf("executed due wait task = %#v", value)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("executor was not called for the due harness wait")
	}
	waitTaskWorkerSignal(t, store.claimCalls)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if genericCalls < 1 {
		t.Fatalf("generic claims = %d, want the worker to fall through to the generic claim after draining due waits", genericCalls)
	}
}

func TestTaskWorkerRetriesDueHarnessWaitClaimError(t *testing.T) {
	store := &taskLeaseStoreStub{dueClaimCalls: make(chan struct{}, 8), claimCalls: make(chan struct{}, 8)}
	calls := 0
	store.claimDueWait = func(context.Context, app.TaskHarnessWaitClaimRequest) (app.TaskHarnessWaitClaim, bool, error) {
		calls++
		if calls == 1 {
			return app.TaskHarnessWaitClaim{}, false, errors.New("temporary wait store failure")
		}
		return app.TaskHarnessWaitClaim{}, false, nil
	}
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error {
		t.Fatal("executor called without a due wait claim")
		return nil
	}), time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, store.dueClaimCalls)
	waitTaskWorkerSignal(t, store.dueClaimCalls)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if calls < 2 {
		t.Fatalf("due wait claim calls = %d, want retry after error", calls)
	}
}

func TestTaskWorkerPollWithoutTasksStopsOnCancellation(t *testing.T) {
	store := &taskLeaseStoreStub{claimCalls: make(chan struct{}, 8)}
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error {
		t.Fatal("executor called without a task claim")
		return nil
	}), time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, store.claimCalls)
	waitTaskWorkerSignal(t, store.claimCalls)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	claims, renewals := store.counts()
	if claims < 2 || renewals != 0 {
		t.Fatalf("claim/renew counts = %d/%d, want repeated claims and no renewals", claims, renewals)
	}
}

func TestTaskWorkerSchedulesDueWaitsWhileTaskSlotsAreBusy(t *testing.T) {
	started := make(chan struct{})
	schedulerCalled := make(chan struct{}, 1)
	base := &taskLeaseStoreStub{}
	base.claimWithOwnerLimit = func(_ context.Context, workerID string, _ time.Duration, _ int) (task.Task, bool, error) {
		claims, _ := base.counts()
		if claims == 1 {
			return validTaskClaim(workerID), true, nil
		}
		return task.Task{}, false, nil
	}
	store := &taskWaitSchedulerStore{taskLeaseStoreStub: base, due: func(ctx context.Context) (bool, error) {
		select {
		case <-started:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		select {
		case schedulerCalled <- struct{}{}:
		default:
		}
		return false, nil
	}}
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store, Executor: taskExecutorFunc(func(ctx context.Context, _ task.Task) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}), WorkerID: "worker-test", LeaseDuration: time.Second, PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	select {
	case <-schedulerCalled:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("due wait scheduler did not run while the task executor occupied its slot")
	}
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
}

func TestTaskWorkerRetriesClaimError(t *testing.T) {
	store := &taskLeaseStoreStub{claimCalls: make(chan struct{}, 8)}
	store.claim = func(_ context.Context, _ string, _ time.Duration) (task.Task, bool, error) {
		claims, _ := store.counts()
		if claims == 1 {
			return task.Task{}, false, errors.New("temporary store failure")
		}
		return task.Task{}, false, nil
	}
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error {
		t.Fatal("executor called after claim failure")
		return nil
	}), time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, store.claimCalls)
	waitTaskWorkerSignal(t, store.claimCalls)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	claims, renewals := store.counts()
	if claims < 2 || renewals != 0 {
		t.Fatalf("claim/renew counts = %d/%d, want retry and no renewals", claims, renewals)
	}
}

func TestTaskWorkerRecoversClaimPanicAndKeepsPolling(t *testing.T) {
	store := &taskLeaseStoreStub{claimCalls: make(chan struct{}, 4)}
	calls := 0
	store.claimWithOwnerLimit = func(context.Context, string, time.Duration, int) (task.Task, bool, error) {
		calls++
		if calls == 1 {
			panic("store panic")
		}
		return task.Task{}, false, nil
	}
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error { return nil }), time.Second, time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, store.claimCalls)
	waitTaskWorkerSignal(t, store.claimCalls)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled after recovering claim panic", err)
	}
	if calls < 2 {
		t.Fatalf("claim calls = %d, want retry after panic", calls)
	}
}

func TestTaskWorkerConvertsLeaseRenewalPanicToError(t *testing.T) {
	store := &taskLeaseStoreStub{renew: func(context.Context, string, string, int64, time.Duration) (task.Task, error) {
		panic("store panic")
	}}
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error { return nil }), time.Second, time.Millisecond)
	if _, err := worker.renewTaskSafely(context.Background(), "task-1", "worker-test", 1, time.Second); err == nil || err.Error() != "task lease renewal panicked" {
		t.Fatalf("renewTaskSafely() error = %v, want recovered lease renewal panic", err)
	}
}

func TestTaskWorkerExecutesClaimedTask(t *testing.T) {
	store := &taskLeaseStoreStub{}
	store.claim = func(_ context.Context, workerID string, _ time.Duration) (task.Task, bool, error) {
		claims, _ := store.counts()
		if claims == 1 {
			return validTaskClaim(workerID), true, nil
		}
		return task.Task{}, false, nil
	}
	got := make(chan task.Task, 1)
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(_ context.Context, value task.Task) error {
		got <- value
		return nil
	}), time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	select {
	case value := <-got:
		if value.ID != "task-1" || value.Lease.Owner != "worker-test" || value.Lease.Version != 1 {
			t.Fatalf("executed task = %#v", value)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("executor was not called")
	}
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
}

func TestTaskWorkerCancelsAndWaitsWhenRenewalFails(t *testing.T) {
	store := &taskLeaseStoreStub{claimCalls: make(chan struct{}, 8)}
	store.claim = func(_ context.Context, workerID string, _ time.Duration) (task.Task, bool, error) {
		claims, _ := store.counts()
		if claims == 1 {
			return validTaskClaim(workerID), true, nil
		}
		return task.Task{}, false, nil
	}
	store.renew = func(context.Context, string, string, int64, time.Duration) (task.Task, error) {
		return task.Task{}, errors.New("lease lost")
	}
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(ctx context.Context, _ task.Task) error {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	}), 60*time.Millisecond, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, started)
	waitTaskWorkerSignal(t, canceled)
	select {
	case err := <-done:
		t.Fatalf("Run() returned before executor exited: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	// The worker continues polling after losing the lease; stop it after the executor exits.
	deadline := time.After(3 * time.Second)
	for {
		claims, renewals := store.counts()
		if claims >= 2 && renewals >= 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("worker did not resume polling after lease loss; claims/renewals = %d/%d", claims, renewals)
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
}

func TestTaskWorkerRenewsLeaseWhileExecuting(t *testing.T) {
	store := &taskLeaseStoreStub{renewCalls: make(chan struct{}, 2)}
	store.claim = func(_ context.Context, workerID string, _ time.Duration) (task.Task, bool, error) {
		claims, _ := store.counts()
		if claims == 1 {
			return validTaskClaim(workerID), true, nil
		}
		return task.Task{}, false, nil
	}
	store.renew = func(_ context.Context, taskID, workerID string, version int64, _ time.Duration) (task.Task, error) {
		value := validTaskClaim(workerID)
		value.ID = taskID
		value.Lease.Version = version
		return value, nil
	}
	executorCanceled := make(chan struct{})
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(ctx context.Context, _ task.Task) error {
		<-ctx.Done()
		close(executorCanceled)
		return ctx.Err()
	}), 60*time.Millisecond, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, store.renewCalls)
	waitTaskWorkerSignal(t, store.renewCalls)
	select {
	case <-executorCanceled:
		t.Fatal("successful repeated lease renewals canceled the executor")
	default:
	}
	cancel()
	waitTaskWorkerSignal(t, executorCanceled)
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	_, renewals := store.counts()
	if renewals < 2 {
		t.Fatalf("lease renewals = %d, want at least two while execution remained active", renewals)
	}
}

func TestTaskWorkerStallMonitorFailureDoesNotCancelTask(t *testing.T) {
	base := &taskLeaseStoreStub{renewCalls: make(chan struct{}, 1)}
	base.claim = func(_ context.Context, workerID string, _ time.Duration) (task.Task, bool, error) {
		claims, _ := base.counts()
		if claims == 1 {
			return validTaskClaim(workerID), true, nil
		}
		return task.Task{}, false, nil
	}
	base.renew = func(_ context.Context, taskID, workerID string, version int64, _ time.Duration) (task.Task, error) {
		value := validTaskClaim(workerID)
		value.ID = taskID
		value.Lease.Version = version
		return value, nil
	}
	monitorCalls := make(chan time.Duration, 1)
	store := &monitoredTaskLeaseStore{taskLeaseStoreStub: base, check: func(_ context.Context, _ task.Task, staleAfter time.Duration) error {
		monitorCalls <- staleAfter
		return errors.New("activity store unavailable")
	}}
	executorCanceled := make(chan struct{})
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(ctx context.Context, _ task.Task) error {
		<-ctx.Done()
		close(executorCanceled)
		return ctx.Err()
	}), 60*time.Millisecond, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	select {
	case staleAfter := <-monitorCalls:
		if staleAfter != 2*app.MaxAgentLease {
			t.Fatalf("stall threshold = %s, want %s", staleAfter, 2*app.MaxAgentLease)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Task worker did not check agent activity")
	}
	select {
	case <-executorCanceled:
		t.Fatal("activity monitor failure canceled the Task")
	default:
	}
	cancel()
	waitTaskWorkerSignal(t, executorCanceled)
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
}

func TestTaskWorkerCancelsExecutionAfterConfirmedRootRuntimeLoss(t *testing.T) {
	base := &taskLeaseStoreStub{}
	base.renew = func(_ context.Context, taskID, workerID string, version int64, _ time.Duration) (task.Task, error) {
		value := validTaskClaim(workerID)
		value.ID = taskID
		value.Lease.Version = version
		return value, nil
	}
	signal := domain.NewError(domain.CodeInvalidState, "Task Agent root Runtime is confirmed unavailable")
	signal.Details["task_agent_stall"] = "root_runtime_unavailable"
	monitorCalls := 0
	monitorContexts := make(chan context.Context, 1)
	store := &monitoredTaskLeaseStore{taskLeaseStoreStub: base, check: func(ctx context.Context, _ task.Task, _ time.Duration) error {
		monitorCalls++
		monitorContexts <- ctx
		return fmt.Errorf("committed recovery wait: %w", signal)
	}}
	executorStarted := make(chan struct{})
	executorCanceled := make(chan struct{})
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(ctx context.Context, _ task.Task) error {
		close(executorStarted)
		<-ctx.Done()
		close(executorCanceled)
		return ctx.Err()
	}), 90*time.Millisecond, 5*time.Millisecond)
	done := make(chan error, 1)
	go func() { done <- worker.runClaimed(context.Background(), validTaskClaim("worker-test")) }()
	waitTaskWorkerSignal(t, executorStarted)
	waitTaskWorkerSignal(t, executorCanceled)
	if err := waitTaskWorkerResult(t, done); err != nil {
		t.Fatalf("runClaimed() error = %v, want nil after durable recovery wait", err)
	}
	if monitorCalls != 1 {
		t.Fatalf("stall monitor calls = %d, want one before stopping this execution", monitorCalls)
	}
	monitorCtx := <-monitorContexts
	if err := monitorCtx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("stall monitor context error = %v, want immediate context.Canceled", err)
	}
	_, renewals := base.counts()
	if renewals != 1 {
		t.Fatalf("Task lease renewals after confirmed root Runtime loss = %d, want one", renewals)
	}
}

func TestTaskWorkerShutdownCancelsAndWaitsWithoutChangingTaskState(t *testing.T) {
	store := &taskLeaseStoreStub{}
	store.claim = func(_ context.Context, workerID string, _ time.Duration) (task.Task, bool, error) {
		claims, _ := store.counts()
		if claims == 1 {
			return validTaskClaim(workerID), true, nil
		}
		return task.Task{}, false, nil
	}
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(ctx context.Context, _ task.Task) error {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	}), time.Hour, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, started)
	cancel()
	waitTaskWorkerSignal(t, canceled)
	select {
	case err := <-done:
		t.Fatalf("Run() returned before executor exited: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	_, renewals := store.counts()
	if renewals != 0 {
		t.Fatalf("shutdown changed lease state with %d renewals", renewals)
	}
}

func TestTaskWorkerRejectsClaimWithoutLease(t *testing.T) {
	store := &taskLeaseStoreStub{claimCalls: make(chan struct{}, 8)}
	store.claim = func(_ context.Context, _ string, _ time.Duration) (task.Task, bool, error) {
		claims, _ := store.counts()
		if claims == 1 {
			return task.Task{ID: "task-without-lease", Status: task.StatusRunning}, true, nil
		}
		return task.Task{}, false, nil
	}
	executed := false
	worker := newTestTaskWorker(t, store, taskExecutorFunc(func(context.Context, task.Task) error {
		executed = true
		return nil
	}), time.Second, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	waitTaskWorkerSignal(t, store.claimCalls)
	waitTaskWorkerSignal(t, store.claimCalls)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	claims, renewals := store.counts()
	if executed || claims < 2 || renewals != 0 {
		t.Fatalf("executed/claim/renew counts = %v/%d/%d, want false/retries/0", executed, claims, renewals)
	}
}

func TestNewTaskWorkerRejectsInvalidLeaseConfiguration(t *testing.T) {
	store := &taskLeaseStoreStub{}
	executor := taskExecutorFunc(func(context.Context, task.Task) error { return nil })
	for _, options := range []TaskWorkerOptions{
		{Store: store, Executor: executor, WorkerID: "", LeaseDuration: time.Second, PollInterval: time.Second},
		{Store: store, Executor: executor, WorkerID: " worker", LeaseDuration: time.Second, PollInterval: time.Second},
		{Store: store, Executor: executor, WorkerID: "worker", LeaseDuration: time.Microsecond, PollInterval: time.Second},
		{Store: store, Executor: executor, WorkerID: "worker", LeaseDuration: time.Second, PollInterval: 0},
	} {
		if _, err := NewTaskWorker(options); err == nil {
			t.Fatalf("NewTaskWorker(%#v) succeeded, want validation error", options)
		}
	}
}

func TestNewTaskWorkerUsesNonZeroRenewIntervalForShortLease(t *testing.T) {
	worker := newTestTaskWorker(t, &taskLeaseStoreStub{}, taskExecutorFunc(func(context.Context, task.Task) error {
		return nil
	}), time.Millisecond, time.Second)
	if worker.renewInterval < time.Millisecond {
		t.Fatalf("renew interval = %s, want at least 1ms", worker.renewInterval)
	}
}

func TestTaskWorkerRunsTasksConcurrentlyWithinConfiguredLimit(t *testing.T) {
	store := &taskLeaseStoreStub{}
	var next int
	store.claimWithOwnerLimit = func(_ context.Context, workerID string, _ time.Duration, ownerLimit int) (task.Task, bool, error) {
		if ownerLimit != 2 {
			t.Errorf("per-owner task limit = %d, want 2", ownerLimit)
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		next++
		if next > 2 {
			return task.Task{}, false, nil
		}
		claim := validTaskClaim(workerID)
		claim.ID = fmt.Sprintf("task-%d", next)
		return claim, true, nil
	}
	started := make(chan string, 2)
	release := make(chan struct{})
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store, Executor: taskExecutorFunc(func(ctx context.Context, value task.Task) error {
			started <- value.ID
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}), WorkerID: "worker-test", LeaseDuration: time.Second, PollInterval: time.Millisecond,
		MaxConcurrentTasks: 2, MaxConcurrentTasksPerOwner: 2,
	})
	if err != nil {
		t.Fatalf("NewTaskWorker() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	first := receiveTaskWorkerStart(t, started)
	second := receiveTaskWorkerStart(t, started)
	if first == second {
		t.Fatalf("worker started duplicate Task %q", first)
	}
	close(release)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
}

func TestTaskWorkerLeaseLossCancelsOnlyThatTasksExecution(t *testing.T) {
	const firstID, secondID = "task-first", "task-second"
	store := &taskLeaseStoreStub{}
	next := 0
	store.claimWithOwnerLimit = func(_ context.Context, workerID string, _ time.Duration, ownerLimit int) (task.Task, bool, error) {
		if ownerLimit != 2 {
			t.Errorf("per-owner task limit = %d, want 2", ownerLimit)
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		next++
		if next > 2 {
			return task.Task{}, false, nil
		}
		claim := validTaskClaim(workerID)
		claim.ID = []string{firstID, secondID}[next-1]
		claim.OwnerID, claim.ConversationID = "owner-1", "conversation-1"
		return claim, true, nil
	}
	started := make(chan string, 2)
	canceled := make(chan string, 2)
	siblingRenewed := make(chan struct{}, 4)
	releaseSibling := make(chan struct{})
	store.renew = func(_ context.Context, taskID, workerID string, _ int64, _ time.Duration) (task.Task, error) {
		if taskID == firstID {
			return task.Task{}, errors.New("first task lease was lost")
		}
		if taskID != secondID {
			return task.Task{}, fmt.Errorf("unexpected Task lease renewal %q", taskID)
		}
		select {
		case siblingRenewed <- struct{}{}:
		default:
		}
		claim := validTaskClaim(workerID)
		claim.ID = secondID
		return claim, nil
	}
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store, Executor: taskExecutorFunc(func(ctx context.Context, value task.Task) error {
			started <- value.ID
			if value.ID == firstID {
				<-ctx.Done()
				canceled <- value.ID
				return ctx.Err()
			}
			select {
			case <-releaseSibling:
				return nil
			case <-ctx.Done():
				canceled <- value.ID
				return ctx.Err()
			}
		}),
		WorkerID: "worker-test", LeaseDuration: 90 * time.Millisecond, PollInterval: time.Millisecond,
		MaxConcurrentTasks: 2, MaxConcurrentTasksPerOwner: 2,
	})
	if err != nil {
		t.Fatalf("NewTaskWorker() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := startTaskWorker(ctx, worker)
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
				t.Errorf("Run() error = %v, want context.Canceled", err)
			}
		}
	})
	seen := map[string]bool{}
	for range 2 {
		id := receiveTaskWorkerStart(t, started)
		if seen[id] {
			t.Fatalf("worker started duplicate Task %q", id)
		}
		seen[id] = true
	}
	if !seen[firstID] || !seen[secondID] {
		t.Fatalf("worker started Tasks %v; want both Tasks from the same conversation", seen)
	}
	select {
	case id := <-canceled:
		if id != firstID {
			t.Fatalf("lease loss canceled sibling Task %q; want only %q", id, firstID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("TaskWorker did not cancel the execution that lost its lease")
	}
	for range 3 {
		select {
		case <-siblingRenewed:
		case id := <-canceled:
			t.Fatalf("sibling Task %q was canceled while retaining its lease", id)
		case <-time.After(3 * time.Second):
			t.Fatal("sibling Task did not continue renewing its own lease")
		}
	}
	close(releaseSibling)
	cancel()
	if err := waitTaskWorkerResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	joined = true
}

func receiveTaskWorkerStart(t *testing.T, started <-chan string) string {
	t.Helper()
	select {
	case taskID := <-started:
		return taskID
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not execute tasks concurrently")
		return ""
	}
}

func TestNewTaskWorkerRejectsNegativeConcurrencyLimits(t *testing.T) {
	store := &taskLeaseStoreStub{}
	executor := taskExecutorFunc(func(context.Context, task.Task) error { return nil })
	for _, options := range []TaskWorkerOptions{
		{Store: store, Executor: executor, WorkerID: "worker", LeaseDuration: time.Second, PollInterval: time.Second, MaxConcurrentTasks: -1},
		{Store: store, Executor: executor, WorkerID: "worker", LeaseDuration: time.Second, PollInterval: time.Second, MaxConcurrentTasksPerOwner: -1},
	} {
		if _, err := NewTaskWorker(options); err == nil {
			t.Fatalf("NewTaskWorker(%#v) succeeded, want validation error", options)
		}
	}
}

func TestTaskWorkerLifecycleFailureCancelsClaimLoops(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	store := &taskLeaseStoreStub{claimWithOwnerLimit: func(ctx context.Context, _ string, _ time.Duration, _ int) (task.Task, bool, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return task.Task{}, false, ctx.Err()
	}}
	lifecycleErr := errors.New("runtime reaper failed")
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store, Executor: taskExecutorFunc(func(context.Context, task.Task) error { return nil }),
		WorkerID: "worker-test", LeaseDuration: time.Second, PollInterval: time.Millisecond,
		Lifecycle: func(context.Context) error {
			<-started
			return lifecycleErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Run(context.Background()); !errors.Is(err, lifecycleErr) {
		t.Fatalf("Run() error = %v, want lifecycle failure", err)
	}
}

func TestTaskWorkerRecoversLifecyclePanic(t *testing.T) {
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: &taskLeaseStoreStub{}, Executor: taskExecutorFunc(func(context.Context, task.Task) error { return nil }),
		WorkerID: "worker-test", LeaseDuration: time.Second, PollInterval: time.Millisecond,
		Lifecycle: func(context.Context) error { panic("runtime panic") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Run(context.Background()); err == nil || err.Error() != "task worker lifecycle: task worker lifecycle panicked" {
		t.Fatalf("Run() error = %v, want recovered lifecycle panic", err)
	}
}
