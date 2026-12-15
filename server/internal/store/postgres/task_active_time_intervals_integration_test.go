package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func startActiveIntervalTestTask(t *testing.T, ctx context.Context, store *Store, ownerID, hostID, key string) task.Task {
	t.Helper()
	submission := newTestTaskSubmission(t, ownerID, hostID, key, "record active interval")
	submission.Task.ExecutionLocation = "server"
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task %s: %v", key, err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "active-interval-"+key, time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim Task %s = %#v, found=%t, err=%v", key, claimed, found, err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		t.Fatalf("mark Task %s active attempt: %v", key, err)
	}
	return claimed
}

func bindTaskToActiveIntervalWorkItem(t *testing.T, ctx context.Context, store *Store, value task.Task,
	projectID, workItemID string, boundAt time.Time) {
	t.Helper()
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_budget_work_item_bindings (
task_id,owner_id,project_id,work_item_id,bound_at,baseline_active_seconds,baseline_tool_calls,baseline_model_tokens
) VALUES ($1,$2,$3,$4,$5,0,0,0)`, value.ID, value.OwnerID, projectID, workItemID, boundAt); err != nil {
		t.Fatalf("bind Task %s to work item: %v", value.ID, err)
	}
}

func setActiveIntervalTestRange(t *testing.T, ctx context.Context, store *Store, value task.Task,
	startedAt, endedAt time.Time) {
	t.Helper()
	tag, err := store.pool.Exec(ctx, `UPDATE task_active_time_intervals SET started_at=$3,ended_at=$4,updated_at=clock_timestamp()
WHERE task_id=$1 AND lease_version=$2 AND attempt_id='lease:'||$2::text`,
		value.ID, value.Lease.Version, startedAt, endedAt)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("set Task %s interval = rows:%d err:%v", value.ID, tag.RowsAffected(), err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET usage_active_seconds=600 WHERE id=$1`, value.ID); err != nil {
		t.Fatalf("set Task %s active-time usage: %v", value.ID, err)
	}
}

func TestPostgresTaskActiveIntervalWorkItemUnionCountsOverlapOnceAndSerialTimeTwice(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)

	overlapProjectID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	overlapWorkItemID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	serialWorkItemID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	parallelFirst := startActiveIntervalTestTask(t, ctx, store, owner.ID, hostValue.ID, "active-union-overlap-a")
	parallelSecond := startActiveIntervalTestTask(t, ctx, store, owner.ID, hostValue.ID, "active-union-overlap-b")
	serialFirst := startActiveIntervalTestTask(t, ctx, store, owner.ID, hostValue.ID, "active-union-serial-a")
	serialSecond := startActiveIntervalTestTask(t, ctx, store, owner.ID, hostValue.ID, "active-union-serial-b")

	start := time.Now().UTC().Truncate(time.Second).Add(-30 * time.Minute)
	minute10 := start.Add(10 * time.Minute)
	minute20 := start.Add(20 * time.Minute)
	for _, value := range []task.Task{parallelFirst, parallelSecond} {
		bindTaskToActiveIntervalWorkItem(t, ctx, store, value, overlapProjectID, overlapWorkItemID, start.Add(-time.Minute))
		setActiveIntervalTestRange(t, ctx, store, value, start, minute10)
	}
	bindTaskToActiveIntervalWorkItem(t, ctx, store, serialFirst, overlapProjectID, serialWorkItemID, start.Add(-time.Minute))
	bindTaskToActiveIntervalWorkItem(t, ctx, store, serialSecond, overlapProjectID, serialWorkItemID, start.Add(-time.Minute))
	setActiveIntervalTestRange(t, ctx, store, serialFirst, start, minute10)
	setActiveIntervalTestRange(t, ctx, store, serialSecond, minute10, minute20)

	overlapSeconds, err := store.WorkItemTaskActiveSeconds(ctx, overlapProjectID, overlapWorkItemID)
	if err != nil || overlapSeconds != 600 {
		t.Fatalf("overlapping Task interval union = %d seconds, err=%v; want 600", overlapSeconds, err)
	}
	serialSeconds, err := store.WorkItemTaskActiveSeconds(ctx, overlapProjectID, serialWorkItemID)
	if err != nil || serialSeconds != 1200 {
		t.Fatalf("serial Task interval union = %d seconds, err=%v; want 1200", serialSeconds, err)
	}
	for _, value := range []task.Task{parallelFirst, parallelSecond, serialFirst, serialSecond} {
		var usage int64
		if err := store.pool.QueryRow(ctx, `SELECT usage_active_seconds FROM tasks WHERE id=$1`, value.ID).Scan(&usage); err != nil || usage != 600 {
			t.Fatalf("Task %s own active-time usage = %d, err=%v; want 600 independently of work-item union", value.ID, usage, err)
		}
	}
}

