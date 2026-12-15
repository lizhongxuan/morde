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
	modelFence  app.ModelTaskFence
	taskValue   task.Task
	checkpoint  []byte
	checkpointN int64
	requirement string
}

type taskWaitEventGateAuthorizer struct {
	delegate   app.TaskWaitEventIngressAuthorizer
	authorized chan struct{}
	proceed    chan struct{}
	once       sync.Once
}

func (authorizer *taskWaitEventGateAuthorizer) AuthorizeTaskWaitEvent(ctx context.Context, request app.TaskWaitEventIngressRequest) (int64, error) {
	version, err := authorizer.delegate.AuthorizeTaskWaitEvent(ctx, request)
	if err != nil {
		return 0, err
	}
	close(authorizer.authorized)
	<-authorizer.proceed
	return version, nil
}

func (authorizer *taskWaitEventGateAuthorizer) release() {
	authorizer.once.Do(func() { close(authorizer.proceed) })
}

func newTaskExternalWaitFixture(t *testing.T) taskExternalWaitFixture {
	t.Helper()
	f := createS03RunningAgentTaskForRequest(t, newRouteActionsTestFixture(t), "task-wait-request", false,
		"Run the full test suite when the Workspace is available.", "")
	ctx := context.Background()
	current, _, _ := commitRequirementManifestPlan(t, f, 1, "wait-initial-plan")
	store := f.route.store
	checkpoint := sha256.Sum256([]byte("persisted checkpoint before external wait"))
	const through = int64(11)
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET checkpoint_through_seq=$2,checkpoint_digest=$3 WHERE id=$1`,
		current.ID, through, checkpoint[:]); err != nil {
		t.Fatalf("set Task checkpoint fixture: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_agent_sessions SET checkpoint_through_seq=$3,checkpoint_digest=$4,
root_checkpoint_through_seq=$3 WHERE task_id=$1 AND owner_id=$2 AND session_id=$5 AND parent_session_id IS NULL`,
		current.ID, current.OwnerID, through, checkpoint[:], f.fence.AgentSessionID); err != nil {
		t.Fatalf("set root Agent checkpoint fixture: %v", err)
	}
	modelFence := f.modelFence
	modelFence.ThroughSequence = through
	fixture := taskExternalWaitFixture{store: store, ctx: ctx, fence: f.fence, modelFence: modelFence, taskValue: current,
		checkpoint: checkpoint[:], checkpointN: through}
	details := fixture.setPlanStepStatus(t, task.PlanStepBlocked)
	fixture.taskValue = details.Task
	fixture.requirement = string(details.Plan.RequirementManifest.Obligations[0].ID)
	return fixture
}

func (fixture taskExternalWaitFixture) setPlanStepStatus(t *testing.T, status task.PlanStepStatus) app.TaskDetails {
	t.Helper()
	details, err := fixture.store.GetTask(fixture.ctx, fixture.taskValue.ID, fixture.taskValue.OwnerID)
	if err != nil || details.Plan == nil || len(details.Steps) < 1 {
		t.Fatalf("load Task plan: %+v err=%v", details.Plan, err)
	}
	plan := *details.Plan
	plan.Revision++
	plan.Steps[0].Status = status
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	plan.RequirementManifest.Digest = digest
	stepID := mustID(t, domain.NewStepID)
	progress := postgresCloudDSHTaskPlanProgress(t, details.Task, fixture.fence, plan, "wait_plan_"+stepID,
		stepID, details.Steps[len(details.Steps)-1].Sequence+1)
	if _, err := fixture.store.CommitTaskProgress(fixture.ctx, progress); err != nil {
		t.Fatalf("set wait plan step status: %v", err)
	}
	details, err = fixture.store.GetTask(fixture.ctx, fixture.taskValue.ID, fixture.taskValue.OwnerID)
	if err != nil {
		t.Fatalf("reload wait plan: %v", err)
	}
	return details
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
		BlockedRequirementIDs: []string{fixture.requirement}, ResourceIDs: []string{"workspace/project"},
		WakeEventTypes: []string{"workspace_changed"}, ExpiresAt: expiresAt.UTC(), ExpiryAction: task.WaitExpiryPause,
	}
}

