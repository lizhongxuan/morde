package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func submitAndClaimHarnessWaitTask(t *testing.T, store *Store, owner identity.User, key, worker string) task.Task {
	t.Helper()
	ctx := context.Background()
	if _, err := store.SubmitTask(ctx, newTestTaskSubmission(t, owner.ID, "", key, "harness wait task")); err != nil {
		t.Fatalf("submit harness wait task: %v", err)
	}
	claimed, found, err := store.ClaimNextTaskWithOwnerLimit(ctx, worker, time.Minute, 2)
	if err != nil || !found {
		t.Fatalf("claim harness wait task: found=%t err=%v", found, err)
	}
	return claimed
}

func harnessWaitRevision(claimed task.Task) int64 {
	if claimed.CurrentRevision != nil {
		return *claimed.CurrentRevision
	}
	return 0
}

func harnessWaitSpec(claimed task.Task, nextCheck time.Time) app.TaskHarnessWaitSpec {
	return app.TaskHarnessWaitSpec{
		TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		TaskRevision: harnessWaitRevision(claimed), Reason: "waiting for the external report job",
		ExternalRef: "report-job-1", NextCheckAt: nextCheck,
		OnExpiry:      app.TaskHarnessWaitOnExpiryDeliverPartial,
		CheckpointRef: "through:0", LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
	}
}

func releaseClaimedTaskToHarnessWait(t *testing.T, store *Store, claimed task.Task, wait app.TaskHarnessWait) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusQueued, WaitingReason: task.WaitingReasonHarnessWait,
		HarnessWaitRelease: &app.TaskHarnessWaitRelease{WaitSeq: wait.WaitSeq},
		Event: task.Event{Type: "task.wait", Payload: []byte(fmt.Sprintf(
			`{"status":"queued","reason":"harness_wait","wait_seq":%d}`, wait.WaitSeq))},
	}); err != nil {
		t.Fatalf("release task to harness wait: %v", err)
	}
}

func TestPostgresRegisterTaskWaitRequiresLeaseAndRunningTask(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-lease-1", "worker-wait-1")

	wait, err := store.RegisterTaskHarnessWait(ctx, harnessWaitSpec(claimed, time.Now().Add(15*time.Minute)))
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	if wait.WaitSeq != 1 || wait.State != app.TaskHarnessWaitStateWaiting {
		t.Fatalf("registered wait = seq %d state %q, want seq 1 state waiting", wait.WaitSeq, wait.State)
	}

	stale := harnessWaitSpec(claimed, time.Now().Add(15*time.Minute))
	stale.LeaseOwner = "worker-someone-else"
	if _, err := store.RegisterTaskHarnessWait(ctx, stale); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("register with a foreign lease: err=%v, want lease conflict", err)
	}
	stale = harnessWaitSpec(claimed, time.Now().Add(15*time.Minute))
	stale.LeaseVersion = claimed.Lease.Version + 1
	if _, err := store.RegisterTaskHarnessWait(ctx, stale); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("register with a stale lease version: err=%v, want lease conflict", err)
	}

	// A second wait supersedes the first generation; only the newest
	// generation can release the task.
	second, err := store.RegisterTaskHarnessWait(ctx, harnessWaitSpec(claimed, time.Now().Add(30*time.Minute)))
	if err != nil {
		t.Fatalf("register second harness wait: %v", err)
	}
	if second.WaitSeq != 2 {
		t.Fatalf("second wait seq = %d, want 2", second.WaitSeq)
	}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusQueued, WaitingReason: task.WaitingReasonHarnessWait,
		HarnessWaitRelease: &app.TaskHarnessWaitRelease{WaitSeq: wait.WaitSeq},
		Event:              task.Event{Type: "task.wait", Payload: []byte(`{"status":"queued","reason":"harness_wait"}`)},
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("release with a superseded wait generation: err=%v, want conflict", err)
	}
	releaseClaimedTaskToHarnessWait(t, store, claimed, second)
}

