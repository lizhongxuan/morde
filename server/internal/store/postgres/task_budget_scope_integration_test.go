package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func requireTaskBudgetScope(t *testing.T, store *Store, taskID string, initial task.Budget, scheduleID, runID string, scheduleVersion int64) {
	t.Helper()
	var workChainID, policyVersion string
	var contractVersion int16
	var activeSeconds, toolCalls, modelTokens int64
	var storedScheduleID, storedRunID pgtype.Text
	var storedScheduleVersion pgtype.Int8
	err := store.pool.QueryRow(context.Background(), `SELECT work_chain_id,contract_version,policy_version,
initial_budget_active_seconds,initial_budget_tool_calls,initial_budget_model_tokens,
schedule_id,schedule_run_id,schedule_version
FROM task_budget_scopes WHERE task_id=$1`, taskID).Scan(&workChainID, &contractVersion, &policyVersion,
		&activeSeconds, &toolCalls, &modelTokens, &storedScheduleID, &storedRunID, &storedScheduleVersion)
	if err != nil {
		t.Fatalf("read Task budget scope %s: %v", taskID, err)
	}
	if workChainID != "task:"+taskID || contractVersion != 0 || policyVersion != legacyTaskBudgetPolicyVersion ||
		activeSeconds != initial.ActiveSeconds || toolCalls != initial.ToolCalls || modelTokens != initial.ModelTokens {
		t.Fatalf("Task budget scope %s = chain:%q contract:%d policy:%q initial:%d/%d/%d; want task chain and fixed-v0 %d/%d/%d",
			taskID, workChainID, contractVersion, policyVersion, activeSeconds, toolCalls, modelTokens,
			initial.ActiveSeconds, initial.ToolCalls, initial.ModelTokens)
	}
	if scheduleID == "" {
		if storedScheduleID.Valid || storedRunID.Valid || storedScheduleVersion.Valid {
			t.Fatalf("Task budget scope %s unexpectedly has schedule identity %q/%q/%d", taskID,
				storedScheduleID.String, storedRunID.String, storedScheduleVersion.Int64)
		}
		return
	}
	if !storedScheduleID.Valid || !storedRunID.Valid || !storedScheduleVersion.Valid ||
		storedScheduleID.String != scheduleID || storedRunID.String != runID || storedScheduleVersion.Int64 != scheduleVersion {
		t.Fatalf("scheduled Task budget scope %s = %q/%q/%d; want %q/%q/%d", taskID,
			storedScheduleID.String, storedRunID.String, storedScheduleVersion.Int64, scheduleID, runID, scheduleVersion)
	}
}

func requireTaskBudgetWorkItemBinding(t *testing.T, store *Store, taskID, projectID, workItemID string) {
	t.Helper()
	var boundAt pgtype.Timestamptz
	var activeSeconds, toolCalls int64
	var modelTokens pgtype.Int8
	err := store.pool.QueryRow(context.Background(), `SELECT bound_at,baseline_active_seconds,baseline_tool_calls,baseline_model_tokens
FROM task_budget_work_item_bindings WHERE task_id=$1 AND project_id=$2 AND work_item_id=$3`,
		taskID, projectID, workItemID).Scan(&boundAt, &activeSeconds, &toolCalls, &modelTokens)
	if err != nil || !boundAt.Valid || activeSeconds < 0 || toolCalls < 0 || (modelTokens.Valid && modelTokens.Int64 < 0) {
		t.Fatalf("Task work item budget binding %s/%s/%s = at:%v baseline:%d/%d/%d err=%v",
			taskID, projectID, workItemID, boundAt, activeSeconds, toolCalls, modelTokens.Int64, err)
	}
}

func requireNoTaskBudgetWorkItemBinding(t *testing.T, store *Store, taskID, projectID, workItemID string) {
	t.Helper()
	var exists bool
	if err := store.pool.QueryRow(context.Background(), `SELECT EXISTS (
SELECT 1 FROM task_budget_work_item_bindings WHERE task_id=$1 AND project_id=$2 AND work_item_id=$3
)`, taskID, projectID, workItemID).Scan(&exists); err != nil || exists {
		t.Fatalf("unauthorized Task work item budget binding exists=%t err=%v", exists, err)
	}
}

