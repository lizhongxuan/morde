package worker

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

type planWakeupLeaseStore struct {
	mu            sync.Mutex
	pending       []app.TaskPlanAttemptWakeup
	delivered     []string
	claimCalls    int
	panicOnce     bool
	taskToClaim   *task.Task
	claimedOnce   bool
	onAllDrained  func()
	onTaskClaimed func()
}

func (s *planWakeupLeaseStore) ClaimNextTask(_ context.Context, workerID string, lease time.Duration) (task.Task, bool, error) {
	return s.ClaimNextTaskWithOwnerLimit(context.Background(), workerID, lease, 1)
}

func (s *planWakeupLeaseStore) ClaimNextTaskWithOwnerLimit(_ context.Context, workerID string, lease time.Duration, _ int) (task.Task, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskToClaim == nil || s.claimedOnce {
		return task.Task{}, false, nil
	}
	s.claimedOnce = true
	expires := time.Now().Add(lease)
	claimed := *s.taskToClaim
	claimed.Status = task.StatusRunning
	claimed.Lease = task.Lease{Owner: workerID, Version: 1, ExpiresAt: &expires}
	if s.onTaskClaimed != nil {
		s.onTaskClaimed()
	}
	return claimed, true, nil
}

func (s *planWakeupLeaseStore) RenewTaskLease(_ context.Context, taskID, workerID string, version int64, lease time.Duration) (task.Task, error) {
	expires := time.Now().Add(lease)
	return task.Task{ID: taskID, Status: task.StatusRunning, Lease: task.Lease{Owner: workerID, Version: version, ExpiresAt: &expires}}, nil
}

func (s *planWakeupLeaseStore) MarkTaskActiveAttemptStarted(context.Context, task.Task) error {
	return nil
}

func (s *planWakeupLeaseStore) ClaimPendingTaskPlanWakeups(_ context.Context, limit int) ([]app.TaskPlanAttemptWakeup, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimCalls++
	if s.panicOnce {
		s.panicOnce = false
		panic("simulated wakeup store panic")
	}
	if len(s.pending) == 0 {
		return []app.TaskPlanAttemptWakeup{}, nil
	}
	n := len(s.pending)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]app.TaskPlanAttemptWakeup, n)
	copy(out, s.pending[:n])
	return out, nil
}

func (s *planWakeupLeaseStore) MarkTaskPlanWakeupDelivered(_ context.Context, attemptID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delivered = append(s.delivered, attemptID)
	remaining := s.pending[:0]
	for _, w := range s.pending {
		if w.AttemptID != attemptID {
			remaining = append(remaining, w)
		}
	}
	s.pending = remaining
	if len(s.pending) == 0 && s.onAllDrained != nil {
		s.onAllDrained()
	}
	return nil
}

func (s *planWakeupLeaseStore) enqueue(wakeup app.TaskPlanAttemptWakeup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = append(s.pending, wakeup)
}

func (s *planWakeupLeaseStore) deliveredIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.delivered...)
}

func (s *planWakeupLeaseStore) pendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

type noopTaskExecutor struct {
	onExecute func(context.Context, task.Task) error
}

func (e noopTaskExecutor) ExecuteTask(ctx context.Context, value task.Task) error {
	if e.onExecute != nil {
		return e.onExecute(ctx, value)
	}
	return nil
}

type bareLeaseStore struct{}

func (bareLeaseStore) ClaimNextTask(context.Context, string, time.Duration) (task.Task, bool, error) {
	return task.Task{}, false, nil
}
func (bareLeaseStore) ClaimNextTaskWithOwnerLimit(context.Context, string, time.Duration, int) (task.Task, bool, error) {
	return task.Task{}, false, nil
}
func (bareLeaseStore) RenewTaskLease(_ context.Context, taskID, workerID string, version int64, lease time.Duration) (task.Task, error) {
	expires := time.Now().Add(lease)
	return task.Task{ID: taskID, Status: task.StatusRunning, Lease: task.Lease{Owner: workerID, Version: version, ExpiresAt: &expires}}, nil
}
func (bareLeaseStore) MarkTaskActiveAttemptStarted(context.Context, task.Task) error { return nil }