func TestPostgresTaskActiveIntervalExpiredLeaseAndReplayDoNotDuplicateFacts(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	value := startActiveIntervalTestTask(t, ctx, store, owner.ID, hostValue.ID, "active-interval-expired-replay")
	if err := store.MarkTaskActiveAttemptStarted(ctx, value); err != nil {
		t.Fatalf("replay active attempt start: %v", err)
	}
	projectID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	workItemID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	expiredAt := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Minute)
	startedAt := expiredAt.Add(-10 * time.Minute)
	bindTaskToActiveIntervalWorkItem(t, ctx, store, value, projectID, workItemID, startedAt.Add(-time.Minute))
	if _, err := store.pool.Exec(ctx, `UPDATE task_active_time_intervals SET started_at=$3,ended_at=NULL
WHERE task_id=$1 AND lease_version=$2 AND attempt_id='lease:'||$2::text`, value.ID, value.Lease.Version, startedAt); err != nil {
		t.Fatalf("set prior attempt start: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET active_time_attempt_started_at=$2,active_time_accounted_until=$2,
lease_expires_at=$3,runtime_lease_safe_after=$3 WHERE id=$1`, value.ID, startedAt, expiredAt); err != nil {
		t.Fatalf("expire Task lease: %v", err)
	}

	resumed, found, err := store.ClaimNextTask(ctx, "active-interval-recovery-worker", time.Minute)
	if err != nil || !found || resumed.ID != value.ID || resumed.Lease.Version != value.Lease.Version+1 || resumed.Usage.ActiveSeconds != 600 {
		t.Fatalf("recover expired attempt = %#v, found=%t, err=%v; want one settled 600-second attempt", resumed, found, err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, value); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("stale attempt replay error = %v; want stale lease conflict", err)
	}
	var attempts int
	var storedStart, storedEnd time.Time
	if err := store.pool.QueryRow(ctx, `SELECT count(*),min(started_at),max(ended_at) FROM task_active_time_intervals WHERE task_id=$1`, value.ID).
		Scan(&attempts, &storedStart, &storedEnd); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || !storedStart.Equal(startedAt) || !storedEnd.Equal(expiredAt) {
		t.Fatalf("expired attempt facts = count:%d interval:%s..%s; want one interval ending at old lease expiry %s", attempts,
			storedStart, storedEnd, expiredAt)
	}
	seconds, err := store.WorkItemTaskActiveSeconds(ctx, projectID, workItemID)
	if err != nil || seconds != 600 {
		t.Fatalf("expired work-item active interval union = %d seconds, err=%v; want 600", seconds, err)
	}
}

func TestPostgresTaskActiveTimeCommitPreservesUsageBeyondCurrentAllocation(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "active-interval-over-budget-fact", "preserve active-time overage")
	submission.Task.ExecutionLocation = "server"
	submission.Task.Budget.ActiveSeconds = 10
	submission.Task.Budget.ToolCalls = 1
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "active-interval-over-budget-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim Task = %#v, found=%t, err=%v", claimed, found, err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		t.Fatalf("mark Task attempt: %v", err)
	}
	var startedAt time.Time
	if err := store.pool.QueryRow(ctx, `WITH clock AS MATERIALIZED (SELECT clock_timestamp()-interval '15 seconds' AS started_at)
UPDATE tasks SET active_time_attempt_started_at=clock.started_at,active_time_accounted_until=clock.started_at,
lease_expires_at=clock.started_at+interval '1 minute',
runtime_lease_safe_after=GREATEST(COALESCE(runtime_lease_safe_after,'-infinity'::timestamptz),clock.started_at+interval '1 minute')
FROM clock WHERE id=$1 RETURNING active_time_attempt_started_at`, claimed.ID).Scan(&startedAt); err != nil {
		t.Fatalf("set simulated active time beyond allocation: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_active_time_intervals SET started_at=$2
WHERE task_id=$1 AND lease_version=$3 AND attempt_id='lease:'||$3::text`, claimed.ID, startedAt, claimed.Lease.Version); err != nil {
		t.Fatalf("align interval fact with Task active start: %v", err)
	}
	progress := taskProgressWaitingAtReason(claimed, "external_dependency")
	progress.Usage.ToolCalls = 2
	if _, err := store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("commit progress after active-time overage: %v", err)
	}
	stored, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || stored.Task.Usage.ActiveSeconds <= claimed.Budget.ActiveSeconds || stored.Task.Usage.ToolCalls != 2 {
		t.Fatalf("stored over-budget Task usage = active:%d tools:%d err=%v; expected actual values above allocations %d/1",
			stored.Task.Usage.ActiveSeconds, stored.Task.Usage.ToolCalls, err, claimed.Budget.ActiveSeconds)
	}
}

