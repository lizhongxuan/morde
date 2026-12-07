package app

import (
	"fmt"
	"math/bits"

	"morde/server/internal/domain/task"
)

const (
	// TaskBudgetRevisionPolicyVersionV1 is the only revision sizing contract
	// accepted by this pure policy function.
	TaskBudgetRevisionPolicyVersionV1            = "morde.auto_renew.v1"
	TaskBudgetRevisionMaxSafetyMarginBasisPoints = 100_000

	// TaskBudgetRevisionReasonHardLimitInsufficient means the complete next
	// step cannot fit under at least one user-selected hard limit.
	TaskBudgetRevisionReasonHardLimitInsufficient = "hard_limit_insufficient"
	// TaskBudgetRevisionReasonSingleIncreaseInsufficient means one or more
	// required resource increases exceed the configured per-revision maximum.
	TaskBudgetRevisionReasonSingleIncreaseInsufficient = "single_increase_insufficient"
	// TaskBudgetRevisionReasonSystemLimitInsufficient means the complete next
	// step exceeds a fixed Task storage or runtime safety ceiling.
	TaskBudgetRevisionReasonSystemLimitInsufficient = "system_limit_insufficient"
)

// TaskBudgetHardLimit contains optional, user-selected per-resource ceilings.
// A nil dimension has no additional user ceiling; service and account limits
// remain separate checks.
type TaskBudgetHardLimit struct {
	ActiveSeconds *int64
	ToolCalls     *int64
	ModelTokens   *int64
}

// TaskBudgetRevisionPolicy is a caller-supplied, versioned sizing policy. The
// zero value is deliberately unusable: callers must inject an enabled policy,
// an explicit positive margin, and a maximum increase for every dimension.
// Values calibrated by AR13 belong to the caller; this function supplies none.
type TaskBudgetRevisionPolicy struct {
	Enabled                 bool
	Version                 string
	SafetyMarginBasisPoints int64
	MaxSingleIncrease       task.Budget
	ExplorationBudget       *task.Budget
}

// TaskBudgetRevisionSizingInput contains the latest ledger facts and the
// minimum resources needed to start the proposed next step. A nil
// NextStepMinimum means the estimate is unavailable and requires an explicit,
// finite ExplorationBudget in the policy.
type TaskBudgetRevisionSizingInput struct {
	Current         task.Budget
	Used            task.Budget
	Reserved        task.Budget
	RecentActual    task.Budget
	NextStepMinimum *task.Budget
	HardLimit       *TaskBudgetHardLimit
}

// TaskBudgetRevisionSizingResult is either an all-dimension allocation change
// or a needs-replan decision. On needs-replan, NewAllocation is Current and
// Increase is zero in every dimension; callers must not persist partial credit.
type TaskBudgetRevisionSizingResult struct {
	NewAllocation task.Budget
	Increase      task.Budget
	NeedsReplan   bool
	ReasonCode    string
}

