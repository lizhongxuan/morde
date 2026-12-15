package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type TaskLeaseStore interface {
	ClaimNextTask(context.Context, string, time.Duration) (task.Task, bool, error)
	ClaimNextTaskWithOwnerLimit(context.Context, string, time.Duration, int) (task.Task, bool, error)
	RenewTaskLease(context.Context, string, string, int64, time.Duration) (task.Task, error)
	MarkTaskActiveAttemptStarted(context.Context, task.Task) error
}

type TaskAgentStallMonitor interface {
	CheckTaskAgentStall(context.Context, task.Task, time.Duration) error
}

const taskAgentStallNoticeAfter = 2 * app.MaxAgentLease

// TaskApprovalExpiryStore advances one due approval without requiring a client
// to read the Task. Implementations coordinate competing workers in storage.
type TaskApprovalExpiryStore interface {
	ExpireNextPendingRequest(context.Context) (bool, error)
}

// TaskHarnessWaitClaimer claims one due Harness wait (or one wait woken by
// an event) and resumes its Task from the registered checkpoint. Stores
// that do not implement it simply never surface due waits to this worker.
type TaskHarnessWaitClaimer interface {
	ClaimDueHarnessWait(context.Context, app.TaskHarnessWaitClaimRequest) (app.TaskHarnessWaitClaim, bool, error)
}

// TaskWaitSchedulerStore advances one due external-condition wait before the
// normal Task claim. Store implementations use durable rows and database time.
type TaskWaitSchedulerStore interface {
	ClaimDueWait(context.Context) (bool, error)
}

// TaskPlanStepWaitSchedulerStore advances one durable step recheck. The Store
// authorizes the wait and records a wake signal; it never claims that the
// external condition itself has become true.
type TaskPlanStepWaitSchedulerStore interface {
	ClaimDuePlanStepWait(context.Context) (bool, error)
}

// TaskPlanWakeupStore claims and delivers durable plan node Attempt settlement
// wakeups so downstream steps are evaluated on settlement and Worker restart.
type TaskPlanWakeupStore interface {
	ClaimPendingTaskPlanWakeups(context.Context, int) ([]app.TaskPlanAttemptWakeup, error)
	MarkTaskPlanWakeupDelivered(context.Context, string) error
}

const taskPlanWakeupBatchLimit = 32

type TaskExecutor interface {
	ExecuteTask(context.Context, task.Task) error
}

type InternalToolTaskExecutor interface {
	ExecuteInternalToolTask(context.Context, task.Task) error
	PublishPendingReplies(context.Context) (bool, error)
}

var errTaskExecutorPanicked = errors.New("task executor panicked")

type TaskWorkerOptions struct {
	Store                      TaskLeaseStore
	Executor                   TaskExecutor
	InternalToolExecutor       InternalToolTaskExecutor
	Lifecycle                  func(context.Context) error
	OnPlanWakeup               func(context.Context, app.TaskPlanAttemptWakeup) error
	WorkerID                   string
	LeaseDuration              time.Duration
	PollInterval               time.Duration
	MaxConcurrentTasks         int
	MaxConcurrentTasksPerOwner int
	Logger                     *zap.Logger
	Metrics                    prometheus.Registerer
}

type TaskWorker struct {
	store                      TaskLeaseStore
	executor                   TaskExecutor
	internalToolExecutor       InternalToolTaskExecutor
	lifecycle                  func(context.Context) error
	onPlanWakeup               func(context.Context, app.TaskPlanAttemptWakeup) error
	workerID                   string
	leaseDuration              time.Duration
	pollInterval               time.Duration
	renewInterval              time.Duration
	maxConcurrentTasks         int
	maxConcurrentTasksPerOwner int
	logger                     *zap.Logger
	metrics                    *taskClaimMetrics
	runMu                      sync.Mutex
	started                    bool
	lastHarnessWaitPoll        atomic.Int64
}

