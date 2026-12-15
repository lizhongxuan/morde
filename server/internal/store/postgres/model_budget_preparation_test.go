package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func TestModelBudgetStageMinimumRefusalRecordsSafeCapacityEvidence(t *testing.T) {
	preparation := app.ModelBudgetReservationPreparation{
		InputTokenReservation: 123, MinimumTokens: 512, ContextWindowTokens: 32768,
		InputContextUpperBound: 456, ContextSafetyMargin: 1024,
	}

	t.Run("task capacity", func(t *testing.T) {
		refusal := modelBudgetStageMinimumRefusal(preparation, 400, map[string]int64{
			"model_or_context": 16000, "account": 1200, "task": 400, "project": 800,
		})
		if refusal.Details["request_input_reserved_tokens"] != int64(123) ||
			refusal.Details["available_output_tokens"] != int64(400) ||
			refusal.Details["minimum_output_tokens"] != int64(512) ||
			refusal.Details["task_output_capacity_tokens"] != int64(400) ||
			refusal.Details["account_output_capacity_tokens"] != int64(1200) ||
			refusal.Details["project_output_capacity_tokens"] != int64(800) ||
			refusal.Details["context_window_tokens"] != int64(32768) ||
			refusal.Details["context_input_estimate_tokens"] != int64(456) ||
			refusal.Details["context_safety_margin_tokens"] != int64(1024) {
			t.Fatalf("stage-minimum refusal lost safe capacity evidence: %+v", refusal.Details)
		}
		if got, ok := refusal.Details["limiting_dimensions"].([]string); !ok || !reflect.DeepEqual(got, []string{"task"}) {
			t.Fatalf("limiting dimensions = %v, want [task]", refusal.Details["limiting_dimensions"])
		}
		if _, leaked := refusal.Details["model_or_context_output_capacity_tokens"]; leaked {
			t.Fatalf("emitted capacity field outside the trace export allowlist: %+v", refusal.Details)
		}
	})

	t.Run("context capacity", func(t *testing.T) {
		refusal := modelBudgetStageMinimumRefusal(preparation, 10, map[string]int64{"model_or_context": 10})
		if got, ok := refusal.Details["limiting_dimensions"].([]string); !ok || !reflect.DeepEqual(got, []string{"model_or_context"}) {
			t.Fatalf("limiting dimensions = %v, want [model_or_context]", refusal.Details["limiting_dimensions"])
		}
		if refusal.Details["available_output_tokens"] != int64(10) ||
			refusal.Details["context_window_tokens"] != int64(32768) {
			t.Fatalf("context-capacity refusal lost available or context facts: %+v", refusal.Details)
		}
	})
}

func taskModelBudgetDecisionPreparationFixture(t *testing.T, tag string, allocation task.Budget,
	projectLimit, accountLimit int64) (routeActionsTestFixture, string, app.ModelTaskFence,
	app.AgentCheckpointFence, app.ModelBudgetReservationPreparation) {
	t.Helper()
	fixture, projectID, initialFence := newProjectBudgetTaskFixture(t,
		"Task model decision budget "+tag, projectLimit, accountLimit)
	fence, rootFence := prepareTaskBudgetDecisionFence(t, fixture, initialFence, allocation)
	rate := project.RateSnapshot{Provider: "budget-test", Currency: "USD", Version: 1,
		InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 1_000_000}
	preparation, _ := projectBudgetPreparationForFence(t, fixture.store, fixture.ownerID, projectID,
		fence, "plan-decision-"+tag, "budget-decision-"+tag, rate)
	preparation.GoalTokens = 512
	return fixture, projectID, fence, rootFence, preparation
}

