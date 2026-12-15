package app

import (
	"context"
	"reflect"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type planNodeSettlementTestStore struct {
	*cloudDSHBrokerTaskStore
	calls    int
	ready    bool
	receipts map[string]TaskPlanNodeSettlementResult
}

func (s *planNodeSettlementTestStore) SettleTaskPlanNode(_ context.Context, input TaskPlanNodeSettlement) (TaskPlanNodeSettlementResult, error) {
	s.calls++
	if result, ok := s.receipts[input.ReceiptID]; ok {
		result.Replayed = true
		return result, nil
	}
	if s.receipts == nil {
		s.receipts = make(map[string]TaskPlanNodeSettlementResult)
	}
	if !s.ready {
		result := TaskPlanNodeSettlementResult{State: "rejected"}
		s.receipts[input.ReceiptID] = result
		return result, nil
	}
	result := TaskPlanNodeSettlementResult{AttemptID: "pa_0123456789abcdef0123456789abcdef", State: "succeeded", ReadySteps: []string{"next"}}
	s.receipts[input.ReceiptID] = result
	return result, nil
}

func TestTaskPlanStepCompletionPreservesCheckpointedRejection(t *testing.T) {
	base, broker, current := newBriefPlanBroker(t)
	store := &planNodeSettlementTestStore{cloudDSHBrokerTaskStore: base}
	broker.store = store
	call := briefPlanCall(current, "complete-checkpoint", `{"plan_revision":1,"step_id":"work"}`)
	call.Name = cloudDSHTaskPlanStepCompleteToolName
	first, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, false, nil)
	if err != nil || first.Status != AgentToolFailed || store.calls != 1 {
		t.Fatalf("first rejection = %+v calls=%d err=%v", first, store.calls, err)
	}
	checkpoint := dshToolResultText(first)
	store.ready = true
	replay, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, true, &checkpoint)
	if err != nil || !reflect.DeepEqual(replay, first) || store.calls != 1 {
		t.Fatalf("checkpoint replay changed or settled work: %+v calls=%d err=%v", replay, store.calls, err)
	}
	withoutCheckpoint, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, true, nil)
	if err != nil || !reflect.DeepEqual(withoutCheckpoint, first) || store.calls != 2 {
		t.Fatalf("rejected receipt without checkpoint was not replayed: %+v calls=%d err=%v", withoutCheckpoint, store.calls, err)
	}
	call.CallID = "complete-after-repair"
	second, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, false, nil)
	if err != nil || second.Status != AgentToolSucceeded || store.calls != 3 {
		t.Fatalf("fresh completion after repair = %+v calls=%d err=%v", second, store.calls, err)
	}
}

func TestTaskPlanStepCompletionRechecksSuccessfulCheckpoint(t *testing.T) {
	base, broker, current := newBriefPlanBroker(t)
	store := &planNodeSettlementTestStore{cloudDSHBrokerTaskStore: base, ready: true}
	broker.store = store
	call := briefPlanCall(current, "complete-success", `{"plan_revision":1,"step_id":"work"}`)
	call.Name = cloudDSHTaskPlanStepCompleteToolName
	first, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, false, nil)
	if err != nil || first.Status != AgentToolSucceeded {
		t.Fatalf("completion = %+v err=%v", first, err)
	}
	checkpoint := dshToolResultText(first)
	replay, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, true, &checkpoint)
	if err != nil || !reflect.DeepEqual(replay, first) {
		t.Fatalf("successful replay = %+v err=%v", replay, err)
	}
	bad := `{"state":"succeeded","step_id":"different"}`
	if _, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, true, &bad); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("mismatched checkpoint was accepted: %v", err)
	}
	store.ready = false
	delete(store.receipts, call.CallID)
	if _, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, true, &checkpoint); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("successful checkpoint silently changed to failure: %v", err)
	}
}

func TestTaskPlanStepCompletionRejectsChildSessionWithForbidden(t *testing.T) {
	base, broker, current := newBriefPlanBroker(t)
	store := &planNodeSettlementTestStore{cloudDSHBrokerTaskStore: base, ready: true}
	broker.store = store
	call := briefPlanCall(current, "child-complete-attempt", `{"plan_revision":1,"step_id":"work"}`)
	call.Name = cloudDSHTaskPlanStepCompleteToolName
	call.TaskFence.AgentSessionID = "as_child_01"
	if _, err := broker.executeTaskPlanStepComplete(context.Background(), current, call, false, nil); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("child step completion error = %v; want forbidden", err)
	}
	if store.calls != 0 {
		t.Fatalf("child step completion reached settlement store %d times; want 0", store.calls)
	}
}

func (s *planNodeSettlementTestStore) ReadTaskPlanDAGContract(context.Context, task.Task) (int16, error) {
	return 1, nil
}
