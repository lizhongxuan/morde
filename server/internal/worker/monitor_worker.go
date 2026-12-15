package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
)

const (
	maxMonitorWorkerBatchSize    int32         = 100
	maxMonitorWorkerPollInterval time.Duration = time.Minute
	monitorWorkerDeadlineMargin                = 100 * time.Millisecond
)

type MonitorWorkerOptions struct {
	Service       *app.MonitorService
	TaskProbe     *app.TaskMonitorProbe
	ResourceProbe *app.MonitorResourceProbe
	WorkerID      string
	PollInterval  time.Duration
	BatchSize     int32
	Logger        *zap.Logger
}

// MonitorWorker polls durable monitor records and commits bounded status
// observations. It deliberately does not execute Monitor.Action side effects.
type MonitorWorker struct {
	service       *app.MonitorService
	taskProbe     *app.TaskMonitorProbe
	resourceProbe *app.MonitorResourceProbe
	workerID      string
	pollInterval  time.Duration
	batchSize     int32
	logger        *zap.Logger

	runMu   sync.Mutex
	started bool
}

func NewMonitorWorker(options MonitorWorkerOptions) (*MonitorWorker, error) {
	workerID := strings.TrimSpace(options.WorkerID)
	if options.Service == nil || options.TaskProbe == nil || workerID == "" || workerID != options.WorkerID ||
		len(workerID) > 128 || strings.ContainsAny(workerID, "\x00\r\n") ||
		options.PollInterval <= 0 || options.PollInterval > maxMonitorWorkerPollInterval ||
		options.BatchSize < 1 || options.BatchSize > maxMonitorWorkerBatchSize {
		return nil, errors.New("monitor worker requires a service, task probe, worker id, bounded polling interval and batch size")
	}
	logger := options.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &MonitorWorker{
		service: options.Service, taskProbe: options.TaskProbe, resourceProbe: options.ResourceProbe, workerID: workerID,
		pollInterval: options.PollInterval, batchSize: options.BatchSize, logger: logger,
	}, nil
}

func (worker *MonitorWorker) Run(ctx context.Context) error {
	if worker == nil || ctx == nil {
		return errors.New("monitor worker context is required")
	}
	worker.runMu.Lock()
	if worker.started {
		worker.runMu.Unlock()
		return errors.New("monitor worker can only be run once")
	}
	worker.started = true
	worker.runMu.Unlock()

	for ctx.Err() == nil {
		worked, err := worker.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			worker.logger.Warn("monitor processing failed; will retry",
				zap.String("job", "monitor"), zap.String("error_type", fmt.Sprintf("%T", err)))
		}
		if worked && err == nil {
			continue
		}
		if !waitMonitorWorker(ctx, worker.pollInterval) {
			break
		}
	}
	return ctx.Err()
}

// RunOnce claims at most BatchSize records and attempts each independently.
// Unprocessed leases remain fenced by their database expiry and can be reclaimed.
func (worker *MonitorWorker) RunOnce(ctx context.Context) (worked bool, runErr error) {
	if worker == nil || ctx == nil {
		return false, errors.New("monitor worker context is required")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			worker.logger.Error("monitor claim iteration panicked", zap.String("job", "monitor"),
				zap.Any("panic", recovered), zap.ByteString("stack", debug.Stack()))
			runErr = errors.Join(runErr, errors.New("monitor claim iteration panicked"))
		}
	}()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	claims, err := worker.service.ClaimDue(ctx, worker.workerID, worker.batchSize)
	if err != nil {
		return false, err
	}
	worked = len(claims) > 0
	var failures []error
	for _, claim := range claims {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if err := worker.processClaimSafely(ctx, claim); err != nil {
			failures = append(failures, err)
		}
	}
	return worked, errors.Join(failures...)
}

func (worker *MonitorWorker) processClaimSafely(ctx context.Context, claim monitor.Record) (runErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			worker.logger.Error("monitor probe panicked", zap.String("job", "monitor"),
				zap.Any("panic", recovered), zap.ByteString("stack", debug.Stack()))
			runErr = errors.New("monitor probe panicked")
		}
	}()
	if claim.Lease == nil {
		return domain.NewError(domain.CodeConflict, "claimed monitor has no lease")
	}
	deadline := claim.Lease.ExpiresAt.Add(-monitorWorkerDeadlineMargin)
	workCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	return worker.processClaim(workCtx, claim)
}

