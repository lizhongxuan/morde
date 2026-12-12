package task

import (
	"fmt"
	"testing"
)

func TestPlanDAGCapacityAndReferences(t *testing.T) {
	makePlan := func(count int) Plan {
		plan := Plan{TaskRevision: 2, Revision: 1, Goal: "Complete all steps", CostEstimateState: "unknown"}
		for i := 0; i < count; i++ {
			step := PlanStep{ID: fmt.Sprintf("node_%02d", i), Title: "Execute step", Status: PlanStepPending}
			if i > 0 {
				step.DependsOn = []string{fmt.Sprintf("node_%02d", i-1)}
			}
			plan.Steps = append(plan.Steps, step)
		}
		return plan
	}
	for _, count := range []int{33, 64} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			if err := makePlan(count).Validate(); err != nil {
				t.Fatalf("valid %d-step DAG rejected: %v", count, err)
			}
		})
	}
	if err := makePlan(65).Validate(); err == nil {
		t.Fatal("a plan above the documented capacity was accepted")
	}
	invalid := map[string]func(*Plan){
		"cycle across expanded boundary": func(p *Plan) { p.Steps[0].DependsOn = []string{p.Steps[63].ID} },
		"missing late reference":         func(p *Plan) { p.Steps[63].DependsOn = []string{"missing"} },
		"duplicate late ID":              func(p *Plan) { p.Steps[63].ID = p.Steps[32].ID },
	}
	for name, mutate := range invalid {
		t.Run(name, func(t *testing.T) {
			p := makePlan(64)
			mutate(&p)
			if err := p.Validate(); err == nil {
				t.Fatal("invalid expanded DAG was accepted")
			}
		})
	}
}

func TestPlanStagedContinuationBeyond64Steps(t *testing.T) {
	stage1 := Plan{
		TaskRevision: 1, Revision: 1, Goal: "Complete 80-step rollout", CostEstimateState: "unknown",
		StageIndex: 1, StageTotal: 2,
	}
	for i := 0; i < MaxPlanSteps; i++ {
		step := PlanStep{ID: fmt.Sprintf("s1_%02d", i), Title: "Stage 1 step", Status: PlanStepPending}
		if i > 0 {
			step.DependsOn = []string{fmt.Sprintf("s1_%02d", i-1)}
		}
		stage1.Steps = append(stage1.Steps, step)
	}
	if err := stage1.Validate(); err != nil {
		t.Fatalf("valid stage 1 rejected: %v", err)
	}
	if !stage1.HasRemainingStages() {
		t.Fatal("stage 1 should report remaining stages")
	}

	stage2 := Plan{
		TaskRevision: 1, Revision: 2, Goal: "Complete 80-step rollout", CostEstimateState: "unknown",
		StageIndex: 2, StageTotal: 2, ContinuesPlanRevision: 1, CarriedStepIDs: []string{"s1_63"},
	}
	for i := 0; i < 16; i++ {
		step := PlanStep{ID: fmt.Sprintf("s2_%02d", i), Title: "Stage 2 step", Status: PlanStepPending}
		if i == 0 {
			step.DependsOn = []string{"s1_63"}
		} else {
			step.DependsOn = []string{fmt.Sprintf("s2_%02d", i-1)}
		}
		stage2.Steps = append(stage2.Steps, step)
	}
	if err := stage2.Validate(); err != nil {
		t.Fatalf("valid stage 2 rejected: %v", err)
	}
	if stage2.HasRemainingStages() {
		t.Fatal("final stage should not report remaining stages")
	}

	invalidCases := map[string]func(*Plan){
		"stage 1 with continues_plan_revision": func(p *Plan) {
			p.StageIndex, p.StageTotal, p.ContinuesPlanRevision, p.CarriedStepIDs = 1, 2, 1, nil
		},
		"stage 1 with carried steps": func(p *Plan) {
			p.StageIndex, p.StageTotal, p.ContinuesPlanRevision, p.CarriedStepIDs = 1, 2, 0, []string{"s1_63"}
		},
		"stage 2 missing continues_plan_revision": func(p *Plan) {
			p.ContinuesPlanRevision = 0
		},
		"stage 2 continues self revision": func(p *Plan) {
			p.ContinuesPlanRevision = p.Revision
		},
		"stage index exceeds total": func(p *Plan) {
			p.StageIndex = 3
		},
		"carried step collides with current step": func(p *Plan) {
			p.CarriedStepIDs = []string{"s1_63", "s2_00"}
		},
		"duplicate carried step": func(p *Plan) {
			p.CarriedStepIDs = []string{"s1_63", "s1_63"}
		},
		"dependency not in stage or carried": func(p *Plan) {
			p.Steps[0].DependsOn = []string{"s1_62"}
		},
	}
	for name, mutate := range invalidCases {
		t.Run(name, func(t *testing.T) {
			candidate := stage2
			candidate.Steps = append([]PlanStep(nil), stage2.Steps...)
			candidate.CarriedStepIDs = append([]string(nil), stage2.CarriedStepIDs...)
			mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatalf("invalid staged plan %q was accepted", name)
			}
		})
	}
}