func TestTaskBudgetScopeMigrationBackfillsExistingTasksAsFixedContract(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 3, 20_000, 40_000)
	manual, err := store.SubmitTask(ctx, newTestTaskSubmission(t, owner.ID, "", "budget-scope-migration-task", "legacy manual Task"))
	if err != nil {
		t.Fatalf("create manual Task before scope migration: %v", err)
	}
	runAt := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second)
	timing := schedule.Timing{Kind: schedule.TimingOnce, RunAt: runAt.Format(time.RFC3339), TimeZone: "UTC"}
	planned, _ := createPostgresSchedule(t, ctx, store, owner.ID, "", timing, schedule.MisfireRunOnce,
		[]schedule.NotificationEvent{schedule.NotifyFailed})
	occurrence, err := schedule.FirstOccurrence(timing, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	plannedRun, committed, err := store.CommitScheduleOccurrence(ctx, app.ScheduleOccurrenceCommit{
		ScheduleID: planned.ID, OwnerID: owner.ID, ExpectedVersion: planned.Version, ExpectedEpoch: planned.ExecutionEpoch,
		Occurrence:         schedule.Occurrence{Key: occurrence.Key, ScheduledAt: occurrence.ScheduledAt, CheckAt: occurrence.CheckAt, Status: schedule.RunQueued},
		NotificationEvents: planned.NotificationEvents,
	})
	if err != nil || !committed || plannedRun.TaskID == nil {
		t.Fatalf("create scheduled Task before scope migration: run=%#v committed=%t err=%v", plannedRun, committed, err)
	}
	provider, closeProvider, err := newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 315); err != nil {
		closeProvider()
		t.Fatalf("prepare schema before budget scope migration: %v", err)
	}
	closeProvider()
	provider, closeProvider, err = newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 316); err != nil {
		closeProvider()
		t.Fatalf("apply budget scope migration: %v", err)
	}
	closeProvider()
	requireTaskBudgetScope(t, store, manual.Task.ID, manual.Task.Budget, "", "", 0)
	requireTaskBudgetScope(t, store, *plannedRun.TaskID, planned.Budget, planned.ID, plannedRun.ID, planned.Version)

	provider, closeProvider, err = newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 315); err != nil {
		closeProvider()
		t.Fatalf("roll back budget scope migration: %v", err)
	}
	if _, err := provider.UpTo(ctx, 316); err != nil {
		closeProvider()
		t.Fatalf("reapply budget scope migration: %v", err)
	}
	closeProvider()
	requireTaskBudgetScope(t, store, manual.Task.ID, manual.Task.Budget, "", "", 0)
	requireTaskBudgetScope(t, store, *plannedRun.TaskID, planned.Budget, planned.ID, plannedRun.ID, planned.Version)
}

func TestTaskBudgetScopeIdentityRollsBackWithTaskTransaction(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 3, 20_000, 40_000)
	first, err := store.SubmitTask(ctx, newTestTaskSubmission(t, owner.ID, "", "budget-scope-rollback-first", "first Task"))
	if err != nil {
		t.Fatal(err)
	}
	failed := newTestTaskSubmission(t, owner.ID, "", "budget-scope-rollback-second", "second Task")
	failed.Message.ID = first.Message.ID
	if _, err := store.SubmitTask(ctx, failed); err == nil {
		t.Fatal("duplicate message ID unexpectedly committed a Task")
	}
	var taskExists, scopeExists bool
	if err := store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1),