func TestPostgresCommitTaskProgressReleasesOnlyWithWaitRecord(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-release-1", "worker-wait-1")

	release := func(seq int64) error {
		_, err := store.CommitTaskProgress(ctx, app.TaskProgress{
			TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
			Status: task.StatusQueued, WaitingReason: task.WaitingReasonHarnessWait,
			HarnessWaitRelease: &app.TaskHarnessWaitRelease{WaitSeq: seq},
			Event:              task.Event{Type: "task.wait", Payload: []byte(`{"status":"queued","reason":"harness_wait"}`)},
		})
		return err
	}
	// No wait record exists yet: the running task cannot be released into
	// a wait-constrained queue.
	if err := release(1); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("release without a wait record: err=%v, want conflict", err)
	}
	wait, err := store.RegisterTaskHarnessWait(ctx, harnessWaitSpec(claimed, time.Now().Add(15*time.Minute)))
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	if err := release(wait.WaitSeq + 1); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("release with an unknown wait sequence: err=%v, want conflict", err)
	}
	if err := release(wait.WaitSeq); err != nil {
		t.Fatalf("release with the registered wait: %v", err)
	}
	details, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil {
		t.Fatalf("read released task: %v", err)
	}
	if details.Task.Status != task.StatusQueued || details.Task.WaitingReason != task.WaitingReasonHarnessWait {
		t.Fatalf("released task = status %q reason %q, want queued/harness_wait", details.Task.Status, details.Task.WaitingReason)
	}
	if details.Task.Lease.Owner != "" || details.Task.Lease.ExpiresAt != nil {
		t.Fatalf("released task still holds a lease: %#v", details.Task.Lease)
	}
	if details.Task.Usage.ActiveSeconds != 0 || details.Task.Usage.ToolCalls != 0 {
		t.Fatalf("release consumed work: usage=%+v, want zero", details.Task.Usage)
	}
	if details.HarnessWait == nil || details.HarnessWait.Reason != "waiting for the external report job" ||
		!details.HarnessWait.NextCheckAt.Equal(wait.NextCheckAt) {
		t.Fatalf("released task outcome = %#v, want the registered wait", details.HarnessWait)
	}
}

func TestPostgresGenericClaimSkipsHarnessWaitTasks(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-skip-1", "worker-wait-1")
	wait, err := store.RegisterTaskHarnessWait(ctx, harnessWaitSpec(claimed, time.Now().Add(15*time.Minute)))
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	releaseClaimedTaskToHarnessWait(t, store, claimed, wait)

	if _, found, err := store.ClaimNextTaskWithOwnerLimit(ctx, "worker-wait-2", time.Minute, 2); err != nil || found {
		t.Fatalf("generic claim picked up a not-due waiting task: found=%t err=%v", found, err)
	}
	// Even once the wait is due, only ClaimDueHarnessWait may consume the wait
	// generation; the generic claim path must keep skipping it.
	if _, err := store.pool.Exec(ctx, `UPDATE task_harness_waits SET next_check_at=clock_timestamp()-interval '1 minute' WHERE task_id=$1`, claimed.ID); err != nil {
		t.Fatalf("make harness wait due: %v", err)
	}
	if _, found, err := store.ClaimNextTaskWithOwnerLimit(ctx, "worker-wait-2", time.Minute, 2); err != nil || found {
		t.Fatalf("generic claim picked up a due waiting task: found=%t err=%v", found, err)
	}
	claim, found, err := store.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: "worker-wait-2", LeaseDuration: time.Minute})
	if err != nil || !found || claim.Task.ID != claimed.ID {
		t.Fatalf("due wait claim: found=%t task=%q err=%v", found, claim.Task.ID, err)
	}
}

func TestPostgresClaimDueWaitRacesTwoWorkers(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-race-1", "worker-wait-1")
	wait, err := store.RegisterTaskHarnessWait(ctx, harnessWaitSpec(claimed, time.Now().Add(-time.Minute)))
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	releaseClaimedTaskToHarnessWait(t, store, claimed, wait)

	otherPool, err := pgxpool.NewWithConfig(ctx, pool.Config().Copy())
	if err != nil {
		t.Fatalf("open second Portal database pool: %v", err)
	}
	t.Cleanup(otherPool.Close)
	otherStore := New(otherPool)

	start := make(chan struct{})
	results := make(chan error, 2)
	claims := make(chan bool, 2)
	var workers sync.WaitGroup
	for _, candidate := range []struct {
		store  *Store
		worker string
	}{{store, "worker-race-a"}, {otherStore, "worker-race-b"}} {
		candidate := candidate
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			claim, found, err := candidate.store.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: candidate.worker, LeaseDuration: time.Minute})
			if err == nil && found && claim.Task.ID != claimed.ID {
				err = fmt.Errorf("claimed unexpected task %q", claim.Task.ID)
			}
			claims <- found
			results <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	close(claims)
	winners := 0
	for found := range claims {
		if found {
			winners++
		}
	}
	for err := range results {
		if err != nil {
			t.Fatalf("due wait race claim: %v", err)
		}
	}
	if winners != 1 {
		t.Fatalf("due wait race winners = %d, want exactly 1", winners)
	}
}

