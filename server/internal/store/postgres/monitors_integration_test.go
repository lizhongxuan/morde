package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

func TestPostgresMonitorCreateReplayOwnerIsolationAndMicrosecondExpiry(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 2000, 4000)
	conversation := createMainConversationForTest(t, store, owner.ID)
	value, idempotency := monitorRecordForTest(t, owner.ID, conversation.ID, monitor.ModeOnce, time.Now().Add(time.Hour))
	value.Policy.ExpiresAt = value.Policy.ExpiresAt.Add(789 * time.Nanosecond)
	value.UpdatedAt = value.UpdatedAt.Add(789 * time.Nanosecond)
	created, replayed, err := store.CreateMonitor(ctx, value, idempotency)
	if err != nil || replayed {
		t.Fatalf("create monitor = %#v, replayed=%t err=%v", created, replayed, err)
	}
	replayBeforeCapture, found, err := store.FindMonitorCreateReplay(ctx, idempotency)
	if err != nil || !found || replayBeforeCapture.ID != created.ID {
		t.Fatalf("find monitor create replay = %#v found=%t err=%v", replayBeforeCapture, found, err)
	}
	changedRequest := idempotency
	changedDigest := sha256.Sum256([]byte("different monitor request"))
	changedRequest.RequestHash = changedDigest[:]
	if _, found, err := store.FindMonitorCreateReplay(ctx, changedRequest); domain.CodeOf(err) != domain.CodeIdempotencyConflict || found {
		t.Fatalf("find conflicting monitor request = found=%t err=%v", found, err)
	}
	wantExpiry := value.Policy.ExpiresAt.UTC().Truncate(time.Microsecond)
	if !created.Policy.ExpiresAt.Equal(wantExpiry) || !created.CreatedAt.Equal(value.CreatedAt.UTC().Truncate(time.Microsecond)) ||
		!created.UpdatedAt.Equal(created.CreatedAt) || created.LeaseVersion != 0 {
		t.Fatalf("stored monitor time precision/state = %#v, want expiry %s", created, wantExpiry)
	}
	replayedValue, replayed, err := store.CreateMonitor(ctx, value, idempotency)
	if err != nil || !replayed || replayedValue.ID != created.ID {
		t.Fatalf("replay monitor = %#v, replayed=%t err=%v", replayedValue, replayed, err)
	}

	other := createTestUser(t, store, 1, 1000, 2000)
	if _, err := store.GetMonitor(ctx, other.ID, created.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-owner monitor read error = %v, want not found", err)
	}
	page, err := store.ListMonitors(ctx, other.ID, "", app.PageRequest{Limit: 10})
	if err != nil || page.Items == nil || len(page.Items) != 0 {
		t.Fatalf("cross-owner monitor list = %#v, err=%v", page, err)
	}
}

