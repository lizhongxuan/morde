package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func TestPostgresScheduleBudgetProtectionPersistsAcrossOccurrencesAndRecoversAfterWindow(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	anchor := time.Now().UTC().Add(-5 * time.Hour).Truncate(time.Second)
	initial := task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 100}
	protection := schedule.BudgetProtection{CalibrationVersion: "test-only-calibration", WindowSeconds: 3600,
		MaxActiveSeconds: 600, MaxToolCalls: 20, MaxModelTokens: 600}
	value, firstOccurrence := createBudgetProtectedSchedule(t, ctx, store, owner.ID, anchor, initial, protection)
	if value.BudgetPolicyVersion != schedule.BudgetPolicyAutoRenew || value.BudgetProtection == nil {
		t.Fatalf("schedule policy snapshot = %q/%#v", value.BudgetPolicyVersion, value.BudgetProtection)
	}

	secondOccurrence, err := schedule.NextOccurrence(value.Timing, firstOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	firstCommit := scheduleBudgetOccurrenceCommit(value, firstOccurrence, &secondOccurrence)
	firstRun, committed, err := store.CommitScheduleOccurrence(ctx, firstCommit)
	if err != nil || !committed || firstRun.Status != schedule.RunQueued || firstRun.TaskID == nil {
		t.Fatalf("first protected occurrence = %#v committed=%t err=%v", firstRun, committed, err)
	}
	assertScheduleBudgetRunSnapshot(t, ctx, store, firstRun.ID, protection)
	var contractVersion int16
	var taskPolicy string
	if err := store.pool.QueryRow(ctx, `SELECT contract_version,policy_version FROM task_budget_scopes WHERE task_id=$1`, *firstRun.TaskID).
		Scan(&contractVersion, &taskPolicy); err != nil || contractVersion != 1 || taskPolicy != string(schedule.BudgetPolicyAutoRenew) {
		t.Fatalf("scheduled Task budget contract=%d/%q err=%v", contractVersion, taskPolicy, err)
	}

	settledAt := time.Now().UTC()
	completeScheduleBudgetTask(t, ctx, store, *firstRun.TaskID, 550, 0, settledAt)
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, owner.ID, *firstRun.TaskID,
		"schedule-budget-actual-001", "settled", 550, 550, 0, &settledAt); err != nil {
		t.Fatal(err)
	}
	thirdOccurrence, err := schedule.NextOccurrence(value.Timing, secondOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	secondCommit := scheduleBudgetOccurrenceCommit(value, secondOccurrence, &thirdOccurrence)

	// Two workers racing at the protection boundary must persist one skip and
	// never create a Task that consumes a fresh per-occurrence allowance.
	start := make(chan struct{})
	type outcome struct {
		run       schedule.Run
		committed bool
		err       error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			run, committed, err := store.CommitScheduleOccurrence(ctx, secondCommit)
			results <- outcome{run: run, committed: committed, err: err}
		}()
	}
	close(start)
	var skipped schedule.Run
	committedCount := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("concurrent protected occurrence: %v", result.err)
		}
		if result.committed {
			committedCount++
			skipped = result.run
		}
	}
	if committedCount != 1 || skipped.Status != schedule.RunSkipped || skipped.SkipReason == nil ||
		*skipped.SkipReason != schedule.SkipBudgetProtection || skipped.TaskID != nil {
		t.Fatalf("cross-run budget boundary = committed:%d run:%#v", committedCount, skipped)
	}
	var runCount, taskCount int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM schedule_runs WHERE schedule_id=$1),
(SELECT count(*) FROM task_budget_scopes WHERE schedule_id=$1)`, value.ID).Scan(&runCount, &taskCount); err != nil || runCount != 2 || taskCount != 1 {
		t.Fatalf("cross-run usage reset or duplicate dispatch: runs=%d Tasks=%d err=%v", runCount, taskCount, err)
	}
	if _, committed, err := store.CommitScheduleOccurrence(ctx, secondCommit); err != nil || committed {
		t.Fatalf("stale occurrence replay committed=%t err=%v", committed, err)
	}

	// Settled usage older than the configured window releases only its window
	// occupancy; the same unchanged plan can then create the next occurrence.
	oldSettlement := time.Now().UTC().Add(-2 * time.Hour)
	if _, err := store.pool.Exec(ctx, `UPDATE model_call_ledger SET settled_at=$2
