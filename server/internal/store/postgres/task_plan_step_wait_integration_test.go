package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"

	"github.com/jackc/pgx/v5"
)

type taskPlanStepWaitFixture struct {
	agent       s03AgentTaskFixture
	current     task.Task
	checkpoints *app.AgentCheckpointService
	children    *app.AgentChildSessionService
}

func newTaskPlanStepWaitFixture(t *testing.T) taskPlanStepWaitFixture {
	return newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for A", Status: task.PlanStepPending},
		{ID: "b", Title: "Wait for B", Status: task.PlanStepPending}, {ID: "c", Title: "Continue work", Status: task.PlanStepPending}})
}

func newTaskPlanStepWaitFixtureWithSteps(t *testing.T, steps []task.PlanStep) taskPlanStepWaitFixture {
	t.Helper()
	ctx := context.Background()
	agent := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-step-wait-fixture", false)
	enableTaskPlanAttemptContract(t, agent)
	if _, err := agent.route.store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=100 WHERE id=$1`, agent.task.ID); err != nil {
		t.Fatal(err)
	}
	agent.task = refreshPlanAttemptTask(t, agent, agent.task)
	plan := task.Plan{TaskRevision: *agent.task.CurrentRevision, Revision: 1, Goal: "Complete independent steps",
		Scope: "Authorized work", VerificationMethod: "Review results", CostEstimateState: "unknown",
		Steps: steps}
	current := commitTaskPlanForStepBinding(t, agent, plan, "step-wait-plan")
	children, err := app.NewAgentChildSessionService(agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(agent.route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	return taskPlanStepWaitFixture{agent: agent, current: current, children: children, checkpoints: checkpoints}
}

func (f taskPlanStepWaitFixture) register(t *testing.T, stepID string, now time.Time) (app.TaskPlanStepWait, app.TaskPlanStepWaitRegistration) {
	t.Helper()
	input := f.prepareRegistration(t, stepID, now, nil)
	wait, err := f.agent.route.store.RegisterTaskPlanStepWait(context.Background(), input)
	if err != nil {
		t.Fatalf("register step wait: %v", err)
	}
	return wait, input
}

func (f taskPlanStepWaitFixture) prepareRegistration(t *testing.T, stepID string, now time.Time, sources []app.TaskPlanStepWaitSourceRequest) app.TaskPlanStepWaitRegistration {
	t.Helper()
	ctx := context.Background()
	child, _, err := f.children.Create(ctx, app.AgentChildSessionCommand{Fence: f.agent.fence,
		ParentSessionID: f.agent.fence.AgentSessionID, SpawnKey: "wait-child-" + stepID, PlanStepID: stepID, PlanRevision: 1,
		RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, f.agent.route.store, f.current.ID, f.current.OwnerID, f.agent.fence.AgentSessionID),
		Arguments:                     []byte(fmt.Sprintf(`{"objective":"work on %s"}`, stepID)), Title: "Step " + stepID,
		AllowedTools: []string{app.CloudDSHTaskWaitToolName}})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	checkpointDigest := saveStep5AgentChildCheckpoint(t, ctx, f.checkpoints, f.agent, child)
	callID := "step-wait-call-" + stepID
	encoded := []byte(`{"blocked_requirement_ids":["req"],"wake_event_types":["resource_changed"],"expires_after_seconds":172800,"expiry_action":"pause"}`)
	if len(sources) > 0 {
		arguments := map[string]any{"blocked_requirement_ids": []string{"req"}, "wake_event_types": []string{"resource_changed"},
			"expires_after_seconds": 172800, "expiry_action": "pause", "wake_sources": sources}
		encoded, err = json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
	}
	call := f.agent.call(callID, app.CloudDSHTaskWaitToolName, string(encoded))
	callFence := *call.TaskFence
	callFence.AgentSessionID, callFence.AgentRootSessionID, callFence.ThroughSequence = child.SessionID, f.agent.fence.AgentSessionID, 0
	call.TaskFence = &callFence
	admitted, err := f.agent.route.store.AdmitAgentToolCall(ctx, call, false)
	if err != nil || admitted.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit wait call: %+v %v", admitted, err)
	}
	callDigest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	var attemptID string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT attempt_id FROM task_plan_step_execution_bindings
WHERE task_id=$1 AND plan_step_id=$2 AND execution_kind='child_session' AND execution_id=$3`,
		f.current.ID, stepID, child.SessionID).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	operationKey := mustID(t, domain.NewOperationID)
	deadline := now.Add(20 * 24 * time.Hour)
	input := app.TaskPlanStepWaitRegistration{Fence: f.agent.fence, PlanRevision: 1, PlanStepID: stepID,
		AttemptID: attemptID, ChildSessionID: child.SessionID, AdmissionDigest: callDigest[:], BusinessDeadline: &deadline, WakeSources: sources,
		Wait: task.TaskWaitRegistration{TaskID: f.current.ID, OwnerID: f.current.OwnerID, TaskRevision: *f.current.CurrentRevision,
			CallID: callID, OperationKey: operationKey, LeaseOwner: f.agent.fence.LeaseOwner, LeaseVersion: f.agent.fence.LeaseVersion,
			AuthorizationVersion: f.agent.fence.AuthorizationVersion, AgentInstanceID: f.agent.fence.AgentInstanceID,
			AgentGeneration: f.agent.fence.AgentGeneration, AgentSessionID: child.SessionID,
			CheckpointThroughSequence: 0, CheckpointDigest: checkpointDigest, BlockedRequirementIDs: []string{"req"},
			WakeEventTypes: []string{"resource_changed"}, ExpiresAt: now.Add(2 * 24 * time.Hour), ExpiryAction: task.WaitExpiryPause}}
	return input
}