func TestPostgresMonitorClaimCommitAndControlFenceLateResults(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 2000, 4000)
	conversation := createMainConversationForTest(t, store, owner.ID)
	value, idempotency := monitorRecordForTest(t, owner.ID, conversation.ID, monitor.ModeOnce, time.Now().Add(time.Hour))
	if _, _, err := store.CreateMonitor(ctx, value, idempotency); err != nil {
		t.Fatalf("create monitor: %v", err)
	}

	start := make(chan struct{})
	var group sync.WaitGroup
	type claimResult struct {
		values []monitor.Record
		err    error
	}
	results := make(chan claimResult, 2)
	for _, workerID := range []string{"monitor-worker-a", "monitor-worker-b"} {
		group.Add(1)
		go func(workerID string) {
			defer group.Done()
			<-start
			values, err := store.ClaimDueMonitors(ctx, 1, workerID, time.Minute)
			results <- claimResult{values: values, err: err}
		}(workerID)
	}
	close(start)
	group.Wait()
	close(results)
	var claimed monitor.Record
	claimCount := 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("claim due monitor: %v", result.err)
		}
		if len(result.values) > 0 {
			claimCount += len(result.values)
			claimed = result.values[0]
		}
	}
	if claimCount != 1 || claimed.Lease == nil || claimed.LeaseVersion != 1 || claimed.Lease.Version != 1 ||
		claimed.Lease.Generation != claimed.Generation || claimed.Lease.AuthorizationVersion != claimed.AuthorizationVersion {
		t.Fatalf("competing claims = %d, claimed=%#v", claimCount, claimed)
	}

	observation := monitor.Observation{Outcome: monitor.OutcomeUncheckable, Reason: "target_unavailable",
		CheckedAt: time.Now().UTC().Truncate(time.Microsecond)}
	updated, committed, err := store.CommitMonitorObservation(ctx, claimed.ID, owner.ID, *claimed.Lease, observation, 30*time.Second)
	if err != nil || !committed || updated.Status != monitor.StatusEnabled || updated.Lease != nil ||
		updated.NextCheckAt == nil || updated.LastObservation == nil || updated.LastObservation.Outcome != monitor.OutcomeUncheckable {
		t.Fatalf("commit monitor observation = %#v, committed=%t err=%v", updated, committed, err)
	}
	if _, committed, err := store.CommitMonitorObservation(ctx, claimed.ID, owner.ID, *claimed.Lease, observation, 30*time.Second); domain.CodeOf(err) != domain.CodeConflict || committed {
		t.Fatalf("replay stale observation = committed %t err=%v, want conflict", committed, err)
	}
	history, err := store.GetMonitorObservationHistory(ctx, owner.ID, claimed.ID, 10)
	if err != nil || len(history) != 1 || history[0].Reason != "target_unavailable" {
		t.Fatalf("monitor observation history = %#v, err=%v", history, err)
	}

	pauseRecord := monitorControlRecord(owner.ID, claimed.ID, monitor.ControlPause, 1, "monitor-pause-001")
	paused, err := store.ControlMonitor(ctx, owner.ID, claimed.ID, monitor.ControlPause, 1, pauseRecord)
	if err != nil || paused.Status != monitor.StatusPaused || paused.Generation != claimed.Generation+1 ||
		paused.Lease != nil || paused.NextCheckAt != nil {
		t.Fatalf("pause monitor = %#v, err=%v", paused, err)
	}
	if _, committed, err := store.CommitMonitorObservation(ctx, claimed.ID, owner.ID, *claimed.Lease, observation, 30*time.Second); domain.CodeOf(err) != domain.CodeConflict || committed {
		t.Fatalf("late result after pause = committed %t err=%v", committed, err)
	}

	resumeRecord := monitorControlRecord(owner.ID, claimed.ID, monitor.ControlResume, paused.Version, "monitor-resume-001")
	resumed, err := store.ControlMonitor(ctx, owner.ID, claimed.ID, monitor.ControlResume, paused.Version, resumeRecord)
	if err != nil || resumed.Status != monitor.StatusEnabled || resumed.Generation != paused.Generation+1 || resumed.NextCheckAt == nil {
		t.Fatalf("resume monitor = %#v, err=%v", resumed, err)
	}
	stopRecord := monitorControlRecord(owner.ID, claimed.ID, monitor.ControlStop, resumed.Version, "monitor-stop-001")
	stopped, err := store.ControlMonitor(ctx, owner.ID, claimed.ID, monitor.ControlStop, resumed.Version, stopRecord)
	if err != nil || stopped.Status != monitor.StatusStopped || stopped.Generation != resumed.Generation+1 || stopped.NextCheckAt != nil {
		t.Fatalf("stop monitor = %#v, err=%v", stopped, err)
	}
}