WHERE task_id=$1 AND call_id='schedule-budget-actual-001'`, *firstRun.TaskID, oldSettlement); err != nil {
		t.Fatalf("age settled model usage beyond the protection window: %v", err)
	}
	fourthOccurrence, err := schedule.NextOccurrence(value.Timing, thirdOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	thirdCommit := scheduleBudgetOccurrenceCommit(value, thirdOccurrence, &fourthOccurrence)
	thirdRun, committed, err := store.CommitScheduleOccurrence(ctx, thirdCommit)
	if err != nil || !committed || thirdRun.Status != schedule.RunQueued || thirdRun.TaskID == nil {
		t.Fatalf("occurrence after window recovery = %#v committed=%t err=%v", thirdRun, committed, err)
	}
	assertScheduleBudgetRunSnapshot(t, ctx, store, thirdRun.ID, protection)

	// A schedule-linked unknown tool outcome blocks the next run even after its
	// timestamp falls outside the window. It remains occupied until reconciled.
	completeScheduleBudgetTask(t, ctx, store, *thirdRun.TaskID, 0, 0, time.Now().UTC())
	insertScheduleBudgetToolUsage(t, ctx, store, owner.ID, *firstRun.TaskID,
		"schedule-budget-unknown-001", "unknown", time.Now().UTC().Add(-2*time.Hour))
	if err := checkScheduleBudgetReservation(ctx, store, value.ID, "", initial, time.Now().UTC()); !errors.Is(err, errScheduleBudgetUsageUnknown) {
		t.Fatalf("unknown schedule usage error = %v; want fail-closed usage unknown", err)
	}
	fifthOccurrence, err := schedule.NextOccurrence(value.Timing, fourthOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	fourthCommit := scheduleBudgetOccurrenceCommit(value, fourthOccurrence, &fifthOccurrence)
	fourthRun, committed, err := store.CommitScheduleOccurrence(ctx, fourthCommit)
	if err != nil || !committed || fourthRun.Status != schedule.RunSkipped || fourthRun.SkipReason == nil ||
		*fourthRun.SkipReason != schedule.SkipBudgetProtection || fourthRun.TaskID != nil {
		t.Fatalf("unknown usage did not block schedule occurrence: %#v committed=%t err=%v", fourthRun, committed, err)
	}
	assertScheduleBudgetRunSnapshot(t, ctx, store, fourthRun.ID, protection)

	provider, closeProvider, err := newMigrationProvider(store.pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 321); err == nil || !strings.Contains(err.Error(), "cannot roll back schedule budget protection facts") {
		closeProvider()
		t.Fatalf("migration Down with schedule protection facts = %v; want data guard", err)
	}
	closeProvider()
}

func TestPostgresScheduleBudgetProtectionReservationCountsKnownInFlightAndRejectsUnknown(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	anchor := time.Now().UTC().Add(-5 * time.Hour).Truncate(time.Second)
	initial := task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 100}
	protection := schedule.BudgetProtection{CalibrationVersion: "test-only-calibration", WindowSeconds: 3600,
		MaxActiveSeconds: 600, MaxToolCalls: 20, MaxModelTokens: 600}
	value, occurrence := createBudgetProtectedSchedule(t, ctx, store, owner.ID, anchor, initial, protection)
	next, err := schedule.NextOccurrence(value.Timing, occurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	run, committed, err := store.CommitScheduleOccurrence(ctx, scheduleBudgetOccurrenceCommit(value, occurrence, &next))
	if err != nil || !committed || run.TaskID == nil {
		t.Fatalf("create reservation fixture Task: run=%#v committed=%t err=%v", run, committed, err)
	}
	taskID := *run.TaskID
	now := time.Now().UTC()
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET status='running',lease_owner='budget-worker',lease_version=1,
lease_expires_at=$2,usage_active_seconds=20,usage_tool_calls=0,usage_model_tokens=450,updated_at=$3 WHERE id=$1`,
		taskID, now.Add(5*time.Minute), now); err != nil {
		t.Fatalf("prepare active scheduled Task: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_active_time_intervals(task_id,owner_id,lease_version,attempt_id,started_at)
VALUES ($1,$2,1,'lease:1',$3)`, taskID, owner.ID, now.Add(-20*time.Second)); err != nil {
		t.Fatalf("insert active scheduled Task interval: %v", err)
	}
	settledAt := now
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, owner.ID, taskID, "schedule-budget-known-actual", "settled", 450, 450, 0, &settledAt); err != nil {
		t.Fatal(err)
	}
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, owner.ID, taskID, "schedule-budget-known-pending", "dispatched", 51, 0, 0, &now); err != nil {
		t.Fatal(err)
	}
	insertScheduleBudgetToolUsage(t, ctx, store, owner.ID, taskID, "schedule-budget-reserved-tool", "reserved", now)
	if err := checkScheduleBudgetReservation(ctx, store, value.ID, taskID,
		task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 550}, now); err != nil {
		t.Fatalf("reservation exactly within the schedule window was rejected: %v", err)
	}
	if err := checkScheduleBudgetReservation(ctx, store, value.ID, taskID,
		task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 650}, now); !errors.Is(err, errScheduleBudgetProtectionExceeded) {
		t.Fatalf("reservation above the schedule window = %v; want protection exhausted", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_active_time_intervals SET ended_at=$2,updated_at=$2 WHERE task_id=$1`, taskID, now); err != nil {
		t.Fatalf("close active scheduled Task interval: %v", err)
	}
	completeScheduleBudgetTask(t, ctx, store, taskID, 450, 0, now)
	if err := checkScheduleBudgetReservation(ctx, store, value.ID, "", initial, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("known dispatched and reserved usage after window was treated as unknown or released: %v", err)
	}
}

