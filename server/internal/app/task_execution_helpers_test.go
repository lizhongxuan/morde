package app

import (
	"testing"

	"morde/server/internal/domain/task"
)

func TestRemainingTaskActiveSecondsUsesPersistedUsage(t *testing.T) {
	tests := []struct {
		name string
		used int64
		want int64
	}{
		{name: "fresh task", used: 0, want: 30},
		{name: "recovered task", used: 19, want: 11},
		{name: "exhausted task", used: 30, want: 0},
		{name: "over budget is clamped", used: 31, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := task.Task{Budget: task.Budget{ActiveSeconds: 30}, Usage: task.Usage{ActiveSeconds: test.used}}
			if got := RemainingTaskActiveSeconds(value); got != test.want {
				t.Fatalf("remaining active seconds = %d, want %d", got, test.want)
			}
		})
	}
}

func TestTaskAttemptActiveSecondsRetainsSingleAttemptCap(t *testing.T) {
	value := task.Task{Budget: task.Budget{ActiveSeconds: task.MaxCumulativeActiveSeconds}, Usage: task.Usage{ActiveSeconds: 100}}
	if got := TaskAttemptActiveSeconds(value); got != task.MaxSingleAttemptActiveSeconds {
		t.Fatalf("attempt allowance = %d, want %d", got, task.MaxSingleAttemptActiveSeconds)
	}
	value.Usage.ActiveSeconds = task.MaxCumulativeActiveSeconds - 12
	if got := TaskAttemptActiveSeconds(value); got != 12 {
		t.Fatalf("attempt allowance near cumulative limit = %d, want 12", got)
	}
}

func TestTaskUsageForCommitPreservesMeasuredOverage(t *testing.T) {
	modelTokens := int64(25)
	usage := task.Usage{ActiveSeconds: 120, ToolCalls: 8, ModelTokens: &modelTokens}
	committed := taskUsageForCommit(usage)
	if committed.ActiveSeconds != usage.ActiveSeconds || committed.ToolCalls != usage.ToolCalls ||
		committed.ModelTokens == nil || *committed.ModelTokens != modelTokens {
		t.Fatalf("committed usage = %+v; want measured values preserved", committed)
	}
	*committed.ModelTokens++
	if *usage.ModelTokens != modelTokens {
		t.Fatal("committed usage shares the caller's model-token pointer")
	}
}