func (f taskPlanStepWaitFixture) bind(t *testing.T, wait app.TaskPlanStepWait, source string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.agent.route.store.pool.Exec(ctx, `INSERT INTO task_wait_event_sources(owner_id,source_kind,source_id,authorization_version,enabled)
VALUES($1,'app',$2,1,true) ON CONFLICT DO NOTHING`, wait.OwnerID, source); err != nil {
		t.Fatal(err)
	}
	err := f.agent.route.store.BindTaskPlanStepWaitSource(ctx, app.TaskPlanStepWaitSourceBinding{TaskID: wait.TaskID, OwnerID: wait.OwnerID,
		TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence, SourceKind: task.TaskWaitEventSourceApp,
		SourceID: source, SourceAuthorizationVersion: 1, EventType: "resource_changed"})
	if err != nil {
		t.Fatalf("bind step wait source: %v", err)
	}
}

func (f taskPlanStepWaitFixture) bindWebhook(t *testing.T, wait app.TaskPlanStepWait) {
	t.Helper()
	f.createWebhook(t, wait.TaskID, wait.OwnerID)
	if err := f.agent.route.store.BindTaskPlanStepWaitSource(context.Background(), app.TaskPlanStepWaitSourceBinding{
		TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
		SourceKind: task.TaskWaitEventSourceWebhook, SourceID: "e1234567", SourceAuthorizationVersion: 1,
		EventType: "resource_changed"}); err != nil {
		t.Fatal(err)
	}
}

