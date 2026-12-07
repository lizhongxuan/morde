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