func TestPostgresScheduleBudgetProtectionRejectsNullModelProjectionWithoutUnknownLedger(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	anchor := time.Now().UTC().Add(-5 * time.Hour).Truncate(time.Second)
	initial := task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 100}
	protection := schedule.BudgetProtection{CalibrationVersion: "test-only-calibration", WindowSeconds: 3600,
		MaxActiveSeconds: 600, MaxToolCalls: 20, MaxModelTokens: 600}
	value, firstOccurrence := createBudgetProtectedSchedule(t, ctx, store, owner.ID, anchor, initial, protection)
	secondOccurrence, err := schedule.NextOccurrence(value.Timing, firstOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	firstRun, committed, err := store.CommitScheduleOccurrence(ctx,
		scheduleBudgetOccurrenceCommit(value, firstOccurrence, &secondOccurrence))
	if err != nil || !committed || firstRun.TaskID == nil {
		t.Fatalf("first protected occurrence = %#v committed=%t err=%v", firstRun, committed, err)
	}
	completeScheduleBudgetTask(t, ctx, store, *firstRun.TaskID, 0, 0, time.Now().UTC())
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET usage_model_tokens=NULL WHERE id=$1`, *firstRun.TaskID); err != nil {
		t.Fatalf("set unreconciled nullable model projection: %v", err)
	}
	var ledgerCalls int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM model_call_ledger WHERE task_id=$1`, *firstRun.TaskID).Scan(&ledgerCalls); err != nil || ledgerCalls != 0 {
		t.Fatalf("model ledger fixture count=%d err=%v; want no ledger rows", ledgerCalls, err)
	}
	if err := checkScheduleBudgetReservation(ctx, store, value.ID, "", initial, time.Now().UTC()); !errors.Is(err, errScheduleBudgetUsageUnknown) {
		t.Fatalf("NULL model projection without unknown ledger = %v; want fail-closed usage unknown", err)
	}
	thirdOccurrence, err := schedule.NextOccurrence(value.Timing, secondOccurrence.Key)
	if err != nil {
		t.Fatal(err)
	}
	secondRun, committed, err := store.CommitScheduleOccurrence(ctx,
		scheduleBudgetOccurrenceCommit(value, secondOccurrence, &thirdOccurrence))
	if err != nil || !committed || secondRun.Status != schedule.RunSkipped || secondRun.SkipReason == nil ||
		*secondRun.SkipReason != schedule.SkipBudgetProtection || secondRun.TaskID != nil {
		t.Fatalf("NULL model projection did not block occurrence: %#v committed=%t err=%v", secondRun, committed, err)
	}
}