func (fixture taskExternalWaitFixture) call(t *testing.T, callID string) app.ModelToolCall {
	t.Helper()
	arguments, err := json.Marshal(map[string]any{"blocked_requirement_ids": []string{fixture.requirement},
		"resource_ids": []string{"workspace/project"}, "wake_event_types": []string{"workspace_changed"},
		"recheck_after_seconds": 1800, "expires_after_seconds": 3600, "expiry_action": "resume"})
	if err != nil {
		t.Fatal(err)
	}
	return app.ModelToolCall{CallID: callID, Name: app.CloudDSHTaskWaitToolName, Arguments: string(arguments), TaskFence: &fixture.modelFence}
}

func commitTaskExternalWait(t *testing.T, fixture taskExternalWaitFixture, wait task.TaskWait) task.Event {
	t.Helper()
	event, err := fixture.store.CommitTaskProgress(fixture.ctx, externalWaitProgress(t, fixture, wait))
	if err != nil {
		t.Fatalf("commit external wait: %v", err)
	}
	return event
}

func externalWaitProgress(t *testing.T, fixture taskExternalWaitFixture, wait task.TaskWait) app.TaskProgress {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"status": string(task.StatusQueued), "reason": task.WaitingReasonExternalConditions,
		"task_revision": wait.TaskRevision, "wait_seq": wait.WaitSequence, "operation_key": wait.OperationKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	return app.TaskProgress{
		TaskID: fixture.taskValue.ID, LeaseOwner: fixture.fence.LeaseOwner, LeaseVersion: fixture.fence.LeaseVersion,
		Status: task.StatusQueued, WaitingReason: task.WaitingReasonExternalConditions,
		CurrentStep: fixture.taskValue.CurrentStep, Result: fixture.taskValue.Result, Usage: fixture.taskValue.Usage,
		Event: task.Event{Type: "task.status", Payload: payload},
	}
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

func TestPostgresTaskWaitRevalidatesBlockedPlanBeforeReleasingLease(t *testing.T) {
	f := newTaskExternalWaitFixture(t)
	registration := f.registration(t, mustID(t, domain.NewOperationID), time.Now().Add(time.Hour))
	unknown := registration
	unknown.BlockedRequirementIDs = []string{"unknown_requirement"}
	if _, err := f.store.RegisterTaskWait(f.ctx, unknown); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unknown plan requirement was eligible for waiting: %v", err)
	}
	wait, err := f.store.RegisterTaskWait(f.ctx, registration)
	if err != nil {
		t.Fatal(err)
	}
	f.setPlanStepStatus(t, task.PlanStepPending)
	if _, err := f.store.CommitTaskProgress(f.ctx, externalWaitProgress(t, f, wait)); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("obsolete blocked plan could release the running lease: %v", err)
	}
	details, err := f.store.GetTask(f.ctx, wait.TaskID, wait.OwnerID)
	if err != nil || details.Task.Status != task.StatusRunning || details.Task.Lease.Version != f.fence.LeaseVersion {
		t.Fatalf("rejected wait changed the active Task lease: status=%s lease=%+v err=%v", details.Task.Status, details.Task.Lease, err)
	}
}

