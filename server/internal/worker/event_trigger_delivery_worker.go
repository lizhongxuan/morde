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
	"morde/server/internal/domain/eventtrigger"
)

const (
	maxEventTriggerDeliveryBatchSize = 100
	eventTriggerDeliveryCleanupTime  = 2 * time.Second
	eventTriggerDeliveryLeaseMargin  = 100 * time.Millisecond
)

type EventTriggerDeliveryProcessor interface {
	Claim(context.Context, string, int) ([]app.EventTriggerDeliveryRecord, error)
	OpenPayload(app.EventTriggerDeliveryRecord) ([]byte, error)
	Complete(context.Context, app.EventTriggerDeliveryCompletion) (eventtrigger.Delivery, error)
	PurgeExpiredPayloads(context.Context, int) (int64, error)
	PurgeExpiredIdentities(context.Context, int) (int64, error)
}

type EventTriggerDeliveryDispatch interface {
	Dispatch(context.Context, app.EventTriggerDeliveryRecord, []byte) error
}

type EventTriggerDeliveryWorkerOptions struct {
	Service      EventTriggerDeliveryProcessor
	Dispatcher   EventTriggerDeliveryDispatch
	WorkerID     string
	PollInterval time.Duration
	BatchSize    int
	RetryBase    time.Duration
	RetryMax     time.Duration
	Logger       *zap.Logger
}

type EventTriggerDeliveryWorker struct {
	service      EventTriggerDeliveryProcessor
	dispatcher   EventTriggerDeliveryDispatch
	workerID     string
	pollInterval time.Duration
	batchSize    int
	retryBase    time.Duration
	retryMax     time.Duration
	logger       *zap.Logger
	runMu        sync.Mutex
	started      bool
	now          func() time.Time
}

func NewEventTriggerDeliveryWorker(options EventTriggerDeliveryWorkerOptions) (*EventTriggerDeliveryWorker, error) {
	workerID := strings.TrimSpace(options.WorkerID)
	if options.Service == nil || options.Dispatcher == nil || workerID == "" || workerID != options.WorkerID ||
		len(workerID) > 128 || strings.ContainsAny(workerID, "\x00\r\n") || options.PollInterval <= 0 || options.PollInterval > time.Minute ||
		options.BatchSize < 1 || options.BatchSize > maxEventTriggerDeliveryBatchSize {
		return nil, errors.New("event trigger delivery worker requires a service, dispatcher, worker id, bounded polling interval and batch size")
	}
	retryBase, retryMax := options.RetryBase, options.RetryMax
	if retryBase == 0 {
		retryBase = 5 * time.Second
	}
	if retryMax == 0 {
		retryMax = 5 * time.Minute
	}
	if retryBase < time.Second || retryMax < retryBase || retryMax > time.Hour {
		return nil, errors.New("event trigger delivery retry bounds are invalid")
	}
	logger := options.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &EventTriggerDeliveryWorker{
		service: options.Service, dispatcher: options.Dispatcher, workerID: workerID,
		pollInterval: options.PollInterval, batchSize: options.BatchSize,
		retryBase: retryBase, retryMax: retryMax, logger: logger, now: time.Now,
	}, nil
}

func (worker *EventTriggerDeliveryWorker) Run(ctx context.Context) error {
	if worker == nil || ctx == nil {
		return errors.New("event trigger delivery worker context is required")
	}
	worker.runMu.Lock()
	if worker.started {
		worker.runMu.Unlock()
		return errors.New("event trigger delivery worker can only be run once")
	}
	worker.started = true
	worker.runMu.Unlock()

	for ctx.Err() == nil {
		worked, err := worker.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			worker.logger.Warn("webhook delivery processing failed; will retry",
				zap.String("job", "event_trigger_delivery"), zap.String("error_type", fmt.Sprintf("%T", err)))
		}
		if worked && err == nil {
			continue
		}
		if !waitEventTriggerDeliveryWorker(ctx, worker.pollInterval) {
			break
		}
	}
	return ctx.Err()
}

