package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestTaskStreamStopsAfterConversationPrivacyBlock(t *testing.T) {
	for _, source := range []string{"stage", "turn"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			f := newCloudDSHStreamFixture(t)
			if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
				t.Fatalf("initial stream: appended=%t err=%v", appended, err)
			}
			var before string
			if err := f.route.store.pool.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE id=$1`, f.delta.MessageID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
				if source == "stage" {
					insertBlockedTaskConversationStage(t, ctx, tx, f.route, f.conversationID)
				} else {
					insertBlockedTaskConversationTurnFence(t, ctx, tx, f.route, f.conversationID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			after := f.delta
			after.Text = "must not be published"
			if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, after); err != nil || appended {
				t.Fatalf("blocked stream: appended=%t err=%v", appended, err)
			}
			if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, after); err != nil || appended {
				t.Fatalf("blocked stream replay: appended=%t err=%v", appended, err)
			}
			var content, status, taskStatus string
			var reason *string
			var privacyEvents int
			if err := f.route.store.pool.QueryRow(ctx, `SELECT m.content,m.output_status,t.status,t.conversation_delivery_blocked_reason,
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.event_type='task.status'
 AND e.payload='{"status":"running","reason":"privacy_context_blocked"}'::jsonb)
FROM conversation_messages m JOIN tasks t ON t.id=m.task_id WHERE m.id=$1`, f.delta.MessageID).
				Scan(&content, &status, &taskStatus, &reason, &privacyEvents); err != nil || content != before || status != "interrupted" ||
				taskStatus != "running" || reason == nil || *reason != "privacy_context_blocked" || privacyEvents != 1 {
				t.Fatalf("blocked stream state changed or lost its fact: status=%q task=%q reason=%v privacy_events=%d err=%v", status, taskStatus, reason, privacyEvents, err)
			}
		})
	}
}

func TestTaskStreamIgnoresDifferentBlockedConversation(t *testing.T) {
	ctx := context.Background()
	f := newCloudDSHStreamFixture(t)
	other := createMainConversationForTest(t, f.route.store, f.task.OwnerID)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.task.OwnerID,
		ActorID: f.task.InitiatorID, ConversationID: other.ID, Role: conversation.RoleUser,
		Content: "A different conversation.", ModelID: "p1234567", SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		insertBlockedTaskConversationTurnFence(t, ctx, tx, f.route, other.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("another conversation blocked this Task stream: appended=%t err=%v", appended, err)
	}
}

func TestTaskStreamAndPrivacyBlockSerializeBeforePublishing(t *testing.T) {
	ctx := context.Background()
	f := newCloudDSHStreamFixture(t)
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial stream: appended=%t err=%v", appended, err)
	}
	blockTx, err := f.route.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blockTx.Rollback(ctx) }()
	if _, err := blockTx.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, f.conversationID); err != nil {
		t.Fatal(err)
	}
	insertBlockedTaskConversationTurnFence(t, ctx, blockTx, f.route, f.conversationID)
	done := make(chan error, 1)
	go func() {
		delta := f.delta
		delta.Text = "must not be published"
		appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, delta)
		if err == nil && appended {
			err = context.Canceled // sentinel: a post-block delta escaped
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("stream escaped before the blocking transaction committed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := blockTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("blocked stream was not safely stopped: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream remained blocked after the privacy transaction committed")
	}
}