func initializeTaskModelDecisionReservation(t *testing.T, fixture routeActionsTestFixture,
	fence app.ModelTaskFence, rootFence app.AgentCheckpointFence, reservedTokens, usedTokens int64,
	tag string, createTrigger bool) string {
	t.Helper()
	ctx := context.Background()
	service, err := app.NewTaskBudgetDecisionService(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.InitializeReservation(ctx, app.TaskBudgetDecisionReservationCommand{
		Fence: rootFence, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
		Resources:      app.TaskBudgetDecisionResources{ModelTokens: reservedTokens},
		IdempotencyKey: "model-decision-reserve-" + tag,
	}); err != nil {
		t.Fatalf("initialize Task model-decision reserve: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET usage_model_tokens=$2 WHERE id=$1`,
		fence.TaskID, usedTokens); err != nil {
		t.Fatalf("seed Task model token usage: %v", err)
	}
	if !createTrigger {
		return ""
	}
	var checkpointDigest []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT checkpoint_digest FROM tasks WHERE id=$1`,
		fence.TaskID).Scan(&checkpointDigest); err != nil {
		t.Fatalf("read Task model decision checkpoint: %v", err)
	}
	command := taskBudgetDecisionTriggerCommand(fence, rootFence, checkpointDigest, tag)
	trigger, err := service.CreateTrigger(ctx, command)
	if err != nil {
		t.Fatalf("create Task model decision trigger: %v", err)
	}
	return trigger.TriggerID
}

func TestPostgresTaskModelBudgetPreparationReservesDecisionShare(t *testing.T) {
	fixture, _, _, rootFence, preparation := taskModelBudgetDecisionPreparationFixture(t, "reserve-share",
		task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, 100_000_000, 1_000_000)
	initializeTaskModelDecisionReservation(t, fixture, *preparation.Reservation.Task, rootFence, 300, 200,
		"reserve-share", false)
	plan, err := fixture.store.PrepareTaskModelBudget(context.Background(), preparation)
	if err != nil {
		t.Fatalf("prepare ordinary Task model call: %v", err)
	}
	if plan.MaxOutputTokens != 450 {
		t.Fatalf("ordinary Task output cap = %d; want 450 after reserving 300 tokens", plan.MaxOutputTokens)
	}
}

func TestPostgresTaskModelBudgetDecisionAdmissionBindsOneRootCall(t *testing.T) {
	fixture, _, fence, rootFence, preparation := taskModelBudgetDecisionPreparationFixture(t, "decision-bind",
		task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 2_000}, 100_000_000, 1_000_000)
	triggerID := initializeTaskModelDecisionReservation(t, fixture, fence, rootFence, 1_000, 1_050,
		"decision-bind", true)
	store := fixture.store
	ctx := context.Background()
	if _, err := store.PrepareTaskModelBudget(ctx, preparation); err == nil {
		t.Fatal("ordinary model call bypassed the protected decision share")
	} else {
		var refusal *domain.Error
		if !errors.As(err, &refusal) || refusal.Code != domain.CodeQuotaExceeded ||
			refusal.Details["reason"] != app.TaskModelBudgetDecisionRequiredReason ||
			refusal.Details["budget_version"] != int64(1) {
			t.Fatalf("ordinary model call refusal = %v; want budget-versioned decision-required quota", err)
		}
	}
	var deniedRows int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM model_call_ledger WHERE owner_id=$1 AND call_id=$2`,
		preparation.Reservation.OwnerID, preparation.Reservation.CallID).Scan(&deniedRows); err != nil || deniedRows != 0 {
		t.Fatalf("decision-required refusal left %d model ledger rows: %v", deniedRows, err)
	}

	preparation.DecisionTriggerID = triggerID
	preparation.GoalTokens = 128
	plan, err := store.PrepareTaskModelBudget(ctx, preparation)
	if err != nil || plan.MaxOutputTokens != 128 {
		t.Fatalf("root decision call plan = %+v, %v; want output cap 128", plan, err)
	}
	replay := preparation
	replay.PlanID = "plan-decision-replay"
	replayed, err := store.PrepareTaskModelBudget(ctx, replay)
	if err != nil || replayed != plan {
		t.Fatalf("exact decision-call replay = %+v, %v; want %+v", replayed, err, plan)
	}
	omittedTrigger := preparation
	omittedTrigger.DecisionTriggerID = ""
	if _, err := store.PrepareTaskModelBudget(ctx, omittedTrigger); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("decision-call replay without trigger ID = %v; want idempotency conflict", err)
	}

	second := preparation
	second.PlanID = "plan-decision-second"
	second.BudgetCallID = "budget-decision-second"
	second.Reservation.BudgetCallID = second.BudgetCallID
	second.Reservation.CallID = "decision-call-second"
	second.Reservation.DSHCallID = "decision-dsh-second"
	secondDigest := sha256.Sum256([]byte("second decision provider request"))
	second.ProviderRequestDigest = hex.EncodeToString(secondDigest[:])
	second.Reservation.BudgetRequestDigest = second.ProviderRequestDigest
	if _, err := store.PrepareTaskModelBudget(ctx, second); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("second different call consumed the same trigger: %v; want idempotency conflict", err)
	}

	child := preparation
	child.Reservation.Task.AgentRootSessionID = "other-root-session"
	if _, err := store.PrepareTaskModelBudget(ctx, child); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("child Agent used a decision trigger: %v; want invalid argument", err)
	}
	compaction := preparation
	compaction.Stage = "summary"
	if _, err := store.PrepareTaskModelBudget(ctx, compaction); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("compaction used a decision trigger: %v; want invalid argument", err)
	}

	newDigest := sha256.Sum256([]byte("advanced checkpoint"))
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET checkpoint_digest=$2 WHERE id=$1`,
		fence.TaskID, newDigest[:]); err != nil {
		t.Fatalf("advance current Task checkpoint digest: %v", err)
	}
	if _, err := store.PrepareTaskModelBudget(ctx, preparation); err == nil {
		t.Fatal("decision-call replay ignored a changed current checkpoint")
	}
}

func TestPostgresTaskModelBudgetDecisionReserveCapsRootDecisionCall(t *testing.T) {
	fixture, _, fence, rootFence, preparation := taskModelBudgetDecisionPreparationFixture(t, "decision-cap",
		task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 5_000}, 100_000_000, 1_000_000)
	triggerID := initializeTaskModelDecisionReservation(t, fixture, fence, rootFence, 300, 0,
		"decision-cap", true)
	preparation.DecisionTriggerID = triggerID
	preparation.GoalTokens = 512
	plan, err := fixture.store.PrepareTaskModelBudget(context.Background(), preparation)
	if err != nil || plan.MaxOutputTokens != 250 {
		t.Fatalf("decision model call output cap = %d, %v; want reserve-limited 250", plan.MaxOutputTokens, err)
	}
	var reservedTokens int64
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT reserved_tokens FROM model_call_ledger
WHERE owner_id=$1 AND source='task' AND call_id=$2`, preparation.Reservation.OwnerID,
		preparation.Reservation.CallID).Scan(&reservedTokens); err != nil || reservedTokens != 300 {
		t.Fatalf("decision call ledger reservation = %d, %v; want input plus output = 300", reservedTokens, err)
	}
}

