package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"morde/server/internal/domain"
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

func TestCloudDSHPlanStagedContinuationThroughBroker(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	stage1 := cloudDSHTaskPlanInput{
		Goal: "Complete 70 steps in two stages", Scope: "Authorized work",
		VerificationMethod: "Verify each stage", StageIndex: 1, StageTotal: 2,
	}
	for i := 0; i < task.MaxPlanSteps; i++ {
		step := task.PlanStep{ID: fmt.Sprintf("s1_%02d", i), Title: "Stage 1 step",
			Status: task.PlanStepPending, CompletionCriteria: []string{"Done"}}
		if i > 0 {
			step.DependsOn = []string{fmt.Sprintf("s1_%02d", i-1)}
		}
		stage1.Steps = append(stage1.Steps, step)
	}
	args1, err := json.Marshal(stage1)
	if err != nil {
		t.Fatal(err)
	}
	res1, err := broker.Execute(context.Background(), current, briefPlanCall(current, "staged-plan-1", string(args1)))
	if err != nil || res1.Status != AgentToolSucceeded {
		t.Fatalf("stage 1 rejected: status=%s err=%v output=%s", res1.Status, err, res1.Output)
	}
	var saved1 task.Plan
	if err := json.Unmarshal([]byte(res1.Output), &saved1); err != nil {
		t.Fatal(err)
	}
	if saved1.Revision != 1 || saved1.StageIndex != 1 || saved1.StageTotal != 2 {
		t.Fatalf("unexpected stage 1 receipt: %+v", saved1)
	}
	store.details.Plan = &saved1

	stage2 := cloudDSHTaskPlanInput{
		Goal: "Complete 70 steps in two stages", Scope: "Authorized work",
		VerificationMethod: "Verify each stage", StageIndex: 2, StageTotal: 2,
		ContinuesPlanRevision: 1, CarriedStepIDs: []string{"s1_63"},
	}
	for i := 0; i < 6; i++ {
		step := task.PlanStep{ID: fmt.Sprintf("s2_%02d", i), Title: "Stage 2 step",
			Status: task.PlanStepPending, CompletionCriteria: []string{"Done"}}
		if i == 0 {
			step.DependsOn = []string{"s1_63"}
		} else {
			step.DependsOn = []string{fmt.Sprintf("s2_%02d", i-1)}
		}
		stage2.Steps = append(stage2.Steps, step)
	}
	args2, err := json.Marshal(stage2)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := broker.Execute(context.Background(), current, briefPlanCall(current, "staged-plan-2", string(args2)))
	if err != nil || res2.Status != AgentToolSucceeded {
		t.Fatalf("stage 2 rejected: status=%s err=%v output=%s", res2.Status, err, res2.Output)
	}
	var saved2 task.Plan
	if err := json.Unmarshal([]byte(res2.Output), &saved2); err != nil {
		t.Fatal(err)
	}
	if saved2.Revision != 2 || saved2.StageIndex != 2 || saved2.StageTotal != 2 ||
		saved2.ContinuesPlanRevision != 1 || len(saved2.CarriedStepIDs) != 1 || saved2.CarriedStepIDs[0] != "s1_63" {
		t.Fatalf("unexpected stage 2 receipt: %+v", saved2)
	}
}

func TestCloudDSHPlanRejectsChildSessionMutationWithForbidden(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	input := cloudDSHTaskPlanInput{
		Goal: "Unauthorized mutation", Scope: "Authorized work", VerificationMethod: "Verify",
		Steps: []task.PlanStep{{ID: "work", Title: "Work", Status: task.PlanStepPending, CompletionCriteria: []string{"Done"}}},
	}
	args, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	call := briefPlanCall(current, "child-plan-mutation", string(args))
	call.TaskFence.AgentRootSessionID = current.AgentSessionID
	call.TaskFence.AgentSessionID = "session-child-unauthorized"
	_, err = broker.Execute(context.Background(), current, call)
	if domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("child plan mutation error = %v (code %s); want forbidden", err, domain.CodeOf(err))
	}
	for _, progress := range store.committedTaskProgress {
		if progress.CloudDSHTaskPlan != nil {
			t.Fatal("child plan mutation persisted a plan")
		}
	}
}