func NewTaskWorker(options TaskWorkerOptions) (*TaskWorker, error) {
	if options.Store == nil || options.Executor == nil {
		return nil, errors.New("task worker dependencies are required")
	}
	if options.WorkerID == "" || strings.TrimSpace(options.WorkerID) != options.WorkerID ||
		len(options.WorkerID) > 255 || !utf8.ValidString(options.WorkerID) {
		return nil, errors.New("task worker id is invalid")
	}
	if options.LeaseDuration < time.Millisecond {
		return nil, errors.New("task worker lease duration must be at least 1ms")
	}
	if options.PollInterval <= 0 {
		return nil, errors.New("task worker poll interval must be positive")
	}
	if options.MaxConcurrentTasks < 0 || options.MaxConcurrentTasksPerOwner < 0 {
		return nil, errors.New("task worker concurrency limits cannot be negative")
	}
	if options.MaxConcurrentTasks == 0 {
		options.MaxConcurrentTasks = 1
	}
	if options.MaxConcurrentTasksPerOwner == 0 {
		options.MaxConcurrentTasksPerOwner = 1
	}
	logger := options.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	renewInterval := options.LeaseDuration / 3
	if renewInterval < time.Millisecond {
		renewInterval = time.Millisecond
	}
	metrics, err := newTaskClaimMetrics(options.Metrics)
	if err != nil {
		return nil, err
	}
	return &TaskWorker{
		store: options.Store, executor: options.Executor, internalToolExecutor: options.InternalToolExecutor,
		lifecycle: options.Lifecycle, onPlanWakeup: options.OnPlanWakeup, workerID: options.WorkerID,
		leaseDuration: options.LeaseDuration, pollInterval: options.PollInterval,
		renewInterval: renewInterval, maxConcurrentTasks: options.MaxConcurrentTasks,
		maxConcurrentTasksPerOwner: options.MaxConcurrentTasksPerOwner, logger: logger, metrics: metrics,
	}, nil
}

// Run must receive the service lifecycle context, not an HTTP request context.
func (w *TaskWorker) Run(ctx context.Context) (runErr error) {
	if ctx == nil {
		return errors.New("task worker context is required")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			w.logger.Error("task worker panicked", zap.String("worker_id", w.workerID), zap.ByteString("stack", debug.Stack()))
			runErr = errors.New("task worker panicked")
		}
	}()
	w.runMu.Lock()
	if w.started {
		w.runMu.Unlock()
		return errors.New("task worker can only be run once")
	}
	w.started = true
	w.runMu.Unlock()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var lifecycleDone chan error
	if w.lifecycle != nil {
		lifecycleDone = make(chan error, 1)
		go func() {
			var lifecycleErr error
			defer func() {
				if recovered := recover(); recovered != nil {
					w.logger.Error("task worker lifecycle panicked", zap.String("worker_id", w.workerID), zap.ByteString("stack", debug.Stack()))
					lifecycleErr = errors.New("task worker lifecycle panicked")
				}
				lifecycleDone <- lifecycleErr
				cancel()
			}()
			lifecycleErr = w.lifecycle(runCtx)
		}()
	}
	var workers sync.WaitGroup
	workers.Add(w.maxConcurrentTasks)
	if expirer, ok := w.store.(TaskApprovalExpiryStore); ok {
		workers.Add(1)
		go func() {
			defer workers.Done()
			w.runApprovalExpiryLoopRecovering(runCtx, expirer)
		}()
	}
	scheduler, hasWaitScheduler := w.store.(TaskWaitSchedulerStore)
	planScheduler, hasPlanWaitScheduler := w.store.(TaskPlanStepWaitSchedulerStore)
	if hasWaitScheduler || hasPlanWaitScheduler {
		workers.Add(1)
		go func() {
			defer workers.Done()
			w.runTaskWaitLoopRecovering(runCtx, scheduler, planScheduler)
		}()
	}
	if wakeupStore, ok := w.store.(TaskPlanWakeupStore); ok {
		// Scan once at startup/restart so wakeups orphaned by a prior crash are
		// consumed immediately before/as claim loops begin.
		_, _ = w.drainPendingTaskPlanWakeupsSafely(runCtx, wakeupStore)
		workers.Add(1)
		go func() {
			defer workers.Done()
			w.runTaskPlanWakeupLoopRecovering(runCtx, wakeupStore)
		}()
	}
	for range w.maxConcurrentTasks {
		go func() {
			defer workers.Done()
			w.runClaimLoopRecovering(runCtx)
		}()
	}
	workers.Wait()
	if lifecycleDone != nil {
		lifecycleErr := <-lifecycleDone
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if lifecycleErr == nil {
			return errors.New("task worker lifecycle stopped unexpectedly")
		}
		return fmt.Errorf("task worker lifecycle: %w", lifecycleErr)
	}
	return ctx.Err()
}