func TestPostgresMonitorActionOutboxClaimsAndNotificationReplay(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 2000, 4000)
	conversation := createMainConversationForTest(t, store, owner.ID)
	value, idempotency := monitorRecordForTest(t, owner.ID, conversation.ID, monitor.ModeOnce, time.Now().Add(time.Hour))
	if _, _, err := store.CreateMonitor(ctx, value, idempotency); err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	claims, err := store.ClaimDueMonitors(ctx, 1, "monitor-probe-worker", time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim monitor: claims=%#v err=%v", claims, err)
	}
	observation := monitor.Observation{Outcome: monitor.OutcomeSatisfied, Reason: "completed",
		CheckedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if _, committed, err := store.CommitMonitorObservation(ctx, value.ID, owner.ID, *claims[0].Lease, observation, 30*time.Second); err != nil || !committed {
		t.Fatalf("commit satisfying observation: committed=%t err=%v", committed, err)
	}
	var receiptCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM monitor_action_outbox WHERE monitor_id=$1 AND owner_id=$2`, value.ID, owner.ID).Scan(&receiptCount); err != nil || receiptCount != 1 {
		t.Fatalf("satisfaction receipts = %d, err=%v; want one", receiptCount, err)
	}

	start := make(chan struct{})
	var group sync.WaitGroup
	type claimResult struct {
		claims []app.MonitorActionClaim
		err    error
	}
	results := make(chan claimResult, 2)
	for _, workerID := range []string{"monitor-action-a", "monitor-action-b"} {
		group.Add(1)
		go func(workerID string) {
			defer group.Done()
			<-start
			items, err := store.ClaimMonitorActions(ctx, workerID, 1, time.Minute)
			results <- claimResult{claims: items, err: err}
		}(workerID)
	}
	close(start)
	group.Wait()
	close(results)
	var actionClaim app.MonitorActionClaim
	claimCount := 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("claim monitor action: %v", result.err)
		}
		claimCount += len(result.claims)
		if len(result.claims) == 1 {
			actionClaim = result.claims[0]
		}
	}
	if claimCount != 1 || actionClaim.ActionKind != monitor.ActionNotify || actionClaim.MonitorID != value.ID ||
		actionClaim.OwnerID != owner.ID || len(actionClaim.ConfigDigest) != 32 {
		t.Fatalf("competing action claims = %d, claim=%#v", claimCount, actionClaim)
	}

	// A worker crash after leasing is recovered after the database lease expires;
	// the old claim is fenced and the stable action receipt is reused.
	if _, err := pool.Exec(ctx, `UPDATE monitor_action_outbox SET claim_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, actionClaim.ID); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := store.ClaimMonitorActions(ctx, "monitor-action-restart", 1, time.Minute)
	if err != nil || len(reclaimed) != 1 || reclaimed[0].ID != actionClaim.ID || reclaimed[0].ClaimVersion != actionClaim.ClaimVersion+1 {
		t.Fatalf("recovered action claim = %#v err=%v", reclaimed, err)
	}
	if err := store.EnqueueMonitorNotification(ctx, actionClaim); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale action lease enqueued a notification: %v", err)
	}
	if err := store.EnqueueMonitorNotification(ctx, reclaimed[0]); err != nil {
		t.Fatalf("enqueue monitor notification: %v", err)
	}
	if pending, err := store.ClaimMonitorActions(ctx, "monitor-action-after", 1, time.Minute); err != nil || len(pending) != 0 {
		t.Fatalf("completed receipt was claimable again: %#v err=%v", pending, err)
	}
	service, err := app.NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := service.ProcessPending(ctx, 10); err != nil || processed != 1 {
		t.Fatalf("process monitor notification source event: processed=%d err=%v", processed, err)
	}
	page, err := store.ListNotifications(ctx, owner.ID, false, app.PageRequest{Limit: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].Kind != "monitor_satisfied" ||
		page.Items[0].SourceKind != "monitor" || page.Items[0].SourceID != value.ID || page.Items[0].Summary != "条件监控已满足" {
		t.Fatalf("owner monitor notifications = %#v err=%v", page.Items, err)
	}
	var sourceEvents, notifications int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM notification_source_events WHERE source_kind='monitor' AND source_id=$1`, value.ID).Scan(&sourceEvents); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE source_kind='monitor' AND source_id=$1`, value.ID).Scan(&notifications); err != nil {
		t.Fatal(err)
	}
	if sourceEvents != 1 || notifications != 1 {
		t.Fatalf("replayed notification counts = source events %d / notifications %d", sourceEvents, notifications)
	}
}

