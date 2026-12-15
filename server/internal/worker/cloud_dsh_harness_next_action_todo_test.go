package worker

import (
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestCloudDSHNextActionBudgetReserveUsesKnownRemainingTaskUsage(t *testing.T) {
	used := int64(700)
	value := task.Task{Budget: task.Budget{ModelTokens: 1000}, Usage: task.Usage{ModelTokens: &used}}
	if !cloudDSHNextActionBudgetReserveAvailable(value) {
		t.Fatal("known positive remaining model budget should allow a continue decision")
	}

	used = 1000
	if cloudDSHNextActionBudgetReserveAvailable(value) {
		t.Fatal("exhausted model budget must not allow a continue decision")
	}
	used = 1001
	if cloudDSHNextActionBudgetReserveAvailable(value) {
		t.Fatal("usage above the budget must not allow a continue decision")
	}

	value.Usage.ModelTokens = nil
	if cloudDSHNextActionBudgetReserveAvailable(value) {
		t.Fatal("unknown model usage must not be treated as available reserve")
	}
}

func TestCloudDSHAccumulateModelTokenUsageFailsClosedWhenUnknownOrOverflowed(t *testing.T) {
	used, known := cloudDSHAccumulateModelTokenUsage(100, true, app.ModelUsage{Known: true, InputTokens: 200, OutputTokens: 50})
	if !known || used != 350 {
		t.Fatalf("known usage = %d, %t; want 350, true", used, known)
	}
	if _, known := cloudDSHAccumulateModelTokenUsage(used, true, app.ModelUsage{Known: false}); known {
		t.Fatal("unknown provider usage must make the total unknown")
	}
	if _, known := cloudDSHAccumulateModelTokenUsage(1<<63-1, true, app.ModelUsage{Known: true, InputTokens: 1}); known {
		t.Fatal("overflowed usage must make the total unknown")
	}
}