func (w *TaskWorker) runApprovalExpiryLoopRecovering(ctx context.Context, expirer TaskApprovalExpiryStore) {
	for ctx.Err() == nil {
		panicked := func() (panicked bool) {
			defer func() {
				if recovered := recover(); recovered != nil {
					w.logger.Error("task approval expiry loop panicked", zap.String("worker_id", w.workerID), zap.ByteString("stack", debug.Stack()))
					panicked = true
				}
			}()
			w.runApprovalExpiryLoop(ctx, expirer)
			return false
		}()
		if !panicked || !waitTaskWorker(ctx, w.pollInterval) {
			return
		}
	}
}

func (w *TaskWorker) runApprovalExpiryLoop(ctx context.Context, expirer TaskApprovalExpiryStore) {
	for ctx.Err() == nil {
		expired, err := expirer.ExpireNextPendingRequest(ctx)
		if err != nil && ctx.Err() == nil {
			w.logger.Warn("expire pending task approval failed", zap.String("error_type", fmt.Sprintf("%T", err)))
		}
		if expired && err == nil {
			continue
		}
		if !waitTaskWorker(ctx, w.pollInterval) {
			return
		}
	}
}

func (w *TaskWorker) runTaskWaitLoopRecovering(ctx context.Context, scheduler TaskWaitSchedulerStore, planScheduler TaskPlanStepWaitSchedulerStore) {
	for ctx.Err() == nil {
		panicked := func() (panicked bool) {
			defer func() {
				if recovered := recover(); recovered != nil {
					w.logger.Error("task wait loop panicked", zap.String("worker_id", w.workerID), zap.ByteString("stack", debug.Stack()))
					panicked = true
				}
			}()
			w.runTaskWaitLoop(ctx, scheduler, planScheduler)
			return false
		}()
		if !panicked || !waitTaskWorker(ctx, w.pollInterval) {
			return
		}
	}
}

