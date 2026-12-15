package postgres

import (
	"context"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresPlanRootHostWriteRequiresDelegatedChildOnlyForDAGV1(t *testing.T) {
	for _, tc := range []struct {
		name string
		v1   bool
	}{
		{name: "legacy", v1: false},
		{name: "dag_v1", v1: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-root-host-"+tc.name, true)
			if tc.v1 {
				enableTaskPlanAttemptContract(t, fixture)
			}
			plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete the work",
				Scope: "Authorized work", VerificationMethod: "Review output", CostEstimateState: "unknown",
				Steps: []task.PlanStep{{ID: "work", Title: "Execute work", Status: task.PlanStepPending}}}
			current := commitTaskPlanForStepBinding(t, fixture, plan, "root-host-plan")
			call, operation := taskPlanStepOperationFixture(t, fixture, current, "root-host-call", "terminal_exec", taskPlanStepTestDigest("host write"))
			if _, _, err := fixture.route.store.CreateOperation(ctx, operation, current.Lease.Owner); err != nil {
				t.Fatal(err)
			}
			commitToolCallStepForPlanBindingWithStatus(t, fixture, current, call, "root-host-step", task.StepRunning, "")
			_, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, operation, 1, "work", task.OperationDispatched))
			if tc.v1 && domain.CodeOf(err) != domain.CodeForbidden || !tc.v1 && err != nil {
				t.Fatalf("unexpected dispatch authorization: v1=%t err=%v", tc.v1, err)
			}
			var status string
			if err := fixture.route.store.pool.QueryRow(ctx, `SELECT status FROM task_operations WHERE id=$1`, operation.ID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			want := string(task.OperationDispatched)
			if tc.v1 {
				want = string(task.OperationPrepared)
			}
			if status != want {
				t.Fatalf("operation status = %q, want %q", status, want)
			}
		})
	}
}