// RunOnce purges expired bodies, claims one bounded batch, and processes each
// receipt independently. A panic or cancellation never logs request contents.
func (worker *EventTriggerDeliveryWorker) RunOnce(ctx context.Context) (worked bool, runErr error) {
	if worker == nil || ctx == nil {
		return false, errors.New("event trigger delivery worker context is required")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			worker.logger.Error("webhook delivery iteration panicked", zap.String("job", "event_trigger_delivery"),
				zap.String("error_type", fmt.Sprintf("%T", recovered)), zap.ByteString("stack", debug.Stack()))
			runErr = errors.Join(runErr, errors.New("webhook delivery iteration panicked"))
		}
	}()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	purged, err := worker.service.PurgeExpiredPayloads(ctx, worker.batchSize)
	if err != nil {
		return false, fmt.Errorf("purge expired webhook payloads: %w", err)
	}
	identitiesPurged, err := worker.service.PurgeExpiredIdentities(ctx, worker.batchSize)
	if err != nil {
		return purged > 0, fmt.Errorf("purge expired webhook delivery identities: %w", err)
	}
	claims, err := worker.service.Claim(ctx, worker.workerID, worker.batchSize)
	if err != nil {
		return purged > 0 || identitiesPurged > 0, fmt.Errorf("claim webhook deliveries: %w", err)
	}
	worked = len(claims) > 0 || purged > 0 || identitiesPurged > 0
	var failures []error
	for index, claim := range claims {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			for _, unprocessed := range claims[index:] {
				if releaseErr := worker.scheduleRetry(ctx, unprocessed, "worker_cancelled", nil); releaseErr != nil {
					failures = append(failures, releaseErr)
				}
			}
			break
		}
		if err := worker.processClaimSafely(ctx, claim); err != nil {
			failures = append(failures, err)
		}
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}
	return worked, errors.Join(failures...)
}

func (worker *EventTriggerDeliveryWorker) processClaimSafely(ctx context.Context, claim app.EventTriggerDeliveryRecord) (runErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			worker.logger.Error("webhook delivery processing panicked",
				zap.String("job", "event_trigger_delivery"), zap.String("receipt_id", claim.Delivery.ReceiptID),
				zap.String("error_type", fmt.Sprintf("%T", recovered)), zap.ByteString("stack", debug.Stack()))
			runErr = errors.Join(errors.New("webhook delivery processing panicked"),
				worker.completeWithContext(ctx, claim, eventtrigger.DeliveryUnknown, "worker_panic", nil))
		}
	}()
	if claim.Delivery.LeaseOwner != worker.workerID || claim.Delivery.LeaseUntil == nil || claim.Delivery.LeaseVersion < 1 {
		return worker.completeWithContext(ctx, claim, eventtrigger.DeliveryFailed, "invalid_claim", nil)
	}
	deadline := claim.Delivery.LeaseUntil.Add(-eventTriggerDeliveryLeaseMargin)
	if !deadline.After(worker.now()) {
		return worker.scheduleRetry(ctx, claim, "lease_near_expiry", nil)
	}
	workCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	return worker.processClaim(workCtx, claim)
}

func (worker *EventTriggerDeliveryWorker) processClaim(ctx context.Context, claim app.EventTriggerDeliveryRecord) error {
	if err := ctx.Err(); err != nil {
		return worker.scheduleRetry(ctx, claim, "worker_cancelled", err)
	}
	payload, err := worker.service.OpenPayload(claim)
	if err != nil {
		worker.logger.Warn("webhook delivery payload could not be opened", zap.String("job", "event_trigger_delivery"),
			zap.String("receipt_id", claim.Delivery.ReceiptID), zap.String("error_type", fmt.Sprintf("%T", err)))
		return worker.dispatchPayload(ctx, claim, nil)
	}
	defer clear(payload)
	return worker.dispatchPayload(ctx, claim, payload)
}

