package app

import (
	"context"
	"testing"

	"morde/server/internal/domain/task"
)

type taskBudgetRevisionStoreStub struct {
	result  TaskBudgetRevisionResult
	err     error
	calls   int
	command TaskBudgetRevisionCommand
	policy  TaskBudgetRevisionPolicy
}

func (s *taskBudgetRevisionStoreStub) ApplyTaskBudgetRevision(_ context.Context, command TaskBudgetRevisionCommand,
	policy TaskBudgetRevisionPolicy) (TaskBudgetRevisionResult, error) {
	s.calls++
	s.command = command
	s.policy = policy
	return s.result, s.err
}

func TestTaskBudgetRevisionServiceRequiresEnabledCalibratedPolicy(t *testing.T) {
	store := &taskBudgetRevisionStoreStub{}
	service, err := NewTaskBudgetRevisionService(store, TaskBudgetRevisionPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), validTaskBudgetRevisionCommand()); err == nil {
		t.Fatal("disabled policy was accepted")
	}
	if store.calls != 0 {
		t.Fatalf("store called %d times for disabled policy", store.calls)
	}
}

func TestTaskBudgetRevisionServiceNormalizesAndForwardsRootDecision(t *testing.T) {
	store := &taskBudgetRevisionStoreStub{result: TaskBudgetRevisionResult{
		Applied:       true,
		BudgetVersion: 2,
		Allocation:    taskBudgetVector(1_801, 100, 60_000),
		Increase:      taskBudgetVector(1, 0, 10_000),
		WorkItems:     []TaskBudgetRevisionWorkItemResult{},
	}}
	policy := validTaskBudgetRevisionPolicy()
	service, err := NewTaskBudgetRevisionService(store, policy)
	if err != nil {
		t.Fatal(err)
	}
	command := validTaskBudgetRevisionCommand()
	command.Evidence = []TaskBudgetEvidenceReference{
		{Kind: TaskBudgetEvidenceArtifact, ID: "artifact-001", SHA256: make([]byte, 32)},
		{Kind: TaskBudgetEvidenceTaskStep, ID: "step-001", SHA256: make([]byte, 32)},
	}
	command.WorkItemBudgetVersions = []TaskBudgetRevisionWorkItemVersion{
		{ProjectID: "j7654321", WorkItemID: "j1234567", ExpectedVersion: 2},
		{ProjectID: "j1234567", WorkItemID: "j7654321", ExpectedVersion: 1},
	}

	if _, err := service.Apply(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	if store.calls != 1 || store.policy != policy {
		t.Fatalf("store calls/policy = %d/%+v", store.calls, store.policy)
	}
	if store.command.Evidence[0].Kind != TaskBudgetEvidenceArtifact ||
		store.command.Evidence[1].Kind != TaskBudgetEvidenceTaskStep ||
		store.command.WorkItemBudgetVersions[0].ProjectID != "j1234567" {
		t.Fatalf("references were not normalized deterministically: %+v", store.command)
	}
}

func TestTaskBudgetRevisionServiceRejectsChildAndDuplicateEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*TaskBudgetRevisionCommand)
	}{
		{
			name: "child session",
			mutate: func(command *TaskBudgetRevisionCommand) {
				command.Fence.AgentSessionID = "child-session"
			},
		},
		{
			name: "duplicate evidence",
			mutate: func(command *TaskBudgetRevisionCommand) {
				command.Evidence = append(command.Evidence, command.Evidence[0])
			},
		},
		{
			name: "evidence is a reference, not prose",
			mutate: func(command *TaskBudgetRevisionCommand) {
				command.Evidence[0].ID = "the model thinks it should continue"
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &taskBudgetRevisionStoreStub{}
			service, err := NewTaskBudgetRevisionService(store, validTaskBudgetRevisionPolicy())
			if err != nil {
				t.Fatal(err)
			}
			command := validTaskBudgetRevisionCommand()
			test.mutate(&command)
			if _, err := service.Apply(context.Background(), command); err == nil {
				t.Fatal("invalid root decision was accepted")
			}
			if store.calls != 0 {
				t.Fatalf("store called %d times for invalid decision", store.calls)
			}
		})
	}
}

