package postgres

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresTaskActiveTimeAccountingPersistsHeartbeatsAndReleasesWaitTime(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "active-time-heartbeats", "account active time")
	submission.Task.ExecutionLocation = "server"
	submission.Task.Budget.ActiveSeconds = 15
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "active-time-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID || claimed.ActiveTimeAccountedUntil == nil {
		t.Fatalf("claim Task = %#v, found=%t, err=%v", claimed, found, err)
	}
	if claimed.Usage.ActiveSeconds != 0 {
		t.Fatalf("active time on initial claim = %d, want 0", claimed.Usage.ActiveSeconds)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		t.Fatalf("mark initial active attempt started: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET active_time_accounted_until=clock_timestamp()-interval '3.25 seconds' WHERE id=$1`, claimed.ID); err != nil {
		t.Fatalf("set first heartbeat interval: %v", err)
	}
	renewed, err := store.RenewTaskLease(ctx, claimed.ID, claimed.Lease.Owner, claimed.Lease.Version, time.Minute)
	if err != nil || renewed.Usage.ActiveSeconds != 3 || renewed.ActiveTimeAccountedUntil == nil {
		t.Fatalf("first active-time heartbeat = %#v, err=%v; want 3 settled seconds with a fractional remainder", renewed, err)
	}
	if _, err := store.CommitTaskProgress(ctx, taskProgressWaitingAtReason(renewed, "external_dependency")); err != nil {
		t.Fatalf("commit Task wait: %v", err)
	}
	waiting, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || waiting.Task.Status != task.StatusWaitingUser || waiting.Task.WaitingReason != "external_dependency" ||
		waiting.Task.Usage.ActiveSeconds != 4 || waiting.Task.ActiveTimeAccountedUntil != nil {
		t.Fatalf("Task after active-time wait = %#v, err=%v; want one conservative rounded second and no active marker", waiting.Task, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET status='queued',waiting_reason='',updated_at=clock_timestamp()-interval '30 seconds' WHERE id=$1`, claimed.ID); err != nil {
		t.Fatalf("prepare queued Task resume: %v", err)
	}
	resumed, found, err := store.ClaimNextTask(ctx, "active-time-resume-worker", time.Minute)
	if err != nil || !found || resumed.ID != claimed.ID || resumed.Usage.ActiveSeconds != 4 || resumed.ActiveTimeAccountedUntil == nil {
		t.Fatalf("resume claim = %#v, found=%t, err=%v; want preserved 4 seconds", resumed, found, err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, resumed); err != nil {
		t.Fatalf("mark resumed active attempt started: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET active_time_accounted_until=clock_timestamp()-interval '2.25 seconds' WHERE id=$1`, resumed.ID); err != nil {
		t.Fatalf("set resumed execution interval: %v", err)
	}
	resumedHeartbeat, err := store.RenewTaskLease(ctx, resumed.ID, resumed.Lease.Owner, resumed.Lease.Version, time.Minute)
	if err != nil || resumedHeartbeat.Usage.ActiveSeconds != 6 {
		t.Fatalf("resumed execution heartbeat = %#v, err=%v; want 6 settled seconds with a fractional remainder", resumedHeartbeat, err)
	}
	if _, err := store.CommitTaskProgress(ctx, taskProgressWaitingAtReason(resumedHeartbeat, "external_dependency")); err != nil {
		t.Fatalf("commit post-resume wait: %v", err)
	}
	waiting, err = store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || waiting.Task.Usage.ActiveSeconds != 7 || waiting.Task.ActiveTimeAccountedUntil != nil {
		t.Fatalf("Task after resumed execution = %#v, err=%v; want 7 seconds and no active marker", waiting.Task, err)
	}
}

func TestSettleTaskActiveSecondsKeepsExactActiveSegmentsAcrossWaits(t *testing.T) {
	started := time.Unix(1_800_000_000, 0)
	firstWait := started.Add(4 * time.Second)
	usage := settleTaskActiveSeconds(0, 60, started, firstWait, false)
	if usage != 4 {
		t.Fatalf("usage after first active segment = %d, want 4", usage)
	}
	// The 30-second wait has no accounting marker and therefore contributes no
	// active time. The next running segment resumes from the persisted usage.
	resumedAt := firstWait.Add(30 * time.Second)
	usage = settleTaskActiveSeconds(usage, 60, resumedAt, resumedAt.Add(3*time.Second), false)
	if usage != 7 {
		t.Fatalf("usage after resumed active segment = %d, want 7", usage)
	}
	closed := settleTaskActiveSeconds(0, 60, started, started.Add(250*time.Millisecond), true)
	if closed != 1 {
		t.Fatalf("closed partial active segment = %d, want a conservative 1-second charge", closed)
	}
}

func TestPostgresTaskActiveTimeAccountingRoundsUpWhenClosingAnAttempt(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "active-time-rounding", "round active time")
	submission.Task.ExecutionLocation = "server"
	submission.Task.Budget.ActiveSeconds = 15
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "active-time-rounding-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim Task = %#v, found=%t, err=%v", claimed, found, err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		t.Fatalf("mark Task execution started: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET active_time_accounted_until=clock_timestamp()-interval '250 milliseconds' WHERE id=$1`, claimed.ID); err != nil {
		t.Fatalf("set partial active-time interval: %v", err)
	}
	if _, err := store.CommitTaskProgress(ctx, taskProgressWaitingAtReason(claimed, "external_dependency")); err != nil {
		t.Fatalf("close Task active-time interval: %v", err)
	}
	waiting, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || waiting.Task.Usage.ActiveSeconds != 1 || waiting.Task.ActiveTimeAccountedUntil != nil {
		t.Fatalf("Task after partial interval closed = %#v, err=%v; want one conservatively charged second", waiting.Task, err)
	}
}