func (f taskPlanStepWaitFixture) createWebhook(t *testing.T, taskID, ownerID string) {
	t.Helper()
	ctx := context.Background()
	var conversationID string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1`, taskID).Scan(&conversationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `INSERT INTO task_wait_event_sources
(owner_id,source_kind,source_id,authorization_version,enabled) VALUES($1,'webhook','e1234567',1,true)`, ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `INSERT INTO event_triggers
(id,owner_id,idempotency_key,name,target_conversation_id,event_types,action,action_event_type,instruction,
 enabled,revision,secret_cipher,secret_version)
VALUES ('e1234567',$1,'o1234567','wait source',$2,ARRAY['push'],'wake_wait','resource_changed','wake configured wait',
	true,1,$3,1)`, ownerID, conversationID, make([]byte, 60)); err != nil {
		t.Fatal(err)
	}
}

func (f taskPlanStepWaitFixture) activate(t *testing.T, wait app.TaskPlanStepWait) app.TaskPlanStepWait {
	t.Helper()
	result, err := f.agent.route.store.ActivateTaskPlanStepWait(context.Background(), app.TaskPlanStepWaitActivation{
		Fence: f.agent.fence, TaskRevision: wait.TaskRevision, AttemptID: wait.AttemptID, WaitSequence: wait.WaitSequence})
	if err != nil {
		t.Fatalf("activate step wait: %v", err)
	}
	return result
}

func taskPlanWaitEvent(t *testing.T, wait app.TaskPlanStepWait, source string) app.TaskWaitEventIngressRequest {
	t.Helper()
	return app.TaskWaitEventIngressRequest{TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision,
		WaitSequence: wait.WaitSequence, EventID: mustID(t, domain.NewOperationID), EventType: "resource_changed",
		SourceKind: task.TaskWaitEventSourceApp, SourceID: source, SourceAuthorizationVersion: 1}
}

func recordTrustedStepWaitEventForTest(t *testing.T, store *Store, request app.TaskWaitEventIngressRequest) {
	t.Helper()
	ctx := context.Background()
	version, err := store.AuthorizeTaskWaitEvent(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	event := task.TaskWaitEvent{TaskID: request.TaskID, OwnerID: request.OwnerID, TaskRevision: request.TaskRevision,
		TaskAuthorizationVersion: version, WaitSequence: request.WaitSequence, EventID: request.EventID,
		EventType: request.EventType, SourceKind: request.SourceKind, SourceID: request.SourceID,
		SourceAuthorizationVersion: request.SourceAuthorizationVersion}
	var accepted bool
	err = store.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		accepted, err = recordTaskPlanStepWaitEventInTx(ctx, tx, event)
		return err
	})
	if err != nil || !accepted {
		t.Fatalf("record trusted fixture event: accepted=%t err=%v", accepted, err)
	}
}

func TestTaskPlanStepWaitRegistrationAtomicallyBindsAuthorizedWebhook(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	f.createWebhook(t, f.current.ID, f.current.OwnerID)
	source := app.TaskPlanStepWaitSourceRequest{Kind: task.TaskWaitEventSourceWebhook, ID: "e1234567", EventType: "resource_changed"}
	registration := f.prepareRegistration(t, "a", now, []app.TaskPlanStepWaitSourceRequest{source})
	wait, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, registration)
	if err != nil {
		t.Fatalf("register with authorized source: %v", err)
	}
	var sourceVersion int64
	err = f.agent.route.store.pool.QueryRow(ctx, `SELECT source_authorization_version FROM task_plan_step_wait_sources
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND source_kind='webhook' AND source_id='e1234567'`,
		wait.TaskID, wait.TaskRevision, wait.WaitSequence).Scan(&sourceVersion)
	if err != nil || sourceVersion != 1 {
		t.Fatalf("registration did not bind live source version: version=%d err=%v", sourceVersion, err)
	}
	if replay, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, registration); err != nil || replay.WaitSequence != wait.WaitSequence {
		t.Fatalf("identical registration did not replay: %+v %v", replay, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false
WHERE owner_id=$1 AND source_kind='webhook' AND source_id='e1234567'`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, registration); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("replay silently rebound revoked source: %v", err)
	}

	unsupported := app.TaskPlanStepWaitSourceRequest{Kind: task.TaskWaitEventSourceApp, ID: "app-source", EventType: "resource_changed"}
	other := f.prepareRegistration(t, "b", now, []app.TaskPlanStepWaitSourceRequest{unsupported})
	if _, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, other); domain.CodeOf(err) != domain.CodeUnsupported {
		t.Fatalf("unsupported app source was not rejected: %v", err)
	}
	var exists bool
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_waits
WHERE task_id=$1 AND child_session_id=$2 AND call_id=$3)`, other.Wait.TaskID, other.ChildSessionID, other.Wait.CallID).Scan(&exists); err != nil || exists {
		t.Fatalf("failed source registration persisted a wait: exists=%t err=%v", exists, err)
	}
}

func TestTaskPlanStepWaitLookupPreservesExactCallAndAuthorization(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	wait, registration := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	request := app.TaskPlanStepWaitLookup{Fence: f.agent.fence, ChildSessionID: wait.ChildSessionID, CallID: wait.CallID}
	check := func(state task.WaitState) app.TaskPlanStepWaitLookupResult {
		t.Helper()
		got, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, request)
		if err != nil || !found || got.Wait.State != state || got.Wait.AttemptID != wait.AttemptID ||
			got.Wait.WaitSequence != wait.WaitSequence || got.Wait.ChildSessionID != wait.ChildSessionID ||
			!bytes.Equal(got.AdmissionDigest, registration.AdmissionDigest) || len(got.RequestDigest) != 32 {
			t.Fatalf("lookup %s: found=%t result=%+v err=%v", state, found, got, err)
		}
		return got
	}
	if got := check(task.WaitStatePrepared); len(got.Sources) != 0 || got.ReadyEvent != nil {
		t.Fatalf("prepared wait reported a source event: %+v", got)
	}
	unknown := request
	unknown.CallID = "other-call"
	if _, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, unknown); err != nil || found {
		t.Fatalf("unknown call selected a wait: found=%t err=%v", found, err)
	}
	f.activate(t, wait)
	if got := check(task.WaitStateActive); len(got.Sources) != 0 || got.ReadyEvent != nil {
		t.Fatalf("unbound active wait reported a source event: %+v", got)
	}
	f.bind(t, wait, "lookup-source")
	if got := check(task.WaitStateActive); len(got.Sources) != 1 || got.ReadyEvent != nil {
		t.Fatalf("active wait source: %+v", got)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	event := taskPlanWaitEvent(t, wait, "lookup-source")
	if accepted, err := ingress.Record(ctx, event); err != nil || !accepted {
		t.Fatalf("record event: %t %v", accepted, err)
	}
	if got := check(task.WaitStateReady); got.ReadyEvent == nil || got.ReadyEvent.EventID != event.EventID ||
		got.ReadyEvent.SourceID != event.SourceID || got.ReadyEvent.TaskRevision != wait.TaskRevision {
		t.Fatalf("ready wait lost event identity: %+v", got)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false
WHERE owner_id=$1 AND source_kind='app' AND source_id='lookup-source'`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, request); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("revoked source was returned by lookup: %v", err)
	}
}

func TestTaskPlanStepWaitLookupRejectsExpiredRegistration(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.activate(t, wait)
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_plan_step_waits SET created_at=clock_timestamp()-interval '8 days',
expires_at=clock_timestamp()-interval '1 second' WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence); err != nil {
		t.Fatal(err)
	}
	request := app.TaskPlanStepWaitLookup{Fence: f.agent.fence, ChildSessionID: wait.ChildSessionID, CallID: wait.CallID}
	if _, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, request); domain.CodeOf(err) != domain.CodeConflict || found {
		t.Fatalf("expired wait was considered recoverable: found=%t err=%v", found, err)
	}
}

