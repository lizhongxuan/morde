package postgres

import (
	"context"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"

	"github.com/jackc/pgx/v5"
)

type missingProtectedAssistantOutputQueryer struct{}

type missingProtectedAssistantOutputRow struct{}

func (missingProtectedAssistantOutputQueryer) QueryRow(context.Context, string, ...any) pgx.Row {
	return missingProtectedAssistantOutputRow{}
}

func (missingProtectedAssistantOutputRow) Scan(...any) error {
	return pgx.ErrNoRows
}

func TestOpenTaskAssistantMessageUsesUnavailableNoticeWhenRecordMissing(t *testing.T) {
	ctx := context.Background()
	store := &Store{}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetOperationResultSealer(sealer); err != nil {
		t.Fatal(err)
	}

	ownerID, err := domain.NewUserID()
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := domain.NewTaskID()
	if err != nil {
		t.Fatal(err)
	}
	conversationID, err := domain.NewConversationID()
	if err != nil {
		t.Fatal(err)
	}
	messageID, err := domain.NewMessageID()
	if err != nil {
		t.Fatal(err)
	}
	const unavailableNotice = "回复内容暂不可用，请稍后重试。"
	message := conversation.Message{ID: messageID, OwnerID: ownerID, ConversationID: conversationID,
		Role: conversation.RoleAssistant, Content: "旧版未受保护的原文"}
	if err := store.openTaskAssistantMessage(ctx, missingProtectedAssistantOutputQueryer{}, &message, taskID, 1); err != nil {
		t.Fatalf("open assistant message without its protected record: %v", err)
	}
	if message.Content != unavailableNotice {
		t.Fatalf("message content = %q, want unavailable notice", message.Content)
	}
}

func TestListMessagesDoesNotFailWhenProtectedAssistantOutputIsMissing(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	claim := f.receive(t, "missing-protected-output-001", "run a task", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}

	var taskID string
	var revision int64
	if err := f.store.pool.QueryRow(ctx, `SELECT task.id,task.current_revision FROM tasks task
JOIN conversation_messages message ON message.task_id=task.id WHERE message.id=$1`, claim.Message.ID).Scan(&taskID, &revision); err != nil {
		t.Fatal(err)
	}
	var sequence int64
	if err := f.store.pool.QueryRow(ctx, `UPDATE conversations SET message_seq=message_seq+1 WHERE id=$1 RETURNING message_seq`,
		claim.Message.ConversationID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}

	messageID := mustID(t, domain.NewMessageID)
	const unavailableNotice = "回复内容暂不可用，请稍后重试。"
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO conversation_messages
(id,conversation_id,owner_id,role,content,task_id,model_id,source_kind,sequence,output_status,output_task_revision)
VALUES ($1,$2,$3,'assistant',$4,$5,$6,'task',$7,'interrupted',$8)`, messageID, claim.Message.ConversationID, f.ownerID,
		"旧版未受保护的原文", taskID, claim.Input.ModelID, sequence, revision); err != nil {
		t.Fatal(err)
	}

	page, err := f.store.ListMessages(ctx, f.ownerID, claim.Message.ConversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatalf("list conversation messages with missing protected output: %v", err)
	}
	for _, message := range page.Items {
		if message.ID == messageID {
			if message.Content != unavailableNotice {
				t.Fatalf("message content = %q, want unavailable notice", message.Content)
			}
			return
		}
	}
	t.Fatal("assistant message with a stored projection is missing from the page")
}
