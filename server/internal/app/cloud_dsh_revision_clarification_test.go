package app

import (
	"bytes"
	"context"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestCloudDSHRevisionClarificationKeepsCallIdentityForRecovery(t *testing.T) {
	fixture := newRuntimeToolExecutorFixture(t, nil)
	store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
	fixture.executor.store = store
	store.details.Task.HostID = ""
	revision := int64(4)
	store.details.Task.CurrentRevision = &revision
	broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	claimed := store.details.Task
	call := ModelToolCall{CallID: "revision-clarification", Name: "ask_user",
		Arguments: `{"question":"Which environment?","questions":null}`}
	bindCloudDSHStepGateTestCall(&claimed, &call)
	store.details.Task = claimed
	invalid := call
	invalidFence := *call.TaskFence
	invalidFence.TaskRevision++
	invalid.TaskFence = &invalidFence
	if _, err := broker.Execute(context.Background(), claimed, invalid); domain.CodeOf(err) != domain.CodeInvalidState ||
		len(store.details.ClarificationRequests) != 0 || len(store.toolCalls) != 0 {
		t.Fatalf("stale revision created a clarification: err=%v requests=%#v", err, store.details.ClarificationRequests)
	}
	first, err := broker.Execute(context.Background(), claimed, call)
	if err != nil || first.Status != AgentToolNeedsUser || first.DeferredGate == nil {
		t.Fatalf("ask user: result=%#v err=%v", first, err)
	}
	details, err := store.GetTask(context.Background(), claimed.ID, claimed.OwnerID)
	if err != nil || len(details.ClarificationRequests) != 1 || len(details.Steps) != 2 || len(store.toolCalls) != 1 {
		t.Fatalf("clarification state: details=%#v tool calls=%#v err=%v", details, store.toolCalls, err)
	}
	request, progress := details.ClarificationRequests[0], store.toolCalls[0]
	if request.WaitScope != task.WaitScopeStep || request.ToolName != call.Name || request.CallID != call.CallID ||
		request.BlockedStepID != details.Steps[1].ID || request.ModelStepID != details.Steps[0].ID ||
		request.TaskRevision == nil || *request.TaskRevision != revision ||
		progress.ToolName != call.Name || progress.CallKey != call.CallID || progress.TaskRevision != revision ||
		progress.AgentSessionID != claimed.AgentSessionID || progress.AgentGeneration != claimed.AgentGeneration ||
		progress.AuthorizationVersion != claimed.Authorization.Version || progress.Phase != string(task.StepWaitingUser) ||
		progress.DetailState != "not_recorded" || !bytes.Equal(progress.RequestDigest, request.RequestHash) {
		t.Fatalf("clarification tool identity: request=%#v progress=%#v", request, progress)
	}
	for range 2 {
		replayed, err := broker.Reconcile(context.Background(), claimed, call, nil)
		if err != nil || replayed.Status != AgentToolNeedsUser || replayed.DeferredGate == nil ||
			replayed.DeferredGate.RequestID != request.ID || len(store.details.ClarificationRequests) != 1 || len(store.toolCalls) != 1 {
			t.Fatalf("pending replay: result=%#v requests=%#v err=%v", replayed, store.details.ClarificationRequests, err)
		}
	}
	changed := call
	changed.Arguments = `{"question":"A different question?","questions":null}`
	if result, err := broker.Reconcile(context.Background(), claimed, changed, nil); err != nil || result.Status != AgentToolUnknown {
		t.Fatalf("changed call replay: result=%#v err=%v", result, err)
	}
	stale := call
	staleFence := *call.TaskFence
	staleFence.AgentGeneration++
	stale.TaskFence = &staleFence
	if result, err := broker.Reconcile(context.Background(), claimed, stale, nil); err != nil || result.Status != AgentToolUnknown {
		t.Fatalf("stale generation replay: result=%#v err=%v", result, err)
	}
	staleRevision := call
	staleRevisionFence := *call.TaskFence
	staleRevisionFence.TaskRevision++
	staleRevision.TaskFence = &staleRevisionFence
	if result, err := broker.Reconcile(context.Background(), claimed, staleRevision, nil); err != nil || result.Status != AgentToolUnknown {
		t.Fatalf("stale revision fence replay: result=%#v err=%v", result, err)
	}
	store.mu.Lock()
	responded := time.Now().UTC()
	store.details.ClarificationRequests[0].Status = task.ClarificationAnswered
	store.details.ClarificationRequests[0].Answer = "Use staging."
	store.details.ClarificationRequests[0].RespondedAt = &responded
	store.mu.Unlock()
	if result, err := broker.Reconcile(context.Background(), claimed, stale, nil); err != nil || result.Status != AgentToolUnknown || result.Output != "" {
		t.Fatalf("stale generation recovered an answer: result=%#v err=%v", result, err)
	}
	store.mu.Lock()
	newRevision := revision + 1
	store.details.Task.CurrentRevision = &newRevision
	store.mu.Unlock()
	if result, err := broker.Reconcile(context.Background(), claimed, call, nil); err != nil || result.Status != AgentToolUnknown || result.Output != "" {
		t.Fatalf("changed revision recovered an answer: result=%#v err=%v", result, err)
	}
	store.mu.Lock()
	store.details.Task.CurrentRevision = &revision
	store.mu.Unlock()
	for range 2 {
		answer, err := broker.Reconcile(context.Background(), claimed, call, nil)
		if err != nil || answer.Status != AgentToolSucceeded || answer.Output != "Use staging." || len(store.toolCalls) != 1 {
			t.Fatalf("answered replay: result=%#v err=%v", answer, err)
		}
	}
}