func (w *TaskWorker) runTaskWaitLoop(ctx context.Context, scheduler TaskWaitSchedulerStore, planScheduler TaskPlanStepWaitSchedulerStore) {
	for ctx.Err() == nil {
		var handled, failed bool
		if scheduler != nil {
			advanced, err := scheduler.ClaimDueWait(ctx)
			handled = handled || advanced && err == nil
			if err != nil && ctx.Err() == nil {
				failed = true
				w.logger.Warn("advance due task wait failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			}
		}
		if ctx.Err() != nil {
			return
		}
		if planScheduler != nil {
			advanced, err := planScheduler.ClaimDuePlanStepWait(ctx)
			handled = handled || advanced && err == nil
			if err != nil && ctx.Err() == nil {
				failed = true
				w.logger.Warn("advance due plan step wait failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			}
		}
		if handled && !failed {
			continue
		}
		if !waitTaskWorker(ctx, w.pollInterval) {
			return
		}
	}
}

func (w *TaskWorker) runTaskPlanWakeupLoopRecovering(ctx context.Context, wakeupStore TaskPlanWakeupStore) {
	for ctx.Err() == nil {
		panicked := func() (panicked bool) {
			defer func() {
				if recovered := recover(); recovered != nil {
					w.logger.Error("task plan wakeup loop panicked", zap.String("worker_id", w.workerID), zap.ByteString("stack", debug.Stack()))
					panicked = true
				}
			}()
			w.runTaskPlanWakeupLoop(ctx, wakeupStore)
			return false
		}()
		if !panicked || !waitTaskWorker(ctx, w.pollInterval) {
			return
		}
	}
}

func (w *TaskWorker) runTaskPlanWakeupLoop(ctx context.Context, wakeupStore TaskPlanWakeupStore) {
	for ctx.Err() == nil {
		handled, err := w.drainPendingTaskPlanWakeups(ctx, wakeupStore)
		if handled && err == nil {
			continue
		}
		if !waitTaskWorker(ctx, w.pollInterval) {
			return
		}
	}
}

func (w *TaskWorker) drainPendingTaskPlanWakeupsSafely(ctx context.Context, wakeupStore TaskPlanWakeupStore) (handled bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			w.logger.Error("task plan wakeup drain panicked", zap.String("worker_id", w.workerID), zap.ByteString("stack", debug.Stack()))
			handled = false
			err = errors.New("task plan wakeup drain panicked")
		}
	}()
	return w.drainPendingTaskPlanWakeups(ctx, wakeupStore)
}

func (w *TaskWorker) drainPendingTaskPlanWakeups(ctx context.Context, wakeupStore TaskPlanWakeupStore) (bool, error) {
	if wakeupStore == nil || ctx.Err() != nil {
		return false, ctx.Err()
	}
	wakeups, err := wakeupStore.ClaimPendingTaskPlanWakeups(ctx, taskPlanWakeupBatchLimit)
	if err != nil {
		if ctx.Err() == nil {
			w.logger.Warn("claim pending task plan wakeups failed", zap.String("error_type", fmt.Sprintf("%T", err)))
		}
		return false, err
	}
	if len(wakeups) == 0 {
		return false, nil
	}
	var processed int
	var failedErr error
	for _, wakeup := range wakeups {
		if ctx.Err() != nil {
			return processed > 0, ctx.Err()
		}
		if w.onPlanWakeup != nil {
			if hookErr := w.onPlanWakeup(ctx, wakeup); hookErr != nil {
				if ctx.Err() == nil {
					w.logger.Warn("handle task plan wakeup failed", zap.String("task_id", wakeup.TaskID),
						zap.String("attempt_id", wakeup.AttemptID), zap.String("error_type", fmt.Sprintf("%T", hookErr)))
				}
				failedErr = hookErr
				continue
			}
		}
		if err := wakeupStore.MarkTaskPlanWakeupDelivered(ctx, wakeup.AttemptID); err != nil {
			if ctx.Err() == nil {
				w.logger.Warn("mark task plan wakeup delivered failed", zap.String("task_id", wakeup.TaskID),
					zap.String("attempt_id", wakeup.AttemptID), zap.String("error_type", fmt.Sprintf("%T", err)))
			}
			failedErr = err
			continue
		}
		processed++
	}
	return processed > 0, failedErr
}

func (w *TaskWorker) runClaimLoopRecovering(ctx context.Context) {
	for ctx.Err() == nil {
		panicked := func() (panicked bool) {
			defer func() {
				if recovered := recover(); recovered != nil {
					w.logger.Error("task worker claim loop panicked", zap.String("worker_id", w.workerID), zap.ByteString("stack", debug.Stack()))
					panicked = true
				}
			}()
			w.runClaimLoop(ctx)
			return false
		}()
		if !panicked || !waitTaskWorker(ctx, w.pollInterval) {
			return
		}
	}
}

// claimDueHarnessWait claims and runs one due Harness wait when the store
// supports it. It reports whether the iteration is handled: a claimed wait
// was executed, the claim failed and the worker already waited, or the
// context ended. False means no wait was due and the caller should fall
// through to the generic claim.
// harnessWaitPollInterval caps how often the claim loop scans for due
// Harness waits. The claim loop ticks every PollInterval (5ms in the
// e2e test) on every claim goroutine, and an unthrottled scan is a DB
// transaction per tick on top of the generic claim and the task-wait
// loop; under a loaded DB that starves the lease-renewal window and
// runClaimed cancels the running execution on a failed renewal.
// Harness waits resolve on seconds-scale deadlines, so polling every
// 100ms preserves resume behaviour.
const harnessWaitPollInterval = 100 * time.Millisecond

func (w *TaskWorker) claimDueHarnessWait(ctx context.Context) bool {
	now := time.Now().UnixNano()
	last := w.lastHarnessWaitPoll.Load()
	if last != 0 && now-last < int64(harnessWaitPollInterval) {
		return false
	}
	if !w.lastHarnessWaitPoll.CompareAndSwap(last, now) {
		return false
	}
	claimer, ok := w.store.(TaskHarnessWaitClaimer)
	if !ok {
		return false
	}
	claim, claimed, err := claimer.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: w.workerID, LeaseDuration: w.leaseDuration})
	if ctx.Err() != nil {
		return true
	}
	if err != nil {
		w.logger.Error("claim due harness wait failed", zap.String("error_type", fmt.Sprintf("%T", err)))
		waitTaskWorker(ctx, w.pollInterval)
		return true
	}
	if !claimed {
		return false
	}
	if !w.validClaim(claim.Task) {
		w.logger.Error("due harness wait claim returned an invalid lease", zap.String("task_id", claim.Task.ID))
		waitTaskWorker(ctx, w.pollInterval)
		return true
	}
	w.metrics.observeClaim(claim.Task, time.Now())
	if err := w.runClaimed(ctx, claim.Task); err != nil && ctx.Err() == nil {
		if !errors.Is(err, errTaskExecutorPanicked) {
			w.logger.Error("task execution stopped", taskExecutionStoppedFields(claim.Task.ID, err)...)
		}
		waitTaskWorker(ctx, w.pollInterval)
	}
	return true
}