func TestPostgresTaskWaitEarlyCallCanContinueAndReplayWithoutParking(t *testing.T) {
	f := newTaskExternalWaitFixture(t)
	broker, err := app.NewCloudDSHToolBroker(f.store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	current := f.setPlanStepStatus(t, task.PlanStepPending).Task
	call := f.call(t, "too_early_wait")
	rejected, err := broker.Execute(f.ctx, current, call)
	if err != nil || rejected.Status != app.AgentToolFailed || rejected.Output == "" {
		t.Fatalf("early wait was not a recoverable tool rejection: result=%+v err=%v", rejected, err)
	}
	current = f.setPlanStepStatus(t, task.PlanStepBlocked).Task
	checkpointOutput := "Tool failed: " + rejected.Output
	replayed, err := broker.Reconcile(f.ctx, current, call, &checkpointOutput)
	if err != nil || replayed.Status != rejected.Status || replayed.Output != rejected.Output {
		t.Fatalf("retrying an early wait changed its checkpointed rejection: result=%+v err=%v", replayed, err)
	}
	if _, _, found, err := f.store.GetTaskWaitByCall(f.ctx, current.ID, current.OwnerID, *current.CurrentRevision, call.CallID); err != nil || found {
		t.Fatalf("replayed rejection registered a wait: found=%t err=%v", found, err)
	}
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
	deniedID, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	withoutSourceGrant := task.TaskWaitEvent{TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision,
		TaskAuthorizationVersion: wait.AuthorizationVersion, WaitSequence: wait.WaitSequence,
		EventID: deniedID, EventType: "workspace_changed", SourceKind: task.TaskWaitEventSourceWebhook,
		SourceID: "e1234567", SourceAuthorizationVersion: 1}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, withoutSourceGrant); err != nil || accepted {
		t.Fatalf("event without source authorization was accepted: accepted=%t err=%v", accepted, err)
	}
	withoutGrantRequest := app.TaskWaitEventIngressRequest{
		TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
		EventID: deniedID, EventType: "workspace_changed", SourceKind: task.TaskWaitEventSourceWebhook,
		SourceID: "e1234567", SourceAuthorizationVersion: 1,
	}
	if _, err := f.store.AuthorizeTaskWaitEvent(f.ctx, withoutGrantRequest); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("source without grant was authorized: %v", err)
	}
	if _, err := f.store.pool.Exec(f.ctx, `INSERT INTO task_wait_event_sources
(owner_id,source_kind,source_id,authorization_version,enabled) VALUES ($1,'webhook','e1234567',1,true)`, wait.OwnerID); err != nil {
		t.Fatalf("authorize Task wait event source: %v", err)
	}
	var targetConversationID string
	if err := f.store.pool.QueryRow(f.ctx, `SELECT conversation_id FROM tasks WHERE id=$1 AND owner_id=$2`,
		wait.TaskID, wait.OwnerID).Scan(&targetConversationID); err != nil {
		t.Fatalf("read webhook wait target conversation: %v", err)
	}
	if _, err := f.store.pool.Exec(f.ctx, `INSERT INTO event_triggers
(id,owner_id,idempotency_key,name,target_conversation_id,event_types,action,action_event_type,instruction,
 enabled,revision,secret_cipher,secret_version)
VALUES ('e1234567',$1,'o1234567','wait source',$2,ARRAY['push'],'wake_wait','workspace_changed','wake only the configured wait',
 true,1,$3,1)`, wait.OwnerID, targetConversationID, make([]byte, 60)); err != nil {
		t.Fatalf("create webhook Task wait authorization fixture: %v", err)
	}
	wrong := task.TaskWaitEvent{TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision,
		TaskAuthorizationVersion: wait.AuthorizationVersion, WaitSequence: wait.WaitSequence,
		EventID: "o0000001", EventType: "other_event", SourceKind: task.TaskWaitEventSourceWebhook,
		SourceID: "e1234567", SourceAuthorizationVersion: 1}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, wrong); err != nil || accepted {
		t.Fatalf("unlisted event type was accepted: accepted=%t err=%v", accepted, err)
	}
	eventID, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	event := task.TaskWaitEvent{TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision,
		TaskAuthorizationVersion: wait.AuthorizationVersion, WaitSequence: wait.WaitSequence,
		EventID: eventID, EventType: "workspace_changed", SourceKind: task.TaskWaitEventSourceWebhook,
		SourceID: "e1234567", SourceAuthorizationVersion: 1}
	request := app.TaskWaitEventIngressRequest{
		TaskID: event.TaskID, OwnerID: event.OwnerID, TaskRevision: event.TaskRevision, WaitSequence: event.WaitSequence,
		EventID: event.EventID, EventType: event.EventType, SourceKind: event.SourceKind, SourceID: event.SourceID,
		SourceAuthorizationVersion: event.SourceAuthorizationVersion,
	}
	currentAuthorizationVersion, err := f.store.AuthorizeTaskWaitEvent(f.ctx, request)
	if err != nil || currentAuthorizationVersion != wait.AuthorizationVersion {
		t.Fatalf("authorize current Task wait event: authorization=%d want=%d err=%v",
			currentAuthorizationVersion, wait.AuthorizationVersion, err)
	}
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
	changedSource := event
	changedSource.SourceAuthorizationVersion++
	if _, err := f.store.RecordTaskWaitEvent(f.ctx, changedSource); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed source authorization reused its identity: %v", err)
	}
	staleAuthorization := event
	staleAuthorization.TaskAuthorizationVersion++
	staleAuthorization.EventID, err = domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, staleAuthorization); err != nil || accepted {
		t.Fatalf("stale Task authorization woke the wait: accepted=%t err=%v", accepted, err)
	}
	wrongOwner := event
	wrongOwner.OwnerID = "u7654321"
	wrongOwner.EventID, err = domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, wrongOwner); err != nil || accepted {
		t.Fatalf("wrong Task owner woke the wait: accepted=%t err=%v", accepted, err)
	}
	expiredEvent := event
	expiredEvent.EventID, err = domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE event_triggers SET expires_at=clock_timestamp()-interval '1 second' WHERE id='e1234567'`); err != nil {
		t.Fatalf("expire webhook wait source: %v", err)
	}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, expiredEvent); err != nil || accepted {
		t.Fatalf("expired webhook source woke the wait: accepted=%t err=%v", accepted, err)
	}
	rotatedEvent := event
	rotatedEvent.EventID, err = domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE event_triggers SET expires_at=NULL,revision=2 WHERE id='e1234567'`); err != nil {
		t.Fatalf("rotate webhook wait source revision: %v", err)
	}
	if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_wait_event_sources SET authorization_version=2 WHERE owner_id=$1
