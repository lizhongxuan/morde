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
