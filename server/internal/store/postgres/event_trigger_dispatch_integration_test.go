package postgres

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
)

func TestEventTriggerCreateTaskDispatchAndLeaseRecoveryAreExactlyOnce(t *testing.T) {
	fixture := newEventTriggerDispatchIntegrationFixture(t, eventtrigger.ActionCreateTask)
	ctx := context.Background()
	body := []byte(`{"build_id":"build-19","result":"failed"}`)
	accepted, err := fixture.deliveries.Accept(ctx, string(fixture.trigger.Config.ID),
		signEventDeliveryForTest(t, fixture.secret, time.Now().UTC(), "build-19", "build.completed", body))
	if err != nil || accepted.Status != eventtrigger.DeliveryPending {
		t.Fatalf("accept create_task delivery = %+v, %v", accepted, err)
	}
	claims, err := fixture.deliveries.Claim(ctx, "create-task-worker", 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim create_task delivery = %d, %v", len(claims), err)
	}
	payload, err := fixture.deliveries.OpenPayload(claims[0])
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := app.NewTaskWaitEventIngress(fixture.store, fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := app.NewEventTriggerDeliveryDispatcher(fixture.store, ingress)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(fixture.store, k4FixtureAuthorization{}, testConfiguredModelCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.SetTaskSubmitter(tasks); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(ctx, claims[0], payload); err != nil {
		t.Fatalf("dispatch create_task: %v (cause: %v)", err, errors.Unwrap(err))
	}

	// Simulate process loss after the Task transaction committed but before the
	// delivery receipt was acknowledged. Claiming an expired lease reconciles the
	// committed source mapping without redispatching the Task.
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE event_trigger_delivery_outbox
SET lease_until=clock_timestamp()-interval '1 second' WHERE receipt_id=$1`, accepted.ReceiptID); err != nil {
		t.Fatal(err)
	}
	if recovered, err := fixture.deliveries.Claim(ctx, "create-task-recovery", 1); err != nil || len(recovered) != 0 {
		t.Fatalf("completed create_task receipt was reclaimed: %#v, %v", recovered, err)
	}
	var firstStatus string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT status FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, accepted.ReceiptID).Scan(&firstStatus); err != nil ||
		firstStatus != string(eventtrigger.DeliveryDispatched) {
		t.Fatalf("create_task receipt after crash recovery = %q, err=%v", firstStatus, err)
	}

	// If the process dies after the source/Task transaction and the trigger is
	// revoked before lease recovery, the durable mapping still proves success.
	secondBody := []byte(`{"build_id":"build-20","result":"passed"}`)
	secondReceipt, err := fixture.deliveries.Accept(ctx, string(fixture.trigger.Config.ID),
		signEventDeliveryForTest(t, fixture.secret, time.Now().UTC(), "build-20", "build.completed", secondBody))
	if err != nil {
		t.Fatal(err)
	}
	secondClaim, err := fixture.deliveries.Claim(ctx, "create-task-worker-2", 1)
	if err != nil || len(secondClaim) != 1 {
		t.Fatalf("claim second create_task delivery = %d, %v", len(secondClaim), err)
	}
	secondPayload, err := fixture.deliveries.OpenPayload(secondClaim[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(ctx, secondClaim[0], secondPayload); err != nil {
		t.Fatalf("dispatch second create_task: %v", err)
	}
	if _, err := fixture.store.SetEventTriggerEnabled(ctx, fixture.owner.ID, string(fixture.trigger.Config.ID), false, 2,
		testSessionTokenID(fixture.owner.ID)); err != nil {
		t.Fatalf("revoke trigger after Task commit: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE event_trigger_delivery_outbox
SET lease_until=clock_timestamp()-interval '1 second' WHERE receipt_id=$1`, secondReceipt.ReceiptID); err != nil {
		t.Fatal(err)
	}
	if stale, err := fixture.deliveries.Claim(ctx, "create-task-stale-recovery", 1); err != nil || len(stale) != 0 {
		t.Fatalf("stale trigger replay claims = %#v, %v", stale, err)
	}
	var secondStatus string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT status FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, secondReceipt.ReceiptID).Scan(&secondStatus); err != nil ||
		secondStatus != string(eventtrigger.DeliveryDispatched) {
		t.Fatalf("completed source receipt after trigger revocation = %q, err=%v", secondStatus, err)
	}

	source, result, found, err := fixture.store.GetTaskSubmissionSource(ctx, fixture.owner.ID,
		string(fixture.trigger.Config.ID), accepted.ReceiptID)
	if err != nil || !found || result.Task.ID == "" || result.Message.TaskID != result.Task.ID ||
		source.ReceiptID != accepted.ReceiptID || !strings.Contains(result.Task.Objective, "<untrusted_event_payload") {
		t.Fatalf("durable create_task result = found %t, source=%#v, task=%#v, err=%v", found, source, result.Task, err)
	}
	var taskCount, messageCount int
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE owner_id=$1 AND conversation_id=$2`,
		fixture.owner.ID, fixture.conversation.ID).Scan(&taskCount); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE owner_id=$1 AND conversation_id=$2 AND task_id=$3`,
		fixture.owner.ID, fixture.conversation.ID, result.Task.ID).Scan(&messageCount); err != nil {
		t.Fatal(err)
	}
	if taskCount != 2 || messageCount != 1 {
		t.Fatalf("recovered create_task side effects = tasks %d, first task messages %d; want 2/1", taskCount, messageCount)
	}
	var status string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT status FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, accepted.ReceiptID).Scan(&status); err != nil ||
		status != string(eventtrigger.DeliveryDispatched) {
		t.Fatalf("create_task receipt status = %q, err=%v", status, err)
	}
}