func TestTaskPlanStepWaitExactIngressAndIndependentSteps(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	a, input := f.register(t, "a", now)
	b, _ := f.register(t, "b", now)
	if a.WaitSequence == b.WaitSequence || a.AttemptID == b.AttemptID {
		t.Fatal("independent waits shared an identity")
	}
	if replay, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, input); err != nil || replay.WaitSequence != a.WaitSequence {
		t.Fatalf("wait registration replay: %+v %v", replay, err)
	}
	f.bind(t, a, "condition-a")
	f.bind(t, b, "condition-b")
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	event := taskPlanWaitEvent(t, a, "condition-a")
	if accepted, err := ingress.Record(ctx, event); err != nil || !accepted {
		t.Fatalf("early event: %t %v", accepted, err)
	}
	if got := f.activate(t, a); got.State != task.WaitStateReady {
		t.Fatalf("early event lost during activation: %+v", got)
	}
	if got := f.activate(t, b); got.State != task.WaitStateActive {
		t.Fatalf("other wait state: %+v", got)
	}
	if accepted, err := ingress.Record(ctx, event); err != nil || !accepted {
		t.Fatalf("same event replay: %t %v", accepted, err)
	}
	wrong := taskPlanWaitEvent(t, b, "condition-a")
	if _, err := ingress.Record(ctx, wrong); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wrong source woke another wait: %v", err)
	}
	var status, first, second string
	var eventCount int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT (SELECT status FROM tasks WHERE id=$1),
 (SELECT state FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2),
 (SELECT state FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$3),
 (SELECT count(*) FROM task_plan_step_wait_events WHERE task_id=$1)`, a.TaskID, a.WaitSequence, b.WaitSequence).
		Scan(&status, &first, &second, &eventCount); err != nil || status != "running" || first != "ready" || second != "active" || eventCount != 1 {
		t.Fatalf("waits affected independent work: task=%q first=%q second=%q events=%d err=%v", status, first, second, eventCount, err)
	}
}

func TestTaskPlanStepWaitRenewalAndEventSerialize(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	wait, _ := f.register(t, "a", now)
	f.bind(t, wait, "renewal-source")
	f.activate(t, wait)
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	event := taskPlanWaitEvent(t, wait, "renewal-source")
	start := make(chan struct{})
	var wg sync.WaitGroup
	var renewErr, eventErr error
	var accepted bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, renewErr = f.agent.route.store.RenewTaskPlanStepWait(ctx, app.TaskPlanStepWaitRenewal{
			TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
			ExpiresAt: now.Add(4 * 24 * time.Hour)})
	}()
	go func() { defer wg.Done(); <-start; accepted, eventErr = ingress.Record(ctx, event) }()
	close(start)
	wg.Wait()
	if eventErr != nil || !accepted || renewErr != nil && domain.CodeOf(renewErr) != domain.CodeConflict {
		t.Fatalf("event/renewal race event=%t err=%v renew=%v", accepted, eventErr, renewErr)
	}
	var state string
	var events, bindings int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT (SELECT state FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2),
 (SELECT count(*) FROM task_plan_step_wait_events WHERE task_id=$1 AND wait_seq=$2),
 (SELECT count(*) FROM task_plan_step_wait_sources WHERE task_id=$1 AND wait_seq=$2)`, wait.TaskID, wait.WaitSequence).
		Scan(&state, &events, &bindings); err != nil || state != "ready" || events != 1 || bindings != 1 {
		t.Fatalf("event was lost during renewal: state=%q events=%d bindings=%d err=%v", state, events, bindings, err)
	}
}