AND source_kind='webhook' AND source_id='e1234567'`, wait.OwnerID); err != nil {
		t.Fatalf("rotate Task wait source authorization revision: %v", err)
	}
	if accepted, err := f.store.RecordTaskWaitEvent(f.ctx, rotatedEvent); err != nil || accepted {
		t.Fatalf("stale webhook source revision woke the wait: accepted=%t err=%v", accepted, err)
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
	if err != nil || !found || len(eventTypes) != 1 || eventTypes[0] != "workspace_changed" || loaded.State != task.WaitStateConsumed {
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
		len(observed) != 1 || observed[0] != "workspace_changed" || consumed.ReadyAt == nil || loaded.ReadyAt == nil ||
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

func TestPostgresTaskWaitEventReceivedWhilePreparedBecomesReadyOnCommit(t *testing.T) {
	f := newTaskExternalWaitFixture(t)
	wait, err := f.store.RegisterTaskWait(f.ctx, f.registration(t, mustID(t, domain.NewOperationID), time.Now().Add(time.Hour)))
	if err != nil || wait.State != task.WaitStatePrepared {
		t.Fatalf("register prepared wait: wait=%+v err=%v", wait, err)
	}
	const sourceID = "app_test_source"
	if _, err := f.store.pool.Exec(f.ctx, `INSERT INTO task_wait_event_sources