func (w *TaskWorker) runClaimLoop(ctx context.Context) {
	for ctx.Err() == nil {
		if w.internalToolExecutor != nil {
			published, err := w.internalToolExecutor.PublishPendingReplies(ctx)
			if err != nil && ctx.Err() == nil {
				w.logger.Warn("publish pending internal route tool reply failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			} else if published {
				continue
			}
		}
		if w.claimDueHarnessWait(ctx) {
			continue
		}
		claimed, ok, err := w.store.ClaimNextTaskWithOwnerLimit(ctx, w.workerID, w.leaseDuration, w.maxConcurrentTasksPerOwner)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			w.logger.Error("claim task failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			if !waitTaskWorker(ctx, w.pollInterval) {
				break
			}
			continue
		}
		if !ok {
			if !waitTaskWorker(ctx, w.pollInterval) {
				break
			}
			continue
		}
		if !w.validClaim(claimed) {
			w.logger.Error("task claim returned an invalid lease", zap.String("task_id", claimed.ID))
			if !waitTaskWorker(ctx, w.pollInterval) {
				break
			}
			continue
		}
		w.metrics.observeClaim(claimed, time.Now())
		execErr := w.runClaimed(ctx, claimed)
		if wakeupStore, ok := w.store.(TaskPlanWakeupStore); ok && ctx.Err() == nil {
			_, _ = w.drainPendingTaskPlanWakeupsSafely(ctx, wakeupStore)
		}
		if execErr != nil && ctx.Err() == nil {
			if !errors.Is(execErr, errTaskExecutorPanicked) {
				w.logger.Error("task execution stopped", taskExecutionStoppedFields(claimed.ID, execErr)...)
			}
			if !waitTaskWorker(ctx, w.pollInterval) {
				break
			}
		}
	}
}