func TestTaskPlanStepWaitMissedRenewalAndRevocationFailClosed(t *testing.T) {
	for _, change := range []string{"expired registration", "revoked source", "changed source version", "revoked token"} {
		t.Run(change, func(t *testing.T) {
			f := newTaskPlanStepWaitFixture(t)
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Microsecond)
			wait, _ := f.register(t, "a", now)
			f.bind(t, wait, "expiry-source")
			f.activate(t, wait)
			event := taskPlanWaitEvent(t, wait, "expiry-source")
			switch change {
			case "expired registration":
				// Move database timestamps instead of sleeping for days; this models
				// downtime after the last valid registration has already elapsed.
				if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_plan_step_waits SET created_at=clock_timestamp()-interval '8 days',
expires_at=clock_timestamp()-interval '1 second' WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence); err != nil {
					t.Fatal(err)
				}
				_, err := f.agent.route.store.RenewTaskPlanStepWait(ctx, app.TaskPlanStepWaitRenewal{TaskID: wait.TaskID,
					OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence, ExpiresAt: now.Add(3 * 24 * time.Hour)})
				if domain.CodeOf(err) != domain.CodeConflict {
					t.Fatalf("expired registration blindly renewed: %v", err)
				}
			case "revoked source":
				if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false
WHERE owner_id=$1 AND source_kind='app' AND source_id='expiry-source'`, wait.OwnerID); err != nil {
					t.Fatal(err)
				}
			case "changed source version":
				if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET authorization_version=2
WHERE owner_id=$1 AND source_kind='app' AND source_id='expiry-source'`, wait.OwnerID); err != nil {
					t.Fatal(err)
				}
			case "revoked token":
				if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, f.agent.task.Authorization.TokenID); err != nil {
					t.Fatal(err)
				}
			}
			if change != "expired registration" {
				_, err := f.agent.route.store.RenewTaskPlanStepWait(ctx, app.TaskPlanStepWaitRenewal{TaskID: wait.TaskID,
					OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence, ExpiresAt: now.Add(3 * 24 * time.Hour)})
				if err == nil {
					t.Fatal("renewal accepted revoked authorization or changed source version")
				}
			}
			ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := ingress.Record(ctx, event)
			if err == nil || accepted {
				t.Fatalf("stale or revoked wait accepted event: accepted=%t err=%v", accepted, err)
			}
			var state string
			var events int
			if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT (SELECT state FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2),
 (SELECT count(*) FROM task_plan_step_wait_events WHERE task_id=$1 AND wait_seq=$2)`, wait.TaskID, wait.WaitSequence).
				Scan(&state, &events); err != nil || state != "active" || events != 0 {
				t.Fatalf("stale wait changed: state=%q events=%d err=%v", state, events, err)
			}
		})
	}
}

// Trigger modifications lock event_triggers before their shared source grant.
// Renewal and wake validation must use that same order to avoid deadlocks.
func TestTaskPlanStepWaitWebhookRevocationLockOrder(t *testing.T) {
	for _, operation := range []string{"renew", "wake"} {
		t.Run(operation, func(t *testing.T) {
			f := newTaskPlanStepWaitFixture(t)
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Microsecond)
			wait, _ := f.register(t, "a", now)
			f.bindWebhook(t, wait)
			f.activate(t, wait)
			if operation == "wake" {
				event := taskPlanWaitEvent(t, wait, "e1234567")
				event.SourceKind = task.TaskWaitEventSourceWebhook
				recordTrustedStepWaitEventForTest(t, f.agent.route.store, event)
			}
			tx, err := f.agent.route.store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			var blockerPID int
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `UPDATE event_triggers SET enabled=false,revision=2 WHERE id='e1234567' AND owner_id=$1`, wait.OwnerID); err != nil {
				t.Fatal(err)
			}
			workCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			finished := make(chan error, 1)
			go func() {
				if operation == "renew" {
					_, err := f.agent.route.store.RenewTaskPlanStepWait(workCtx, app.TaskPlanStepWaitRenewal{
						TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence,
						ExpiresAt: now.Add(3 * 24 * time.Hour)})
					finished <- err
					return
				}
				finished <- f.agent.route.store.WithTx(workCtx, func(workerTx pgx.Tx) error {
					if err := lockCurrentTaskPlanStepWait(workCtx, workerTx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.WaitSequence); err != nil {
						return err
					}
					return lockCurrentTaskPlanStepWaitWakeSource(workCtx, workerTx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.WaitSequence, wait.AuthorizationVersion, "")
				})
			}()
			deadline := time.Now().Add(4 * time.Second)
			for {
				var blocked bool
				err := f.agent.route.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
WHERE $1=ANY(pg_blocking_pids(pid)) AND query LIKE '%FROM event_triggers WHERE id=%')`, blockerPID).Scan(&blocked)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-finished:
					t.Fatalf("operation finished before trigger lock: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("operation did not wait on trigger")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := tx.Exec(workCtx, `UPDATE task_wait_event_sources SET authorization_version=2,enabled=false
WHERE owner_id=$1 AND source_kind='webhook' AND source_id='e1234567'`, wait.OwnerID); err != nil {
				t.Fatalf("source revoke blocked by reverse lock order: %v", err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-finished; domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("revoked trigger still accepted: %v", err)
			}
		})
	}
}

func TestTaskPlanStepWaitClaimRechecksWebhookConfiguration(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for webhook", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.bindWebhook(t, wait)
	f.activate(t, wait)
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	stopTaskPlanStepWaitAgent(t, f)
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, taskPlanStepWaitReleaseCommand(t, f)); err != nil {
		t.Fatal(err)
	}
	event := taskPlanWaitEvent(t, wait, "e1234567")
	event.SourceKind = task.TaskWaitEventSourceWebhook
	recordTrustedStepWaitEventForTest(t, f.agent.route.store, event)
	// Even if the registry was not updated, configuration itself must be current.
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE event_triggers SET enabled=false WHERE id='e1234567' AND owner_id=$1`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-disabled-webhook", time.Minute); err != nil || found {
		t.Fatalf("disabled webhook allowed claim: found=%t err=%v", found, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE event_triggers SET enabled=true WHERE id='e1234567' AND owner_id=$1`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-enabled-webhook", time.Minute); err != nil || !found {
		t.Fatalf("authorized webhook did not allow claim: found=%t err=%v", found, err)
	}
}

func TestTaskPlanStepWaitClaimRechecksMonitorConfiguration(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for monitor", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	value, idempotency := monitorRecordForTest(t, wait.OwnerID, f.current.ConversationID, monitor.ModeOnce, time.Now().Add(time.Hour))
	value.Condition.Task.TaskID = wait.TaskID
	value.Condition.Task.TaskRevision = wait.TaskRevision
	value.Condition.Task.ExpectedTaskState = task.StatusQueued
	value.AuthorizationVersion = f.agent.fence.AuthorizationVersion
	value.Action = monitor.Action{Kind: monitor.ActionResume, TaskID: wait.TaskID, TaskRevision: wait.TaskRevision,
		WaitSequence: wait.WaitSequence, EventType: "resource_changed"}
	if _, _, err := f.agent.route.store.CreateMonitor(ctx, value, idempotency); err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	var bindings int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_step_wait_sources
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND source_kind='monitor'
AND source_id=$5 AND source_authorization_version=$6 AND event_type='resource_changed'`, wait.TaskID, wait.OwnerID,
		wait.TaskRevision, wait.WaitSequence, value.ID, value.Generation).Scan(&bindings); err != nil || bindings != 1 {
		t.Fatalf("Monitor did not atomically bind the step wait: count=%d err=%v", bindings, err)
	}
	f.activate(t, wait)
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	stopTaskPlanStepWaitAgent(t, f)
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, taskPlanStepWaitReleaseCommand(t, f)); err != nil {
		t.Fatal(err)
	}
	claims, err := f.agent.route.store.ClaimDueMonitors(ctx, 1, "step-wait-monitor", time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim monitor: %v %v", claims, err)
	}
	observation := monitor.Observation{Outcome: monitor.OutcomeSatisfied, CheckedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if _, committed, err := f.agent.route.store.CommitMonitorObservation(ctx, value.ID, wait.OwnerID, *claims[0].Lease, observation, 30*time.Second); err != nil || !committed {
		t.Fatalf("commit monitor observation: %t %v", committed, err)
	}
	var eventID string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT id FROM monitor_action_outbox WHERE monitor_id=$1 AND owner_id=$2`, value.ID, wait.OwnerID).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	event := taskPlanWaitEvent(t, wait, value.ID)
	event.EventID, event.SourceKind, event.SourceAuthorizationVersion = eventID, task.TaskWaitEventSourceMonitor, value.Generation
	if accepted, err := ingress.Record(ctx, event); err != nil || !accepted {
		t.Fatalf("record monitor event: %t %v", accepted, err)
	}
	// Model downtime after the monitor has delivered its event but before the
	// dispatcher has repaired the durable outbox receipt.
	if _, err := f.agent.route.store.pool.Exec(ctx, `WITH simulated AS (SELECT clock_timestamp()-interval '1 second' AS expiry)
UPDATE monitors SET created_at=simulated.expiry-interval '1 hour',expires_at=simulated.expiry,
policy_json=jsonb_set(policy_json,'{ExpiresAt}',to_jsonb(simulated.expiry)) FROM simulated
WHERE id=$1 AND owner_id=$2`, value.ID, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.ClaimDueMonitors(ctx, 1, "expired-step-monitor", time.Minute); err != nil {
		t.Fatalf("scan expired monitors: %v", err)
	}
	actionClaims, err := f.agent.route.store.ClaimMonitorActions(ctx, "step-wait-action", 1, time.Minute)
	if err != nil || len(actionClaims) != 1 {
		t.Fatalf("claim monitor action: %v %v", actionClaims, err)
	}
	if accepted, err := f.agent.route.store.HasAcceptedMonitorWaitEvent(ctx, actionClaims[0]); err != nil || !accepted {
		t.Fatalf("recover monitor event receipt: %t %v", accepted, err)
	}
	if err := f.agent.route.store.CompleteMonitorAction(ctx, actionClaims[0]); err != nil {
		t.Fatalf("complete exact monitor action: %v", err)
	}
	var sourceEnabled bool
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT enabled FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='monitor' AND source_id=$2`, wait.OwnerID, value.ID).Scan(&sourceEnabled); err != nil || !sourceEnabled {
		t.Fatalf("completed monitor lost its pending wake authorization: %t %v", sourceEnabled, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false
WHERE owner_id=$1 AND source_kind='monitor' AND source_id=$2`, wait.OwnerID, value.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-revoked-monitor", time.Minute); err != nil || found {
		t.Fatalf("revoked monitor allowed claim: found=%t err=%v", found, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=true
WHERE owner_id=$1 AND source_kind='monitor' AND source_id=$2`, wait.OwnerID, value.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate stale configuration even if its source registry has not changed.
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE monitors SET status='paused',next_check_at=NULL WHERE id=$1 AND owner_id=$2`, value.ID, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-paused-monitor", time.Minute); err != nil || found {
		t.Fatalf("paused monitor allowed claim: found=%t err=%v", found, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE monitors SET status='satisfied',next_check_at=NULL WHERE id=$1 AND owner_id=$2`, value.ID, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-valid-monitor", time.Minute); err != nil || !found {
		t.Fatalf("authorized monitor did not allow claim: found=%t err=%v", found, err)
	}
}