func TestPostgresRepeatMonitorActionOccurrencesFollowSatisfiedEdges(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 2000, 4000)
	conversation := createMainConversationForTest(t, store, owner.ID)
	value, idempotency := monitorRecordForTest(t, owner.ID, conversation.ID, monitor.ModeRepeat, time.Now().Add(time.Hour))
	if _, _, err := store.CreateMonitor(ctx, value, idempotency); err != nil {
		t.Fatalf("create repeating monitor: %v", err)
	}
	commitNext := func(outcome monitor.ProbeOutcome) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE monitors SET next_check_at=clock_timestamp() WHERE id=$1 AND owner_id=$2`, value.ID, owner.ID); err != nil {
			t.Fatalf("make monitor due: %v", err)
		}
		claims, err := store.ClaimDueMonitors(ctx, 1, "monitor-probe-edge-worker", time.Minute)
		if err != nil || len(claims) != 1 {
			t.Fatalf("claim monitor edge: claims=%#v err=%v", claims, err)
		}
		observation := monitor.Observation{Outcome: outcome, CheckedAt: time.Now().UTC().Truncate(time.Microsecond)}
		if outcome == monitor.OutcomeUnsatisfied {
			observation.Reason = "condition_unmatched"
		}
		if _, committed, err := store.CommitMonitorObservation(ctx, value.ID, owner.ID, *claims[0].Lease, observation, time.Minute); err != nil || !committed {
			t.Fatalf("commit monitor edge %q: committed=%t err=%v", outcome, committed, err)
		}
	}
	count := func() int {
		t.Helper()
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM monitor_action_outbox WHERE monitor_id=$1`, value.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	commitNext(monitor.OutcomeSatisfied)
	if got := count(); got != 1 {
		t.Fatalf("first satisfaction generated %d receipts, want 1", got)
	}
	commitNext(monitor.OutcomeSatisfied)
	if got := count(); got != 1 {
		t.Fatalf("continuous satisfaction generated %d receipts, want 1", got)
	}
	commitNext(monitor.OutcomeUnsatisfied)
	if got := count(); got != 1 {
		t.Fatalf("unsatisfied observation generated an action: receipts=%d", got)
	}
	commitNext(monitor.OutcomeSatisfied)
	if got := count(); got != 2 {
		t.Fatalf("second satisfaction edge generated %d receipts, want 2 total", got)
	}
}

func TestPostgresMonitorActionPauseRevokesWaitGrantAndCancelsPendingReceipt(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 2000, 4000)
	conversation := createMainConversationForTest(t, store, owner.ID)
	value, idempotency := monitorRecordForTest(t, owner.ID, conversation.ID, monitor.ModeRepeat, time.Now().Add(time.Hour))
	value.Action = monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 1,
		WaitSequence: 1, EventType: "workspace_changed"}
	if _, _, err := store.CreateMonitor(ctx, value, idempotency); err != nil {
		t.Fatalf("create resume monitor: %v", err)
	}
	claims, err := store.ClaimDueMonitors(ctx, 1, "monitor-probe-worker", time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim monitor: claims=%#v err=%v", claims, err)
	}
	observation := monitor.Observation{Outcome: monitor.OutcomeSatisfied,
		CheckedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if _, committed, err := store.CommitMonitorObservation(ctx, value.ID, owner.ID, *claims[0].Lease, observation, 30*time.Second); err != nil || !committed {
		t.Fatalf("commit satisfying observation: committed=%t err=%v", committed, err)
	}
	paused, err := store.ControlMonitor(ctx, owner.ID, value.ID, monitor.ControlPause, value.Version,
		monitorControlRecord(owner.ID, value.ID, monitor.ControlPause, value.Version, "monitor-action-pause-01"))
	if err != nil || paused.Status != monitor.StatusPaused || paused.Generation != value.Generation+1 {
		t.Fatalf("pause monitor: %#v err=%v", paused, err)
	}
	var authorizationVersion int64
	var enabled bool
	if err := pool.QueryRow(ctx, `SELECT authorization_version,enabled FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='monitor' AND source_id=$2`, owner.ID, value.ID).Scan(&authorizationVersion, &enabled); err != nil {
		t.Fatal(err)
	}
	if authorizationVersion != paused.Generation || enabled {
		t.Fatalf("paused monitor wait grant = version %d enabled %t", authorizationVersion, enabled)
	}
	var status, errorCode string
	if err := pool.QueryRow(ctx, `SELECT status,last_error_code FROM monitor_action_outbox WHERE monitor_id=$1`, value.ID).Scan(&status, &errorCode); err != nil {
		t.Fatal(err)
	}
	if status != "cancelled" || errorCode != "monitor_changed" {
		t.Fatalf("revoked action receipt = status %q, code %q", status, errorCode)
	}
	if pending, err := store.ClaimMonitorActions(ctx, "monitor-action-after-pause", 1, time.Minute); err != nil || len(pending) != 0 {
		t.Fatalf("revoked action remained claimable: %#v err=%v", pending, err)
	}
}

