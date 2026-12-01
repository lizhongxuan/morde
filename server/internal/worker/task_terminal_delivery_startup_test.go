package worker

import (
	"context"
	"strings"
	"testing"

	"morde/server/internal/app"
)

func TestFreshStartupFailureDeliveryDoesNotNeedAWorkingModel(t *testing.T) {
	store, _ := taskTerminalDeliveryTestStore(t, app.TaskTerminalDeliveryStateClaimed)
	store.facts.FailureCode = app.AgentRecoveryReasonFreshRuntimeStartInvalid
	store.facts.StepCounts = app.TaskTerminalDeliveryStepCounts{Total: 1, Failed: 1}
	digest, err := app.TaskTerminalDeliveryFactsDigest(store.facts)
	if err != nil {
		t.Fatal(err)
	}
	store.facts.FactsSHA256 = digest
	gateway := &taskTerminalDeliveryGatewayStub{}
	worker := newTaskTerminalDeliveryTestWorker(t, store, gateway)
	found, err := worker.RunOnce(context.Background())
	if err != nil || !found || store.persisted != 1 || store.published != 1 ||
		gateway.recoverCalls != 0 || gateway.resolveCalls != 0 || gateway.completeCalls != 0 {
		t.Fatalf("startup explanation did not publish independently: found=%t err=%v persisted=%d published=%d model=%d/%d/%d",
			found, err, store.persisted, store.published, gateway.recoverCalls, gateway.resolveCalls, gateway.completeCalls)
	}
	if !strings.Contains(store.publishedText, "任务启动信息未通过执行环境校验") ||
		strings.Contains(store.publishedText, app.AgentRecoveryReasonFreshRuntimeStartInvalid) {
		t.Fatalf("startup explanation is not user-readable: %q", store.publishedText)
	}
}