func TestPostgresTaskActiveTimeAccountingParksResumedExhaustedTask(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "active-time-exhausted-resume", "resume an exhausted task")
	submission.Task.ExecutionLocation = "server"
	submission.Task.Budget.ActiveSeconds = 10
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET status='paused',waiting_reason='',usage_active_seconds=budget_active_seconds,
lease_owner='',lease_expires_at=NULL WHERE id=$1`, created.Task.ID); err != nil {
		t.Fatalf("prepare exhausted paused Task: %v", err)
	}
	resumeID := mustID(t, domain.NewTaskActionID)
	resumeRecord := taskActionIdempotency(owner.ID, task.ActionResume, "resume-exhausted-task", created.Task.ID, task.StatusPaused, resumeID)
	resumed, err := store.RequestTaskAction(ctx, resumeRecord, created.Task.ID, task.ActionResume, task.StatusPaused, nil, resumeID)
	if err != nil || resumed.Task.Status != task.StatusQueued {
		t.Fatalf("resume exhausted Task = %#v, err=%v", resumed, err)
	}
	if _, found, err := store.ClaimNextTask(ctx, "active-time-exhausted-worker", time.Minute); err != nil || found {
		t.Fatalf("claim exhausted Task = found %t, err %v; want a parked Task", found, err)
	}
	parked, err := store.GetTask(ctx, created.Task.ID, owner.ID)
	if err != nil || parked.Task.Status != task.StatusWaitingUser || parked.Task.WaitingReason != "active_time_budget" ||
		parked.Task.Usage.ActiveSeconds != 10 || parked.Task.ActiveTimeAccountedUntil != nil {
		t.Fatalf("resumed exhausted Task = %#v, err=%v; want active-time budget wait", parked.Task, err)
	}
}

func TestPostgresTaskActiveTimeAccountingStartRequiresCurrentLeaseAndIsIdempotent(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "active-time-start-fence", "start an active attempt")
	submission.Task.ExecutionLocation = "server"
	submission.Task.Budget.ActiveSeconds = 10
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "active-time-start-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("initial claim = %#v, found=%t, err=%v", claimed, found, err)
	}
	wrongOwner := claimed
	wrongOwner.Lease.Owner = "another-worker"
	if err := store.MarkTaskActiveAttemptStarted(ctx, wrongOwner); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("mark with stale worker owner = %v; want stale-lease rejection", err)
	}
	wrongVersion := claimed
	wrongVersion.Lease.Version++
	if err := store.MarkTaskActiveAttemptStarted(ctx, wrongVersion); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("mark with stale lease version = %v; want stale-lease rejection", err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		t.Fatalf("mark current lease active: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET active_time_attempt_started_at=clock_timestamp()-interval '1 second',
active_time_accounted_until=clock_timestamp()-interval '1 second' WHERE id=$1`, claimed.ID); err != nil {
		t.Fatalf("prepare idempotent active-attempt marker: %v", err)
	}
	var beforeStarted, beforeAccounted time.Time
	if err := pool.QueryRow(ctx, `SELECT active_time_attempt_started_at,active_time_accounted_until FROM tasks WHERE id=$1`, claimed.ID).
		Scan(&beforeStarted, &beforeAccounted); err != nil {
		t.Fatalf("read active-attempt marker before replay: %v", err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		t.Fatalf("replay active-attempt marker: %v", err)
	}
	var afterStarted, afterAccounted time.Time
	if err := pool.QueryRow(ctx, `SELECT active_time_attempt_started_at,active_time_accounted_until FROM tasks WHERE id=$1`, claimed.ID).
		Scan(&afterStarted, &afterAccounted); err != nil {
		t.Fatalf("read active-attempt marker after replay: %v", err)
	}
	if !afterStarted.Equal(beforeStarted) || !afterAccounted.Equal(beforeAccounted) {
		t.Fatalf("active-attempt replay moved accounting boundary: started %s→%s, accounted %s→%s",
			beforeStarted, afterStarted, beforeAccounted, afterAccounted)
	}
}

