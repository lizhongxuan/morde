package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/notification"
)

func terminalNotificationEvent(t *testing.T, f agentLifecycleFixture, sequence int64) notification.TaskEvent {
	t.Helper()
	events, err := f.store.ListUnprocessedNotificationEvents(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.TaskID == f.request.Fence.TaskID && event.Sequence == sequence {
			return event
		}
	}
	t.Fatal("terminal event missing from notification scan")
	return notification.TaskEvent{}
}

func TestTaskNotificationPrivacyBlockRecordsReceiptWithoutPublishing(t *testing.T) {
	for _, source := range []string{"stage", "turn"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			f := newAgentLifecycleFixture(t)
			sequence := commitTaskTerminalDeliveryFailure(t, f)
			event := terminalNotificationEvent(t, f, sequence)
			var priorChanges int
			if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM account_change_log WHERE owner_id=$1 AND object_type='task' AND object_id=$2`,
				event.OwnerID, event.TaskID).Scan(&priorChanges); err != nil {
				t.Fatal(err)
			}
			effect := notificationEffectForTest(t, event)
			if effect.Notification == nil {
				t.Fatal("terminal notification has no effect")
			}
			var conversationID string
			if err := f.store.pool.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1`, event.TaskID).Scan(&conversationID); err != nil {
				t.Fatal(err)
			}
			route := taskPrivacyRouteFixture(t, f)
			if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
				if source == "stage" {
					insertBlockedTaskConversationStage(t, ctx, tx, route, conversationID)
				} else {
					insertBlockedTaskConversationTurnFence(t, ctx, tx, route, conversationID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			consumed, err := f.store.ConsumeTaskNotificationEvent(ctx, event, effect.Notification, effect.ClosePending)
			if err != nil || !consumed {
				t.Fatalf("consume blocked event: consumed=%t err=%v", consumed, err)
			}
			if consumed, err := f.store.ConsumeTaskNotificationEvent(ctx, event, effect.Notification, effect.ClosePending); err != nil || consumed {
				t.Fatalf("blocked event replay: consumed=%t err=%v", consumed, err)
			}
			var notices, receipts, events, changes, privacyEvents int
			var state, reason string
			if err := f.store.pool.QueryRow(ctx, `SELECT t.status,t.conversation_delivery_blocked_reason,
(SELECT count(*) FROM notifications n WHERE n.task_id=t.id),
(SELECT count(*) FROM notification_event_receipts r WHERE r.task_id=t.id AND r.event_sequence=$2),
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.sequence=$2),
(SELECT count(*) FROM account_change_log l WHERE l.owner_id=t.owner_id AND l.object_type='task' AND l.object_id=t.id),
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.event_type='task.status'
 AND e.payload='{"status":"failed","reason":"privacy_context_blocked"}'::jsonb)
FROM tasks t WHERE t.id=$1`, event.TaskID, sequence).Scan(&state, &reason, &notices, &receipts, &events, &changes, &privacyEvents); err != nil {
				t.Fatal(err)
			}
			if state != "failed" || reason != "privacy_context_blocked" || notices != 0 || receipts != 1 || events != 1 ||
				changes != priorChanges+1 || privacyEvents != 1 {
				t.Fatalf("blocked notification state=%q reason=%q notices=%d receipts=%d source_events=%d privacy_events=%d changes=%d",
					state, reason, notices, receipts, events, privacyEvents, changes)
			}
		})
	}
}

func TestTaskNotificationIgnoresDifferentBlockedConversation(t *testing.T) {
	ctx := context.Background()
	f := newAgentLifecycleFixture(t)
	sequence := commitTaskTerminalDeliveryFailure(t, f)
	event := terminalNotificationEvent(t, f, sequence)
	effect := notificationEffectForTest(t, event)
	route := taskPrivacyRouteFixture(t, f)
	other := createMainConversationForTest(t, f.store, event.OwnerID)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: event.OwnerID,
		ActorID: event.OwnerID, ConversationID: other.ID, Role: conversation.RoleUser,
		Content: "A different conversation.", ModelID: "p1234567", SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		insertBlockedTaskConversationTurnFence(t, ctx, tx, route, other.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if consumed, err := f.store.ConsumeTaskNotificationEvent(ctx, event, effect.Notification, effect.ClosePending); err != nil || !consumed {
		t.Fatalf("consume event after unrelated conversation block: consumed=%t err=%v", consumed, err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE task_id=$1`, event.TaskID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unrelated block suppressed notification: count=%d err=%v", count, err)
	}
}

func TestTaskNotificationAndPrivacyBlockSerialize(t *testing.T) {
	ctx := context.Background()
	f := newAgentLifecycleFixture(t)
	sequence := commitTaskTerminalDeliveryFailure(t, f)
	event := terminalNotificationEvent(t, f, sequence)
	effect := notificationEffectForTest(t, event)
	var conversationID string
	if err := f.store.pool.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1`, event.TaskID).Scan(&conversationID); err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, conversationID); err != nil {
		t.Fatal(err)
	}
	insertBlockedTaskConversationTurnFence(t, ctx, tx, taskPrivacyRouteFixture(t, f), conversationID)
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	consumed, err := f.store.ConsumeTaskNotificationEvent(probe, event, effect.Notification, effect.ClosePending)
	cancel()
	if consumed || domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("publication raced an uncommitted privacy block: consumed=%t err=%v", consumed, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if consumed, err := f.store.ConsumeTaskNotificationEvent(ctx, event, effect.Notification, effect.ClosePending); err != nil || !consumed {
		t.Fatalf("retry after privacy block: consumed=%t err=%v", consumed, err)
	}
	var notices, receipts int
	if err := f.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM notifications WHERE task_id=$1),
(SELECT count(*) FROM notification_event_receipts WHERE task_id=$1 AND event_sequence=$2)`, event.TaskID, sequence).
		Scan(&notices, &receipts); err != nil || notices != 0 || receipts != 1 {
		t.Fatalf("raced block produced incorrect state: notices=%d receipts=%d err=%v", notices, receipts, err)
	}
}

func TestTaskNotificationIgnoresUnrelatedSameConversationRevocation(t *testing.T) {
	ctx := context.Background()
	f := newAgentLifecycleFixture(t)
	sequence := commitTaskTerminalDeliveryFailure(t, f)
	event := terminalNotificationEvent(t, f, sequence)
	effect := notificationEffectForTest(t, event)
	var conversationID string
	if err := f.store.pool.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1`, event.TaskID).Scan(&conversationID); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 1021, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertUnrelatedTaskPrivacyFence(t, ctx, tx, taskPrivacyRouteFixture(t, f), conversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 1022, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	if consumed, err := f.store.ConsumeTaskNotificationEvent(ctx, event, effect.Notification, effect.ClosePending); err != nil || !consumed {
		t.Fatalf("unrelated revoked Turn blocked Task notification: consumed=%t err=%v", consumed, err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE task_id=$1`, event.TaskID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unrelated revoked Turn suppressed Task notification: count=%d err=%v", count, err)
	}
}