(owner_id,source_kind,source_id,authorization_version,enabled) VALUES ($1,'app',$2,1,true)`, wait.OwnerID, sourceID); err != nil {
		t.Fatalf("authorize app wait source: %v", err)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.store, f.store)
	if err != nil {
		t.Fatal(err)
	}
	request := app.TaskWaitEventIngressRequest{
		TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
		EventID: mustID(t, domain.NewOperationID), EventType: "workspace_changed",
		SourceKind: task.TaskWaitEventSourceApp, SourceID: sourceID, SourceAuthorizationVersion: 1,
	}
	accepted, err := ingress.Record(f.ctx, request)
	if err != nil || !accepted {
		t.Fatalf("record event for prepared wait: accepted=%t err=%v", accepted, err)
	}
	prepared, _, found, err := f.store.GetTaskWaitByCall(f.ctx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.CallID)
	if err != nil || !found || prepared.State != task.WaitStatePrepared {
		t.Fatalf("event changed uncommitted wait state: wait=%+v found=%t err=%v", prepared, found, err)
	}
	commitTaskExternalWait(t, f, wait)
	activated, observed, found, err := f.store.GetTaskWaitByCall(f.ctx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.CallID)
	if err != nil || !found || activated.State != task.WaitStateReady || len(observed) != 1 || observed[0] != request.EventType {
		t.Fatalf("committed prepared wait did not activate with its event: wait=%+v observed=%v found=%t err=%v", activated, observed, found, err)
	}
	accepted, err = ingress.Record(f.ctx, request)
	if err != nil || !accepted {
		t.Fatalf("replay prepared wait event: accepted=%t err=%v", accepted, err)
	}
	var eventCount int
	if err := f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM task_external_wait_events WHERE task_id=$1 AND event_id=$2`,
		wait.TaskID, request.EventID).Scan(&eventCount); err != nil || eventCount != 1 {
		t.Fatalf("prepared wait event rows = %d, err=%v", eventCount, err)
	}
}

