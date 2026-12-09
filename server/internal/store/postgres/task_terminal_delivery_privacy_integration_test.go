package postgres

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func taskPrivacyRouteFixture(t *testing.T, f agentLifecycleFixture) routeActionsTestFixture {
	t.Helper()
	var instanceID string
	if err := f.store.pool.QueryRow(context.Background(), `SELECT instance_id::text FROM service_identity WHERE singleton=true`).Scan(&instanceID); err != nil {
		t.Fatal(err)
	}
	return routeActionsTestFixture{store: f.store, ownerID: f.request.Fence.OwnerID, instanceID: instanceID}
}

func readyPrivacyTerminalDelivery(t *testing.T) (agentLifecycleFixture, routeActionsTestFixture, app.TaskTerminalDeliveryClaim, []byte, string, int64) {
	t.Helper()
	ctx := context.Background()
	f := newAgentLifecycleFixture(t)
	sequence := commitTaskTerminalDeliveryFailure(t, f)
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "privacy-terminal-publisher", time.Minute, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim terminal delivery: claims=%d err=%v", len(claims), err)
	}
	reply := "系统状态说明：任务执行失败，请检查后重试。"
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x2a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claims[0], app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState, Text: reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], ciphertext)
	if err != nil || !changed {
		t.Fatalf("prepare terminal delivery: changed=%t err=%v", changed, err)
	}
	return f, taskPrivacyRouteFixture(t, f), ready, ciphertext, reply, sequence
}

func TestTaskTerminalDeliveryPrivacyBlockPreservesEvidence(t *testing.T) {
	for _, source := range []string{"stage", "turn"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			f, route, ready, ciphertext, reply, sequence := readyPrivacyTerminalDelivery(t)
			var priorChanges int
			if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM account_change_log WHERE owner_id=$1 AND object_type='task' AND object_id=$2`,
				ready.OwnerID, ready.TaskID).Scan(&priorChanges); err != nil {
				t.Fatal(err)
			}
			if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
				if source == "stage" {
					insertBlockedTaskConversationStage(t, ctx, tx, route, ready.ConversationID)
				} else {
					insertBlockedTaskConversationTurnFence(t, ctx, tx, route, ready.ConversationID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
			if err != nil || published || messageID != "" {
				t.Fatalf("blocked delivery published: published=%t message=%q err=%v", published, messageID, err)
			}
			if replayed, replayMessage, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply); err != nil || replayed || replayMessage != "" {
				t.Fatalf("blocked delivery replay changed outcome: published=%t message=%q err=%v", replayed, replayMessage, err)
			}
			var state, reason, taskStatus, taskReason string
			var preserved []byte
			var messages, events, changes, privacyEvents int
			if err := f.store.pool.QueryRow(ctx, `SELECT o.state,o.blocked_reason,o.response_ciphertext,t.status,t.conversation_delivery_blocked_reason,
(SELECT count(*) FROM conversation_messages m WHERE m.task_id=t.id AND m.role='assistant'),
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.sequence=$2),
(SELECT count(*) FROM account_change_log l WHERE l.owner_id=t.owner_id AND l.object_type='task' AND l.object_id=t.id),
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.event_type='task.status'
 AND e.payload='{"status":"failed","reason":"privacy_context_blocked"}'::jsonb)
FROM task_terminal_delivery_outbox o JOIN tasks t ON t.id=o.task_id WHERE o.id=$1`, ready.DeliveryID, sequence).
				Scan(&state, &reason, &preserved, &taskStatus, &taskReason, &messages, &events, &changes, &privacyEvents); err != nil {
				t.Fatal(err)
			}
			if state != "invalidated" || reason != "privacy_context_blocked" || taskReason != reason ||
				taskStatus != "failed" || messages != 0 || events != 1 || changes != priorChanges+1 || privacyEvents != 1 ||
				!bytes.Equal(preserved, ciphertext) || bytes.Contains(preserved, []byte(reply)) {
				t.Fatalf("blocked delivery lost evidence or changed Task: state=%q reason=%q task=%q messages=%d source_events=%d privacy_events=%d changes=%d ciphertext_preserved=%t",
					state, reason, taskStatus, messages, events, privacyEvents, changes, bytes.Equal(preserved, ciphertext))
			}
		})
	}
}

func TestTaskTerminalDeliverySerializesWithPrivacyBlock(t *testing.T) {
	ctx := context.Background()
	f, route, ready, _, reply, _ := readyPrivacyTerminalDelivery(t)
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, ready.ConversationID); err != nil {
		t.Fatal(err)
	}
	insertBlockedTaskConversationTurnFence(t, ctx, tx, route, ready.ConversationID)
	type result struct {
		published bool
		messageID string
		err       error
	}
	done := make(chan result, 1)
	go func() {
		published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
		done <- result{published, messageID, err}
	}()
	select {
	case got := <-done:
		t.Fatalf("delivery escaped before block committed: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.published || got.messageID != "" {
			t.Fatalf("delivery escaped after block: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delivery remained locked after block committed")
	}
}

func TestTaskTerminalDeliveryIgnoresDifferentBlockedConversation(t *testing.T) {
	ctx := context.Background()
	f, route, ready, _, reply, _ := readyPrivacyTerminalDelivery(t)
	other := createMainConversationForTest(t, f.store, ready.OwnerID)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: ready.OwnerID,
		ActorID: ready.InitiatorID, ConversationID: other.ID, Role: conversation.RoleUser,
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
	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("other conversation blocked terminal delivery: published=%t message=%q err=%v", published, messageID, err)
	}
}

func TestTaskTerminalDeliveryIgnoresUnrelatedSameConversationRevocation(t *testing.T) {
	ctx := context.Background()
	f, route, ready, _, reply, _ := readyPrivacyTerminalDelivery(t)
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 1011, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertUnrelatedTaskPrivacyFence(t, ctx, tx, route, ready.ConversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 1012, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("unrelated revoked Turn blocked Task terminal delivery: published=%t message=%q err=%v", published, messageID, err)
	}
}