func TestPostgresScheduleBudgetProtectionAllowsContinuingTaskAfterScheduleStops(t *testing.T) {
	t.Run("one-time schedule completed", func(t *testing.T) {
		store, _ := newTemporaryStore(t)
		ctx := context.Background()
		owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
		scheduledAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
		timing := schedule.Timing{Kind: schedule.TimingOnce, RunAt: scheduledAt.Format(time.RFC3339), TimeZone: "UTC"}
		value, _ := createPostgresSchedule(t, ctx, store, owner.ID, "", timing, schedule.MisfireRunOnce,
			[]schedule.NotificationEvent{schedule.NotifyCompleted, schedule.NotifyFailed})
		protection := schedule.BudgetProtection{CalibrationVersion: "test-only-calibration", WindowSeconds: 3600,
			MaxActiveSeconds: 600, MaxToolCalls: 20, MaxModelTokens: 600}
		initial := task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 100}
		if _, err := store.pool.Exec(ctx, `UPDATE schedules SET budget_active_seconds=$2,budget_tool_calls=$3,budget_model_tokens=$4,
budget_policy_version=$5,budget_protection_calibration_version=$6,budget_protection_window_seconds=$7,
budget_protection_max_active_seconds=$8,budget_protection_max_tool_calls=$9,budget_protection_max_model_tokens=$10
WHERE id=$1`, value.ID, initial.ActiveSeconds, initial.ToolCalls, initial.ModelTokens, string(schedule.BudgetPolicyAutoRenew),
			protection.CalibrationVersion, protection.WindowSeconds, protection.MaxActiveSeconds, protection.MaxToolCalls, protection.MaxModelTokens); err != nil {
			t.Fatalf("install test-only one-time protection: %v", err)
		}
		value, err := store.GetSchedule(ctx, owner.ID, value.ID)
		if err != nil {
			t.Fatal(err)
		}
		occurrence := schedule.Occurrence{Key: value.NextOccurrenceKey, ScheduledAt: value.NextRunAt,
			CheckAt: *value.NextCheckAt, Status: schedule.RunQueued}
		run, committed, err := store.CommitScheduleOccurrence(ctx, scheduleBudgetOccurrenceCommit(value, occurrence, nil))
		if err != nil || !committed || run.TaskID == nil {
			t.Fatalf("complete one-time schedule with active Task: run=%#v committed=%t err=%v", run, committed, err)
		}
		var scheduleStatus string
		if err := store.pool.QueryRow(ctx, `SELECT status FROM schedules WHERE id=$1`, value.ID).Scan(&scheduleStatus); err != nil ||
			scheduleStatus != string(schedule.StatusCompleted) {
			t.Fatalf("one-time schedule status=%q err=%v", scheduleStatus, err)
		}
		startScheduleBudgetTask(t, ctx, store, *run.TaskID)
		if err := checkScheduleBudgetReservation(ctx, store, value.ID, *run.TaskID, initial, time.Now().UTC()); err != nil {
			t.Fatalf("completed schedule blocked its still-running Task renewal: %v", err)
		}
	})

	t.Run("disabled with current run continued", func(t *testing.T) {
		store, _ := newTemporaryStore(t)
		ctx := context.Background()
		owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
		anchor := time.Now().UTC().Add(-5 * time.Hour).Truncate(time.Second)
		value, occurrence := createBudgetProtectedSchedule(t, ctx, store, owner.ID, anchor,
			task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 100},
			schedule.BudgetProtection{CalibrationVersion: "test-only-calibration", WindowSeconds: 3600,
				MaxActiveSeconds: 600, MaxToolCalls: 20, MaxModelTokens: 600})
		next, err := schedule.NextOccurrence(value.Timing, occurrence.Key)
		if err != nil {
			t.Fatal(err)
		}
		run, committed, err := store.CommitScheduleOccurrence(ctx, scheduleBudgetOccurrenceCommit(value, occurrence, &next))
		if err != nil || !committed || run.TaskID == nil {
			t.Fatalf("create recurring schedule Task: run=%#v committed=%t err=%v", run, committed, err)
		}
		startScheduleBudgetTask(t, ctx, store, *run.TaskID)
		if _, err := store.SetScheduleStatus(ctx, scheduleActionIdempotency(owner.ID, value.ID, "disable-continue"),
			value.ID, schedule.StatusDisabled, value.Version, value.Authorization, ""); err != nil {
			t.Fatalf("disable future occurrences while keeping the current run: %v", err)
		}
		if err := checkScheduleBudgetReservation(ctx, store, value.ID, *run.TaskID, value.Budget, time.Now().UTC()); err != nil {
			t.Fatalf("disabled schedule blocked its explicitly continued Task renewal: %v", err)
		}
	})
}