// PlanTaskBudgetRevision calculates a complete, atomic allocation increase.
// Each dimension must cover used + reserved + the larger of the next-step
// minimum and recent actual consumption, plus a ceiling-rounded margin on
// that step estimate. When the estimate is missing, the configured exploration
// amount is used as its finite fallback. This function has no side effects and
// does not check account or project balances, authorization, or ledger state.
func PlanTaskBudgetRevision(policy TaskBudgetRevisionPolicy, input TaskBudgetRevisionSizingInput) (TaskBudgetRevisionSizingResult, error) {
	if !policy.Enabled {
		return TaskBudgetRevisionSizingResult{}, fmt.Errorf("task budget revision policy is disabled")
	}
	if policy.Version != TaskBudgetRevisionPolicyVersionV1 {
		return TaskBudgetRevisionSizingResult{}, fmt.Errorf("unsupported task budget revision policy version %q", policy.Version)
	}
	if policy.SafetyMarginBasisPoints <= 0 || policy.SafetyMarginBasisPoints > TaskBudgetRevisionMaxSafetyMarginBasisPoints {
		return TaskBudgetRevisionSizingResult{}, fmt.Errorf("task budget revision safety margin must be between 1 and %d basis points", TaskBudgetRevisionMaxSafetyMarginBasisPoints)
	}
	if err := input.Current.Validate(); err != nil {
		return TaskBudgetRevisionSizingResult{}, fmt.Errorf("current Task budget is invalid: %w", err)
	}
	if err := validateRevisionAmounts("maximum single increase", policy.MaxSingleIncrease, false); err != nil {
		return TaskBudgetRevisionSizingResult{}, err
	}
	for _, value := range []struct {
		name   string
		budget task.Budget
	}{
		{name: "used usage", budget: input.Used},
		{name: "reserved usage", budget: input.Reserved},
		{name: "recent actual usage", budget: input.RecentActual},
	} {
		if err := validateRevisionAmounts(value.name, value.budget, true); err != nil {
			return TaskBudgetRevisionSizingResult{}, err
		}
	}
	if policy.ExplorationBudget != nil {
		if err := validateRevisionAmounts("exploration budget", *policy.ExplorationBudget, false); err != nil {
			return TaskBudgetRevisionSizingResult{}, err
		}
	}

	stepMinimum := input.NextStepMinimum
	if stepMinimum == nil {
		if policy.ExplorationBudget == nil {
			return TaskBudgetRevisionSizingResult{}, fmt.Errorf("next-step estimate is missing and no finite exploration budget is configured")
		}
		stepMinimum = policy.ExplorationBudget
	} else if err := validateRevisionAmounts("next-step minimum", *stepMinimum, true); err != nil {
		return TaskBudgetRevisionSizingResult{}, err
	}

	if err := validateTaskBudgetRevisionHardLimit(input.Current, input.HardLimit); err != nil {
		return TaskBudgetRevisionSizingResult{}, err
	}

	current := budgetDimensions(input.Current)
	used := budgetDimensions(input.Used)
	reserved := budgetDimensions(input.Reserved)
	recent := budgetDimensions(input.RecentActual)
	minimum := budgetDimensions(*stepMinimum)
	maxIncrease := budgetDimensions(policy.MaxSingleIncrease)
	limits := hardLimitDimensions(input.HardLimit)
	newAllocation := current
	var increase [3]int64

	for dimension := range current {
		stepNeed := maxBudgetAmount(minimum[dimension], recent[dimension])
		margin, err := budgetRevisionMargin(stepNeed, policy.SafetyMarginBasisPoints)
		if err != nil {
			return TaskBudgetRevisionSizingResult{}, fmt.Errorf("calculate budget revision margin for %s: %w", budgetDimensionName(dimension), err)
		}
		required, err := addBudgetAmounts(used[dimension], reserved[dimension], stepNeed, margin)
		if err != nil {
			return TaskBudgetRevisionSizingResult{}, fmt.Errorf("calculate required Task allocation for %s: %w", budgetDimensionName(dimension), err)
		}
		if required > newAllocation[dimension] {
			newAllocation[dimension] = required
		}
		increase[dimension] = newAllocation[dimension] - current[dimension]
	}
	for dimension := range current {
		if maximumTaskBudgetDimension(dimension) < newAllocation[dimension] {
			return taskBudgetRevisionNeedsReplan(input.Current, TaskBudgetRevisionReasonSystemLimitInsufficient), nil
		}
	}
	for dimension := range current {
		if limits[dimension] != nil && newAllocation[dimension] > *limits[dimension] {
			return taskBudgetRevisionNeedsReplan(input.Current, TaskBudgetRevisionReasonHardLimitInsufficient), nil
		}
	}
	for dimension := range current {
		if increase[dimension] > maxIncrease[dimension] {
			return taskBudgetRevisionNeedsReplan(input.Current, TaskBudgetRevisionReasonSingleIncreaseInsufficient), nil
		}
	}

	return TaskBudgetRevisionSizingResult{
		NewAllocation: budgetFromDimensions(newAllocation),
		Increase:      budgetFromDimensions(increase),
	}, nil
}

