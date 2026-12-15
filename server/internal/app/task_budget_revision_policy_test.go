package app

import (
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestPlanTaskBudgetRevisionSizesAllResourcesWithMargin(t *testing.T) {
	policy := validTaskBudgetRevisionPolicy()
	input := TaskBudgetRevisionSizingInput{
		Current:         taskBudgetVector(100, 8, 1_000),
		Used:            taskBudgetVector(50, 4, 500),
		Reserved:        taskBudgetVector(10, 2, 100),
		RecentActual:    taskBudgetVector(20, 3, 300),
		NextStepMinimum: ptrTaskBudget(taskBudgetVector(40, 1, 400)),
	}

	got, err := PlanTaskBudgetRevision(policy, input)
	if err != nil {
		t.Fatal(err)
	}
	wantNew := taskBudgetVector(110, 10, 1_100)
	wantIncrease := taskBudgetVector(10, 2, 100)
	if got.NeedsReplan || got.ReasonCode != "" || got.NewAllocation != wantNew || got.Increase != wantIncrease {
		t.Fatalf("sizing result = %+v; want allocation=%+v increase=%+v", got, wantNew, wantIncrease)
	}
}

func TestPlanTaskBudgetRevisionUsesFiniteExplorationWhenEstimateIsMissing(t *testing.T) {
	policy := validTaskBudgetRevisionPolicy()
	policy.SafetyMarginBasisPoints = 1_000
	policy.ExplorationBudget = ptrTaskBudget(taskBudgetVector(20, 5, 200))
	input := TaskBudgetRevisionSizingInput{
		Current:      taskBudgetVector(40, 7, 300),
		Used:         taskBudgetVector(10, 1, 50),
		Reserved:     taskBudgetVector(5, 1, 10),
		RecentActual: taskBudgetVector(30, 2, 300),
	}

	got, err := PlanTaskBudgetRevision(policy, input)
	if err != nil {
		t.Fatal(err)
	}
	wantNew := taskBudgetVector(48, 8, 390)
	wantIncrease := taskBudgetVector(8, 1, 90)
	if got.NeedsReplan || got.NewAllocation != wantNew || got.Increase != wantIncrease {
		t.Fatalf("exploration sizing = %+v; want allocation=%+v increase=%+v", got, wantNew, wantIncrease)
	}
}

func TestPlanTaskBudgetRevisionDoesNotIncreaseDimensionsWithoutNeed(t *testing.T) {
	policy := validTaskBudgetRevisionPolicy()
	minimum := taskBudgetVector(1, 0, 0)
	input := TaskBudgetRevisionSizingInput{
		Current:         taskBudgetVector(100, 10, 1_000),
		NextStepMinimum: &minimum,
		RecentActual:    taskBudgetVector(0, 0, 0),
	}

	got, err := PlanTaskBudgetRevision(policy, input)
	if err != nil {
		t.Fatal(err)
	}
	if got.NeedsReplan || got.NewAllocation != input.Current || got.Increase != (task.Budget{}) {
		t.Fatalf("no-need dimensions were increased: %+v", got)
	}
}

func TestPlanTaskBudgetRevisionAcceptsExactOptionalHardLimits(t *testing.T) {
	policy := validTaskBudgetRevisionPolicy()
	activeLimit, toolLimit, tokenLimit := int64(110), int64(10), int64(1_100)
	input := sizingInputRequiring()
	input.HardLimit = &TaskBudgetHardLimit{
		ActiveSeconds: &activeLimit,
		ToolCalls:     &toolLimit,
		ModelTokens:   &tokenLimit,
	}

	got, err := PlanTaskBudgetRevision(policy, input)
	if err != nil {
		t.Fatal(err)
	}
	if got.NeedsReplan || got.NewAllocation != taskBudgetVector(110, 10, 1_100) {
		t.Fatalf("allocation at exact hard limits = %+v", got)
	}
}

func TestPlanTaskBudgetRevisionHardLimitInsufficientInAnyDimensionIsAtomic(t *testing.T) {
	for _, test := range []struct {
		name  string
		limit TaskBudgetHardLimit
	}{
		{
			name:  "active seconds",
			limit: TaskBudgetHardLimit{ActiveSeconds: budgetRevisionPtrInt64(109)},
		},
		{
			name:  "tool calls",
			limit: TaskBudgetHardLimit{ToolCalls: budgetRevisionPtrInt64(9)},
		},
		{
			name:  "model tokens",
			limit: TaskBudgetHardLimit{ModelTokens: budgetRevisionPtrInt64(1_099)},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := PlanTaskBudgetRevision(validTaskBudgetRevisionPolicy(), sizingInputRequiring(&test.limit))
			if err != nil {
				t.Fatal(err)
			}
			assertBudgetRevisionReplan(t, got, TaskBudgetRevisionReasonHardLimitInsufficient)
		})
	}
}