func TestPostgresClaimDueWaitReclaimsMissedCallbackWhenDue(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-missed-1", "worker-wait-1")
	// The callback for this external job never arrives. The wait is only
	// reclaimed when its re-check time passes.
	spec := harnessWaitSpec(claimed, time.Now().Add(15*time.Minute))
	spec.ExternalRef = "report-job-never-calls-back"
	wait, err := store.RegisterTaskHarnessWait(ctx, spec)
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	releaseClaimedTaskToHarnessWait(t, store, claimed, wait)

	if _, found, err := store.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: "worker-wait-2", LeaseDuration: time.Minute}); err != nil || found {
		t.Fatalf("due scan claimed a wait before its re-check time: found=%t err=%v", found, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_harness_waits SET next_check_at=clock_timestamp()-interval '1 minute' WHERE task_id=$1`, claimed.ID); err != nil {
		t.Fatalf("advance harness wait past its re-check time: %v", err)
	}
	claim, found, err := store.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: "worker-wait-2", LeaseDuration: time.Minute})
	if err != nil || !found {
		t.Fatalf("due scan missed the overdue wait: found=%t err=%v", found, err)
	}
	if claim.Wait.ConsumedVia != "due" || claim.Wait.ExternalRef != "report-job-never-calls-back" || claim.Wait.State != app.TaskHarnessWaitStateConsumed {
		t.Fatalf("missed callback claim = %+v, want a due-consumed wait for the same external job", claim.Wait)
	}
	if claim.Task.Status != task.StatusRunning || claim.Task.Lease.Owner != "worker-wait-2" {
		t.Fatalf("missed callback resume = status %q lease %#v, want running/worker-wait-2", claim.Task.Status, claim.Task.Lease)
	}
	if claim.Task.HarnessWaitResume == nil || claim.Task.HarnessWaitResume.WaitSeq != wait.WaitSeq {
		t.Fatalf("missed callback resume carries no wait: %#v", claim.Task.HarnessWaitResume)
	}
	// Waiting added no work rounds: the resumed task settles on the
	// original ledger with the same usage and budget.
	if claim.Task.Usage.ActiveSeconds != 0 || claim.Task.Budget.ActiveSeconds != 1800 {
		t.Fatalf("wait consumed budget: usage=%+v budget=%+v", claim.Task.Usage, claim.Task.Budget)
	}
}

func TestPostgresClaimDueWaitWithoutClientHeartbeat(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-offline-1", "worker-wait-1")
	wait, err := store.RegisterTaskHarnessWait(ctx, harnessWaitSpec(claimed, time.Now().Add(8*time.Hour)))
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	releaseClaimedTaskToHarnessWait(t, store, claimed, wait)
	// The endpoint is off from here on: no client heartbeat, no SSE read,
	// no GetTask poll. Only wall-clock time passes on the server.
	if _, err := store.pool.Exec(ctx, `UPDATE task_harness_waits SET next_check_at=clock_timestamp()-interval '1 minute' WHERE task_id=$1`, claimed.ID); err != nil {
		t.Fatalf("advance harness wait past its re-check time: %v", err)
	}
	claim, found, err := store.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: "worker-wait-2", LeaseDuration: time.Minute})
	if err != nil || !found || claim.Task.ID != claimed.ID {
		t.Fatalf("due wait claim with the endpoint off: found=%t task=%q err=%v", found, claim.Task.ID, err)
	}
}

func TestPostgresClaimDueWaitRejectsWrongGenerationCallback(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-generation-1", "worker-wait-1")
	wait, err := store.RegisterTaskHarnessWait(ctx, harnessWaitSpec(claimed, time.Now().Add(15*time.Minute)))
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	releaseClaimedTaskToHarnessWait(t, store, claimed, wait)

	claimRequest := func(revision, seq int64, eventID string) app.TaskHarnessWaitClaimRequest {
		return app.TaskHarnessWaitClaimRequest{Worker: "worker-wait-2", LeaseDuration: time.Minute,
			Event: &app.TaskHarnessWaitEvent{TaskID: claimed.ID, TaskRevision: revision, WaitSeq: seq, EventID: eventID}}
	}
	revision := harnessWaitRevision(claimed)
	// A callback for a wait sequence that was never registered.
	if _, _, err := store.ClaimDueHarnessWait(ctx, claimRequest(revision, wait.WaitSeq+1, "evt-stale-seq")); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("callback for an unknown wait sequence: err=%v, want conflict", err)
	}
	// A callback for a later revision that does not exist yet.
	if _, _, err := store.ClaimDueHarnessWait(ctx, claimRequest(revision+1, wait.WaitSeq, "evt-stale-rev")); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("callback for a future revision: err=%v, want conflict", err)
	}
	// The right generation consumes the wait exactly once.
	claim, found, err := store.ClaimDueHarnessWait(ctx, claimRequest(revision, wait.WaitSeq, "evt-callback-1"))
	if err != nil || !found || claim.Wait.ConsumedEventID != "evt-callback-1" || claim.Wait.ConsumedVia != "event" {
		t.Fatalf("callback for the current generation: found=%t wait=%+v err=%v", found, claim.Wait, err)
	}
	// Replaying the same callback is idempotent: no second claim.
	replay, found, err := store.ClaimDueHarnessWait(ctx, claimRequest(revision, wait.WaitSeq, "evt-callback-1"))
	if err != nil || found || !replay.AlreadyConsumed {
		t.Fatalf("replayed callback: found=%t alreadyConsumed=%t err=%v, want no claim and already consumed", found, replay.AlreadyConsumed, err)
	}
	// A different callback for the already-consumed generation is stale.
	if _, _, err := store.ClaimDueHarnessWait(ctx, claimRequest(revision, wait.WaitSeq, "evt-callback-2")); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("second callback for a consumed generation: err=%v, want conflict", err)
	}
	// The task is running under the first claim; the due scan finds
	// nothing left to claim.
	if _, found, err := store.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: "worker-wait-3", LeaseDuration: time.Minute}); err != nil || found {
		t.Fatalf("due scan after an event claim: found=%t err=%v", found, err)
	}
}

func TestPostgresClaimDueWaitResumesPastDeadline(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	claimed := submitAndClaimHarnessWaitTask(t, store, owner, "harness-wait-deadline-1", "worker-wait-1")
	spec := harnessWaitSpec(claimed, time.Now().Add(15*time.Minute))
	deadline := time.Now().Add(30 * time.Minute)
	spec.DeadlineAt = &deadline
	wait, err := store.RegisterTaskHarnessWait(ctx, spec)
	if err != nil {
		t.Fatalf("register harness wait: %v", err)
	}
	releaseClaimedTaskToHarnessWait(t, store, claimed, wait)
	// The deadline passes while the task waits: the resume must say so
	// and carry the pre-stored expiry policy instead of silently
	// continuing the old wait.
	if _, err := store.pool.Exec(ctx, `UPDATE task_harness_waits SET next_check_at=clock_timestamp()-interval '2 minutes',
deadline_at=clock_timestamp()-interval '1 minute' WHERE task_id=$1`, claimed.ID); err != nil {
		t.Fatalf("advance harness wait past its deadline: %v", err)
	}
	claim, found, err := store.ClaimDueHarnessWait(ctx, app.TaskHarnessWaitClaimRequest{Worker: "worker-wait-2", LeaseDuration: time.Minute})
	if err != nil || !found {
		t.Fatalf("past-deadline wait claim: found=%t err=%v", found, err)
	}
	if !claim.PastDeadline || claim.Wait.OnExpiry != app.TaskHarnessWaitOnExpiryDeliverPartial {
		t.Fatalf("past-deadline claim = pastDeadline %t onExpiry %q, want true/deliver_partial", claim.PastDeadline, claim.Wait.OnExpiry)
	}
	if claim.Task.HarnessWaitResume == nil || !claim.Task.HarnessWaitResume.PastDeadline ||
		claim.Task.HarnessWaitResume.OnExpiry != string(app.TaskHarnessWaitOnExpiryDeliverPartial) {
		t.Fatalf("past-deadline resume = %#v, want the expiry policy attached", claim.Task.HarnessWaitResume)
	}
}