EXISTS(SELECT 1 FROM task_budget_scopes WHERE task_id=$1)`, failed.Task.ID).Scan(&taskExists, &scopeExists); err != nil {
		t.Fatal(err)
	}
	if taskExists || scopeExists {
		t.Fatalf("failed Task transaction left task=%t budget_scope=%t", taskExists, scopeExists)
	}
}

func TestRepeatedScheduleOccurrencesHaveSeparateBudgetScopes(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 3, 20_000, 40_000)
	timing := schedule.Timing{Kind: schedule.TimingEveryNHours, IntervalHours: 1, TimeZone: "UTC"}
	value, _ := createPostgresSchedule(t, ctx, store, owner.ID, "", timing, schedule.MisfireRunOnce,
		[]schedule.NotificationEvent{schedule.NotifyFailed})
	firstCheck := time.Now().UTC().Add(-2 * time.Second)
	if _, err := store.pool.Exec(ctx, `UPDATE schedules SET next_check_at=$2 WHERE id=$1`, value.ID, firstCheck); err != nil {
		t.Fatal(err)
	}
	firstSchedule, err := store.GetSchedule(ctx, owner.ID, value.ID)
	if err != nil {
		t.Fatal(err)
	}
	firstOccurrence := schedule.Occurrence{Key: firstSchedule.NextOccurrenceKey, ScheduledAt: firstSchedule.NextRunAt,
		CheckAt: *firstSchedule.NextCheckAt, Status: schedule.RunQueued}
	firstNextOccurrence, err := schedule.NextOccurrence(timing, firstOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	firstRun, committed, err := store.CommitScheduleOccurrence(ctx, app.ScheduleOccurrenceCommit{
		ScheduleID: value.ID, OwnerID: owner.ID, ExpectedVersion: firstSchedule.Version, ExpectedEpoch: firstSchedule.ExecutionEpoch,
		Occurrence: firstOccurrence, NextOccurrence: &firstNextOccurrence, NotificationEvents: value.NotificationEvents,
	})
	if err != nil || !committed || firstRun.TaskID == nil {
		t.Fatalf("commit first occurrence = %#v committed=%t err=%v", firstRun, committed, err)
	}

	secondNextOccurrence, err := schedule.NextOccurrence(timing, firstNextOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET status='completed',lease_owner='',lease_expires_at=NULL,finished_at=clock_timestamp()
WHERE id=$1`, *firstRun.TaskID); err != nil {
		t.Fatalf("complete first scheduled Task fixture: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE schedule_runs SET status='completed',finished_at=clock_timestamp() WHERE id=$1`, firstRun.ID); err != nil {
		t.Fatalf("complete first scheduled run fixture: %v", err)
	}
	secondCheck := time.Now().UTC().Add(-2 * time.Second)
	if _, err := store.pool.Exec(ctx, `UPDATE schedules SET next_occurrence_key=$2,next_run_at=$3,next_check_at=$4 WHERE id=$1`,
		value.ID, firstNextOccurrence.Key, firstNextOccurrence.ScheduledAt, secondCheck); err != nil {
		t.Fatal(err)
	}
	secondSchedule, err := store.GetSchedule(ctx, owner.ID, value.ID)
	if err != nil {
		t.Fatal(err)
	}
	secondOccurrence := schedule.Occurrence{Key: secondSchedule.NextOccurrenceKey, ScheduledAt: secondSchedule.NextRunAt,
		CheckAt: *secondSchedule.NextCheckAt, Status: schedule.RunQueued}
	secondRun, committed, err := store.CommitScheduleOccurrence(ctx, app.ScheduleOccurrenceCommit{
		ScheduleID: value.ID, OwnerID: owner.ID, ExpectedVersion: secondSchedule.Version, ExpectedEpoch: secondSchedule.ExecutionEpoch,
		Occurrence: secondOccurrence, NextOccurrence: &secondNextOccurrence, NotificationEvents: value.NotificationEvents,
	})
	if err != nil || !committed || secondRun.TaskID == nil {
		t.Fatalf("commit second occurrence = %#v committed=%t err=%v", secondRun, committed, err)
	}
	if *firstRun.TaskID == *secondRun.TaskID || firstRun.ID == secondRun.ID {
		t.Fatalf("repeated occurrences reused identity: first=%#v second=%#v", firstRun, secondRun)
	}
	requireTaskBudgetScope(t, store, *firstRun.TaskID, value.Budget, value.ID, firstRun.ID, value.Version)
	requireTaskBudgetScope(t, store, *secondRun.TaskID, value.Budget, value.ID, secondRun.ID, value.Version)
}
