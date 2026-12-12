package postgres

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type stepWaitWebhookFixture struct {
	triggerID  string
	principal  identity.Principal
	secret     []byte
	deliveries *app.EventTriggerDeliveryService
}

func createStepWaitWebhookFixture(t *testing.T, f taskPlanStepWaitFixture) stepWaitWebhookFixture {
	t.Helper()
	ctx := context.Background()
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x57}, 32))
	if err != nil {
		t.Fatal(err)
	}
	triggers, err := app.NewEventTriggerService(f.agent.route.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: f.current.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: testSessionTokenID(f.current.OwnerID)}
	created, err := triggers.Create(ctx, principal, app.CreateEventTriggerCommand{IdempotencyKey: "o8234567",
		Name: "Step wait webhook", TargetConversationID: f.current.ConversationID,
		Protocol: eventtrigger.EventTriggerProtocolGeneric, EventTypes: []string{"build.completed"},
		Action: eventtrigger.ActionWakeWait, ActionEventType: "resource_changed", Instruction: "Recheck build"})
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	if _, err := triggers.SetEnabled(ctx, principal, created.Trigger.ID, true, app.EventTriggerRevisionCommand{ExpectedRevision: 1}); err != nil {
		t.Fatalf("enable webhook: %v", err)
	}
	secret, err := base64.RawURLEncoding.DecodeString(created.Secret)
	if err != nil {
		t.Fatal(err)
	}
	deliveries, err := app.NewEventTriggerDeliveryService(f.agent.route.store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	return stepWaitWebhookFixture{triggerID: created.Trigger.ID, principal: principal, secret: secret, deliveries: deliveries}
}

func TestTaskPlanStepWaitWebhookDeliveryFansOutOnlyToBoundSteps(t *testing.T) {
	steps := []task.PlanStep{{ID: "a", Title: "Wait A", Status: task.PlanStepPending},
		{ID: "b", Title: "Wait B", Status: task.PlanStepPending}, {ID: "c", Title: "Unbound", Status: task.PlanStepPending},
		{ID: "d", Title: "Late binding", Status: task.PlanStepPending}, {ID: "e", Title: "Equal timestamp", Status: task.PlanStepPending}}
	f := newTaskPlanStepWaitFixtureWithSteps(t, steps)
	ctx := context.Background()
	hook := createStepWaitWebhookFixture(t, f)
	source := app.TaskPlanStepWaitSourceRequest{Kind: task.TaskWaitEventSourceWebhook, ID: hook.triggerID, EventType: "resource_changed"}
	now := time.Now().UTC().Truncate(time.Microsecond)
	registerBound := func(step string) app.TaskPlanStepWait {
		t.Helper()
		input := f.prepareRegistration(t, step, now, []app.TaskPlanStepWaitSourceRequest{source})
		wait, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, input)
		if err != nil {
			t.Fatalf("register bound step %s: %v", step, err)
		}
		f.activate(t, wait)
		return wait
	}
	a, b := registerBound("a"), registerBound("b")
	unbound, _ := f.register(t, "c", now)
	f.activate(t, unbound)
	body := []byte(fmt.Sprintf(`{"event_type":"build.completed","task_id":%q,"task_revision":%d,"wait_sequence":%d}`,
		unbound.TaskID, unbound.TaskRevision, unbound.WaitSequence))
	receipt, err := hook.deliveries.Accept(ctx, hook.triggerID,
		signEventDeliveryForTest(t, hook.secret, time.Now().UTC(), "step-build-1", "build.completed", body))
	if err != nil {
		t.Fatalf("accept signed webhook: %v", err)
	}
	late := registerBound("d")
	equal := registerBound("e")
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_plan_step_wait_sources binding SET created_at=outbox.created_at+interval '1 second'
FROM event_trigger_delivery_outbox outbox WHERE outbox.receipt_id=$1 AND binding.task_id=$2 AND binding.wait_seq=$3
AND binding.source_kind='webhook' AND binding.source_id=$4`, receipt.ReceiptID, late.TaskID, late.WaitSequence, hook.triggerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_plan_step_wait_sources binding SET created_at=outbox.created_at
FROM event_trigger_delivery_outbox outbox WHERE outbox.receipt_id=$1 AND binding.task_id=$2 AND binding.wait_seq=$3
AND binding.source_kind='webhook' AND binding.source_id=$4`, receipt.ReceiptID, equal.TaskID, equal.WaitSequence, hook.triggerID); err != nil {
		t.Fatal(err)
	}
	claims, err := hook.deliveries.Claim(ctx, "step-webhook-worker", 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim signed webhook: %d %v", len(claims), err)
	}
	payload, err := hook.deliveries.OpenPayload(claims[0])
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := app.NewEventTriggerDeliveryDispatcher(f.agent.route.store, ingress)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 2; n++ {
		if err := dispatcher.Dispatch(ctx, claims[0], payload); err != nil {
			t.Fatalf("dispatch signed webhook %d: %v", n, err)
		}
	}
	var mappingCount, distinctIDs int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT count(*),count(DISTINCT event_id)
