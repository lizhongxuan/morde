package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func registerTimerWait(t *testing.T, f taskPlanStepWaitFixture, step string, recheckAt time.Time,
	sources []app.TaskPlanStepWaitSourceRequest) app.TaskPlanStepWait {
	t.Helper()
	input := f.prepareRegistration(t, step, time.Now().UTC().Truncate(time.Microsecond), sources)
	if !recheckAt.IsZero() {
		input.Wait.RecheckAt = &recheckAt
	}
	wait, err := f.agent.route.store.RegisterTaskPlanStepWait(context.Background(), input)
	if err != nil {
		t.Fatalf("register timer wait: %v", err)
	}
	f.activate(t, wait)
	return wait
}

func TestTaskPlanStepWaitTimerRecheckIsDurableAndExact(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Recheck condition", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait := registerTimerWait(t, f, "a", time.Now().Add(-time.Second), nil)
	const workers = 4
	var wg sync.WaitGroup
	results := make([]bool, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = f.agent.route.store.ClaimDuePlanStepWait(ctx)
		}(i)
	}
	wg.Wait()
	count := 0
	for i, result := range results {
		if errs[i] != nil {
			t.Fatalf("timer scanner %d: %v", i, errs[i])
		}
		if result {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("concurrent scanners committed %d receipts", count)
	}
	lookup, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, app.TaskPlanStepWaitLookup{
		Fence: f.agent.fence, ChildSessionID: wait.ChildSessionID, CallID: wait.CallID})
	if err != nil || !found || lookup.Wait.State != task.WaitStateReady || lookup.ReadyEvent == nil ||
		lookup.ReadyEvent.SourceKind != task.TaskWaitEventSourceTimer || lookup.ReadyEvent.EventType != "recheck_due" {
		t.Fatalf("timer wake lacks exact recheck receipt: %+v found=%t err=%v", lookup, found, err)
	}
	var receipts, events int
	var status, attempt string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM task_plan_step_wait_timer_receipts WHERE task_id=$1 AND wait_seq=$2),
 (SELECT count(*) FROM task_plan_step_wait_events WHERE task_id=$1 AND wait_seq=$2),
 (SELECT status FROM tasks WHERE id=$1),(SELECT state FROM task_plan_node_attempts WHERE attempt_id=$3)`,
		wait.TaskID, wait.WaitSequence, wait.AttemptID).Scan(&receipts, &events, &status, &attempt); err != nil ||
		receipts != 1 || events != 1 || status != "running" || attempt != "running" {
		t.Fatalf("timer became completion or duplicated: receipt=%d event=%d Task=%s Attempt=%s err=%v", receipts, events, status, attempt, err)
	}
	if _, err := f.agent.route.store.RecordTaskPlanStepWaitEvent(ctx, *lookup.ReadyEvent); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("caller forged a timer event: %v", err)
	}
}

func TestTaskPlanStepWaitTimerRecoversParkedTaskAfterDowntime(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Recheck after restart", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait := registerTimerWait(t, f, "a", time.Now().Add(time.Hour), nil)
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	stopTaskPlanStepWaitAgent(t, f)
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, taskPlanStepWaitReleaseCommand(t, f)); err != nil {
		t.Fatalf("park timer wait: %v", err)
	}
	// Simulate a restart after the original registration lease expired. The
	// explicit recheck is still due and no business deadline was crossed.
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_plan_step_waits
SET created_at=clock_timestamp()-interval '3 days',expires_at=clock_timestamp()-interval '1 second',
recheck_at=clock_timestamp()-interval '1 hour' WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence); err != nil {
		t.Fatal(err)
	}
	if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
		t.Fatalf("recover overdue timer: handled=%t err=%v", handled, err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "timer-restart-worker", time.Minute); err != nil || !found {
		t.Fatalf("claim stopped Task after timer receipt: found=%t err=%v", found, err)
	}
	var attemptID, eventType string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT w.attempt_id,receipt.event_type FROM task_plan_step_waits w
JOIN task_plan_step_wait_timer_receipts receipt USING(task_id,task_revision,wait_seq)
WHERE w.task_id=$1 AND w.wait_seq=$2`, wait.TaskID, wait.WaitSequence).Scan(&attemptID, &eventType); err != nil ||
		attemptID != wait.AttemptID || eventType != "recheck_due" {
		t.Fatalf("restart changed Attempt or asserted success: attempt=%q event=%q err=%v", attemptID, eventType, err)
	}
}

