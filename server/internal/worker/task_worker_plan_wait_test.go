package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
)

type planWaitLoopFixture struct {
	legacyCalls int
	stepCalls   int
	cancel      context.CancelFunc
}

func (f *planWaitLoopFixture) ClaimDueWait(context.Context) (bool, error) {
	f.legacyCalls++
	return true, nil
}

func (f *planWaitLoopFixture) ClaimDuePlanStepWait(context.Context) (bool, error) {
	f.stepCalls++
	if f.stepCalls == 1 {
		return false, errors.New("temporary store failure")
	}
	if f.stepCalls == 3 {
		f.cancel()
	}
	return true, nil
}

func TestPlanStepWaitLoopDoesNotStarveOrIgnoreCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	fixture := &planWaitLoopFixture{cancel: cancel}
	worker := &TaskWorker{pollInterval: time.Millisecond, logger: zap.NewNop()}
	worker.runTaskWaitLoop(ctx, fixture, fixture)
	if fixture.legacyCalls != 3 || fixture.stepCalls != 3 {
		t.Fatalf("due wait loops were starved or did not stop: legacy=%d steps=%d", fixture.legacyCalls, fixture.stepCalls)
	}
}
