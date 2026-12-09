package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestCloudDSHPlanCapacityMatchesToolSchema(t *testing.T) {
	var schema struct {
		Properties map[string]struct {
			MaxItems int `json:"maxItems"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(cloudDSHTaskPlanDefinition().Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	if got := schema.Properties["steps"].MaxItems; got != task.MaxPlanSteps {
		t.Fatalf("tool schema allows %d steps; domain allows %d", got, task.MaxPlanSteps)
	}
}

func TestCloudDSHPlanExpandedCapacityThroughBroker(t *testing.T) {
	for _, count := range []int{33, 64, 65} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			store, broker, current := newBriefPlanBroker(t)
			input := cloudDSHTaskPlanInput{Goal: "Complete all steps", Scope: "Authorized work",
				VerificationMethod: "Review each result"}
			for i := 0; i < count; i++ {
				step := task.PlanStep{ID: fmt.Sprintf("node_%02d", i), Title: "Execute step",
					Status: task.PlanStepPending, CompletionCriteria: []string{"Result available"}}
				if i > 0 {
					step.DependsOn = []string{fmt.Sprintf("node_%02d", i-1)}
				}
				input.Steps = append(input.Steps, step)
			}
			arguments, err := json.Marshal(input)
			if err != nil || len(arguments) >= maxAgentToolArgsBytes {
				t.Fatalf("plan arguments exceed tool limit: len=%d err=%v", len(arguments), err)
			}
			result, err := broker.Execute(context.Background(), current, briefPlanCall(current, "capacity-plan", string(arguments)))
			if count > task.MaxPlanSteps {
				if err == nil && result.Status == AgentToolSucceeded {
					t.Fatal("oversized plan was accepted")
				}
				for _, progress := range store.committedTaskProgress {
					if progress.CloudDSHTaskPlan != nil {
						t.Fatal("oversized plan was persisted")
					}
				}
				return
			}
			if err != nil || result.Status != AgentToolSucceeded {
				t.Fatalf("%d-step plan was rejected: status=%s err=%v output=%s", count, result.Status, err, result.Output)
			}
			var plan task.Plan
			if err := json.Unmarshal([]byte(result.Output), &plan); err != nil || len(plan.Steps) != count {
				t.Fatalf("plan receipt lost steps: count=%d err=%v", len(plan.Steps), err)
			}
		})
	}
}

func TestCloudDSHPlanRejectsOversizedToolArguments(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	input := cloudDSHTaskPlanInput{Goal: "Complete work", Scope: "Authorized work", VerificationMethod: "Review output"}
	for i := 0; i < task.MaxPlanSteps; i++ {
		input.Steps = append(input.Steps, task.PlanStep{ID: fmt.Sprintf("node_%02d", i), Title: "Execute",
			Description: strings.Repeat("a", 1000), Status: task.PlanStepPending})
	}
	arguments, err := json.Marshal(input)
	if err != nil || len(arguments) <= maxAgentToolArgsBytes {
		t.Fatalf("expected over-limit arguments, len=%d err=%v", len(arguments), err)
	}
	result, err := broker.Execute(context.Background(), current, briefPlanCall(current, "oversized-plan", string(arguments)))
	if err == nil && result.Status == AgentToolSucceeded {
		t.Fatal("over-limit arguments were accepted")
	}
	for _, progress := range store.committedTaskProgress {
		if progress.CloudDSHTaskPlan != nil {
			t.Fatal("oversized arguments persisted a plan")
		}
	}
}