func taskExecutionStoppedFields(taskID string, err error) []zap.Field {
	fields := []zap.Field{zap.String("task_id", taskID), zap.String("error_type", fmt.Sprintf("%T", err))}
	var startupFailure interface {
		RecoveryDiagnostic() app.AgentRecoveryDiagnostic
	}
	if errors.As(err, &startupFailure) {
		diagnostic := startupFailure.RecoveryDiagnostic()
		if diagnostic.Stage == app.AgentRecoveryStageCloudDSHStartup && app.IsCloudDSHFreshStartupFailure(diagnostic.ReasonCode) {
			fields = append(fields, zap.String("failure_stage", diagnostic.Stage), zap.String("failure_reason", diagnostic.ReasonCode))
			if cloudDSHValidRuntimeStartupStage(diagnostic.FailureStage) || cloudDSHValidPreModelFailureStage(cloudDSHPreModelFailureStage(diagnostic.FailureStage)) {
				fields = append(fields, zap.String("failure_code", diagnostic.FailureStage))
			}
		}
	}
	var modelFailure cloudDSHModelFailureDiagnosticSource
	if errors.As(err, &modelFailure) {
		diagnostic := modelFailure.ModelFailureDiagnostic()
		if diagnostic.Stage != "" {
			fields = append(fields, zap.String("failure_stage", diagnostic.Stage))
		}
		fields = append(fields, zap.String("failure_category", diagnostic.Category))
		if diagnostic.ReasonCode != "" {
			fields = append(fields, zap.String("failure_reason", diagnostic.ReasonCode))
		}
		if diagnostic.ToolName != "" {
			fields = append(fields, zap.String("tool_name", diagnostic.ToolName))
		}
		if diagnostic.ToolCallID != "" {
			fields = append(fields, zap.String("tool_call_id", diagnostic.ToolCallID))
		}
		if diagnostic.Category == "unauthorized_tool" || diagnostic.ReasonCode == "tool_arguments_not_object" ||
			diagnostic.ReasonCode == "tool_call_metadata_invalid" {
			fields = append(fields, zap.Bool("tool_dispatched", false))
		}
		if diagnostic.Category == "task_budget_exhausted" {
			var modelErr *domain.Error
			if errors.As(err, &modelErr) && modelErr.Details["reason"] == "task_model_budget_exhausted" {
				for _, value := range []struct{ detail, field string }{
					{"task_budget_tokens", "task_budget_tokens"},
					{"task_usage_tokens", "task_usage_tokens"},
					{"task_pending_reserved_tokens", "task_pending_reserved_tokens"},
					{"request_input_reserved_tokens", "request_input_reserved_tokens"},
					{"request_output_cap_tokens", "request_output_cap_tokens"},
					{"request_total_reserved_tokens", "request_total_reserved_tokens"},
				} {
					if tokens, ok := modelErr.Details[value.detail].(int64); ok && tokens >= 0 {
						fields = append(fields, zap.Int64(value.field, tokens))
					}
				}
			}
		}
		if diagnostic.ReasonCode == app.TaskModelBudgetStageMinimumReason {
			var modelErr *domain.Error
			if errors.As(err, &modelErr) && modelErr.Details["reason"] == app.TaskModelBudgetStageMinimumReason {
				for _, name := range []string{"request_input_reserved_tokens", "available_output_tokens", "minimum_output_tokens"} {
					if tokens, ok := modelErr.Details[name].(int64); ok && tokens >= 0 {
						fields = append(fields, zap.Int64(name, tokens))
					}
				}
			}
		}
	}
	var toolFailure interface {
		ToolExecutionDiagnostic() cloudDSHToolExecutionDiagnostic
	}
	if errors.As(err, &toolFailure) {
		diagnostic := toolFailure.ToolExecutionDiagnostic()
		fields = append(fields, zap.String("failure_stage", diagnostic.Stage))
		if diagnostic.ReasonCode != "" {
			fields = append(fields, zap.String("failure_reason", diagnostic.ReasonCode))
		}
		if diagnostic.ToolName != "" {
			fields = append(fields, zap.String("tool_name", diagnostic.ToolName))
		}
		if diagnostic.CallID != "" {
			fields = append(fields, zap.String("tool_call_id", diagnostic.CallID))
		}
		if diagnostic.Dispatch != "" {
			fields = append(fields, zap.String("tool_dispatch_status", diagnostic.Dispatch))
		}
		if diagnostic.ErrorType != "" {
			fields = append(fields, zap.String("tool_error_type", diagnostic.ErrorType))
		}
	}
	var staged interface{ RuntimeStartupStage() string }
	if errors.As(err, &staged) {
		if stage := staged.RuntimeStartupStage(); cloudDSHValidRuntimeStartupStage(stage) {
			fields = append(fields, zap.String("runtime_startup_stage", stage))
		}
	}
	return fields
}