func TestTaskBudgetRevisionServiceRejectsInvalidStoreResult(t *testing.T) {
	store := &taskBudgetRevisionStoreStub{result: TaskBudgetRevisionResult{
		Applied:       true,
		BudgetVersion: 2,
		Allocation:    task.Budget{},
		Increase:      taskBudgetVector(1, 1, 1),
		WorkItems:     []TaskBudgetRevisionWorkItemResult{},
	}}
	service, err := NewTaskBudgetRevisionService(store, validTaskBudgetRevisionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), validTaskBudgetRevisionCommand()); err == nil {
		t.Fatal("invalid persisted result was accepted")
	}
}

func TestTaskBudgetRevisionServiceAcceptsNeedsReplanWithoutWritingBudget(t *testing.T) {
	store := &taskBudgetRevisionStoreStub{result: TaskBudgetRevisionResult{
		NeedsReplan:   true,
		ReasonCode:    TaskBudgetRevisionReasonSingleIncreaseInsufficient,
		BudgetVersion: 1,
		Allocation:    taskBudgetVector(1_800, 100, 50_000),
		WorkItems:     []TaskBudgetRevisionWorkItemResult{},
	}}
	service, err := NewTaskBudgetRevisionService(store, validTaskBudgetRevisionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Apply(context.Background(), validTaskBudgetRevisionCommand())
	if err != nil {
		t.Fatal(err)
	}
	if !result.NeedsReplan || result.Applied || result.BudgetVersion != 1 {
		t.Fatalf("needs-replan result = %+v", result)
	}
}

func TestTaskBudgetRevisionServiceAcceptsWorkItemOnlyIncrease(t *testing.T) {
	store := &taskBudgetRevisionStoreStub{result: TaskBudgetRevisionResult{
		Applied:       true,
		BudgetVersion: 2,
		Allocation:    taskBudgetVector(1_800, 100, 50_000),
		Increase:      task.Budget{},
		WorkItems: []TaskBudgetRevisionWorkItemResult{{
			ProjectID: "j1234567", WorkItemID: "j7654321", BudgetVersionBefore: 1,
			BudgetVersionAfter: 2, AllocatedTokensBefore: 100_000, IncreaseTokens: 25_000,
			AllocatedTokensAfter: 125_000,
		}},
	}}
	service, err := NewTaskBudgetRevisionService(store, validTaskBudgetRevisionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Apply(context.Background(), validTaskBudgetRevisionCommand())
	if err != nil {
		t.Fatal(err)
	}
	if !result.Applied || result.Increase != (task.Budget{}) || len(result.WorkItems) != 1 {
		t.Fatalf("work-item-only revision = %+v", result)
	}
}

func validTaskBudgetRevisionCommand() TaskBudgetRevisionCommand {
	return TaskBudgetRevisionCommand{
		Fence: AgentCheckpointFence{
			TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567",
			AgentInstanceID: "agent-instance", AgentGeneration: 1, AgentSessionID: "root-session",
			AgentRootSessionID: "root-session", AuthorizationVersion: 1,
			LeaseOwner: "worker-1", LeaseVersion: 1, EngineVersion: "dsh-v1", ProfileVersion: "profile-v1",
		},
		TaskRevision: 1, ExpectedBudgetVersion: 1, CheckpointThroughSequence: 0,
		CheckpointDigest: make([]byte, 32), TriggerID: "trigger-0001", IdempotencyKey: "renewal-0001",
		Decision: TaskBudgetRevisionContinue, Reason: TaskBudgetRevisionReasonProgress,
		NextStepMinimum: ptrTaskBudget(taskBudgetVector(1, 1, 10)),
		Evidence:        []TaskBudgetEvidenceReference{{Kind: TaskBudgetEvidenceTaskStep, ID: "step-001", SHA256: make([]byte, 32)}},
	}
}
