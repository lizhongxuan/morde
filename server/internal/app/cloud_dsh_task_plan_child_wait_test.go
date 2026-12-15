package app

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type childWaitBrokerStore struct {
	*cloudDSHBrokerTaskStore
	TaskPlanStepWaitStore
	target        TaskPlanChildWaitTarget
	version       int16
	registered    TaskPlanStepWaitRegistration
	registerCalls int
	activateCalls int
	activateErr   error
}

func (s *childWaitBrokerStore) ReadTaskPlanDAGContract(context.Context, task.Task) (int16, error) {
	return s.version, nil
}

func (s *childWaitBrokerStore) ResolveTaskPlanChildWaitTarget(_ context.Context, _ AgentInstanceFence, child string) (TaskPlanChildWaitTarget, error) {
	if child != s.target.ChildSessionID {
		return TaskPlanChildWaitTarget{}, domain.NewError(domain.CodeForbidden, "wrong child")
	}
	return s.target, nil
}

func (s *childWaitBrokerStore) RegisterTaskPlanStepWait(_ context.Context, input TaskPlanStepWaitRegistration) (TaskPlanStepWait, error) {
	value, err := input.Normalize()
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	s.registerCalls++
	s.registered = value
	return TaskPlanStepWait{TaskID: value.Wait.TaskID, OwnerID: value.Wait.OwnerID, TaskRevision: value.Wait.TaskRevision,
		AttemptID: value.AttemptID, ChildSessionID: value.ChildSessionID, CallID: value.Wait.CallID, WaitSequence: 1,
		CheckpointThroughSequence: value.Wait.CheckpointThroughSequence, CheckpointDigest: value.Wait.CheckpointDigest,
		State: task.WaitStatePrepared}, nil
}

func (s *childWaitBrokerStore) ActivateTaskPlanStepWait(_ context.Context, input TaskPlanStepWaitActivation) (TaskPlanStepWait, error) {
	s.activateCalls++
	if s.activateErr != nil {
		return TaskPlanStepWait{}, s.activateErr
	}
	r := s.registered
	if input.Fence != r.Fence || input.AttemptID != r.AttemptID || input.TaskRevision != r.Wait.TaskRevision || input.WaitSequence != 1 {
		return TaskPlanStepWait{}, errors.New("wrong activation")
	}
	return TaskPlanStepWait{TaskID: r.Wait.TaskID, OwnerID: r.Wait.OwnerID, TaskRevision: r.Wait.TaskRevision,
		AttemptID: r.AttemptID, ChildSessionID: r.ChildSessionID, CallID: r.Wait.CallID, WaitSequence: 1,
		CheckpointThroughSequence: r.Wait.CheckpointThroughSequence, CheckpointDigest: r.Wait.CheckpointDigest,
		State: task.WaitStateActive}, nil
}