func TestPostgresTaskModelBudgetDecisionDoesNotOverrideAccountOrProjectLimits(t *testing.T) {
	tests := []struct {
		name          string
		projectLimit  int64
		accountLimit  int64
		wantDimension string
	}{
		{name: "account", projectLimit: 100_000_000, accountLimit: 60, wantDimension: "account"},
		{name: "project", projectLimit: 65, accountLimit: 1_000_000, wantDimension: "project"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, _, rootFence, preparation := taskModelBudgetDecisionPreparationFixture(t,
				"priority-"+test.name, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000},
				test.projectLimit, test.accountLimit)
			initializeTaskModelDecisionReservation(t, fixture, *preparation.Reservation.Task, rootFence,
				300, 0, "priority-"+test.name, false)
			_, err := fixture.store.PrepareTaskModelBudget(context.Background(), preparation)
			var refusal *domain.Error
			if !errors.As(err, &refusal) || refusal.Code != domain.CodeQuotaExceeded ||
				refusal.Details["reason"] != app.TaskModelBudgetStageMinimumReason {
				t.Fatalf("%s-limited call refusal = %v; want ordinary stage-minimum quota", test.name, err)
			}
			if got, ok := refusal.Details["limiting_dimensions"].([]string); !ok ||
				len(got) != 1 || got[0] != test.wantDimension {
				t.Fatalf("%s-limited dimensions = %v; want [%s]", test.name, refusal.Details["limiting_dimensions"], test.wantDimension)
			}
		})
	}
}

func TestPostgresTaskModelBudgetPreparationLeavesLegacyV0CapacityUnchanged(t *testing.T) {
	fixture, preparation := taskModelBudgetPreparationFixture(t)
	ctx := context.Background()
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_budget_scopes SET contract_version=0,
policy_version='legacy.fixed.v0',budget_version=1 WHERE task_id=$1`, preparation.Reservation.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	plan, err := fixture.store.PrepareTaskModelBudget(ctx, preparation)
	if err != nil || plan.MaxOutputTokens != 256 {
		t.Fatalf("legacy v0 Task model plan = %+v, %v; want historical cap 256", plan, err)
	}
}