func startScheduleBudgetTask(t *testing.T, ctx context.Context, store *Store, taskID string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET status='running',lease_owner='schedule-budget-worker',lease_version=1,
lease_expires_at=$2,updated_at=$3 WHERE id=$1`, taskID, now.Add(5*time.Minute), now); err != nil {
		t.Fatalf("start scheduled Task %s: %v", taskID, err)
	}
}

func TestPostgresLegacyScheduleKeepsFixedBudgetContract(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	scheduledAt := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second)
	timing := schedule.Timing{Kind: schedule.TimingOnce, RunAt: scheduledAt.Format(time.RFC3339), TimeZone: "UTC"}
	value, _ := createPostgresSchedule(t, ctx, store, owner.ID, "", timing, schedule.MisfireRunOnce,
		[]schedule.NotificationEvent{schedule.NotifyCompleted})
	if value.BudgetPolicyVersion != schedule.BudgetPolicyLegacyFixed || value.BudgetProtection != nil {
		t.Fatalf("new legacy schedule contract = %q/%#v", value.BudgetPolicyVersion, value.BudgetProtection)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE schedules SET budget_policy_version=$2,budget_protection_calibration_version='partial'
WHERE id=$1`, value.ID, string(schedule.BudgetPolicyAutoRenew)); err == nil {
		t.Fatal("schedule CHECK accepted a partial budget-protection snapshot with NULL limits")
	}
	occurrence := schedule.Occurrence{Key: value.NextOccurrenceKey, ScheduledAt: value.NextRunAt,
		CheckAt: *value.NextCheckAt, Status: schedule.RunQueued}
	run, committed, err := store.CommitScheduleOccurrence(ctx, scheduleBudgetOccurrenceCommit(value, occurrence, nil))
	if err != nil || !committed || run.TaskID == nil || run.Status != schedule.RunQueued {
		t.Fatalf("legacy occurrence = %#v committed=%t err=%v", run, committed, err)
	}
	var policy string
	var calibration *string
	if err := store.pool.QueryRow(ctx, `SELECT budget_policy_version,budget_protection_calibration_version FROM schedule_runs WHERE id=$1`, run.ID).
		Scan(&policy, &calibration); err != nil || policy != string(schedule.BudgetPolicyLegacyFixed) || calibration != nil {
		t.Fatalf("legacy occurrence snapshot=%q/%v err=%v", policy, calibration, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE schedule_runs SET budget_policy_version=$2,budget_protection_calibration_version='partial'
WHERE id=$1`, run.ID, string(schedule.BudgetPolicyAutoRenew)); err == nil {
		t.Fatal("schedule run CHECK accepted a partial budget-protection snapshot with NULL limits")
	}
	if err := checkScheduleBudgetReservation(ctx, store, value.ID, "", value.Budget, time.Now().UTC()); !errors.Is(err, errScheduleBudgetProtectionUnavailable) {
		t.Fatalf("legacy schedule unexpectedly enabled a new protection policy: %v", err)
	}
}

func createBudgetProtectedSchedule(t *testing.T, ctx context.Context, store *Store, ownerID string, anchor time.Time,
	initial task.Budget, protection schedule.BudgetProtection) (schedule.Schedule, schedule.Occurrence) {
	t.Helper()
	timing := schedule.Timing{Kind: schedule.TimingEveryNHours, IntervalHours: 1, TimeZone: "UTC", AnchorAt: anchor.Format(time.RFC3339)}
	value, _ := createPostgresSchedule(t, ctx, store, ownerID, "", timing, schedule.MisfireRunOnce,
		[]schedule.NotificationEvent{schedule.NotifyCompleted, schedule.NotifyFailed})
	_, err := store.pool.Exec(ctx, `UPDATE schedules SET budget_active_seconds=$2,budget_tool_calls=$3,budget_model_tokens=$4,
budget_policy_version=$5,budget_protection_calibration_version=$6,budget_protection_window_seconds=$7,
budget_protection_max_active_seconds=$8,budget_protection_max_tool_calls=$9,budget_protection_max_model_tokens=$10
WHERE id=$1`, value.ID, initial.ActiveSeconds, initial.ToolCalls, initial.ModelTokens, string(schedule.BudgetPolicyAutoRenew),
		protection.CalibrationVersion, protection.WindowSeconds, protection.MaxActiveSeconds, protection.MaxToolCalls, protection.MaxModelTokens)
	if err != nil {
		t.Fatalf("install test-only calibrated schedule protection: %v", err)
	}
	anchor = anchor.UTC()
	occurrence := schedule.Occurrence{Key: "every_n_hours:" + anchor.Format(time.RFC3339Nano), ScheduledAt: &anchor,
		CheckAt: anchor, Status: schedule.RunQueued}
	if _, err := schedule.NextOccurrence(timing, occurrence.Key); err != nil {
		t.Fatalf("create recurrence key: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE schedules SET next_occurrence_key=$2,next_run_at=$3,next_check_at=$3 WHERE id=$1`,
		value.ID, occurrence.Key, anchor); err != nil {
		t.Fatalf("make protected test schedule immediately due: %v", err)
	}
	value, err = store.GetSchedule(ctx, ownerID, value.ID)
	if err != nil {
		t.Fatalf("reload protected test schedule: %v", err)
	}
	return value, occurrence
}