func TestTaskPlanStepWaitTimerRenewsValidSourceAndReportsRevocation(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for source", Status: task.PlanStepPending}})
	ctx := context.Background()
	f.createWebhook(t, f.current.ID, f.current.OwnerID)
	source := app.TaskPlanStepWaitSourceRequest{Kind: task.TaskWaitEventSourceWebhook, ID: "e1234567", EventType: "resource_changed"}
	wait := registerTimerWait(t, f, "a", time.Time{}, []app.TaskPlanStepWaitSourceRequest{source})
	for n := 0; n < 2; n++ {
		if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_plan_step_waits SET created_at=clock_timestamp()-interval '3 days',
expires_at=clock_timestamp()-interval '1 second' WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence); err != nil {
			t.Fatal(err)
		}
		if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
			t.Fatalf("renew valid source %d: handled=%t err=%v", n, handled, err)
		}
		var active bool
		if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT state='active' AND expires_at>clock_timestamp()
AND attempt_id=$3 AND NOT EXISTS(SELECT 1 FROM task_plan_step_wait_timer_receipts receipt
 WHERE receipt.task_id=w.task_id AND receipt.task_revision=w.task_revision AND receipt.wait_seq=w.wait_seq)
FROM task_plan_step_waits w WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence, wait.AttemptID).Scan(&active); err != nil || !active {
			t.Fatalf("renewal changed wait identity or produced completion: active=%t err=%v", active, err)
		}
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE event_triggers SET enabled=false,revision=revision+1
WHERE id='e1234567' AND owner_id=$1`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
		t.Fatalf("record revoked source: handled=%t err=%v", handled, err)
	}
	lookup, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, app.TaskPlanStepWaitLookup{
		Fence: f.agent.fence, ChildSessionID: wait.ChildSessionID, CallID: wait.CallID})
	if err != nil || !found || lookup.ReadyEvent == nil || lookup.ReadyEvent.SourceKind != task.TaskWaitEventSourceTimer ||
		lookup.ReadyEvent.EventType != "source_changed" {
		t.Fatalf("revoked source was not reported as a recheck: %+v found=%t err=%v", lookup, found, err)
	}
	assertStepWaitIssue(t, f, wait, "step_wait_source_changed")
}

func TestTaskPlanStepWaitTimerRejectsRevokedTaskAuthorization(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait := registerTimerWait(t, f, "a", time.Now().Add(-time.Second), nil)
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, f.agent.task.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
		t.Fatalf("revoked Task authorization was not surfaced: handled=%t err=%v", handled, err)
	}
	var state string
	var count int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT state,(SELECT count(*) FROM task_plan_step_wait_timer_receipts
WHERE task_id=$1 AND wait_seq=$2) FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence).
		Scan(&state, &count); err != nil || state != "active" || count != 0 {
		t.Fatalf("revoked Task wait changed: state=%s receipts=%d err=%v", state, count, err)
	}
	assertStepWaitIssue(t, f, wait, "step_wait_authorization_changed")
}

func TestTaskPlanStepWaitTimerDoesNotExceedBusinessDeadline(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait := registerTimerWait(t, f, "a", time.Now().Add(-time.Second), nil)
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_plan_step_waits SET created_at=clock_timestamp()-interval '3 days',
recheck_at=clock_timestamp()-interval '2 days',expires_at=clock_timestamp()-interval '1 day',
business_deadline_at=clock_timestamp()-interval '1 hour' WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence); err != nil {
		t.Fatal(err)
	}
	if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
		t.Fatalf("expired business deadline was not surfaced: handled=%t err=%v", handled, err)
	}
	var state, status string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT w.state,t.status FROM task_plan_step_waits w
JOIN tasks t ON t.id=w.task_id WHERE w.task_id=$1 AND w.wait_seq=$2`, wait.TaskID, wait.WaitSequence).
		Scan(&state, &status); err != nil || state != "active" || status != "running" {
		t.Fatalf("business deadline was silently completed: wait=%s task=%s err=%v", state, status, err)
	}
	assertStepWaitIssue(t, f, wait, "step_wait_deadline_reached")
}