func stopTaskPlanStepWaitAgent(t *testing.T, f taskPlanStepWaitFixture) {
	t.Helper()
	key := make([]byte, 32)
	key[0] = 0x53
	nonce := make([]byte, 32)
	nonce[0] = 0x39
	auth, err := app.NewAgentStopAuthenticator(f.agent.fence.SupervisorID, key)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewAgentInstanceService(f.agent.route.store, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ConfirmStopped(context.Background(), signAgentLifecycleReceipt(t, key, f.agent.fence, nonce)); err != nil {
		t.Fatal(err)
	}
}

func taskPlanStepWaitReleaseCommand(t *testing.T, f taskPlanStepWaitFixture) app.TaskPlanStepWaitRelease {
	t.Helper()
	var through int64
	var digest []byte
	if err := f.agent.route.store.pool.QueryRow(context.Background(), `SELECT checkpoint_through_seq,checkpoint_digest FROM tasks WHERE id=$1`, f.current.ID).
		Scan(&through, &digest); err != nil {
		t.Fatal(err)
	}
	return app.TaskPlanStepWaitRelease{Fence: f.agent.fence, TaskRevision: *f.current.CurrentRevision,
		RootCheckpointThrough: through, RootCheckpointDigest: digest}
}

func TestTaskPlanStepWaitReleaseRejectsRunnableWork(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.bind(t, wait, "release-source")
	f.activate(t, wait)
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	command := taskPlanStepWaitReleaseCommand(t, f)
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, command); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("released before stop proof: %v", err)
	}
	stopTaskPlanStepWaitAgent(t, f)
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, command); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("released while other steps are runnable: %v", err)
	}
	var status string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id=$1`, f.current.ID).Scan(&status); err != nil || status != "running" {
		t.Fatalf("rejected release changed Task: %q %v", status, err)
	}
}

func TestTaskPlanStepWaitReleasePreflightKeepsAgentActive(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for condition", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.activate(t, wait)
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	command := taskPlanStepWaitReleaseCommand(t, f)
	if ready, err := f.agent.route.store.CanReleaseTaskPlanStepWaits(ctx, command); err != nil || ready {
		t.Fatalf("unbound wait allowed release preflight: ready=%t err=%v", ready, err)
	}
	f.bind(t, wait, "preflight-source")
	if ready, err := f.agent.route.store.CanReleaseTaskPlanStepWaits(ctx, command); err != nil || !ready {
		t.Fatalf("safe wait did not allow release preflight: ready=%t err=%v", ready, err)
	}
	var status, instance string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT t.status,a.state FROM tasks t JOIN task_agent_instances a
ON a.task_id=t.id AND a.agent_generation=t.agent_generation WHERE t.id=$1`, wait.TaskID).Scan(&status, &instance); err != nil || status != "running" || instance != "active" {
		t.Fatalf("preflight changed execution: Task=%s Agent=%s err=%v", status, instance, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false
WHERE owner_id=$1 AND source_kind='app' AND source_id='preflight-source'`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if ready, err := f.agent.route.store.CanReleaseTaskPlanStepWaits(ctx, command); err != nil || ready {
		t.Fatalf("revoked wait allowed release preflight: ready=%t err=%v", ready, err)
	}
}

func TestTaskPlanStepWaitReleasePreflightOnlyExemptsExactBackgroundDelegate(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for condition", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.bind(t, wait, "delegate-preflight")
	f.activate(t, wait)
	call := f.agent.call("wait-child-a", "dsh_delegate", `{"objective":"wait"}`)
	admitted, err := f.agent.route.store.AdmitAgentToolCall(ctx, call, false)
	if err != nil || admitted.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit root delegate: %+v %v", admitted, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_sessions SET is_background=true WHERE task_id=$1 AND session_id=$2`,
		wait.TaskID, wait.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	command := taskPlanStepWaitReleaseCommand(t, f)
	check := func(want bool, label string) {
		t.Helper()
		ready, err := f.agent.route.store.CanReleaseTaskPlanStepWaits(ctx, command)
		if err != nil || ready != want {
			t.Fatalf("%s: ready=%t want=%t err=%v", label, ready, want, err)
		}
	}
	check(true, "exact reserved background delegate")
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_sessions SET is_background=false WHERE task_id=$1 AND session_id=$2`, wait.TaskID, wait.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	check(false, "non-background child")
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_sessions SET is_background=true,spawn_key='other-spawn' WHERE task_id=$1 AND session_id=$2`, wait.TaskID, wait.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	check(false, "different child spawn")
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_sessions SET spawn_key='wait-child-a' WHERE task_id=$1 AND session_id=$2`, wait.TaskID, wait.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state='unknown',unknown_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2`, wait.TaskID, app.AgentOperationKey(call.CallID)); err != nil {
		t.Fatal(err)
	}
	check(false, "unknown root delegate")
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state='reserved'
WHERE task_id=$1 AND operation_key=$2`, wait.TaskID, app.AgentOperationKey(call.CallID)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state='unknown',unknown_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2`, wait.TaskID, app.AgentOperationKey(wait.CallID)); err != nil {
		t.Fatal(err)
	}
	check(false, "unknown wait invocation")
}

