package postgres

import (
	"strings"
	"testing"
)

func TestTaskStartAcknowledgementContentUsesPlanOrDeterministicFallback(t *testing.T) {
	const plan = "先核对两个公开来源，再整理结论。"
	tests := []struct {
		name string
		plan string
		want string
	}{
		{name: "valid plan", plan: plan, want: plan},
		{name: "missing plan", plan: "", want: taskStartAcknowledgementFallback},
		{name: "blank plan", plan: "   ", want: taskStartAcknowledgementFallback},
		{name: "oversized plan", plan: strings.Repeat("x", 201), want: taskStartAcknowledgementFallback},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := taskStartAcknowledgementContent(tt.plan); got != tt.want {
				t.Fatalf("taskStartAcknowledgementContent(%q) = %q, want %q", tt.plan, got, tt.want)
			}
		})
	}
}