func TestTaskPlanStepWaitSourceChangeSupersedesUncommittedWake(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Recheck", Status: task.PlanStepPending}})
	ctx := context.Background()
	f.createWebhook(t, f.current.ID, f.current.OwnerID)
	source := app.TaskPlanStepWaitSourceRequest{Kind: task.TaskWaitEventSourceWebhook, ID: "e1234567", EventType: "resource_changed"}
	wait := registerTimerWait(t, f, "a", time.Now().Add(-time.Second), []app.TaskPlanStepWaitSourceRequest{source})
	if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
		t.Fatalf("record initial recheck: %t %v", handled, err)
	}
	lookup := app.TaskPlanStepWaitLookup{Fence: f.agent.fence, ChildSessionID: wait.ChildSessionID, CallID: wait.CallID}
	initial, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, lookup)
	if err != nil || !found || initial.ReadyEvent == nil || initial.ReadyEvent.EventType != "recheck_due" {
		t.Fatalf("initial recheck: %+v %t %v", initial, found, err)
	}
	if _, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, app.TaskPlanChildWaitRebind{Fence: f.agent.fence,
		AttemptID: wait.AttemptID, WaitSequence: wait.WaitSequence}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE event_triggers SET enabled=false,revision=revision+1
WHERE id='e1234567' AND owner_id=$1`, wait.OwnerID); err != nil {
		t.Fatal(err)
	}
	if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
		t.Fatalf("record newer source change: %t %v", handled, err)
	}
	latest, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, lookup)
	if err != nil || !found || latest.ReadyEvent == nil || latest.ReadyEvent.EventType != "source_changed" {
		t.Fatalf("source change did not supersede recheck: %+v %t %v", latest, found, err)
	}
	fence := app.AgentCheckpointFence{TaskID: f.agent.fence.TaskID, OwnerID: f.agent.fence.OwnerID,
		InitiatorID: f.agent.fence.InitiatorID, AgentInstanceID: f.agent.fence.AgentInstanceID, AgentGeneration: f.agent.fence.AgentGeneration,
		AgentSessionID: wait.ChildSessionID, AgentRootSessionID: f.agent.fence.AgentSessionID, AuthorizationVersion: f.agent.fence.AuthorizationVersion,
		LeaseOwner: f.agent.fence.LeaseOwner, LeaseVersion: f.agent.fence.LeaseVersion, EngineVersion: f.agent.fence.EngineVersion,
		ProfileVersion: f.agent.fence.ProfileVersion}
	makeCommand := func(eventID, result string) app.AgentCheckpointCommand {
		payload := []byte(fmt.Sprintf(`{"header":{"id":%q},"from_seq":1,"events":[{"seq":1,"type":"tool/result","data":{"text":%q}}]}`, wait.ChildSessionID, result))
		digest, resultDigest := sha256.Sum256(payload), sha256.Sum256([]byte(result))
		receipt := app.TaskPlanStepWaitConsumption{Fence: f.agent.fence, TaskRevision: wait.TaskRevision, AttemptID: wait.AttemptID,
			WaitSequence: wait.WaitSequence, ChildSessionID: wait.ChildSessionID, EventID: eventID, CheckpointThrough: 1,
			CheckpointDigest: digest[:], ResultDigest: resultDigest[:]}
		return app.AgentCheckpointCommand{Fence: fence, From: 1, Through: 1, Digest: digest[:], Payload: payload, PlanChildWait: &receipt}
	}
	if _, err := f.checkpoints.Save(ctx, makeCommand(initial.ReadyEvent.EventID, "Scheduled recheck")); !errors.Is(err, app.ErrTaskPlanStepWaitWakeSuperseded) {
		t.Fatalf("stale recheck checkpoint was not fenced: %v", err)
	}
	var head int64
	var state string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT child.checkpoint_through_seq,w.state FROM task_plan_step_waits w
JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.session_id=w.child_session_id
WHERE w.task_id=$1 AND w.wait_seq=$2`, wait.TaskID, wait.WaitSequence).Scan(&head, &state); err != nil || head != 0 || state != "ready" {
		t.Fatalf("stale checkpoint leaked: head=%d state=%s err=%v", head, state, err)
	}
	assertStepWaitIssue(t, f, wait, "step_wait_source_changed")
	if _, err := f.checkpoints.Save(ctx, makeCommand(latest.ReadyEvent.EventID, "Source changed; ask user")); err != nil {
		t.Fatalf("checkpoint source-change result: %v", err)
	}
	var sequence int64
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT event_seq FROM tasks WHERE id=$1`, wait.TaskID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	if issue, err := f.agent.route.store.ReadTaskPlanStepWaitIssue(ctx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.AuthorizationVersion, sequence); err != nil || issue != "" {
		t.Fatalf("consumed source-change issue remained visible: %q %v", issue, err)
	}
}

func assertStepWaitIssue(t *testing.T, f taskPlanStepWaitFixture, wait app.TaskPlanStepWait, expected string) {
	t.Helper()
	ctx := context.Background()
	var sequence int64
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT event_seq FROM tasks WHERE id=$1`, wait.TaskID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	reason, err := f.agent.route.store.ReadTaskPlanStepWaitIssue(ctx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.AuthorizationVersion, sequence)
	if err != nil || reason != expected {
		t.Fatalf("wait issue: got=%q want=%q err=%v", reason, expected, err)
	}
	service, err := app.NewTaskService(f.agent.route.store, k4FixtureAuthorization{}, testConfiguredModelCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: wait.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t8765432"}
	details, err := service.Get(ctx, principal, wait.TaskID)
	if err != nil || details.Attention == nil || details.Attention.Reason != expected || details.Attention.Action != nil ||
		details.Attention.EventSequence != sequence {
		t.Fatalf("authorized Task did not project exact issue: %+v err=%v", details.Attention, err)
	}
	var count int
	var eventType, eventReason string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT count(*),max(event.event_type),max(event.payload->>'reason')
FROM task_plan_step_wait_issues issue JOIN task_events event ON event.task_id=issue.task_id AND event.sequence=issue.event_sequence
WHERE issue.task_id=$1 AND issue.wait_seq=$2 AND issue.reason=$3`, wait.TaskID, wait.WaitSequence, expected).
		Scan(&count, &eventType, &eventReason); err != nil || count != 1 || eventType != "task.wait" || eventReason != expected {
		t.Fatalf("issue/event mismatch: count=%d event=%q reason=%q err=%v", count, eventType, eventReason, err)
	}
	if foreign, err := f.agent.route.store.ReadTaskPlanStepWaitIssue(ctx, wait.TaskID, "u0000000", wait.TaskRevision, wait.AuthorizationVersion, sequence); err != nil || foreign != "" {
		t.Fatalf("foreign issue read returned %q: %v", foreign, err)
	}
	if other, err := f.agent.route.store.ReadTaskPlanStepWaitIssue(ctx, wait.TaskID, wait.OwnerID, wait.TaskRevision, wait.AuthorizationVersion, sequence-1); err != nil || other != "" {
		t.Fatalf("stale Task snapshot received issue %q: %v", other, err)
	}
}