func validateRevisionAmounts(name string, value task.Budget, allowZero bool) error {
	minimum := int64(1)
	if allowZero {
		minimum = 0
	}
	for dimension, amount := range budgetDimensions(value) {
		if amount < minimum {
			return fmt.Errorf("%s %s must be at least %d", name, budgetDimensionName(dimension), minimum)
		}
	}
	return nil
}

func validateTaskBudgetRevisionHardLimit(current task.Budget, limit *TaskBudgetHardLimit) error {
	if limit == nil {
		return nil
	}
	currentValues := budgetDimensions(current)
	limitValues := hardLimitDimensions(limit)
	for dimension, value := range limitValues {
		if value == nil {
			continue
		}
		if *value < 1 {
			return fmt.Errorf("hard limit %s must be positive", budgetDimensionName(dimension))
		}
		if *value < currentValues[dimension] {
			return fmt.Errorf("hard limit %s is below the current Task allocation", budgetDimensionName(dimension))
		}
		if *value > maximumTaskBudgetDimension(dimension) {
			return fmt.Errorf("hard limit %s exceeds the system maximum", budgetDimensionName(dimension))
		}
	}
	return nil
}

func taskBudgetRevisionNeedsReplan(current task.Budget, reason string) TaskBudgetRevisionSizingResult {
	return TaskBudgetRevisionSizingResult{
		NewAllocation: current,
		NeedsReplan:   true,
		ReasonCode:    reason,
	}
}

func budgetRevisionMargin(amount, basisPoints int64) (int64, error) {
	if amount == 0 {
		return 0, nil
	}
	hi, lo := bits.Mul64(uint64(amount), uint64(basisPoints))
	divisor := uint64(10_000)
	if hi >= divisor {
		return 0, fmt.Errorf("margin exceeds int64 range")
	}
	quotient, remainder := bits.Div64(hi, lo, divisor)
	if remainder != 0 {
		if quotient == ^uint64(0) {
			return 0, fmt.Errorf("margin exceeds int64 range")
		}
		quotient++
	}
	if quotient > uint64(^uint64(0)>>1) {
		return 0, fmt.Errorf("margin exceeds int64 range")
	}
	return int64(quotient), nil
}

func addBudgetAmounts(values ...int64) (int64, error) {
	var total int64
	maxInt64 := int64(^uint64(0) >> 1)
	for _, value := range values {
		if value < 0 || total > maxInt64-value {
			return 0, fmt.Errorf("required allocation overflows int64")
		}
		total += value
	}
	return total, nil
}

func budgetDimensions(value task.Budget) [3]int64 {
	return [3]int64{value.ActiveSeconds, value.ToolCalls, value.ModelTokens}
}

func budgetFromDimensions(value [3]int64) task.Budget {
	return task.Budget{ActiveSeconds: value[0], ToolCalls: value[1], ModelTokens: value[2]}
}

func hardLimitDimensions(value *TaskBudgetHardLimit) [3]*int64 {
	if value == nil {
		return [3]*int64{}
	}
	return [3]*int64{value.ActiveSeconds, value.ToolCalls, value.ModelTokens}
}

func budgetDimensionName(dimension int) string {
	switch dimension {
	case 0:
		return "active_seconds"
	case 1:
		return "tool_calls"
	default:
		return "model_tokens"
	}
}

func maximumTaskBudgetDimension(dimension int) int64 {
	switch dimension {
	case 0:
		return task.MaxCumulativeActiveSeconds
	case 1:
		return task.MaxCumulativeToolCalls
	default:
		return task.MaxModelTokens
	}
}

func maxBudgetAmount(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
}