func newChildWaitBrokerFixture(t *testing.T) (*childWaitBrokerStore, *CloudDSHToolBroker, task.Task, ModelToolCall, AgentInstanceFence) {
	t.Helper()
	base, broker, current := newBriefPlanBroker(t)
	revision := int64(2)
	current.CurrentRevision, current.DesiredRevision = &revision, &revision
	current.Status = task.StatusRunning
	expires := time.Now().Add(time.Minute)
	current.Lease.ExpiresAt = &expires
	base.details.Task = current
	fence := AgentInstanceFence{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
		AgentInstanceID: current.AgentInstanceID, AgentGeneration: current.AgentGeneration, AgentSessionID: current.AgentSessionID,
		SupervisorID: "supervisor-1", LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		AuthorizationVersion: current.Authorization.Version, EngineVersion: "dsh-v1", ProfileVersion: "profile-v1"}
	call := ModelToolCall{CallID: "child-wait-call", Name: CloudDSHTaskWaitToolName,
		Arguments: `{"blocked_requirement_ids":["condition-a"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"webhook","id":"e1234567","event_type":"resource_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		TaskFence: &ModelTaskFence{TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID,
			TaskRevision: revision, LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion, AgentInstanceID: fence.AgentInstanceID,
			AgentGeneration: fence.AgentGeneration, AgentSessionID: "child-1", AgentRootSessionID: fence.AgentSessionID,
			AuthorizationVersion: fence.AuthorizationVersion, ThroughSequence: 5, EngineVersion: fence.EngineVersion,
			ProfileVersion: fence.ProfileVersion}}
	store := &childWaitBrokerStore{cloudDSHBrokerTaskStore: base, version: 1,
		target: TaskPlanChildWaitTarget{TaskRevision: revision, PlanRevision: 3, PlanStepID: "work",
			AttemptID: "pa_0123456789abcdef0123456789abcdef", ChildSessionID: "child-1",
			CheckpointThroughSequence: 5, CheckpointDigest: bytes.Repeat([]byte{7}, 32)}}
	broker.store = store
	return store, broker, current, call, fence
}

func TestPrepareChildTaskWaitPinsAdmittedChildAndCheckpoint(t *testing.T) {
	store, broker, current, call, fence := newChildWaitBrokerFixture(t)
	wait, err := broker.PrepareChildTaskWait(context.Background(), current, call, fence, store.target.CheckpointDigest)
	if err != nil || wait.State != task.WaitStateActive || wait.AttemptID != store.target.AttemptID ||
		store.registerCalls != 1 || store.activateCalls != 1 {
		t.Fatalf("wait=%+v register=%d activate=%d err=%v", wait, store.registerCalls, store.activateCalls, err)
	}
	digest, _ := AgentToolCallRequestDigest(call)
	if !bytes.Equal(store.registered.AdmissionDigest, digest[:]) ||
		store.registered.Wait.AgentSessionID != store.target.ChildSessionID ||
		store.registered.PlanRevision != store.target.PlanRevision || store.registered.PlanStepID != store.target.PlanStepID ||
		len(store.registered.WakeSources) != 1 || store.registered.WakeSources[0].ID != "e1234567" {
		t.Fatalf("registration is not bound to actual call and child: %+v", store.registered)
	}
}

func TestPrepareChildTaskWaitRejectsLegacyOrChangedFences(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*childWaitBrokerStore, *ModelToolCall, *AgentInstanceFence, *[]byte)
	}{
		{"legacy plan", func(s *childWaitBrokerStore, _ *ModelToolCall, _ *AgentInstanceFence, _ *[]byte) { s.version = 0 }},
		{"changed root", func(_ *childWaitBrokerStore, c *ModelToolCall, _ *AgentInstanceFence, _ *[]byte) {
			c.TaskFence.AgentRootSessionID = "other"
		}},
		{"root impersonation", func(_ *childWaitBrokerStore, c *ModelToolCall, f *AgentInstanceFence, _ *[]byte) {
			c.TaskFence.AgentSessionID = f.AgentSessionID
		}},
		{"changed child", func(_ *childWaitBrokerStore, c *ModelToolCall, _ *AgentInstanceFence, _ *[]byte) {
			c.TaskFence.AgentSessionID = "other"
		}},
		{"changed sequence", func(_ *childWaitBrokerStore, c *ModelToolCall, _ *AgentInstanceFence, _ *[]byte) {
			c.TaskFence.ThroughSequence++
		}},
		{"changed digest", func(_ *childWaitBrokerStore, _ *ModelToolCall, _ *AgentInstanceFence, d *[]byte) { (*d)[0]++ }},
		{"changed lease", func(_ *childWaitBrokerStore, c *ModelToolCall, _ *AgentInstanceFence, _ *[]byte) {
			c.TaskFence.LeaseVersion++
		}},
		{"wrong tool", func(_ *childWaitBrokerStore, c *ModelToolCall, _ *AgentInstanceFence, _ *[]byte) { c.Name = "other" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, broker, current, call, fence := newChildWaitBrokerFixture(t)
			digest := append([]byte(nil), store.target.CheckpointDigest...)
			test.mutate(store, &call, &fence, &digest)
			if _, err := broker.PrepareChildTaskWait(context.Background(), current, call, fence, digest); err == nil {
				t.Fatal("changed identity was accepted")
			}
			if store.registerCalls != 0 || store.activateCalls != 0 {
				t.Fatal("changed identity reached wait registration")
			}
		})
	}
}

func TestPrepareChildTaskWaitDoesNotRetryFailedActivation(t *testing.T) {
	store, broker, current, call, fence := newChildWaitBrokerFixture(t)
	store.activateErr = errors.New("checkpoint changed")
	if _, err := broker.PrepareChildTaskWait(context.Background(), current, call, fence, store.target.CheckpointDigest); err == nil {
		t.Fatal("activation failure was hidden")
	}
	if store.registerCalls != 1 || store.activateCalls != 1 {
		t.Fatalf("unexpected retry: register=%d activate=%d", store.registerCalls, store.activateCalls)
	}
}
