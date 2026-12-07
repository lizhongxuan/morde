package worker

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
)

func TestEventTriggerDeliveryWorkerDispatchesAndCompletesClaim(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 11, 12, 0, time.UTC)
	service := &eventTriggerDeliveryProcessorStub{claims: []app.EventTriggerDeliveryRecord{workerDeliveryClaim(now)}, payload: []byte("signed body")}
	dispatcher := &eventTriggerDeliveryDispatchStub{}
	worker := newTestEventTriggerDeliveryWorker(t, service, dispatcher)
	worker.now = func() time.Time { return now }

	worked, err := worker.RunOnce(context.Background())
	if err != nil || !worked {
		t.Fatalf("RunOnce() worked=%t err=%v", worked, err)
	}
	if service.claimCalls != 1 || service.lastLimit != 10 || service.openCalls != 1 || service.purgeCalls != 1 || len(dispatcher.payloads) != 1 {
		t.Fatalf("worker calls: claims=%d limit=%d opens=%d purges=%d dispatches=%d", service.claimCalls, service.lastLimit, service.openCalls, service.purgeCalls, len(dispatcher.payloads))
	}
	if len(service.completions) != 1 || service.completions[0].Status != eventtrigger.DeliveryDispatched ||
		service.completions[0].ErrorCode != "" || service.completions[0].RetryAt != nil {
		t.Fatalf("successful completion = %#v", service.completions)
	}
}

func TestEventTriggerDeliveryWorkerFailsUnsupportedActionWithoutRetry(t *testing.T) {
	now := time.Now().UTC()
	service := &eventTriggerDeliveryProcessorStub{claims: []app.EventTriggerDeliveryRecord{workerDeliveryClaim(now)}, payload: []byte("payload")}
	dispatcher := &eventTriggerDeliveryDispatchStub{err: &app.EventTriggerDeliveryDispatchError{Code: "action_not_supported"}}
	worker := newTestEventTriggerDeliveryWorker(t, service, dispatcher)
	worker.now = func() time.Time { return now }

	worked, err := worker.RunOnce(context.Background())
	if err != nil || !worked || len(service.completions) != 1 {
		t.Fatalf("RunOnce() worked=%t err=%v completions=%#v", worked, err, service.completions)
	}
	completion := service.completions[0]
	if completion.Status != eventtrigger.DeliveryFailed || completion.ErrorCode != "action_not_supported" || completion.RetryAt != nil {
		t.Fatalf("unsupported action completion = %#v", completion)
	}
}

func TestEventTriggerDeliveryWorkerRetriesTransientFailuresWithBoundedBackoff(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 11, 12, 0, time.UTC)
	service := &eventTriggerDeliveryProcessorStub{claims: []app.EventTriggerDeliveryRecord{workerDeliveryClaim(now)}, payload: []byte("payload")}
	upstreamErr := domain.NewError(domain.CodeRateLimited, "service is busy")
	upstreamErr.RetryAfter = 8 * time.Second
	dispatcher := &eventTriggerDeliveryDispatchStub{err: upstreamErr}
	worker := newTestEventTriggerDeliveryWorker(t, service, dispatcher)
	worker.retryBase = time.Second
	worker.retryMax = 6 * time.Second
	worker.now = func() time.Time { return now }

	worked, err := worker.RunOnce(context.Background())
	if err != nil || !worked || len(service.completions) != 1 {
		t.Fatalf("RunOnce() worked=%t err=%v completions=%#v", worked, err, service.completions)
	}
	completion := service.completions[0]
	if completion.Status != eventtrigger.DeliveryPending || completion.ErrorCode != "transient_failure" || completion.RetryAt == nil ||
		!completion.RetryAt.Equal(now.Add(6*time.Second)) {
		t.Fatalf("bounded retry completion = %#v", completion)
	}
}