func TestTaskWorkerDrainsPendingPlanWakeupsOnStartupAndRestart(t *testing.T) {
	attempt1 := "pa_" + strings.Repeat("1", 32)
	attempt2 := "pa_" + strings.Repeat("2", 32)
	store := &planWakeupLeaseStore{
		pending: []app.TaskPlanAttemptWakeup{
			{AttemptID: attempt1, TaskID: "q1234567", PlanStepID: "a", AttemptState: app.TaskPlanAttemptSucceeded, ReadySteps: []string{"b"}},
			{AttemptID: attempt2, TaskID: "q1234567", PlanStepID: "b", AttemptState: app.TaskPlanAttemptFailed, ReadySteps: []string{}},
		},
	}

	// First worker fails before delivering attempt2 (simulating a crash mid-batch).
	ctx1, cancel1 := context.WithTimeout(context.Background(), time.Second)
	defer cancel1()
	worker1, err := NewTaskWorker(TaskWorkerOptions{
		Store:         store,
		Executor:      noopTaskExecutor{},
		WorkerID:      "worker-before-crash",
		LeaseDuration: 100 * time.Millisecond,
		PollInterval:  5 * time.Millisecond,
		Logger:        zap.NewNop(),
		OnPlanWakeup: func(_ context.Context, w app.TaskPlanAttemptWakeup) error {
			if w.AttemptID == attempt2 {
				cancel1()
				return errors.New("simulated crash before delivery")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = worker1.Run(ctx1)

	if delivered := store.deliveredIDs(); len(delivered) != 1 || delivered[0] != attempt1 {
		t.Fatalf("worker1 delivered = %v; want only [%s]", delivered, attempt1)
	}
	if store.pendingCount() != 1 {
		t.Fatalf("pending count after crash = %d; want 1", store.pendingCount())
	}

	// Second worker restarts and immediately recovers and delivers the remaining wakeup.
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	store.mu.Lock()
	store.onAllDrained = cancel2
	store.mu.Unlock()

	worker2, err := NewTaskWorker(TaskWorkerOptions{
		Store:         store,
		Executor:      noopTaskExecutor{},
		WorkerID:      "worker-after-restart",
		LeaseDuration: 100 * time.Millisecond,
		PollInterval:  5 * time.Millisecond,
		Logger:        zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = worker2.Run(ctx2)

	delivered := store.deliveredIDs()
	if len(delivered) != 2 || delivered[0] != attempt1 || delivered[1] != attempt2 {
		t.Fatalf("delivered after restart = %v; want [%s %s]", delivered, attempt1, attempt2)
	}
	if store.pendingCount() != 0 {
		t.Fatalf("pending count after restart = %d; want 0", store.pendingCount())
	}
}

func TestTaskWorkerDrainsPlanWakeupAfterSettlementAndRecoversPanic(t *testing.T) {
	attemptAfterExec := "pa_" + strings.Repeat("3", 32)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	store := &planWakeupLeaseStore{
		panicOnce:   true,
		taskToClaim: &task.Task{ID: "q7654321", OwnerID: "u1234567"},
		onAllDrained: func() {
			cancel()
		},
	}
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store,
		Executor: noopTaskExecutor{
			onExecute: func(context.Context, task.Task) error {
				store.enqueue(app.TaskPlanAttemptWakeup{
					AttemptID: attemptAfterExec, TaskID: "q7654321", PlanStepID: "step1",
					AttemptState: app.TaskPlanAttemptSucceeded, ReadySteps: []string{"step2"},
				})
				return nil
			},
		},
		WorkerID:      "worker-post-settlement",
		LeaseDuration: 100 * time.Millisecond,
		PollInterval:  5 * time.Millisecond,
		Logger:        zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = worker.Run(ctx)

	delivered := store.deliveredIDs()
	if len(delivered) != 1 || delivered[0] != attemptAfterExec {
		t.Fatalf("post-settlement delivered = %v; want [%s]", delivered, attemptAfterExec)
	}
}

func TestTaskWorkerNilSafeWithoutPlanWakeupStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	worker, err := NewTaskWorker(TaskWorkerOptions{
		Store:         bareLeaseStore{},
		Executor:      noopTaskExecutor{},
		WorkerID:      "worker-bare",
		LeaseDuration: 100 * time.Millisecond,
		PollInterval:  5 * time.Millisecond,
		Logger:        zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("worker without wakeup store returned %v; want deadline exceeded", err)
	}
}