func cloudDSHValidRuntimeStartupStage(stage string) bool {
	switch stage {
	case "runtime_control_read", "runtime_control_ready", "runtime_control_start", "runtime_control_start_validation",
		"runtime_handshake_response", "runtime_handshake_timeout", "runtime_handshake_write", "runtime_process_pipes", "runtime_protocol_mismatch",
		"runtime_supervisor_start", "stale_runtime_recovery", "task_child_start_failed", "task_guardian_arm",
		"task_guardian_started", "task_process_admission_rejected", "task_process_admission_send",
		"task_protocol_admission_rejected", "task_protocol_start_invalid", "task_start_frame_invalid", "task_start_frame_send",
		"container_attach", "container_create", "container_preflight", "container_preflight_cleanup", "container_start",
		"container_started_inspect", "guardian_arm", "guardian_arm_cleanup", "guardian_started", "image_validation",
		"launch_identity", "script_path", "startup_expired", "workspace_mount":
		return true
	}
	return false
}

func (w *TaskWorker) validClaim(value task.Task) bool {
	return value.ID != "" && value.Status == task.StatusRunning &&
		value.Lease.Owner == w.workerID && value.Lease.Version > 0 && value.Lease.ExpiresAt != nil
}

func (w *TaskWorker) runClaimed(ctx context.Context, claimed task.Task) error {
	if err := w.store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		return err
	}
	if resume := claimed.HarnessWaitResume; resume != nil {
		// The resumed Task restarts from the checkpoint its wait was
		// registered against; the executor re-reads the current revision,
		// authorization and budget from the claim. A past-deadline resume
		// carries the wait's pre-stored expiry policy for that round.
		w.logger.Info("task resumed from harness wait", zap.String("task_id", claimed.ID),
			zap.Int64("wait_seq", resume.WaitSeq), zap.Bool("past_deadline", resume.PastDeadline),
			zap.String("on_expiry", resume.OnExpiry), zap.String("consumed_via", resume.ConsumedVia))
	}
	executeCtx, cancelExecute := context.WithCancelCause(ctx)
	executeCtx = app.WithModelTaskLifecycle(executeCtx, ctx)
	defer cancelExecute(context.Canceled)
	executeDone := make(chan error, 1)
	go func() {
		executeDone <- w.executeSafely(executeCtx, claimed)
	}()

	renewTimer := time.NewTimer(taskLeaseRenewDelay(w.renewInterval, claimed.Lease.ExpiresAt, time.Now()))
	defer renewTimer.Stop()
	for {
		if ctx.Err() != nil {
			cancelExecute(context.Cause(ctx))
			w.waitForExecution(executeDone, claimed.ID)
			return ctx.Err()
		}
		select {
		case err := <-executeDone:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		case <-ctx.Done():
			cancelExecute(context.Cause(ctx))
			w.waitForExecution(executeDone, claimed.ID)
			return ctx.Err()
		case <-renewTimer.C:
			renewCtx, cancelRenew := context.WithTimeout(ctx, w.renewInterval)
			renewed, err := w.renewTaskSafely(
				renewCtx, claimed.ID, w.workerID, claimed.Lease.Version, w.leaseDuration,
			)
			cancelRenew()
			if err == nil && !w.validRenewal(renewed, claimed) {
				err = errors.New("renewed task lease is invalid")
			}
			if err == nil {
				if monitor, ok := w.store.(TaskAgentStallMonitor); ok {
					checkTimeout := taskLeaseRenewDelay(w.renewInterval, renewed.Lease.ExpiresAt, time.Now())
					checkCtx, cancelCheck := context.WithTimeout(ctx, checkTimeout)
					checkErr := checkTaskAgentStallSafely(checkCtx, monitor, renewed, taskAgentStallNoticeAfter)
					if confirmedTaskAgentRootRuntimeUnavailable(checkErr) && ctx.Err() == nil {
						cancelCheck()
						cancelExecute(context.Canceled)
						w.waitForExecution(executeDone, claimed.ID)
						return nil
					}
					if checkErr != nil && ctx.Err() == nil {
						w.logger.Warn("observe Task agent activity failed", zap.String("task_id", claimed.ID),
							zap.String("error_type", fmt.Sprintf("%T", checkErr)))
					}
					cancelCheck()
				}
			}
			if err == nil {
				renewTimer.Reset(taskLeaseRenewDelay(w.renewInterval, renewed.Lease.ExpiresAt, time.Now()))
			}
			if err != nil {
				cause := error(context.Canceled)
				if witness, ok := w.store.(CloudDSHRevisionStopWitness); ok && ctx.Err() == nil {
					checkCtx, cancelCheck := context.WithTimeout(ctx, time.Second)
					proven, checkErr := witness.RevisionStopProven(checkCtx, claimed)
					cancelCheck()
					if checkErr == nil && proven && ctx.Err() == nil {
						cause = app.ErrTaskRevisionInterrupted
					}
				}
				cancelExecute(cause)
				w.waitForExecution(executeDone, claimed.ID)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
		}
	}
}