func TestEventTriggerDeliveryWorkerCancellationReleasesWholeClaimBatch(t *testing.T) {
	now := time.Now().UTC()
	service := &eventTriggerDeliveryProcessorStub{
		claims: []app.EventTriggerDeliveryRecord{workerDeliveryClaim(now), workerDeliveryClaim(now)}, payload: []byte("payload"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	dispatcher := &eventTriggerDeliveryDispatchStub{dispatch: func(ctx context.Context, _ app.EventTriggerDeliveryRecord, _ []byte) error {
		cancel()
		return ctx.Err()
	}}
	worker := newTestEventTriggerDeliveryWorker(t, service, dispatcher)
	worker.now = func() time.Time { return now }

	worked, err := worker.RunOnce(ctx)
	if !worked || !errors.Is(err, context.Canceled) {
		t.Fatalf("RunOnce() worked=%t err=%v, want claimed work and cancellation", worked, err)
	}
	if len(service.completions) != 2 {
		t.Fatalf("cancelled batch completions = %d, want both claims released", len(service.completions))
	}
	for _, completion := range service.completions {
		if completion.Status != eventtrigger.DeliveryPending || completion.ErrorCode != "worker_cancelled" || completion.RetryAt == nil {
			t.Fatalf("cancelled claim completion = %#v", completion)
		}
	}
	if service.completionContextCancelled {
		t.Fatal("worker used the cancelled context for lease cleanup")
	}
}

func TestEventTriggerDeliveryWorkerPanicBecomesUnknownWithoutLoggingPayload(t *testing.T) {
	now := time.Now().UTC()
	service := &eventTriggerDeliveryProcessorStub{claims: []app.EventTriggerDeliveryRecord{workerDeliveryClaim(now)}, payload: []byte("secret-body")}
	dispatcher := &eventTriggerDeliveryDispatchStub{dispatch: func(context.Context, app.EventTriggerDeliveryRecord, []byte) error {
		panic("secret-body must not appear in logs")
	}}
	var logs bytes.Buffer
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&logs), zapcore.DebugLevel))
	worker, err := NewEventTriggerDeliveryWorker(EventTriggerDeliveryWorkerOptions{
		Service: service, Dispatcher: dispatcher, WorkerID: "delivery-worker", PollInterval: time.Second, BatchSize: 10, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	worker.now = func() time.Time { return now }

	worked, runErr := worker.RunOnce(context.Background())
	if !worked || runErr == nil || len(service.completions) != 1 {
		t.Fatalf("RunOnce() worked=%t err=%v completions=%#v", worked, runErr, service.completions)
	}
	completion := service.completions[0]
	if completion.Status != eventtrigger.DeliveryUnknown || completion.ErrorCode != "worker_panic" {
		t.Fatalf("panic completion = %#v", completion)
	}
	if bytes.Contains(logs.Bytes(), []byte("secret-body")) || bytes.Contains(logs.Bytes(), []byte("must not appear")) {
		t.Fatalf("payload or panic text appeared in logs: %s", logs.String())
	}
}

func TestNewEventTriggerDeliveryWorkerValidatesBounds(t *testing.T) {
	service := &eventTriggerDeliveryProcessorStub{}
	dispatcher := &eventTriggerDeliveryDispatchStub{}
	base := EventTriggerDeliveryWorkerOptions{
		Service: service, Dispatcher: dispatcher, WorkerID: "delivery-worker", PollInterval: time.Second, BatchSize: 10,
	}
	if _, err := NewEventTriggerDeliveryWorker(base); err != nil {
		t.Fatalf("valid worker rejected: %v", err)
	}
	invalid := base
	invalid.BatchSize = maxEventTriggerDeliveryBatchSize + 1
	if _, err := NewEventTriggerDeliveryWorker(invalid); err == nil {
		t.Fatal("oversized claim batch accepted")
	}
	invalid = base
	invalid.WorkerID = " worker"
	if _, err := NewEventTriggerDeliveryWorker(invalid); err == nil {
		t.Fatal("noncanonical worker ID accepted")
	}
}

func newTestEventTriggerDeliveryWorker(t *testing.T, service EventTriggerDeliveryProcessor, dispatcher EventTriggerDeliveryDispatch) *EventTriggerDeliveryWorker {
	t.Helper()
	worker, err := NewEventTriggerDeliveryWorker(EventTriggerDeliveryWorkerOptions{
		Service: service, Dispatcher: dispatcher, WorkerID: "delivery-worker",
		PollInterval: time.Second, BatchSize: 10, RetryBase: time.Second, RetryMax: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func workerDeliveryClaim(now time.Time) app.EventTriggerDeliveryRecord {
	leaseUntil, payloadExpiresAt := now.Add(time.Minute), now.Add(24*time.Hour)
	return app.EventTriggerDeliveryRecord{Delivery: eventtrigger.Delivery{
		ReceiptID: "o1234567", OwnerID: "u1234567", TriggerID: "e1234567", ExternalDeliveryID: "delivery-1",
		TriggerRevision: 3, SecretVersion: 2, EventType: "build.completed", Status: eventtrigger.DeliveryProcessing,
		Attempts: 2, LeaseOwner: "delivery-worker", LeaseVersion: 4, LeaseUntil: &leaseUntil,
		AvailableAt: now.Add(-time.Minute), PayloadExpiresAt: &payloadExpiresAt,
	}}
}

type eventTriggerDeliveryProcessorStub struct {
	claims                     []app.EventTriggerDeliveryRecord
	payload                    []byte
	openErr                    error
	claimErr                   error
	completeErr                error
	purgeErr                   error
	claimCalls                 int
	lastLimit                  int
	openCalls                  int
	purgeCalls                 int
	completions                []app.EventTriggerDeliveryCompletion
	completionContextCancelled bool
}

func (stub *eventTriggerDeliveryProcessorStub) Claim(_ context.Context, _ string, limit int) ([]app.EventTriggerDeliveryRecord, error) {
	stub.claimCalls++
	stub.lastLimit = limit
	return stub.claims, stub.claimErr
}

func (stub *eventTriggerDeliveryProcessorStub) OpenPayload(app.EventTriggerDeliveryRecord) ([]byte, error) {
	stub.openCalls++
	if stub.openErr != nil {
		return nil, stub.openErr
	}
	return append([]byte(nil), stub.payload...), nil
}

func (stub *eventTriggerDeliveryProcessorStub) Complete(ctx context.Context, completion app.EventTriggerDeliveryCompletion) (eventtrigger.Delivery, error) {
	stub.completionContextCancelled = ctx.Err() != nil
	if completion.RetryAt != nil {
		retryAt := *completion.RetryAt
		completion.RetryAt = &retryAt
	}
	stub.completions = append(stub.completions, completion)
	if stub.completeErr != nil {
		return eventtrigger.Delivery{}, stub.completeErr
	}
	return eventtrigger.Delivery{ReceiptID: completion.ReceiptID, Status: completion.Status}, nil
}

func (stub *eventTriggerDeliveryProcessorStub) PurgeExpiredPayloads(context.Context, int) (int64, error) {
	stub.purgeCalls++
	return 0, stub.purgeErr
}

func (stub *eventTriggerDeliveryProcessorStub) PurgeExpiredIdentities(context.Context, int) (int64, error) {
	return 0, nil
}

type eventTriggerDeliveryDispatchStub struct {
	err      error
	dispatch func(context.Context, app.EventTriggerDeliveryRecord, []byte) error
	payloads [][]byte
}

func (stub *eventTriggerDeliveryDispatchStub) Dispatch(ctx context.Context, record app.EventTriggerDeliveryRecord, payload []byte) error {
	stub.payloads = append(stub.payloads, append([]byte(nil), payload...))
	if stub.dispatch != nil {
		return stub.dispatch(ctx, record, payload)
	}
	return stub.err
}
