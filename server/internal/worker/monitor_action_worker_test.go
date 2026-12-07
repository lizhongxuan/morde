package worker

import (
	"context"
	"errors"
	"testing"
	"time"
)

type monitorActionProcessorFake struct {
	processed int
	err       error
	workerID  string
	limit     int32
	calls     int
}

func (processor *monitorActionProcessorFake) ProcessPending(_ context.Context, workerID string, limit int32) (int, error) {
	processor.calls++
	processor.workerID, processor.limit = workerID, limit
	return processor.processed, processor.err
}

func TestMonitorActionWorkerProcessesBoundedBatch(t *testing.T) {
	service := &monitorActionProcessorFake{processed: 2}
	worker, err := NewMonitorActionWorker(MonitorActionWorkerOptions{
		Service: service, WorkerID: "monitor-action-a", PollInterval: time.Second, BatchSize: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	worked, err := worker.RunOnce(context.Background())
	if err != nil || !worked || service.calls != 1 || service.workerID != "monitor-action-a" || service.limit != 20 {
		t.Fatalf("RunOnce() = worked %t err %v; processor=%#v", worked, err, service)
	}
}

func TestMonitorActionWorkerPropagatesProcessorFailureAndRejectsInvalidConfig(t *testing.T) {
	processorErr := errors.New("database unavailable")
	service := &monitorActionProcessorFake{err: processorErr}
	worker, err := NewMonitorActionWorker(MonitorActionWorkerOptions{
		Service: service, WorkerID: "monitor-action-a", PollInterval: time.Second, BatchSize: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	worked, err := worker.RunOnce(context.Background())
	if worked || !errors.Is(err, processorErr) {
		t.Fatalf("RunOnce() = worked %t err %v; want processor failure", worked, err)
	}
	if _, err := NewMonitorActionWorker(MonitorActionWorkerOptions{
		Service: service, WorkerID: " monitor-action-a", PollInterval: time.Second, BatchSize: 20,
	}); err == nil {
		t.Fatal("worker accepted a non-normalized worker id")
	}
}
