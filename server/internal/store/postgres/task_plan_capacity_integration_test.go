package postgres

import (
	"context"
	"fmt"
	"testing"

	"morde/server/internal/domain/task"
)

func TestPostgresPlanExpandedDAGPersistsAndKeepsDependencies(t *testing.T) {
	for _, count := range []int{33, 64} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), fmt.Sprintf("plan-capacity-%d", count), true)
			plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete all steps",
				Scope: "Authorized work", VerificationMethod: "Review each result", CostEstimateState: "unknown"}
			for i := 0; i < count; i++ {
				step := task.PlanStep{ID: fmt.Sprintf("node_%02d", i), Title: "Execute step",
					Status: task.PlanStepPending, CompletionCriteria: []string{"Result available"}}
				if i > 0 {
					step.DependsOn = []string{fmt.Sprintf("node_%02d", i-1)}
				}
				plan.Steps = append(plan.Steps, step)
			}
			current := commitTaskPlanForStepBinding(t, fixture, plan, "capacity-plan")
			details, err := fixture.route.store.GetTask(context.Background(), current.ID, current.OwnerID)
			if err != nil || details.Plan == nil || len(details.Plan.Steps) != count {
				t.Fatalf("persisted DAG steps=%v err=%v", details.Plan, err)
			}
			last := details.Plan.Steps[count-1]
			if len(last.DependsOn) != 1 || last.DependsOn[0] != plan.Steps[count-2].ID {
				t.Fatalf("late dependency changed: %+v", last.DependsOn)
			}
			assertTaskPlanReadiness(t, fixture.route.store, current, 1, plan.Steps[0].ID, true, "")
			assertTaskPlanReadiness(t, fixture.route.store, current, 1, last.ID, false, planStepReadinessMissingBinding)
		})
	}
}