func (worker *EventTriggerDeliveryWorker) dispatchPayload(ctx context.Context, claim app.EventTriggerDeliveryRecord, payload []byte) error {
	err := worker.dispatcher.Dispatch(ctx, claim, payload)
	if err == nil {
		return worker.completeWithContext(ctx, claim, eventtrigger.DeliveryDispatched, "", nil)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return worker.scheduleRetry(context.WithoutCancel(ctx), claim, "worker_cancelled", err)
	}
	var dispatchErr *app.EventTriggerDeliveryDispatchError
	if errors.As(err, &dispatchErr) {
		code := dispatchErr.Code
		if !eventtrigger.ValidDeliveryErrorCode(code) {
			code = "dispatch_failed"
		}
		worker.logger.Warn("webhook delivery was rejected", zap.String("job", "event_trigger_delivery"),
			zap.String("receipt_id", claim.Delivery.ReceiptID), zap.String("error_code", code))
		return worker.completeWithContext(ctx, claim, eventtrigger.DeliveryFailed, code, nil)
	}
	if eventTriggerDeliveryErrorIsTransient(err) {
		return worker.scheduleRetry(ctx, claim, "transient_failure", err)
	}
	worker.logger.Warn("webhook delivery failed permanently", zap.String("job", "event_trigger_delivery"),
		zap.String("receipt_id", claim.Delivery.ReceiptID), zap.String("error_type", fmt.Sprintf("%T", err)))
	return worker.completeWithContext(ctx, claim, eventtrigger.DeliveryFailed, "dispatch_failed", nil)
}

func (worker *EventTriggerDeliveryWorker) scheduleRetry(ctx context.Context, claim app.EventTriggerDeliveryRecord, code string, cause error) error {
	delay := worker.retryDelay(claim.Delivery.Attempts, cause)
	retryAt := worker.now().UTC().Add(delay)
	if ctx == nil || ctx.Err() != nil {
		base := context.Background()
		if ctx != nil {
			base = context.WithoutCancel(ctx)
		}
		cleanupCtx, cancel := context.WithTimeout(base, eventTriggerDeliveryCleanupTime)
		defer cancel()
		return worker.completeWithContext(cleanupCtx, claim, eventtrigger.DeliveryPending, code, &retryAt)
	}
	return worker.completeWithContext(ctx, claim, eventtrigger.DeliveryPending, code, &retryAt)
}

func (worker *EventTriggerDeliveryWorker) completeWithContext(ctx context.Context, claim app.EventTriggerDeliveryRecord,
	status eventtrigger.DeliveryStatus, code string, retryAt *time.Time) error {
	completionCtx := ctx
	var cancel context.CancelFunc
	if completionCtx == nil || completionCtx.Err() != nil {
		base := context.Background()
		if ctx != nil {
			base = context.WithoutCancel(ctx)
		}
		completionCtx, cancel = context.WithTimeout(base, eventTriggerDeliveryCleanupTime)
		defer cancel()
	}
	_, err := worker.service.Complete(completionCtx, app.EventTriggerDeliveryCompletion{
		ReceiptID: claim.Delivery.ReceiptID, WorkerID: worker.workerID, LeaseVersion: claim.Delivery.LeaseVersion,
		Status: status, ErrorCode: code, RetryAt: retryAt,
	})
	if err != nil {
		return fmt.Errorf("complete webhook delivery receipt %s: %w", claim.Delivery.ReceiptID, err)
	}
	return nil
}

func (worker *EventTriggerDeliveryWorker) retryDelay(attempt int, cause error) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := worker.retryBase
	for current := 1; current < attempt && delay < worker.retryMax; current++ {
		if delay > worker.retryMax/2 {
			delay = worker.retryMax
			break
		}
		delay *= 2
	}
	var domainError *domain.Error
	if errors.As(cause, &domainError) && domainError.RetryAfter > delay {
		delay = domainError.RetryAfter
	}
	if delay > worker.retryMax {
		delay = worker.retryMax
	}
	return delay
}

func eventTriggerDeliveryErrorIsTransient(err error) bool {
	switch domain.CodeOf(err) {
	case domain.CodeInternal, domain.CodeRateLimited, domain.CodeUpstreamError,
		domain.CodeUpstreamTimeout, domain.CodeWorkspaceUnavailable, domain.CodeHostNotReady:
		return true
	default:
		return false
	}
}

func waitEventTriggerDeliveryWorker(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