func TestPostgresTaskActiveIntervalClosesWithPauseAndReplayKeepsOneFact(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	claimed := startActiveIntervalTestTask(t, ctx, store, owner.ID, hostValue.ID, "active-interval-pause-replay")
	startedAt := time.Now().UTC().Add(-12 * time.Second)
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET active_time_attempt_started_at=$2,active_time_accounted_until=$2,
lease_expires_at=clock_timestamp()+interval '1 minute' WHERE id=$1`, claimed.ID, startedAt); err != nil {
		t.Fatalf("set active Task attempt start: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_active_time_intervals SET started_at=$2
WHERE task_id=$1 AND lease_version=$3 AND attempt_id='lease:'||$3::text`, claimed.ID, startedAt, claimed.Lease.Version); err != nil {
		t.Fatalf("align active interval start: %v", err)
	}
	requestID := mustID(t, domain.NewTaskActionID)
	record := taskActionIdempotency(owner.ID, task.ActionPause, "pause-active-interval-replay", claimed.ID,
		task.StatusRunning, requestID)
	paused, err := store.RequestTaskAction(ctx, record, claimed.ID, task.ActionPause, task.StatusRunning, nil, requestID)
	if err != nil || paused.Task.Status != task.StatusPausing {
		t.Fatalf("pause running Task = %#v, err=%v; want pausing", paused.Task, err)
	}
	var intervalCount int
	var firstEnd time.Time
	if err := store.pool.QueryRow(ctx, `SELECT count(*),max(ended_at) FROM task_active_time_intervals WHERE task_id=$1`, claimed.ID).
		Scan(&intervalCount, &firstEnd); err != nil {
		t.Fatal(err)
	}
	if intervalCount != 1 || !firstEnd.After(startedAt) {
		t.Fatalf("paused Task activity facts = count:%d ended:%s; want one closed interval after %s", intervalCount, firstEnd, startedAt)
	}
	replayed, err := store.RequestTaskAction(ctx, record, claimed.ID, task.ActionPause, task.StatusRunning, nil, requestID)
	if err != nil || replayed.Task.Status != task.StatusPausing {
		t.Fatalf("replay Task pause = %#v, err=%v; want original pausing result", replayed.Task, err)
	}
	var replayCount int
	var replayEnd time.Time
	if err := store.pool.QueryRow(ctx, `SELECT count(*),max(ended_at) FROM task_active_time_intervals WHERE task_id=$1`, claimed.ID).
		Scan(&replayCount, &replayEnd); err != nil {
		t.Fatal(err)
	}
	if replayCount != 1 || !replayEnd.Equal(firstEnd) {
		t.Fatalf("replayed pause activity facts = count:%d ended:%s; want unchanged single interval ending %s", replayCount, replayEnd, firstEnd)
	}
}

func TestPostgresTaskActiveIntervalMigrationRefusesLossyRollback(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	value := startActiveIntervalTestTask(t, ctx, store, owner.ID, hostValue.ID, "active-interval-rollback-guard")

	provider, closeProvider, err := newMigrationProvider(store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 318); err == nil || !strings.Contains(err.Error(), "cannot roll back persisted Task active-time interval facts") {
		t.Fatalf("migration downgrade with active-time facts = %v; want data protection rejection", err)
	}
	var intervalCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_active_time_intervals WHERE task_id=$1`, value.ID).Scan(&intervalCount); err != nil {
		t.Fatalf("verify interval facts survived rejected rollback: %v", err)
	}
	if intervalCount != 1 {
		t.Fatalf("interval fact count after rejected rollback = %d; want 1", intervalCount)
	}
}
