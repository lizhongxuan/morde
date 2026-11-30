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
	"morde/server/internal/domain/task"
)

type taskExternalWaitFixture struct {
	store       *Store
	ctx         context.Context
	fence       app.AgentInstanceFence
	taskValue   task.Task
	checkpoint  []byte
	checkpointN int64
}

func newTaskExternalWaitFixture(t *testing.T) taskExternalWaitFixture {
	t.Helper()
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, replayed, err := f.service.Start(ctx, f.request)
	if err != nil || replayed {
		t.Fatalf("start Agent for external wait: replayed=%t err=%v", replayed, err)
	}
	details, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load Task for external wait: current revision=%v err=%v", details.Task.CurrentRevision, err)
	}
	checkpoint := sha256.Sum256([]byte("persisted checkpoint before external wait"))
	const through = int64(11)
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET checkpoint_through_seq=$2,checkpoint_digest=$3 WHERE id=$1`,
		lease.Fence.TaskID, through, checkpoint[:]); err != nil {
		t.Fatalf("set Task checkpoint fixture: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_agent_sessions SET checkpoint_through_seq=$3,checkpoint_digest=$4,
root_checkpoint_through_seq=$3 WHERE task_id=$1 AND owner_id=$2 AND session_id=$5 AND parent_session_id IS NULL`,
		lease.Fence.TaskID, lease.Fence.OwnerID, through, checkpoint[:], lease.Fence.AgentSessionID); err != nil {
		t.Fatalf("set root Agent checkpoint fixture: %v", err)
	}
	details, err = f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil {
		t.Fatalf("reload Task checkpoint fixture: %v", err)
	}
	return taskExternalWaitFixture{store: f.store, ctx: ctx, fence: lease.Fence, taskValue: details.Task,
		checkpoint: checkpoint[:], checkpointN: through}
}

func (fixture taskExternalWaitFixture) registration(t *testing.T, operationKey string, expiresAt time.Time) task.TaskWaitRegistration {
	t.Helper()
	if fixture.taskValue.CurrentRevision == nil {
		t.Fatal("Task fixture has no current revision")
	}
	return task.TaskWaitRegistration{
		TaskID: fixture.taskValue.ID, OwnerID: fixture.taskValue.OwnerID, TaskRevision: *fixture.taskValue.CurrentRevision,
		CallID: "wait_call_01", OperationKey: operationKey,
		LeaseOwner: fixture.fence.LeaseOwner, LeaseVersion: fixture.fence.LeaseVersion,
		AuthorizationVersion: fixture.fence.AuthorizationVersion, AgentInstanceID: fixture.fence.AgentInstanceID,
		AgentGeneration: fixture.fence.AgentGeneration, AgentSessionID: fixture.fence.AgentSessionID,
		CheckpointThroughSequence: fixture.checkpointN, CheckpointDigest: append([]byte(nil), fixture.checkpoint...),
		BlockedRequirementIDs: []string{"req_validation"}, ResourceIDs: []string{"workspace/project"},
		WakeEventTypes: []string{"source_ready"}, ExpiresAt: expiresAt.UTC(), ExpiryAction: task.WaitExpiryPause,
	}
}

func commitTaskExternalWait(t *testing.T, fixture taskExternalWaitFixture, wait task.TaskWait) task.Event {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"status": string(task.StatusQueued), "reason": task.WaitingReasonExternalConditions,
		"task_revision": wait.TaskRevision, "wait_seq": wait.WaitSequence, "operation_key": wait.OperationKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	event, err := fixture.store.CommitTaskProgress(fixture.ctx, app.TaskProgress{
		TaskID: fixture.taskValue.ID, LeaseOwner: fixture.fence.LeaseOwner, LeaseVersion: fixture.fence.LeaseVersion,
		Status: task.StatusQueued, WaitingReason: task.WaitingReasonExternalConditions,
		Event: task.Event{Type: "task.status", Payload: payload},
	})
	if err != nil {
		t.Fatalf("commit external wait: %v", err)
	}
	return event
}

