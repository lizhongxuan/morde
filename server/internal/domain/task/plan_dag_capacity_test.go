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