FROM task_plan_step_wait_delivery_receipts WHERE receipt_id=$1 AND task_id=$2`, receipt.ReceiptID, a.TaskID).
		Scan(&mappingCount, &distinctIDs); err != nil || mappingCount != 3 || distinctIDs != 3 {
		t.Fatalf("fanout receipt mapping: count=%d distinct=%d err=%v", mappingCount, distinctIDs, err)
	}
	for _, expected := range []struct {
		wait  app.TaskPlanStepWait
		state string
	}{{a, "ready"}, {b, "ready"}, {unbound, "active"}, {late, "active"}, {equal, "ready"}} {
		var state string
		if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT state FROM task_plan_step_waits
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, expected.wait.TaskID, expected.wait.TaskRevision, expected.wait.WaitSequence).Scan(&state); err != nil || state != expected.state {
			t.Fatalf("step %s got state %q want %q: %v", expected.wait.PlanStepID, state, expected.state, err)
		}
	}
	// A signed body naming an unbound Step does not authorize that Step.
	request := taskPlanWaitEvent(t, unbound, hook.triggerID)
	request.SourceKind, request.SourceAuthorizationVersion = task.TaskWaitEventSourceWebhook, 2
	if _, err := ingress.Record(ctx, request); domain.CodeOf(err) == "" || err == nil {
		t.Fatalf("unbound payload target was authorized: %v", err)
	}
	if _, err := f.agent.route.store.SetEventTriggerEnabled(ctx, f.current.OwnerID, hook.triggerID, false, 2, hook.principal.TokenID); err != nil {
		t.Fatal(err)
	}
	lookup := app.TaskPlanStepWaitLookup{Fence: f.agent.fence, ChildSessionID: a.ChildSessionID, CallID: a.CallID}
	if _, _, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, lookup); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("revoked source still authorized a ready Step: %v", err)
	}
	// Revocation after a delivered event must not strand the Step forever;
	// the server records a separate source-changed recheck, not success.
	for n := 0; n < 4; n++ {
		if handled, err := f.agent.route.store.ClaimDuePlanStepWait(ctx); err != nil || !handled {
			t.Fatalf("record source change %d: handled=%t err=%v", n, handled, err)
		}
	}
	recovered, found, err := f.agent.route.store.LookupTaskPlanStepWait(ctx, lookup)
	if err != nil || !found || recovered.ReadyEvent == nil || recovered.ReadyEvent.SourceKind != task.TaskWaitEventSourceTimer ||
		recovered.ReadyEvent.EventType != "source_changed" {
		t.Fatalf("source revocation was not surfaced as a recheck: %+v found=%t err=%v", recovered, found, err)
	}
}

func TestTaskPlanStepWaitWebhookRegistrationAndRevocationSerialize(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "First wait", Status: task.PlanStepPending},
		{ID: "b", Title: "Second wait", Status: task.PlanStepPending}})
	ctx := context.Background()
	hook := createStepWaitWebhookFixture(t, f)
	source := app.TaskPlanStepWaitSourceRequest{Kind: task.TaskWaitEventSourceWebhook, ID: hook.triggerID, EventType: "resource_changed"}
	input := f.prepareRegistration(t, "a", time.Now().UTC().Truncate(time.Microsecond), []app.TaskPlanStepWaitSourceRequest{source})
	blocker, err := f.agent.route.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	var blockerPID int
	if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.Exec(ctx, `SELECT id FROM event_triggers WHERE id=$1 FOR SHARE`, hook.triggerID); err != nil {
		t.Fatal(err)
	}
	wait, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, input)
	if err != nil {
		t.Fatalf("register while source is shared: %v", err)
	}
	f.activate(t, wait)
	body := []byte(`{"event_type":"build.completed"}`)
	type acceptResult struct {
		receipt app.EventTriggerDeliveryReceipt
		err     error
	}
	accept := make(chan acceptResult, 1)
	command := signEventDeliveryForTest(t, hook.secret, time.Now().UTC(), "serialize-1", "build.completed", body)
	go func() {
		receipt, err := hook.deliveries.Accept(ctx, hook.triggerID, command)
		accept <- acceptResult{receipt: receipt, err: err}
	}()
	awaitWebhookBlock(t, f.agent.route.store, blockerPID, accept)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	accepted := <-accept
	if accepted.err != nil {
		t.Fatalf("accept after registration: %v", accepted.err)
	}
	claims, err := hook.deliveries.Claim(ctx, "serialize-worker", 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim webhook: %d %v", len(claims), err)
	}
	payload, err := hook.deliveries.OpenPayload(claims[0])
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := app.NewEventTriggerDeliveryDispatcher(f.agent.route.store, ingress)
	if err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(ctx, claims[0], payload); err != nil {
		t.Fatalf("dispatch after registration: %v", err)
	}
	var received bool
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_delivery_receipts
WHERE receipt_id=$1 AND task_id=$2 AND wait_seq=$3)`, accepted.receipt.ReceiptID, wait.TaskID, wait.WaitSequence).Scan(&received); err != nil || !received {
		t.Fatalf("registered wait missed later receipt: %t %v", received, err)
	}

	second := f.prepareRegistration(t, "b", time.Now().UTC().Truncate(time.Microsecond), []app.TaskPlanStepWaitSourceRequest{source})
	secondWait, err := f.agent.route.store.RegisterTaskPlanStepWait(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	f.activate(t, secondWait)
	secondBody := []byte(`{"event_type":"build.completed","build":2}`)
	if _, err := hook.deliveries.Accept(ctx, hook.triggerID,
		signEventDeliveryForTest(t, hook.secret, time.Now().UTC(), "serialize-2", "build.completed", secondBody)); err != nil {
		t.Fatal(err)
	}
	secondClaims, err := hook.deliveries.Claim(ctx, "serialize-worker-2", 1)
	if err != nil || len(secondClaims) != 1 {
		t.Fatalf("claim second webhook: %d %v", len(secondClaims), err)
	}
	secondPayload, err := hook.deliveries.OpenPayload(secondClaims[0])
	if err != nil {
		t.Fatal(err)
	}
	revoke, err := f.agent.route.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = revoke.Rollback(ctx) }()
	if err := revoke.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}
	if _, err := revoke.Exec(ctx, `UPDATE event_triggers SET enabled=false,revision=revision+1 WHERE id=$1`, hook.triggerID); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- dispatcher.Dispatch(ctx, secondClaims[0], secondPayload) }()
	awaitWebhookBlock(t, f.agent.route.store, blockerPID, finished)
	if _, err := revoke.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false,authorization_version=authorization_version+1
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2`, f.current.OwnerID, hook.triggerID); err != nil {
		t.Fatal(err)
	}
	if err := revoke.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err == nil {
		t.Fatal("concurrently revoked webhook was treated as accepted")
	}
	var state string
	var count int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT state,(SELECT count(*) FROM task_plan_step_wait_events
WHERE task_id=$1 AND wait_seq=$2) FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2`, secondWait.TaskID, secondWait.WaitSequence).
		Scan(&state, &count); err != nil || state != "active" || count != 0 {
		t.Fatalf("revocation race changed wait: state=%s events=%d err=%v", state, count, err)
	}
}

func awaitWebhookBlock[T any](t *testing.T, store *Store, blockerPID int, finished <-chan T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		err := store.pool.QueryRow(context.Background(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
WHERE $1=ANY(pg_blocking_pids(pid)) AND query LIKE '%FROM event_triggers WHERE id=%')`, blockerPID).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-finished:
			t.Fatal("webhook operation finished before its trigger lock")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("webhook operation did not wait for its trigger")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