func (worker *MonitorWorker) processClaim(ctx context.Context, claim monitor.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	checkedAt := time.Now().UTC()
	observation := monitor.Observation{Outcome: monitor.OutcomeUncheckable, Reason: "authorization_unavailable", CheckedAt: checkedAt}
	if err := worker.service.AuthorizeProbe(ctx, claim); err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		observation.Reason = monitorWorkerAuthorizationReason(err)
		return worker.commit(ctx, claim, observation)
	}

	if claim.Condition.Kind == monitor.ConditionTask {
		result, err := worker.taskProbe.Check(ctx, claim.OwnerID, *claim.Condition.Task,
			claim.Policy.ExpiresAt, checkedAt)
		if err != nil {
			return fmt.Errorf("check monitor Task condition: %w", err)
		}
		observation = monitorTaskProbeObservation(result, checkedAt)
		return worker.commit(ctx, claim, observation)
	}
	if worker.resourceProbe == nil {
		observation.Reason = "resource_probe_unavailable"
		return worker.commit(ctx, claim, observation)
	}
	baselineConfirmed := monitorWorkerBaselineConfirmed(claim)
	resourceObservation, err := worker.resourceProbe.CheckWithBaseline(ctx, claim.OwnerID, claim.Condition,
		claim.Policy.ExpiresAt, checkedAt, baselineConfirmed)
	if err != nil {
		return fmt.Errorf("check monitor resource condition: %w", err)
	}
	observation = resourceObservation
	if baselineConfirmed && claim.Condition.Kind == monitor.ConditionFile &&
		observation.Outcome == monitor.OutcomeUncheckable {
		// Keep the server-observed baseline through transient read failures. An
		// authorization change at commit replaces the whole observation.
		observation.Evidence.StateCode = "baseline_present"
	}
	return worker.commit(ctx, claim, observation)
}

func monitorWorkerBaselineConfirmed(claim monitor.Record) bool {
	if claim.Condition.Kind != monitor.ConditionFile || claim.Condition.File == nil {
		return false
	}
	if claim.Condition.File.Baseline != nil && claim.Condition.File.Baseline.Exists &&
		claim.Condition.File.Baseline.ServerObserved {
		return true
	}
	if claim.LastObservation == nil {
		return false
	}
	if claim.LastObservation.Evidence.StateCode == "baseline_present" || claim.LastObservation.Evidence.StateCode == "changed" {
		return true
	}
	return claim.LastObservation.Outcome == monitor.OutcomeSatisfied && claim.LastObservation.Reason == "file_disappeared"
}

func (worker *MonitorWorker) commit(ctx context.Context, claim monitor.Record, observation monitor.Observation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, _, err := worker.service.CommitObservation(ctx, claim.ID, claim.OwnerID, *claim.Lease, observation)
	if err != nil {
		return fmt.Errorf("commit monitor observation: %w", err)
	}
	return nil
}

func monitorTaskProbeObservation(result app.TaskMonitorProbeResult, fallbackTime time.Time) monitor.Observation {
	observation := monitor.Observation{
		Outcome: result.Outcome, Reason: string(result.Reason), CheckedAt: result.CheckedAt,
	}
	if observation.CheckedAt.IsZero() {
		observation.CheckedAt = fallbackTime
	}
	if !observation.Outcome.Valid() {
		observation.Outcome = monitor.OutcomeUncheckable
		observation.Reason = "probe_invalid_result"
	}
	if observation.Reason == "" {
		observation.Reason = "probe_state_unavailable"
	}
	if result.ObservedRevision != nil && *result.ObservedRevision > 0 {
		observation.Evidence.TargetRevision = *result.ObservedRevision
	}
	switch {
	case result.AgentState != "":
		observation.Evidence.StateCode = string(result.AgentState)
	case result.TaskState != "":
		observation.Evidence.StateCode = string(result.TaskState)
	}
	if observation.Evidence.Validate() != nil {
		observation.Outcome = monitor.OutcomeUncheckable
		observation.Reason = "probe_invalid_evidence"
		observation.Evidence = monitor.Evidence{}
	}
	return observation.Normalize()
}

func monitorWorkerAuthorizationReason(err error) string {
	switch domain.CodeOf(err) {
	case domain.CodeForbidden, domain.CodeConflict:
		return "authorization_changed"
	default:
		return "authorization_unavailable"
	}
}

func waitMonitorWorker(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
