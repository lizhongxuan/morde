package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type fakeDAGStore struct {
	publishedPlan   task.Plan
	publishedExpRev int64
	readySteps      []DAGStepView
	claimedRequest  DAGClaimRequest
	settledRequest  DAGSettlementRequest
	lateReceipt     TaskPlanLateAttemptReceipt
	graphView       DAGGraphView
}

func (f *fakeDAGStore) PublishPlan(_ context.Context, fence DAGFence, expectedPlanRevision int64, plan task.Plan) (DAGPlanRef, error) {
	f.publishedPlan = plan
	f.publishedExpRev = expectedPlanRevision
	return DAGPlanRef{
		TaskID: fence.TaskID, TaskRevision: fence.TaskRevision,
		PlanRevision: plan.Revision, EventSeq: 5, StepID: "s1234567",
	}, nil
}

func (f *fakeDAGStore) GetReadySteps(_ context.Context, _ DAGFence) ([]DAGStepView, error) {
	return f.readySteps, nil
}

func (f *fakeDAGStore) ClaimStep(_ context.Context, request DAGClaimRequest) (DAGAttempt, error) {
	f.claimedRequest = request
	return DAGAttempt{
		AttemptID: "pa_" + strings.Repeat("a", 32), OwnerID: request.Fence.OwnerID, TaskID: request.Fence.TaskID,
		TaskRevision: request.Fence.TaskRevision, PlanRevision: request.Fence.PlanRevision,
		PlanStepID: request.PlanStepID, AttemptNo: 1, State: TaskPlanAttemptPrepared,
		AgentSessionID: request.Fence.AgentSessionID, AgentInstanceID: request.Fence.AgentInstanceID,
		AgentGeneration: request.Fence.AgentGeneration, LeaseOwner: request.Fence.LeaseOwner,
		LeaseVersion: request.Fence.LeaseVersion, AuthorizationVersion: request.Fence.AuthorizationVersion,
		ClaimCallID: request.CallID, VerificationState: "pending", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, nil
}

func (f *fakeDAGStore) SettleAttempt(_ context.Context, request DAGSettlementRequest) (DAGAttempt, error) {
	f.settledRequest = request
	now := time.Now().UTC()
	return DAGAttempt{
		AttemptID: "pa_" + strings.Repeat("a", 32), OwnerID: request.Fence.OwnerID, TaskID: request.Fence.TaskID,
		TaskRevision: request.Fence.TaskRevision, PlanRevision: request.Fence.PlanRevision,
		PlanStepID: request.PlanStepID, AttemptNo: 1, State: request.OutcomeState,
		AgentSessionID: request.Fence.AgentSessionID, AgentInstanceID: request.Fence.AgentInstanceID,
		AgentGeneration: request.Fence.AgentGeneration, LeaseOwner: request.Fence.LeaseOwner,
		LeaseVersion: request.Fence.LeaseVersion, AuthorizationVersion: request.Fence.AuthorizationVersion,
		ReceiptID: request.ReceiptID, VerificationState: "not_required", SettledAt: &now,
	}, nil
}

func (f *fakeDAGStore) GetGraph(_ context.Context, _ identity.Principal, taskID string, taskRevision int64) (DAGGraphView, error) {
	if f.graphView.TaskID == "" {
		return DAGGraphView{TaskID: taskID, OwnerID: "u1234567", TaskRevision: taskRevision, TaskStatus: task.StatusRunning}, nil
	}
	return f.graphView, nil
}

func (f *fakeDAGStore) RecordLateReceipt(_ context.Context, receipt TaskPlanLateAttemptReceipt) (TaskPlanLateAttemptReceiptResult, error) {
	f.lateReceipt = receipt
	return TaskPlanLateAttemptReceiptResult{
		AttemptID: receipt.AttemptID, State: receipt.OutcomeState, Stale: true, WakeupQueued: false,
	}, nil
}

func testValidDAGFence() DAGFence {
	return DAGFence{
		TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567",
		TaskRevision: 1, PlanRevision: 1,
		AgentSessionID: "session-root", AgentInstanceID: "agent-1", AgentGeneration: 1,
		LeaseOwner: "worker-1", LeaseVersion: 1, AuthorizationVersion: 1,
	}
}

func testDAGDigest(label string) []byte {
	sum := sha256.Sum256([]byte(label))
	return sum[:]
}

func TestTaskPlanDAGServicePublishClaimSettleAndGraphNormalization(t *testing.T) {
	if _, err := NewTaskPlanDAGService(nil); err == nil {
		t.Fatal("expected error for nil DAGStore")
	}
	store := &fakeDAGStore{
		readySteps: []DAGStepView{{StepID: "work", Title: "Work", Ready: true}},
	}
	svc, err := NewTaskPlanDAGService(store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	fence := testValidDAGFence()

	plan := task.Plan{
		TaskRevision: 1, Goal: "Build DAG", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Do work"}},
	}
	ref, err := svc.PublishPlan(ctx, fence, 0, plan)
	if err != nil || ref.PlanRevision != 1 || store.publishedPlan.Revision != 1 {
		t.Fatalf("PublishPlan = %+v err=%v", ref, err)
	}
	if store.publishedPlan.Steps[0].DependsOn == nil || store.publishedPlan.Steps[0].Outputs == nil {
		t.Fatal("PublishPlan did not normalize nil step slices")
	}

	ready, err := svc.GetReadySteps(ctx, fence)
	if err != nil || len(ready) != 1 {
		t.Fatalf("GetReadySteps = %+v err=%v", ready, err)
	}
	encodedReady, err := json.Marshal(ready)
	if err != nil || strings.Contains(string(encodedReady), ":null") {
		t.Fatalf("GetReadySteps encoded null collection: %s err=%v", string(encodedReady), err)
	}

	attempt, err := svc.ClaimStep(ctx, DAGClaimRequest{
		Fence: fence, PlanStepID: "work", CallID: "call-claim-1", RequestDigest: testDAGDigest("claim"),
	})
	if err != nil || attempt.State != TaskPlanAttemptPrepared || attempt.ReadySteps == nil {
		t.Fatalf("ClaimStep = %+v err=%v", attempt, err)
	}

	settled, err := svc.SettleAttempt(ctx, DAGSettlementRequest{
		Fence: fence, PlanStepID: "work", OutcomeState: TaskPlanAttemptFailed,
		ReceiptID: "rcpt-fail", ReceiptDigest: testDAGDigest("fail"), FailureReason: "exit code 1",
	})
	if err != nil || settled.State != TaskPlanAttemptFailed || settled.ReadySteps == nil {
		t.Fatalf("SettleAttempt(failed) = %+v err=%v", settled, err)
	}

	// Safe retry requires evidence.
	if _, err := svc.ClaimStep(ctx, DAGClaimRequest{
		Fence: fence, PlanStepID: "work", CallID: "call-retry-1", RequestDigest: testDAGDigest("retry"),
		SafeRetry: true,
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("safe retry without evidence error = %v, want invalid argument", err)
	}

	// GetGraph requires valid role/scope and normalizes nil collections to [].
	noScope := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567",
	}
	if _, err := svc.GetGraph(ctx, noScope, fence.TaskID, 1); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("GetGraph with API key (no task:read scope) error = %v, want forbidden", err)
	}
	reader := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567",
	}
	graph, err := svc.GetGraph(ctx, reader, fence.TaskID, 1)
	if err != nil {
		t.Fatalf("GetGraph failed: %v", err)
	}
	clientReader := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindClient,
		TokenID: "t1234567", ClientInstallationID: "i1234567",
	}
	if _, err := svc.GetGraph(ctx, clientReader, fence.TaskID, 1); err != nil {
		t.Fatalf("GetGraph with client principal failed: %v", err)
	}
	encodedGraph, err := json.Marshal(graph)
	if err != nil || strings.Contains(string(encodedGraph), ":null") {
		t.Fatalf("GetGraph encoded null collection: %s err=%v", string(encodedGraph), err)
	}

	late, err := svc.RecordLateReceipt(ctx, TaskPlanLateAttemptReceipt{
		OwnerID: fence.OwnerID, TaskID: fence.TaskID, AttemptID: "pa_" + strings.Repeat("a", 32),
		TaskRevision: 0, PlanRevision: 1, PlanStepID: "work", AgentSessionID: fence.AgentSessionID,
		ClaimCallID: "call-claim-1", ReceiptID: "rcpt-late", ReceiptDigest: testDAGDigest("late"),
		OutcomeState: TaskPlanAttemptFailed,
	})
	if err != nil || !late.Stale || late.WakeupQueued {
		t.Fatalf("RecordLateReceipt = %+v err=%v", late, err)
	}
}