func TestPlanTaskBudgetRevisionInsufficientSingleIncreaseIsAtomic(t *testing.T) {
	policy := validTaskBudgetRevisionPolicy()
	policy.MaxSingleIncrease.ActiveSeconds = 9

	got, err := PlanTaskBudgetRevision(policy, sizingInputRequiring())
	if err != nil {
		t.Fatal(err)
	}
	assertBudgetRevisionReplan(t, got, TaskBudgetRevisionReasonSingleIncreaseInsufficient)
}

func TestPlanTaskBudgetRevisionFailsClosedForDisabledOrIncompletePolicy(t *testing.T) {
	for _, test := range []struct {
		name   string
		policy TaskBudgetRevisionPolicy
	}{
		{name: "disabled", policy: TaskBudgetRevisionPolicy{}},
		{
			name: "missing version",
			policy: func() TaskBudgetRevisionPolicy {
				policy := validTaskBudgetRevisionPolicy()
				policy.Version = ""
				return policy
			}(),
		},
		{
			name: "zero margin",
			policy: func() TaskBudgetRevisionPolicy {
				policy := validTaskBudgetRevisionPolicy()
				policy.SafetyMarginBasisPoints = 0
				return policy
			}(),
		},
		{
			name: "margin exceeds the storage bound",
			policy: func() TaskBudgetRevisionPolicy {
				policy := validTaskBudgetRevisionPolicy()
				policy.SafetyMarginBasisPoints = TaskBudgetRevisionMaxSafetyMarginBasisPoints + 1
				return policy
			}(),
		},
		{
			name: "missing per-dimension increase",
			policy: func() TaskBudgetRevisionPolicy {
				policy := validTaskBudgetRevisionPolicy()
				policy.MaxSingleIncrease.ModelTokens = 0
				return policy
			}(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := PlanTaskBudgetRevision(test.policy, sizingInputRequiring()); err == nil {
				t.Fatal("incomplete policy was accepted")
			}
		})
	}
}

func TestPlanTaskBudgetRevisionRequiresExplorationWhenEstimateIsMissing(t *testing.T) {
	policy := validTaskBudgetRevisionPolicy()
	policy.ExplorationBudget = nil
	if _, err := PlanTaskBudgetRevision(policy, TaskBudgetRevisionSizingInput{Current: taskBudgetVector(100, 10, 1_000)}); err == nil ||
		!strings.Contains(err.Error(), "no finite exploration budget") {
		t.Fatalf("missing estimate/exploration error = %v", err)
	}

	policy.ExplorationBudget = ptrTaskBudget(taskBudgetVector(1, 0, 1))
	if _, err := PlanTaskBudgetRevision(policy, TaskBudgetRevisionSizingInput{Current: taskBudgetVector(100, 10, 1_000)}); err == nil {
		t.Fatal("partial exploration budget was accepted")
	}
}

func TestPlanTaskBudgetRevisionRejectsHardLimitsBelowCurrentAllocation(t *testing.T) {
	limit := TaskBudgetHardLimit{ActiveSeconds: budgetRevisionPtrInt64(99)}
	if _, err := PlanTaskBudgetRevision(validTaskBudgetRevisionPolicy(), sizingInputRequiring(&limit)); err == nil {
		t.Fatal("hard limit below current allocation was accepted")
	}
}