func TestPostgresMonitorActionRejectsStaleExactWait(t *testing.T) {
	f := newTaskExternalWaitFixture(t)
	op, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	wait, err := f.store.RegisterTaskWait(f.ctx, f.registration(t, op, time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatalf("register external wait: %v", err)
	}
	if wait.TaskRevision != 0 {
		t.Fatalf("fixture Task wait revision = %d; this regression test must exercise legal revision zero", wait.TaskRevision)
	}
	commitTaskExternalWait(t, f, wait)
	conversationID := f.taskValue.ConversationID
	value, idempotency := monitorRecordForTest(t, wait.OwnerID, conversationID, monitor.ModeOnce, time.Now().Add(time.Hour))
	value.Condition.Task.TaskID = wait.TaskID
	value.Condition.Task.TaskRevision = wait.TaskRevision
	value.Condition.Task.ExpectedTaskState = task.StatusQueued
	value.Action = monitor.Action{Kind: monitor.ActionResume, TaskID: wait.TaskID, TaskRevision: wait.TaskRevision,
		WaitSequence: wait.WaitSequence, EventType: "workspace_changed"}
	if _, _, err := f.store.CreateMonitor(f.ctx, value, idempotency); err != nil {
		t.Fatalf("create wait monitor: %v", err)
	}
	claims, err := f.store.ClaimDueMonitors(f.ctx, 1, "monitor-probe-worker", time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim wait monitor: claims=%#v err=%v", claims, err)
	}
	observation := monitor.Observation{Outcome: monitor.OutcomeSatisfied,
		CheckedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if _, committed, err := f.store.CommitMonitorObservation(f.ctx, value.ID, wait.OwnerID, *claims[0].Lease, observation, 30*time.Second); err != nil || !committed {
		t.Fatalf("commit wait satisfaction: committed=%t err=%v", committed, err)
	}
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_external_waits
SET created_at=clock_timestamp()-interval '1 hour', expires_at=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, wait.TaskID, wait.TaskRevision, wait.WaitSequence); err != nil {
		t.Fatalf("expire exact wait: %v", err)
	}
	monitorAuthorization := &appMonitorAuthorizationForTest{version: value.AuthorizationVersion}
	monitors, err := app.NewMonitorService(f.store, monitorAuthorization, app.MonitorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.store, f.store)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := app.NewMonitorActionDispatcher(app.MonitorActionDispatcherOptions{
		Monitors: monitors, Store: f.store, Authorizer: monitorAuthorization, WaitIngress: ingress,
	})
	if err != nil {
		t.Fatal(err)
	}
	processed, err := dispatcher.ProcessPending(f.ctx, "monitor-action-stale-wait", 10)
	if err != nil || processed != 1 {
		t.Fatalf("dispatch stale wait: processed=%d err=%v", processed, err)
	}
	var eventCount int
	if err := f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM task_external_wait_events WHERE event_id IN
(SELECT id FROM monitor_action_outbox WHERE monitor_id=$1)`, value.ID).Scan(&eventCount); err != nil || eventCount != 0 {
		t.Fatalf("stale wait event count = %d err=%v", eventCount, err)
	}
	var status, errorCode string
	if err := f.store.pool.QueryRow(f.ctx, `SELECT status,last_error_code FROM monitor_action_outbox WHERE monitor_id=$1`, value.ID).Scan(&status, &errorCode); err != nil {
		t.Fatal(err)
	}
	if status != "cancelled" || errorCode != "wait_not_current" {
		t.Fatalf("stale wait action receipt = status %q, code %q", status, errorCode)
	}
}

type appMonitorAuthorizationForTest struct{ version int64 }

func (authorization *appMonitorAuthorizationForTest) AuthorizeMonitor(context.Context, string, monitor.Monitor) (int64, error) {
	return authorization.version, nil
}

func TestPostgresMonitorExpiryAndLeaseReclaimUseDatabaseClock(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 2000, 4000)
	conversation := createMainConversationForTest(t, store, owner.ID)
	value, idempotency := monitorRecordForTest(t, owner.ID, conversation.ID, monitor.ModeOnce, time.Now().Add(time.Hour))
	if _, _, err := store.CreateMonitor(ctx, value, idempotency); err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	first, err := store.ClaimDueMonitors(ctx, 1, "monitor-worker-a", 30*time.Second)
	if err != nil || len(first) != 1 || first[0].LeaseVersion != 1 {
		t.Fatalf("first claim = %#v, err=%v", first, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE monitors SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE id=$1 AND owner_id=$2`, value.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	second, err := store.ClaimDueMonitors(ctx, 1, "monitor-worker-b", 30*time.Second)
	if err != nil || len(second) != 1 || second[0].LeaseVersion != 2 || second[0].Lease == nil || second[0].Lease.Owner != "monitor-worker-b" {
		t.Fatalf("reclaimed lease = %#v, err=%v", second, err)
	}
	expired, expiredIdempotency := monitorRecordForTest(t, owner.ID, conversation.ID, monitor.ModeOnce, time.Now().Add(-time.Minute))
	expired.CreatedAt = time.Now().Add(-2 * time.Hour).UTC()
	expired.UpdatedAt = expired.CreatedAt
	if _, _, err := store.CreateMonitor(ctx, expired, expiredIdempotency); err != nil {
		t.Fatalf("create expired monitor fixture: %v", err)
	}
	if _, err := store.ClaimDueMonitors(ctx, 1, "monitor-worker-c", 30*time.Second); err != nil {
		t.Fatalf("expire due monitor: %v", err)
	}
	storedExpired, err := store.GetMonitor(ctx, owner.ID, expired.ID)
	if err != nil || storedExpired.Status != monitor.StatusExpired || storedExpired.NextCheckAt != nil ||
		storedExpired.Generation != expired.Generation+1 || storedExpired.Version != expired.Version+1 {
		t.Fatalf("expired monitor state = %#v, err=%v", storedExpired, err)
	}
}

func monitorRecordForTest(t *testing.T, ownerID, conversationID string, mode monitor.Mode, expiresAt time.Time) (monitor.Record, app.IdempotencyRecord) {
	t.Helper()
	id, err := monitor.NewID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	next := now.Add(-time.Minute)
	policy := monitor.Policy{Mode: mode, ExpiresAt: expiresAt}
	if mode == monitor.ModeRepeat {
		policy.CheckInterval = time.Minute
	}
	value := monitor.Record{
		Monitor: monitor.Monitor{
			OwnerID: ownerID, ConversationID: conversationID, Status: monitor.StatusEnabled,
			Condition: monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{
				TaskID: "q1234567", TaskRevision: 1, Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted,
			}},
			Policy: policy, Action: monitor.Action{Kind: monitor.ActionNotify, ConversationID: conversationID},
			Version: 1, AuthorizationVersion: 2,
		},
		ID: id, Generation: 1, NextCheckAt: &next, CreatedAt: now, UpdatedAt: now,
	}
	requestBytes, err := json.Marshal(struct {
		ID string
	}{id})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(requestBytes)
	idem := app.IdempotencyRecord{OwnerID: ownerID, Operation: "monitor.create", Key: "monitor-create-" + id,
		RequestHash: hash[:], ResourceID: id}
	return value, idem
}

func monitorControlRecord(ownerID, id string, action monitor.ControlAction, expectedVersion int64, key string) app.IdempotencyRecord {
	requestBytes, _ := json.Marshal(struct {
		ID      string
		Action  monitor.ControlAction
		Version int64
	}{id, action, expectedVersion})
	hash := sha256.Sum256(requestBytes)
	return app.IdempotencyRecord{OwnerID: ownerID, Operation: "monitor." + string(action), Key: key,
		RequestHash: hash[:], ResourceID: id}
}
