package app

import (
	"context"
	"encoding/json"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type cloudDSHPlanVerificationTestStore struct {
	*cloudDSHBrokerTaskStore
	observation *CloudDSHPlanVerification
	reads       int
}

func (s *cloudDSHPlanVerificationTestStore) ReadCloudDSHPlanVerification(_ context.Context, _ task.Task) (*CloudDSHPlanVerification, error) {
	s.reads++
	return s.observation, nil
}

func TestCloudDSHPlanVerificationToolUsesCurrentDurableObservations(t *testing.T) {
	base, broker, current := newBriefPlanBroker(t)
	eventSequence := int64(15)
	base.details.Plan = &task.Plan{TaskRevision: *current.CurrentRevision, Revision: 2, FixPlan: &task.FixPlan{}}
	base.details.PlanEventSequence = &eventSequence
	store := &cloudDSHPlanVerificationTestStore{cloudDSHBrokerTaskStore: base,
		observation: &CloudDSHPlanVerification{TaskRevision: *current.CurrentRevision, PlanRevision: 2, PlanEventSequence: eventSequence,
			Checks: []CloudDSHPlanCheckObservation{{CheckID: "focused", Observation: TaskValidationReplayPending}}}}
	broker.store = store
	ctx := context.Background()
	call := briefPlanCall(current, "read-plan-verification", `{"plan_revision":2}`)
	call.Name = CloudDSHPlanVerificationToolName
	call.TaskFence.TaskRevision = *current.CurrentRevision
	definitions, err := broker.Definitions(ctx, current)
	if err != nil || !containsAgentTool(definitions, call.Name) {
		t.Fatalf("authorized repair Agent could not discover its plan read: %v", err)
	}
	result, err := broker.Execute(ctx, current, call)
	var packet CloudDSHPlanVerification
	if err != nil || result.Status != AgentToolSucceeded || json.Unmarshal([]byte(result.Output), &packet) != nil ||
		len(packet.Checks) != 1 || packet.Checks[0].Observation != TaskValidationReplayPending ||
		packet.Checks[0].RunnerScopeProven || store.reads != 1 || len(base.committedTaskProgress) != 1 {
		t.Fatalf("live check query = %#v, %v reads=%d", result, err, store.reads)
	}
	checkpoint := result.Output
	replayed, err := broker.Reconcile(ctx, current, call, &checkpoint)
	if err != nil || replayed.Output != checkpoint || len(base.committedTaskProgress) != 1 {
		t.Fatalf("exact read must replay without a duplicate progress write: result=%#v err=%v", replayed, err)
	}
	store.observation.Checks[0].Observation = TaskValidationReplayPass
	if _, err := broker.Reconcile(ctx, current, call, &checkpoint); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("changed observation was silently substituted for the checkpoint: %v", err)
	}
	child := call
	child.TaskFence = new(ModelTaskFence)
	*child.TaskFence = *call.TaskFence
	child.TaskFence.AgentSessionID = "child-session"
	lastReads := store.reads
	if _, err := broker.Execute(ctx, current, child); domain.CodeOf(err) != domain.CodeConflict || store.reads != lastReads {
		t.Fatalf("a child asked for root plan facts: reads=%d err=%v", store.reads, err)
	}
	call.Arguments = `{"plan_revision":3}`
	call.CallID = "stale-plan-verification"
	stale, err := broker.Execute(ctx, current, call)
	if err != nil || stale.Status != AgentToolFailed || store.reads != lastReads {
		t.Fatalf("stale plan read leaked current observation: result=%#v err=%v reads=%d", stale, err, store.reads)
	}
}