func TestEventTriggerPostOnlyStoresVisibleMessageOnceAndExcludesItFromModelContext(t *testing.T) {
	fixture := newEventTriggerDispatchIntegrationFixture(t, eventtrigger.ActionPostOnly)
	ctx := context.Background()
	body := []byte(`{"build_id":"build-20","result":"passed"}`)
	accepted, err := fixture.deliveries.Accept(ctx, string(fixture.trigger.Config.ID),
		signEventDeliveryForTest(t, fixture.secret, time.Now().UTC(), "build-20", "build.completed", body))
	if err != nil || accepted.Status != eventtrigger.DeliveryPending {
		t.Fatalf("accept post_only delivery = %+v, %v", accepted, err)
	}
	claims, err := fixture.deliveries.Claim(ctx, "post-only-worker", 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim post_only delivery = %d, %v", len(claims), err)
	}
	payload, err := fixture.deliveries.OpenPayload(claims[0])
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := app.NewTaskWaitEventIngress(fixture.store, fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := app.NewEventTriggerDeliveryDispatcher(fixture.store, ingress)
	if err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.SetPostOnlyWriter(fixture.deliveries); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(ctx, claims[0], payload); err != nil {
		t.Fatalf("dispatch post_only: %v", err)
	}
	var messageID string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT result_message_id FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, accepted.ReceiptID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE event_trigger_delivery_outbox
SET lease_until=clock_timestamp()-interval '1 second' WHERE receipt_id=$1`, accepted.ReceiptID); err != nil {
		t.Fatal(err)
	}
	if recovered, err := fixture.deliveries.Claim(ctx, "post-only-recovery", 1); err != nil || len(recovered) != 0 {
		t.Fatalf("completed post_only receipt was reclaimed: %#v, %v", recovered, err)
	}
	secondBody := []byte(`{"build_id":"build-21","result":"passed"}`)
	secondReceipt, err := fixture.deliveries.Accept(ctx, string(fixture.trigger.Config.ID),
		signEventDeliveryForTest(t, fixture.secret, time.Now().UTC(), "build-21", "build.completed", secondBody))
	if err != nil {
		t.Fatal(err)
	}
	secondClaim, err := fixture.deliveries.Claim(ctx, "post-only-worker-2", 1)
	if err != nil || len(secondClaim) != 1 {
		t.Fatalf("claim second post_only delivery = %d, %v", len(secondClaim), err)
	}
	secondPayload, err := fixture.deliveries.OpenPayload(secondClaim[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(ctx, secondClaim[0], secondPayload); err != nil {
		t.Fatalf("dispatch second post_only: %v", err)
	}
	if _, err := fixture.store.SetEventTriggerEnabled(ctx, fixture.owner.ID, string(fixture.trigger.Config.ID), false, 2,
		testSessionTokenID(fixture.owner.ID)); err != nil {
		t.Fatalf("revoke trigger after post_only commit: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE event_trigger_delivery_outbox
SET lease_until=clock_timestamp()-interval '1 second' WHERE receipt_id=$1`, secondReceipt.ReceiptID); err != nil {
		t.Fatal(err)
	}
	if stale, err := fixture.deliveries.Claim(ctx, "post-only-stale-recovery", 1); err != nil || len(stale) != 0 {
		t.Fatalf("stale post_only replay claims = %#v, %v", stale, err)
	}
	var secondStatus string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT status FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, secondReceipt.ReceiptID).Scan(&secondStatus); err != nil ||
		secondStatus != string(eventtrigger.DeliveryDispatched) {
		t.Fatalf("completed post_only receipt after trigger revocation = %q, err=%v", secondStatus, err)
	}

	var role, sourceKind, content, taskID string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT id,role,source_kind,content,COALESCE(task_id,'')