func TestPostgresTaskWaitEventIngressRechecksFencesAfterAuthorization(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, taskExternalWaitFixture, task.TaskWait)
	}{
		{name: "task_cancelled", mutate: func(t *testing.T, f taskExternalWaitFixture, wait task.TaskWait) {
			if _, err := f.store.pool.Exec(f.ctx, `UPDATE tasks SET status='cancelled',waiting_reason='',lease_owner='',
lease_expires_at=NULL,finished_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1`, wait.TaskID); err != nil {
				t.Fatalf("cancel Task after pre-authorization: %v", err)
			}
		}},
		{name: "task_revision_changed", mutate: func(t *testing.T, f taskExternalWaitFixture, wait task.TaskWait) {
			if _, err := f.store.pool.Exec(f.ctx, `UPDATE tasks SET desired_revision=desired_revision+1 WHERE id=$1`, wait.TaskID); err != nil {
				t.Fatalf("change Task revision after pre-authorization: %v", err)
			}
		}},
		{name: "task_authorization_changed", mutate: func(t *testing.T, f taskExternalWaitFixture, wait task.TaskWait) {
			if _, err := f.store.pool.Exec(f.ctx, `UPDATE tasks SET auth_version=auth_version+1 WHERE id=$1`, wait.TaskID); err != nil {
				t.Fatalf("change Task authorization after pre-authorization: %v", err)
			}
		}},
		{name: "source_authorization_revoked", mutate: func(t *testing.T, f taskExternalWaitFixture, wait task.TaskWait) {
			if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_wait_event_sources SET authorization_version=authorization_version+1,enabled=false
WHERE owner_id=$1 AND source_kind='app' AND source_id='om03_test_source'`, wait.OwnerID); err != nil {
				t.Fatalf("revoke source after pre-authorization: %v", err)
			}
		}},
		{name: "wait_expired", mutate: func(t *testing.T, f taskExternalWaitFixture, wait task.TaskWait) {
			if _, err := f.store.pool.Exec(f.ctx, `UPDATE task_external_waits SET created_at=clock_timestamp()-interval '2 minutes',
expires_at=clock_timestamp()-interval '1 second',updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, wait.TaskID, wait.TaskRevision, wait.WaitSequence); err != nil {
				t.Fatalf("expire wait after pre-authorization: %v", err)
			}
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newTaskExternalWaitFixture(t)
			wait, err := f.store.RegisterTaskWait(f.ctx, f.registration(t, mustID(t, domain.NewOperationID), time.Now().Add(time.Hour)))
			if err != nil {
				t.Fatalf("register wait: %v", err)
			}
			commitTaskExternalWait(t, f, wait)
			const sourceID = "om03_test_source"
			if _, err := f.store.pool.Exec(f.ctx, `INSERT INTO task_wait_event_sources
(owner_id,source_kind,source_id,authorization_version,enabled) VALUES ($1,'app',$2,1,true)`, wait.OwnerID, sourceID); err != nil {
				t.Fatalf("authorize app wait source: %v", err)
			}
			request := app.TaskWaitEventIngressRequest{
				TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
				EventID: mustID(t, domain.NewOperationID), EventType: "workspace_changed",
				SourceKind: task.TaskWaitEventSourceApp, SourceID: sourceID, SourceAuthorizationVersion: 1,
			}
			authorizer := &taskWaitEventGateAuthorizer{
				delegate: f.store, authorized: make(chan struct{}), proceed: make(chan struct{}),
			}
			defer authorizer.release()
			ingress, err := app.NewTaskWaitEventIngress(authorizer, f.store)
			if err != nil {
				t.Fatal(err)
			}
			type result struct {
				accepted bool
				err      error
			}
			resultCh := make(chan result, 1)
			go func() {
				accepted, err := ingress.Record(f.ctx, request)
				resultCh <- result{accepted: accepted, err: err}
			}()
			select {
			case <-authorizer.authorized:
			case <-time.After(5 * time.Second):
				t.Fatal("event authorization did not reach the pre-write barrier")
			}
			test.mutate(t, f, wait)
			authorizer.release()
			select {
			case got := <-resultCh:
				if got.err != nil || got.accepted {
					t.Fatalf("event crossed a stale authorization or wait fence: accepted=%t err=%v", got.accepted, got.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("event ingress did not finish after releasing the pre-write barrier")
			}
			var eventCount int
			if err := f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM task_external_wait_events WHERE task_id=$1 AND event_id=$2`,
				wait.TaskID, request.EventID).Scan(&eventCount); err != nil || eventCount != 0 {
				t.Fatalf("stale wait event rows = %d, err=%v", eventCount, err)
			}
		})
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
		if err != nil || details.Task.Status != task.StatusPaused || details.Task.WaitingReason != task.WaitingReasonExternalConditionsExpired ||
			details.ExternalWait == nil || details.ExternalWait.State != task.WaitStateExpired {
			t.Fatalf("expired wait Task status=%s reason=%s err=%v", details.Task.Status, details.Task.WaitingReason, err)
		}
		if _, found, err := f.store.ClaimNextTask(f.ctx, "expired-wait-worker", 25*time.Second); err != nil || found {
			t.Fatalf("expired Task was automatically resumed: found=%t err=%v", found, err)
		}
	})
}

func TestPostgresTaskWaitWithoutUserConfirmationProjectsCurrentOutcome(t *testing.T) {
	fixture := newTaskExternalWaitFixture(t)
	ctx, current := fixture.ctx, fixture.taskValue
	broker, err := app.NewCloudDSHToolBroker(fixture.store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := fixture.call(t, "wait_outcome_call_01")
	result, err := broker.Execute(ctx, current, call)
	if err != nil || result.Status != app.AgentToolNeedsUser || result.WaitingReason != task.WaitingReasonExternalConditions {
		t.Fatalf("wait without confirmation was not registered: result=%+v err=%v", result, err)
	}
	projected, err := fixture.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || projected.RequirementManifestConfirmation != nil || projected.ExternalWait == nil ||
		projected.ExternalWait.TaskRevision != *current.CurrentRevision || projected.ExternalWait.State != task.WaitStateActive ||
		len(projected.ExternalWait.Requirements) != 1 || projected.ExternalWait.Requirements[0] != "Run the full test suite" ||
		projected.ExternalWait.WakeEventTypes[0] != "workspace_changed" || projected.ExternalWait.RecheckAt == nil {
		t.Fatalf("Task external wait outcome = %+v err=%v", projected.ExternalWait, err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_external_waits SET authorization_version=authorization_version+1
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, current.ID, *current.CurrentRevision, projected.ExternalWait.WaitSequence); err != nil {
		t.Fatalf("set a nonmatching wait authorization version: %v", err)
	}
	projected, err = fixture.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || projected.Task.Status != task.StatusQueued || projected.ExternalWait != nil {
		t.Fatalf("a mismatched wait authorization version must not expose details or hide Task status: status=%s wait=%+v err=%v",
			projected.Task.Status, projected.ExternalWait, err)
	}
}