func TestPostgresTaskActiveTimeAccountingChargesOnlyExpiredLeaseReservation(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "active-time-recovery", "recover active time")
	submission.Task.ExecutionLocation = "server"
	submission.Task.Budget.ActiveSeconds = 10
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "active-time-old-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("initial claim = %#v, found=%t, err=%v", claimed, found, err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, claimed); err != nil {
		t.Fatalf("mark active attempt started: %v", err)
	}
	if _, err := pool.Exec(ctx, `WITH clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
UPDATE tasks SET active_time_accounted_until=clock.now-interval '5 seconds',
lease_expires_at=clock.now-interval '2 seconds'
FROM clock WHERE id=$1`, claimed.ID); err != nil {
		t.Fatalf("simulate expired lease with an outstanding reservation: %v", err)
	}
	recovered, found, err := store.ClaimNextTask(ctx, "active-time-recovery-worker", time.Minute)
	if err != nil || !found || recovered.ID != claimed.ID || recovered.Usage.ActiveSeconds != 3 || recovered.ActiveTimeAccountedUntil == nil {
		t.Fatalf("recover Task = %#v, found=%t, err=%v; want prior reservation charged once", recovered, found, err)
	}
	if recovered.Lease.ExpiresAt == nil || time.Until(*recovered.Lease.ExpiresAt) > 7*time.Second {
		t.Fatalf("recovered lease was not capped to the remaining budget: %#v", recovered.Lease)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, recovered); err != nil {
		t.Fatalf("mark recovered active attempt started: %v", err)
	}
	if _, err := pool.Exec(ctx, `WITH clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
UPDATE tasks SET usage_active_seconds=9, active_time_accounted_until=clock.now-interval '2 seconds',
lease_expires_at=clock.now-interval '1 second'
FROM clock WHERE id=$1`, claimed.ID); err != nil {
		t.Fatalf("prepare exhausted recovered lease: %v", err)
	}
	if _, found, err := store.ClaimNextTask(ctx, "active-time-budget-worker", time.Minute); err != nil || found {
		t.Fatalf("claim after budget exhaustion = found %t, err %v; want a parked Task", found, err)
	}
	parked, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || parked.Task.Status != task.StatusWaitingUser || parked.Task.WaitingReason != "active_time_budget" ||
		parked.Task.Usage.ActiveSeconds != 10 || parked.Task.ActiveTimeAccountedUntil != nil {
		t.Fatalf("Task after exhausted lease = %#v, err=%v", parked.Task, err)
	}
}

func TestPostgresTaskActiveTimeAccountingReleasesUnstartedExpiredReservation(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "active-time-unstarted", "release an unstarted reservation")
	submission.Task.ExecutionLocation = "server"
	submission.Task.Budget.ActiveSeconds = 10
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit Task: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "active-time-unstarted-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("initial claim = %#v, found=%t, err=%v", claimed, found, err)
	}
	if _, err := pool.Exec(ctx, `WITH clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
UPDATE tasks SET active_time_accounted_until=clock.now-interval '5 seconds',lease_expires_at=clock.now-interval '2 seconds'
FROM clock WHERE id=$1`, claimed.ID); err != nil {
		t.Fatalf("simulate expired lease before Task execution starts: %v", err)
	}
	recovered, found, err := store.ClaimNextTask(ctx, "active-time-started-worker", time.Minute)
	if err != nil || !found || recovered.ID != claimed.ID || recovered.Usage.ActiveSeconds != 0 || recovered.ActiveTimeAccountedUntil == nil {
		t.Fatalf("recover unstarted Task = %#v, found=%t, err=%v; want reservation released", recovered, found, err)
	}
	if recovered.Lease.ExpiresAt == nil || time.Until(*recovered.Lease.ExpiresAt) > 10*time.Second || time.Until(*recovered.Lease.ExpiresAt) < 9*time.Second {
		t.Fatalf("recovered lease did not receive the released budget: %#v", recovered.Lease)
	}
}

func taskProgressWaitingAtReason(value task.Task, reason string) app.TaskProgress {
	return app.TaskProgress{
		TaskID: value.ID, LeaseOwner: value.Lease.Owner, LeaseVersion: value.Lease.Version,
		Status: task.StatusWaitingUser, WaitingReason: reason, Usage: value.Usage,
		Event: task.Event{TaskID: value.ID, Type: "task.waiting_user", Payload: []byte(`{"reason":"external_dependency"}`)},
	}
}