func taskLeaseRenewDelay(maximum time.Duration, expiresAt *time.Time, now time.Time) time.Duration {
	delay := maximum
	if expiresAt == nil {
		return time.Millisecond
	}
	remaining := expiresAt.Sub(now)
	if remaining <= time.Millisecond {
		return time.Millisecond
	}
	third := remaining / 3
	if third < time.Millisecond {
		third = time.Millisecond
	}
	if third < delay {
		delay = third
	}
	return delay
}

func confirmedTaskAgentRootRuntimeUnavailable(err error) bool {
	var domainErr *domain.Error
	return errors.As(err, &domainErr) && domainErr.Code == domain.CodeInvalidState &&
		domainErr.Details["task_agent_stall"] == "root_runtime_unavailable"
}

func checkTaskAgentStallSafely(ctx context.Context, monitor TaskAgentStallMonitor, value task.Task, staleAfter time.Duration) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = errors.New("task agent activity monitor panicked")
		}
	}()
	return monitor.CheckTaskAgentStall(ctx, value, staleAfter)
}

func (w *TaskWorker) renewTaskSafely(ctx context.Context, taskID, workerID string, version int64, lease time.Duration) (renewed task.Task, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			w.logger.Error("task lease renewal panicked", zap.String("task_id", taskID), zap.String("worker_id", workerID), zap.ByteString("stack", debug.Stack()))
			renewed = task.Task{}
			err = errors.New("task lease renewal panicked")
		}
	}()
	return w.store.RenewTaskLease(ctx, taskID, workerID, version, lease)
}

func (w *TaskWorker) waitForExecution(done <-chan error, taskID string) {
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		w.logger.Error("task executor stopped after lease cancellation", zap.String("task_id", taskID), zap.String("error_type", fmt.Sprintf("%T", err)))
	}
}

func (w *TaskWorker) validRenewal(value, claimed task.Task) bool {
	return value.ID == claimed.ID && value.Status == task.StatusRunning &&
		value.Lease.Owner == w.workerID && value.Lease.Version == claimed.Lease.Version &&
		value.Lease.ExpiresAt != nil
}

func (w *TaskWorker) executeSafely(ctx context.Context, value task.Task) (result error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			w.logger.Error("task executor panicked", zap.String("task_id", value.ID), zap.ByteString("stack", debug.Stack()))
			result = errTaskExecutorPanicked
		}
	}()
	if value.InternalTool {
		if w.internalToolExecutor == nil {
			return errors.New("internal route tool executor is unavailable")
		}
		return w.internalToolExecutor.ExecuteInternalToolTask(ctx, value)
	}
	result = w.executor.ExecuteTask(ctx, value)
	return result
}

func waitTaskWorker(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
