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
)

const maxMonitorActionPollInterval = time.Minute

type MonitorActionProcessor interface {
	ProcessPending(context.Context, string, int32) (int, error)
}

type MonitorActionWorkerOptions struct {
	Service      MonitorActionProcessor
	WorkerID     string
	PollInterval time.Duration
	BatchSize    int32
	Logger       *zap.Logger
}

type MonitorActionWorker struct {
	service      MonitorActionProcessor
	workerID     string
	pollInterval time.Duration
	batchSize    int32
	logger       *zap.Logger
	runMu        sync.Mutex
	started      bool
}

func NewMonitorActionWorker(options MonitorActionWorkerOptions) (*MonitorActionWorker, error) {
	workerID := strings.TrimSpace(options.WorkerID)
	if options.Service == nil || workerID == "" || workerID != options.WorkerID || len(workerID) > 128 ||
		strings.ContainsAny(workerID, "\x00\r\n") || options.PollInterval <= 0 || options.PollInterval > maxMonitorActionPollInterval ||
		options.BatchSize < 1 || options.BatchSize > 100 {
		return nil, errors.New("monitor action worker requires a service, worker id and bounded polling configuration")
	}
	logger := options.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &MonitorActionWorker{
		service: options.Service, workerID: workerID, pollInterval: options.PollInterval,
		batchSize: options.BatchSize, logger: logger,
	}, nil
}

func (worker *MonitorActionWorker) Run(ctx context.Context) error {
	if worker == nil || ctx == nil {
		return errors.New("monitor action worker context is required")
	}
	worker.runMu.Lock()
	if worker.started {
		worker.runMu.Unlock()
		return errors.New("monitor action worker can only be run once")
	}
	worker.started = true
	worker.runMu.Unlock()

	for ctx.Err() == nil {
		worked, err := worker.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			worker.logger.Warn("monitor action processing failed; will retry",
				zap.String("job", "monitor_action"), zap.String("error_type", fmt.Sprintf("%T", err)))
		}
		if worked && err == nil {
			continue
		}
		if !waitMonitorActionWorker(ctx, worker.pollInterval) {
			break
		}
	}
	return ctx.Err()
}

func (worker *MonitorActionWorker) RunOnce(ctx context.Context) (worked bool, runErr error) {
	if worker == nil || ctx == nil {
		return false, errors.New("monitor action worker context is required")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			worker.logger.Error("monitor action iteration panicked", zap.String("job", "monitor_action"),
				zap.String("panic_type", fmt.Sprintf("%T", recovered)), zap.ByteString("stack", debug.Stack()))
			runErr = errors.Join(runErr, errors.New("monitor action iteration panicked"))
		}
	}()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	processed, err := worker.service.ProcessPending(ctx, worker.workerID, worker.batchSize)
	return processed > 0, err
}

func waitMonitorActionWorker(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