func TestTaskPlanStepWaitReleaseAndExactReadyClaim(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for condition", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.bind(t, wait, "claim-source")
	f.activate(t, wait)
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	command := taskPlanStepWaitReleaseCommand(t, f)
	stopTaskPlanStepWaitAgent(t, f)
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, command); err != nil {
		t.Fatalf("release stopped waiting Task: %v", err)
	}
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, command); err != nil {
		t.Fatalf("release replay: %v", err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-before-event", time.Minute); err != nil || found {
		t.Fatalf("active wait was claimed: found=%t err=%v", found, err)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	event := taskPlanWaitEvent(t, wait, "claim-source")
	if accepted, err := ingress.Record(ctx, event); err != nil || !accepted {
		t.Fatalf("ready event: accepted=%t err=%v", accepted, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false
WHERE owner_id=$1 AND source_kind='app' AND source_id='claim-source'`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-revoked", time.Minute); err != nil || found {
		t.Fatalf("revoked source allowed claim: found=%t err=%v", found, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=true
WHERE owner_id=$1 AND source_kind='app' AND source_id='claim-source'`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `INSERT INTO task_agent_tool_call_usage
(task_id,owner_id,initiator_id,operation_key,request_digest,task_revision,agent_session_id,work_chain_id,state,evidence,unknown_at)
VALUES($1,$2,$3,'agent:unreconciled-test',decode(repeat('01',32),'hex'),$4,$5,'test','unknown','test',clock_timestamp())`,
		wait.TaskID, wait.OwnerID, f.current.InitiatorID, wait.TaskRevision, wait.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-unknown", time.Minute); err != nil || found {
		t.Fatalf("unknown child operation allowed claim: found=%t err=%v", found, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state='not_dispatched',not_dispatched_at=clock_timestamp()
WHERE task_id=$1 AND operation_key='agent:unreconciled-test'`, wait.TaskID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-ready", time.Minute)
	if err != nil || !found || claimed.ID != wait.TaskID {
		t.Fatalf("ready wait not claimable: task=%q found=%t err=%v", claimed.ID, found, err)
	}
	var state string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT state FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2`,
		wait.TaskID, wait.WaitSequence).Scan(&state); err != nil || state != "ready" {
		t.Fatalf("claim consumed wake prematurely: %q %v", state, err)
	}
}

func TestTaskPlanStepWaitClaimRequiresStoppedAgentProof(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for condition", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.bind(t, wait, "stop-proof-source")
	f.activate(t, wait)
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := ingress.Record(ctx, taskPlanWaitEvent(t, wait, "stop-proof-source")); err != nil || !accepted {
		t.Fatalf("event: %t %v", accepted, err)
	}
	// A corrupted or legacy queued row must not bypass the Agent stop proof.
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE tasks SET status='queued',waiting_reason='plan_step_waits',
lease_owner='',lease_expires_at=NULL WHERE id=$1`, wait.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "wait-reclaim-missing-proof", time.Minute); err != nil || found {
		t.Fatalf("ready wait without stop proof was claimed: found=%t err=%v", found, err)
	}
}

func TestTaskPlanStepWaitRejectsEventReuseAcrossWaitContracts(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.bind(t, wait, "cross-contract-source")
	f.activate(t, wait)
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	stepEvent := taskPlanWaitEvent(t, wait, "cross-contract-source")
	if accepted, err := ingress.Record(ctx, stepEvent); err != nil || !accepted {
		t.Fatalf("step event: %t %v", accepted, err)
	}
	oldSeq := wait.WaitSequence + 100
	if _, err := f.agent.route.store.pool.Exec(ctx, `INSERT INTO task_external_waits
(task_id,owner_id,task_revision,wait_seq,operation_key,request_digest,lease_owner,lease_version,authorization_version,
agent_instance_id,agent_generation,agent_session_id,checkpoint_through_sequence,checkpoint_digest,
blocked_requirement_ids,resource_ids,wake_event_types,expires_at,expiry_action,state,call_id)
SELECT task_id,owner_id,task_revision,$3,$4,request_digest,lease_owner,lease_version,authorization_version,
agent_instance_id,agent_generation,root_session_id,checkpoint_through_sequence,checkpoint_digest,
blocked_requirement_ids,resource_ids,wake_event_types,clock_timestamp()+interval '1 day',expiry_action,'expired','legacy-wait-call'
FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence, oldSeq, mustID(t, domain.NewOperationID)); err != nil {
		t.Fatal(err)
	}
	legacyEvent := task.TaskWaitEvent{TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision,
		TaskAuthorizationVersion: wait.AuthorizationVersion, WaitSequence: oldSeq, EventID: stepEvent.EventID,
		EventType: stepEvent.EventType, SourceKind: stepEvent.SourceKind, SourceID: stepEvent.SourceID,
		SourceAuthorizationVersion: stepEvent.SourceAuthorizationVersion}
	if _, err := f.agent.route.store.RecordTaskWaitEvent(ctx, legacyEvent); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("step event reused for whole Task: %v", err)
	}
	legacyEvent.EventID = mustID(t, domain.NewOperationID)
	if _, err := f.agent.route.store.pool.Exec(ctx, `INSERT INTO task_external_wait_events
(task_id,owner_id,task_revision,task_authorization_version,wait_seq,event_id,event_type,source_kind,source_id,source_authorization_version)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, legacyEvent.TaskID, legacyEvent.OwnerID, legacyEvent.TaskRevision,
		legacyEvent.TaskAuthorizationVersion, legacyEvent.WaitSequence, legacyEvent.EventID, legacyEvent.EventType,
		string(legacyEvent.SourceKind), legacyEvent.SourceID, legacyEvent.SourceAuthorizationVersion); err != nil {
		t.Fatal(err)
	}
	legacyEvent.WaitSequence = wait.WaitSequence
	if _, err := f.agent.route.store.RecordTaskPlanStepWaitEvent(ctx, legacyEvent); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("whole Task event reused for step: %v", err)
	}
}