func TestPostgresTaskWaitRegistrationIsIdempotentAndCheckpointBound(t *testing.T) {
	f := newTaskExternalWaitFixture(t)
	op, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	registration := f.registration(t, op, time.Now().Add(time.Hour))
	first, err := f.store.RegisterTaskWait(f.ctx, registration)
	if err != nil || first.WaitSequence != 1 || first.State != task.WaitStatePrepared {
		t.Fatalf("register external wait: wait=%+v err=%v", first, err)
	}
	replayed, err := f.store.RegisterTaskWait(f.ctx, registration)
	if err != nil || replayed.WaitSequence != first.WaitSequence || replayed.State != first.State {
		t.Fatalf("idempotent wait registration: replay=%+v err=%v", replayed, err)
	}
	replayOperationKey, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	newAgentID := "agent_restarted"
	newGeneration := registration.AgentGeneration + 1
	newLeaseOwner := "worker-restarted"
	newLeaseVersion := registration.LeaseVersion + 1
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_agent_instances SET agent_instance_id=$3,agent_generation=$4,
lease_owner=$5,lease_version=$6,lease_expires_at=clock_timestamp()+interval '1 minute',updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND agent_generation=$7 AND state='active'`, registration.TaskID, registration.OwnerID,
		newAgentID, newGeneration, newLeaseOwner, newLeaseVersion, registration.AgentGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE tasks SET agent_instance_id=$2,agent_generation=$3,
lease_owner=$4,lease_version=$5,lease_expires_at=clock_timestamp()+interval '1 minute'
WHERE id=$1`, registration.TaskID, newAgentID, newGeneration, newLeaseOwner, newLeaseVersion); err != nil {
		t.Fatal(err)
	}
	registration.LeaseOwner = newLeaseOwner
	registration.LeaseVersion = newLeaseVersion
	registration.AgentInstanceID = newAgentID
	registration.AgentGeneration = newGeneration
	replayedWithFreshOperationKey := registration
	replayedWithFreshOperationKey.OperationKey = replayOperationKey
	replayedByCallID, err := f.store.RegisterTaskWait(f.ctx, replayedWithFreshOperationKey)
	if err != nil || replayedByCallID.WaitSequence != first.WaitSequence || replayedByCallID.OperationKey != first.OperationKey ||
		replayedByCallID.CallID != registration.CallID || !domain.ValidOperationID(replayedByCallID.OperationKey) ||
		replayedByCallID.LeaseVersion != newLeaseVersion || replayedByCallID.AgentInstanceID != newAgentID ||
		replayedByCallID.AgentGeneration != newGeneration {
		t.Fatalf("stable call ID did not recover original wait and random DB operation key: wait=%+v err=%v", replayedByCallID, err)
	}
	loaded, eventTypes, found, err := f.store.GetTaskWaitByCall(f.ctx, registration.TaskID, registration.OwnerID,
		registration.TaskRevision, registration.CallID)
	if err != nil || !found || loaded.CallID != registration.CallID || loaded.OperationKey != first.OperationKey || len(eventTypes) != 0 {
		t.Fatalf("load prepared wait by stable call ID: wait=%+v eventTypes=%v found=%t err=%v", loaded, eventTypes, found, err)
	}
	if _, _, found, err := f.store.GetTaskWaitByCall(f.ctx, registration.TaskID, "u7654321", registration.TaskRevision, registration.CallID); err != nil || found {
		t.Fatalf("wait call lookup crossed owner scope: found=%t err=%v", found, err)
	}
	changed := registration
	changed.BlockedRequirementIDs = []string{"req_other"}
	if _, err := f.store.RegisterTaskWait(f.ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed wait registration reused its key: %v", err)
	}
	changedCheckpoint := sha256.Sum256([]byte("changed checkpoint"))
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_agent_sessions SET checkpoint_digest=$3 WHERE task_id=$1 AND owner_id=$2 AND session_id=$4`,
		registration.TaskID, registration.OwnerID, changedCheckpoint[:], registration.AgentSessionID); err != nil {
		t.Fatal(err)
	}
	stalePayload, err := json.Marshal(map[string]any{"status": string(task.StatusQueued),
		"reason": task.WaitingReasonExternalConditions, "task_revision": registration.TaskRevision,
		"wait_seq": first.WaitSequence, "operation_key": registration.OperationKey})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CommitTaskProgress(f.ctx, app.TaskProgress{
		TaskID: registration.TaskID, LeaseOwner: registration.LeaseOwner, LeaseVersion: registration.LeaseVersion,
		Status: task.StatusQueued, WaitingReason: task.WaitingReasonExternalConditions,
		Event: task.Event{Type: "task.status", Payload: stalePayload},
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wait commit accepted a changed root checkpoint: %v", err)
	}
}

func TestPostgresTaskWaitReadModelShowsOnlyActiveCurrentWait(t *testing.T) {
	f := newTaskExternalWaitFixture(t)
	op, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	registration := f.registration(t, op, time.Now().Add(time.Hour).Truncate(time.Second))
	nextCheck := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Second)
	registration.RecheckAt = &nextCheck
	registration.WakeEventTypes = []string{"device_online", "private_adapter_label"}
	wait, err := f.store.RegisterTaskWait(f.ctx, registration)
	if err != nil {
		t.Fatal(err)
	}
	check := func(active bool) {
		t.Helper()
		details, err := f.store.GetTask(f.ctx, wait.TaskID, wait.OwnerID)
		if err != nil || (details.ExternalWait != nil) != active {
			t.Fatalf("active=%t: external wait=%+v err=%v", active, details.ExternalWait, err)
		}
		if active {
			got := details.ExternalWait
			if len(got.WakeConditions) != 1 || got.WakeConditions[0] != "device_online" ||
				got.NextCheckAt == nil || !got.NextCheckAt.Equal(nextCheck) || !got.ExpiresAt.Equal(registration.ExpiresAt) {
				t.Fatalf("invalid public wait projection: %+v", got)
			}
		}
	}
	check(false)
	commitTaskExternalWait(t, f, wait)
	check(true)
	event := task.TaskWaitEvent{TaskID: wait.TaskID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
		EventID: "o0000001", EventType: "device_online"}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, event); err != nil || !accepted {
		t.Fatalf("wake: accepted=%t err=%v", accepted, err)
	}
	check(false)
}

func TestPostgresTaskWaitEventAndDueClaimWakeExactlyOneTaskLease(t *testing.T) {
	f := newTaskExternalWaitFixture(t)
	op, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	wait, err := f.store.RegisterTaskWait(f.ctx, f.registration(t, op, time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatalf("register wait: %v", err)
	}
	commitTaskExternalWait(t, f, wait)
	if _, found, err := f.store.ClaimNextTask(f.ctx, "too-early-worker", 25*time.Second); err != nil || found {
		t.Fatalf("unwoken wait was claimable: found=%t err=%v", found, err)
	}
	wrong := task.TaskWaitEvent{TaskID: wait.TaskID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
		EventID: "o0000001", EventType: "other_event"}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, wrong); err != nil || accepted {
		t.Fatalf("unlisted event type was accepted: accepted=%t err=%v", accepted, err)
	}
	eventID, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	event := task.TaskWaitEvent{TaskID: wait.TaskID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
		EventID: eventID, EventType: "source_ready"}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, event); err != nil || !accepted {
		t.Fatalf("record wake event: accepted=%t err=%v", accepted, err)
	}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, event); err != nil || !accepted {
		t.Fatalf("replay wake event: accepted=%t err=%v", accepted, err)
	}
	changedEvent := event
	changedEvent.EventType = "other_event"
	if _, err := f.store.RecordTaskWaitEvent(f.ctx, changedEvent); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed event reused its identity: %v", err)
	}

	var workers sync.WaitGroup
	claims := make(chan task.Task, 2)
	errs := make(chan error, 2)
	for _, workerID := range []string{"external-wait-a", "external-wait-b"} {
		workers.Add(1)
		go func(workerID string) {
			defer workers.Done()
			claimed, found, err := f.store.ClaimNextTaskWithOwnerLimit(f.ctx, workerID, 25*time.Second, 2)
			if err != nil {
				errs <- err
			} else if found {
				claims <- claimed
			}
		}(workerID)
	}
	workers.Wait()
	close(claims)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent due wait claim: %v", err)
	}
	claimedCount := 0
	var claimedTask task.Task
	for claimed := range claims {
		claimedCount++
		if claimed.ID != wait.TaskID || claimed.Status != task.StatusRunning {
			t.Fatalf("claimed wait Task = %+v", claimed)
		}
		claimedTask = claimed
	}
	if claimedCount != 1 {
		t.Fatalf("concurrent worker claims = %d, want exactly one", claimedCount)
	}
	var state string
	if err := f.store.pool.QueryRow(f.ctx, `SELECT state FROM task_external_waits
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, wait.TaskID, wait.TaskRevision, wait.WaitSequence).Scan(&state); err != nil || state != string(task.WaitStateConsumed) {
		t.Fatalf("wait state after claim = %q err=%v", state, err)
	}
	loaded, eventTypes, found, err := f.store.GetTaskWaitByCall(f.ctx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.CallID)
	if err != nil || !found || len(eventTypes) != 1 || eventTypes[0] != "source_ready" || loaded.State != task.WaitStateConsumed {
		t.Fatalf("load consumed wait and persisted event types: wait=%+v eventTypes=%v found=%t err=%v", loaded, eventTypes, found, err)
	}
	// Exercise ready→consumed at the API boundary as well. Production claims
	// may consume the wait in their own transaction before this call runs.
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_external_waits SET state='ready'
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='consumed'`, wait.TaskID, wait.TaskRevision, wait.WaitSequence); err != nil {
		t.Fatal(err)
	}
	consumption := task.TaskWaitConsumption{
		TaskID: claimedTask.ID, OwnerID: claimedTask.OwnerID, TaskRevision: *claimedTask.CurrentRevision,
		CallID: wait.CallID, LeaseOwner: claimedTask.Lease.Owner, LeaseVersion: claimedTask.Lease.Version,
		AuthorizationVersion: claimedTask.Authorization.Version, RootSessionID: claimedTask.AgentSessionID,
		CheckpointThroughSequence: claimedTask.CheckpointThroughSequence, CheckpointDigest: append([]byte(nil), claimedTask.CheckpointDigest...),
	}
	consumed, observed, err := f.store.ConsumeTaskWait(f.ctx, consumption)
	if err != nil || consumed.State != task.WaitStateConsumed || consumed.CallID != wait.CallID ||
		len(observed) != 1 || observed[0] != "source_ready" || consumed.ReadyAt == nil || loaded.ReadyAt == nil ||
		!consumed.ReadyAt.Equal(*loaded.ReadyAt) || !consumed.ExpiresAt.Equal(loaded.ExpiresAt) ||
		consumed.ExpiryAction != loaded.ExpiryAction || consumed.OperationKey != loaded.OperationKey {
		t.Fatalf("consume ready wait snapshot: wait=%+v eventTypes=%v err=%v", consumed, observed, err)
	}
	replayedConsumed, replayedEvents, err := f.store.ConsumeTaskWait(f.ctx, consumption)
	if err != nil || replayedConsumed.State != task.WaitStateConsumed || replayedConsumed.CallID != consumed.CallID ||
		!replayedConsumed.ReadyAt.Equal(*consumed.ReadyAt) || !replayedConsumed.ExpiresAt.Equal(consumed.ExpiresAt) ||
		replayedConsumed.OperationKey != consumed.OperationKey || len(replayedEvents) != 1 || replayedEvents[0] != observed[0] {
		t.Fatalf("replay consumed wait snapshot: wait=%+v eventTypes=%v err=%v", replayedConsumed, replayedEvents, err)
	}
	wrongCheckpoint := consumption
	wrongCheckpoint.CheckpointDigest = append([]byte(nil), consumption.CheckpointDigest...)
	wrongCheckpoint.CheckpointDigest[0] ^= 0xff
	if _, _, err := f.store.ConsumeTaskWait(f.ctx, wrongCheckpoint); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wait consumed with a changed checkpoint fence: %v", err)
	}
}

func TestPostgresTaskWaitTimerWakesAndExpiryPausesWithoutClientHeartbeat(t *testing.T) {
	t.Run("scheduled recheck", func(t *testing.T) {
		f := newTaskExternalWaitFixture(t)
		op, err := domain.NewOperationID()
		if err != nil {
			t.Fatal(err)
		}
		registration := f.registration(t, op, time.Now().Add(time.Hour))
		recheck := time.Now().Add(5 * time.Minute).UTC()
		registration.RecheckAt = &recheck
		wait, err := f.store.RegisterTaskWait(f.ctx, registration)
		if err != nil {
			t.Fatalf("register timer wait: %v", err)
		}
		commitTaskExternalWait(t, f, wait)
		if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_external_waits SET recheck_at=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, wait.TaskID, wait.TaskRevision, wait.WaitSequence); err != nil {
			t.Fatal(err)
		}
		if handled, err := f.store.ClaimDueWait(f.ctx); err != nil || !handled {
			t.Fatalf("claim timer due wait: handled=%t err=%v", handled, err)
		}
		claimed, found, err := f.store.ClaimNextTask(f.ctx, "timer-wait-worker", 25*time.Second)
		if err != nil || !found || claimed.ID != wait.TaskID {
			t.Fatalf("claim timer-woken Task: claimed=%t task=%q err=%v", found, claimed.ID, err)
		}
	})

	t.Run("expiry pause", func(t *testing.T) {
		f := newTaskExternalWaitFixture(t)
		op, err := domain.NewOperationID()
		if err != nil {
			t.Fatal(err)
		}
		wait, err := f.store.RegisterTaskWait(f.ctx, f.registration(t, op, time.Now().Add(time.Hour)))
		if err != nil {
			t.Fatalf("register expiring wait: %v", err)
		}
		commitTaskExternalWait(t, f, wait)
		if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_external_waits SET created_at=clock_timestamp()-interval '2 minutes',
expires_at=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, wait.TaskID, wait.TaskRevision, wait.WaitSequence); err != nil {
			t.Fatal(err)
		}
		if handled, err := f.store.ClaimDueWait(f.ctx); err != nil || !handled {
			t.Fatalf("expire external wait: handled=%t err=%v", handled, err)
		}
		details, err := f.store.GetTask(f.ctx, wait.TaskID, wait.OwnerID)
		if err != nil || details.Task.Status != task.StatusPaused || details.Task.WaitingReason != task.WaitingReasonExternalConditionsExpired {
			t.Fatalf("expired wait Task status=%s reason=%s err=%v", details.Task.Status, details.Task.WaitingReason, err)
		}
		if _, found, err := f.store.ClaimNextTask(f.ctx, "expired-wait-worker", 25*time.Second); err != nil || found {
			t.Fatalf("expired Task was automatically resumed: found=%t err=%v", found, err)
		}
	})
}