FROM conversation_messages WHERE owner_id=$1 AND conversation_id=$2 AND source_exchange_id=$3`,
		fixture.owner.ID, fixture.conversation.ID, accepted.ReceiptID).Scan(&messageID, &role, &sourceKind, &content, &taskID); err != nil {
		t.Fatal(err)
	}
	if role != "assistant" || sourceKind != "event_trigger" || taskID != "" ||
		!strings.Contains(content, "仅记录，不启动任务") || !strings.Contains(content, "<untrusted_event_payload") ||
		!strings.Contains(content, "build-20") {
		t.Fatalf("post_only message = id %q role %q source %q task %q content %q", messageID, role, sourceKind, taskID, content)
	}
	var messageCount, taskCount int
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE owner_id=$1 AND conversation_id=$2 AND source_exchange_id=$3`,
		fixture.owner.ID, fixture.conversation.ID, accepted.ReceiptID).Scan(&messageCount); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE owner_id=$1 AND conversation_id=$2`,
		fixture.owner.ID, fixture.conversation.ID).Scan(&taskCount); err != nil {
		t.Fatal(err)
	}
	if messageCount != 1 || taskCount != 0 {
		t.Fatalf("post_only side effects = messages %d, tasks %d; want 1/0", messageCount, taskCount)
	}
	visible, err := fixture.store.ListMessages(ctx, fixture.owner.ID, fixture.conversation.ID, app.PageRequest{Limit: 10})
	if err != nil || len(visible.Items) != 2 || visible.Items[0].ID == visible.Items[1].ID ||
		!strings.Contains(visible.Items[0].Content+visible.Items[1].Content, "build-20") ||
		!strings.Contains(visible.Items[0].Content+visible.Items[1].Content, "build-21") {
		t.Fatalf("visible post_only conversation messages = %#v, %v", visible, err)
	}
	tx, err := fixture.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("rollback context inspection transaction: %v", err)
		}
	})
	var through int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(sequence),0) FROM conversation_messages WHERE owner_id=$1 AND conversation_id=$2`,
		fixture.owner.ID, fixture.conversation.ID).Scan(&through); err != nil {
		t.Fatal(err)
	}
	contextMessages, err := readTaskConversationContextMessages(ctx, tx, fixture.owner.ID, fixture.conversation.ID, through, nil, false)
	if err != nil || len(contextMessages) != 0 {
		t.Fatalf("post_only data entered future model context: messages=%#v err=%v", contextMessages, err)
	}
}

type eventTriggerDispatchIntegrationFixture struct {
	store        *Store
	owner        identity.User
	conversation conversation.Conversation
	trigger      app.EventTriggerRecord
	deliveries   *app.EventTriggerDeliveryService
	secret       []byte
}

func newEventTriggerDispatchIntegrationFixture(t *testing.T, action eventtrigger.Action) eventTriggerDispatchIntegrationFixture {
	t.Helper()
	requireLocalEventTriggerTestDatabase(t)
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	conversationValue := createMainConversationForTest(t, store, owner.ID)
	if _, err := store.pool.Exec(ctx, `UPDATE conversations SET model_id='model-test' WHERE id=$1 AND owner_id=$2`, conversationValue.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x57}, 32))
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession, TokenID: testSessionTokenID(owner.ID)}
	triggerService, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	command := app.CreateEventTriggerCommand{
		IdempotencyKey: "o8234567", Name: "Integration build event", TargetConversationID: conversationValue.ID,
		Protocol: eventtrigger.EventTriggerProtocolGeneric, EventTypes: []string{"build.completed"}, Action: action,
		Instruction: "Review the received build result.",
	}
	if action == eventtrigger.ActionCreateTask {
		command.AllowedTools = []string{"morde_web_search"}
	}
	created, err := triggerService.Create(ctx, principal, command)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := triggerService.SetEnabled(ctx, principal, created.Trigger.ID, true, app.EventTriggerRevisionCommand{ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	trigger, err := store.GetEventTrigger(ctx, owner.ID, created.Trigger.ID)
	if err != nil || !trigger.Config.Enabled || trigger.Config.AuthorizationTokenID != principal.TokenID {
		t.Fatalf("load enabled event trigger = %#v, %v", trigger, err)
	}
	secret, err := base64.RawURLEncoding.DecodeString(created.Secret)
	if err != nil {
		t.Fatal(err)
	}
	deliveries, err := app.NewEventTriggerDeliveryService(store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	return eventTriggerDispatchIntegrationFixture{
		store: store, owner: owner, conversation: conversationValue,
		trigger: trigger, deliveries: deliveries, secret: secret,
	}
}