func scheduleBudgetOccurrenceCommit(value schedule.Schedule, occurrence schedule.Occurrence, next *schedule.Occurrence) app.ScheduleOccurrenceCommit {
	return app.ScheduleOccurrenceCommit{ScheduleID: value.ID, OwnerID: value.OwnerID, ExpectedVersion: value.Version,
		ExpectedEpoch: value.ExecutionEpoch, Occurrence: occurrence, NextOccurrence: next,
		NotificationEvents: value.NotificationEvents}
}

func completeScheduleBudgetTask(t *testing.T, ctx context.Context, store *Store, taskID string, modelTokens, toolCalls int64, updatedAt time.Time) {
	t.Helper()
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET status='completed',lease_owner='',lease_expires_at=NULL,
finished_at=clock_timestamp(),usage_model_tokens=$2,usage_tool_calls=$3,updated_at=$4 WHERE id=$1`,
		taskID, modelTokens, toolCalls, updatedAt); err != nil {
		t.Fatalf("complete schedule Task %s: %v", taskID, err)
	}
}

func insertScheduleBudgetToolUsage(t *testing.T, ctx context.Context, store *Store, ownerID, taskID, operationKey, state string, at time.Time) {
	t.Helper()
	digest := sha256.Sum256([]byte(operationKey))
	_, err := store.pool.Exec(ctx, `INSERT INTO task_agent_tool_call_usage
(task_id,owner_id,initiator_id,operation_key,request_digest,task_revision,agent_session_id,work_chain_id,state,evidence,
created_at,updated_at,dispatched_at,settled_at,unknown_at)
VALUES ($1,$2,$2,$3,$4,1,'schedule-budget-test','task:'||$1,$5,$6,$7::timestamptz,$7::timestamptz,
CASE WHEN $5 IN ('dispatched','settled','unknown') THEN $7::timestamptz ELSE NULL END,
CASE WHEN $5='settled' THEN $7::timestamptz ELSE NULL END,CASE WHEN $5='unknown' THEN $7::timestamptz ELSE NULL END)`,
		taskID, ownerID, operationKey, digest[:], state, "fixture_evidence", at)
	if err != nil {
		t.Fatalf("insert schedule tool usage %s: %v", operationKey, err)
	}
}

func checkScheduleBudgetReservation(ctx context.Context, store *Store, scheduleID, taskID string, proposed task.Budget, now time.Time) error {
	return store.WithTx(ctx, func(tx pgx.Tx) error {
		var lockedID string
		if err := tx.QueryRow(ctx, `SELECT id FROM schedules WHERE id=$1 FOR UPDATE`, scheduleID).Scan(&lockedID); err != nil {
			return fmt.Errorf("lock schedule for budget helper test: %w", err)
		}
		return checkScheduleBudgetReservationInTx(ctx, tx, scheduleID, taskID, proposed, now)
	})
}

func assertScheduleBudgetRunSnapshot(t *testing.T, ctx context.Context, store *Store, runID string, want schedule.BudgetProtection) {
	t.Helper()
	var policy, calibration string
	var window, active, calls, tokens int64
	if err := store.pool.QueryRow(ctx, `SELECT budget_policy_version,budget_protection_calibration_version,
budget_protection_window_seconds,budget_protection_max_active_seconds,budget_protection_max_tool_calls,budget_protection_max_model_tokens
FROM schedule_runs WHERE id=$1`, runID).Scan(&policy, &calibration, &window, &active, &calls, &tokens); err != nil {
		t.Fatalf("read schedule-run protection snapshot: %v", err)
	}
	if policy != string(schedule.BudgetPolicyAutoRenew) || calibration != want.CalibrationVersion || window != want.WindowSeconds ||
		active != want.MaxActiveSeconds || calls != want.MaxToolCalls || tokens != want.MaxModelTokens {
		t.Fatalf("schedule-run policy snapshot=%s/%s/%d/%d/%d/%d, want v1/%s/%d/%d/%d/%d",
			policy, calibration, window, active, calls, tokens, want.CalibrationVersion, want.WindowSeconds,
			want.MaxActiveSeconds, want.MaxToolCalls, want.MaxModelTokens)
	}
}