func TestPlanTaskBudgetRevisionRejectsHardLimitsAboveSystemMaximum(t *testing.T) {
	limit := TaskBudgetHardLimit{ModelTokens: budgetRevisionPtrInt64(task.MaxModelTokens + 1)}
	if _, err := PlanTaskBudgetRevision(validTaskBudgetRevisionPolicy(), sizingInputRequiring(&limit)); err == nil {
		t.Fatal("hard limit above the system maximum was accepted")
	}
}

func TestPlanTaskBudgetRevisionRejectsArithmeticOverflow(t *testing.T) {
	maxInt64 := int64(^uint64(0) >> 1)
	minimum := taskBudgetVector(maxInt64/2, 1, 1)
	policy := validTaskBudgetRevisionPolicy()
	policy.SafetyMarginBasisPoints = maxInt64
	input := TaskBudgetRevisionSizingInput{Current: taskBudgetVector(100, 10, 1_000), NextStepMinimum: &minimum}
	if _, err := PlanTaskBudgetRevision(policy, input); err == nil || !strings.Contains(err.Error(), "margin") {
		t.Fatalf("overflowing margin error = %v", err)
	}

	policy = validTaskBudgetRevisionPolicy()
	minimum = taskBudgetVector(maxInt64, 1, 1)
	input = TaskBudgetRevisionSizingInput{Current: taskBudgetVector(100, 10, 1_000), NextStepMinimum: &minimum}
	if _, err := PlanTaskBudgetRevision(policy, input); err == nil || !strings.Contains(err.Error(), "overflows int64") {
		t.Fatalf("overflowing required allocation error = %v", err)
	}
}

func TestPlanTaskBudgetRevisionReturnsNeedsReplanAtSystemCeiling(t *testing.T) {
	policy := validTaskBudgetRevisionPolicy()
	minimum := taskBudgetVector(task.MaxCumulativeActiveSeconds, 1, 1)
	input := TaskBudgetRevisionSizingInput{
		Current:         taskBudgetVector(100, 8, 1_000),
		NextStepMinimum: &minimum,
	}

	got, err := PlanTaskBudgetRevision(policy, input)
	if err != nil {
		t.Fatal(err)
	}
	assertBudgetRevisionReplan(t, got, TaskBudgetRevisionReasonSystemLimitInsufficient)
}

func validTaskBudgetRevisionPolicy() TaskBudgetRevisionPolicy {
	return TaskBudgetRevisionPolicy{
		Enabled:                 true,
		Version:                 TaskBudgetRevisionPolicyVersionV1,
		SafetyMarginBasisPoints: 2_500,
		MaxSingleIncrease:       taskBudgetVector(10, 2, 100),
		ExplorationBudget:       ptrTaskBudget(taskBudgetVector(5, 1, 50)),
	}
}

func sizingInputRequiring(hardLimit ...*TaskBudgetHardLimit) TaskBudgetRevisionSizingInput {
	input := TaskBudgetRevisionSizingInput{
		Current:         taskBudgetVector(100, 8, 1_000),
		Used:            taskBudgetVector(50, 4, 500),
		Reserved:        taskBudgetVector(10, 2, 100),
		RecentActual:    taskBudgetVector(20, 3, 300),
		NextStepMinimum: ptrTaskBudget(taskBudgetVector(40, 1, 400)),
	}
	if len(hardLimit) > 0 {
		input.HardLimit = hardLimit[0]
	}
	return input
}

func assertBudgetRevisionReplan(t *testing.T, got TaskBudgetRevisionSizingResult, reason string) {
	t.Helper()
	if !got.NeedsReplan || got.ReasonCode != reason || got.NewAllocation != taskBudgetVector(100, 8, 1_000) || got.Increase != (task.Budget{}) {
		t.Fatalf("replan result = %+v; want current allocation, no partial increase, reason %q", got, reason)
	}
}

func taskBudgetVector(activeSeconds, toolCalls, modelTokens int64) task.Budget {
	return task.Budget{ActiveSeconds: activeSeconds, ToolCalls: toolCalls, ModelTokens: modelTokens}
}

func ptrTaskBudget(value task.Budget) *task.Budget { return &value }

func budgetRevisionPtrInt64(value int64) *int64 { return &value }
