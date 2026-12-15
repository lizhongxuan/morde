package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func insertPrivacyTaskMessage(t *testing.T, f resultAggregationFixture, taskID, actorID, content string, direct bool) string {
	t.Helper()
	ctx := context.Background()
	messageID := mustID(t, domain.NewMessageID)
	err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		storedTaskID := ""
		if direct {
			storedTaskID = taskID
		}
		if err := insertMessage(ctx, tx, conversation.Message{ID: messageID, OwnerID: f.ownerID, ActorID: actorID,
			ConversationID: f.conversation.ID, Role: conversation.RoleAssistant, TaskID: storedTaskID, Content: "protected projection"}); err != nil {
			return err
		}
		identity := taskAssistantOutputIdentity(taskAssistantOutputKindMessage, f.ownerID, taskID, f.conversation.ID, messageID, "", 0)
		record, err := f.store.sealTaskAssistantOutput(identity, content)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE conversation_messages SET content=$2 WHERE id=$1`, messageID, record.Projection); err != nil {
			return err
		}
		return f.store.saveTaskAssistantOutput(ctx, tx, identity, record)
	})
	if err != nil {
		t.Fatalf("insert protected task message: %v", err)
	}
	return messageID
}

func privacyMessageByID(t *testing.T, page app.MessagePage, id string) conversation.Message {
	t.Helper()
	for _, value := range page.Items {
		if value.ID == id {
			return value
		}
	}
	t.Fatalf("message %s was not present", id)
	return conversation.Message{}
}

func assertPrivacyBlockedMessage(t *testing.T, message conversation.Message, secrets ...string) {
	t.Helper()
	if !strings.Contains(message.Content, "隐私设置变化") || !strings.Contains(message.Content, "新建空白会话") ||
		len(message.Sources) != 0 || len(message.AttachmentIDs) != 0 || message.OutputStatus != "" ||
		message.OutputTaskRevision != nil || message.OutputResultEventSequence != nil {
		t.Fatalf("blocked message was not safely projected: %+v", message)
	}
	for _, secret := range secrets {
		if strings.Contains(message.Content, secret) {
			t.Fatalf("blocked message disclosed task content %q", secret)
		}
	}
}

func TestConversationMessagesHideBlockedTaskOutputsOnInitialRead(t *testing.T) {
	f := newResultAggregationFixture(t)
	ctx := context.Background()
	blocked := f.createTask(t, f.ownerID, "protected objective")
	ordinary := f.createTask(t, f.ownerID, "ordinary objective")
	directID := insertPrivacyTaskMessage(t, f, blocked.ID, f.ownerID, "direct private answer", true)
	derivedID := insertPrivacyTaskMessage(t, f, blocked.ID, f.ownerID, "derived private answer", false)
	ordinaryID := insertPrivacyTaskMessage(t, f, ordinary.ID, f.ownerID, "ordinary answer", true)
	formalID := mustID(t, domain.NewMessageID)
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, conversation.Message{ID: formalID, OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleAssistant, Content: "formal private answer"}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO task_outcome_publication_slots
(task_id,owner_id,conversation_id,initiator_id,task_revision,publication_kind,source_type,source_key,message_id,content_sha256)
VALUES($1,$2,$3,$2,0,'final','test','synthetic',$4,decode(repeat('01',32),'hex'))`, blocked.ID, f.ownerID, f.conversation.ID, formalID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 30})
	if err != nil || privacyMessageByID(t, before, directID).Content != "direct private answer" ||
		privacyMessageByID(t, before, derivedID).Content != "derived private answer" ||
		privacyMessageByID(t, before, formalID).Content != "formal private answer" {
		t.Fatalf("unblocked fixture did not expose original outputs: %+v err=%v", before, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET conversation_delivery_blocked_reason='privacy_context_blocked',
 result='private stored result' WHERE id=$1`, blocked.ID); err != nil {
		t.Fatal(err)
	}
	page, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 30})
	if err != nil {
		t.Fatal(err)
	}
	assertPrivacyBlockedMessage(t, privacyMessageByID(t, page, directID), "direct private answer")
	assertPrivacyBlockedMessage(t, privacyMessageByID(t, page, derivedID), "derived private answer")
	assertPrivacyBlockedMessage(t, privacyMessageByID(t, page, formalID), "formal private answer")
	if got := privacyMessageByID(t, page, ordinaryID).Content; got != "ordinary answer" {
		t.Fatalf("unblocked output changed: %q", got)
	}
	if got := privacyMessageByID(t, page, blocked.UserMessageID).Content; got != "protected objective" {
		t.Fatalf("user message changed: %q", got)
	}
	tasks, err := f.store.ListConversationTasks(ctx, f.ownerID, "", f.conversation.ID, nil, app.ConversationTaskViewActive, app.PageRequest{Limit: 30})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range tasks.Items {
		if item.ID == blocked.ID {
			if item.ConversationDeliveryBlockedReason != "privacy_context_blocked" || item.Result != "" {
				t.Fatalf("blocked task not projected safely: %+v", item)
			}
			return
		}
	}
	t.Fatal("blocked task missing from conversation task list")
}

func TestConversationMessagesProjectCommittedPrivacyFenceBeforeTaskRowUpdates(t *testing.T) {
	f := newResultAggregationFixture(t)
	ctx := context.Background()
	blocked := f.createTask(t, f.ownerID, "fence objective")
	messageID := insertPrivacyTaskMessage(t, f, blocked.ID, f.ownerID, "fence private answer", true)
	independent := f.createTask(t, f.ownerID, "independent objective")
	independentID := insertPrivacyTaskMessage(t, f, independent.ID, f.ownerID, "independent answer", true)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload)
VALUES($1,1,'task.created',jsonb_build_object('conversation_context',jsonb_build_object('message_ids',jsonb_build_array($2::text))))`,
		blocked.ID, blocked.UserMessageID); err != nil {
		t.Fatal(err)
	}
	instanceID, err := f.store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fixture := routeActionsTestFixture{store: f.store, ownerID: f.ownerID, instanceID: instanceID}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertBlockedTaskConversationStage(t, ctx, tx, fixture, f.conversation.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	page, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 30})
	if err != nil {
		t.Fatal(err)
	}
	assertPrivacyBlockedMessage(t, privacyMessageByID(t, page, messageID), "fence private answer")
	if got := privacyMessageByID(t, page, independentID).Content; got != "independent answer" {
		t.Fatalf("unrelated task was hidden by another turn's privacy fence: %q", got)
	}
	tasks, err := f.store.ListConversationTasks(ctx, f.ownerID, "", f.conversation.ID, nil, app.ConversationTaskViewActive, app.PageRequest{Limit: 30})
	if err != nil || len(tasks.Items) != 2 {
		t.Fatalf("conversation tasks unavailable: %+v err=%v", tasks, err)
	}
	for _, item := range tasks.Items {
		if item.ID == blocked.ID && item.ConversationDeliveryBlockedReason != "privacy_context_blocked" ||
			item.ID == independent.ID && item.ConversationDeliveryBlockedReason != "" {
			t.Fatalf("task was projected using an unrelated privacy fence: %+v", item)
		}
	}
}

func TestConversationPrivacyReadFailsClosedDuringConcurrentRevocation(t *testing.T) {
	f := newResultAggregationFixture(t)
	ctx := context.Background()
	value := f.createTask(t, f.ownerID, "race objective")
	messageID := insertPrivacyTaskMessage(t, f, value.ID, f.ownerID, "race private answer", true)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload)
VALUES($1,1,'task.created',jsonb_build_object('conversation_context',jsonb_build_object('message_ids',jsonb_build_array($2::text))))`,
		value.ID, value.UserMessageID); err != nil {
		t.Fatal(err)
	}
	instanceID, err := f.store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, f.conversation.ID); err != nil {
		t.Fatal(err)
	}
	insertBlockedTaskConversationStage(t, ctx, tx, routeActionsTestFixture{store: f.store, ownerID: f.ownerID, instanceID: instanceID}, f.conversation.ID)
	readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	_, err = f.store.ListMessages(readCtx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 30})
	cancel()
	if err == nil {
		t.Fatal("message read returned while a conflicting privacy change was uncommitted")
	}
	readCtx, cancel = context.WithTimeout(ctx, time.Second)
	_, err = f.store.ListConversationTasks(readCtx, f.ownerID, "", f.conversation.ID, nil, app.ConversationTaskViewActive, app.PageRequest{Limit: 30})
	cancel()
	if err == nil {
		t.Fatal("task list returned while a conflicting privacy change was uncommitted")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	page, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 30})
	if err != nil {
		t.Fatal(err)
	}
	assertPrivacyBlockedMessage(t, privacyMessageByID(t, page, messageID), "race private answer")
}

func TestProjectConversationMessagesHideBlockedTaskOutputsForAllMembers(t *testing.T) {
	f := newProjectAttachmentFixture(t)
	ctx := context.Background()
	aggregation := resultAggregationFixture{store: f.store, ownerID: f.owner.UserID,
		conversation: conversation.Conversation{ID: f.conversationID, OwnerID: f.owner.UserID, ProjectID: f.projectID}}
	blocked := aggregation.createTask(t, f.owner.UserID, "project protected objective")
	ordinary := aggregation.createTask(t, f.member.UserID, "project ordinary objective")
	blockedID := insertPrivacyTaskMessage(t, aggregation, blocked.ID, f.owner.UserID, "project private answer", true)
	ordinaryID := insertPrivacyTaskMessage(t, aggregation, ordinary.ID, f.member.UserID, "project ordinary answer", true)
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET conversation_delivery_blocked_reason='privacy_context_blocked',
 result='project private result' WHERE id=$1`, blocked.ID); err != nil {
		t.Fatal(err)
	}
	for _, actorID := range []string{f.owner.UserID, f.member.UserID} {
		page, err := f.store.ListProjectConversationMessages(ctx, actorID, f.projectID, f.conversationID, app.PageRequest{Limit: 30})
		if err != nil {
			t.Fatal(err)
		}
		assertPrivacyBlockedMessage(t, privacyMessageByID(t, page, blockedID), "project private answer")
		if got := privacyMessageByID(t, page, ordinaryID).Content; got != "project ordinary answer" {
			t.Fatalf("project unblocked output changed: %q", got)
		}
	}
	if _, err := f.store.ListProjectConversationMessages(ctx, f.outsider.UserID, f.projectID, f.conversationID, app.PageRequest{Limit: 30}); err == nil {
		t.Fatal("outsider could read project history")
	}
	tasks, err := f.store.ListConversationTasks(ctx, f.owner.UserID, f.projectID, f.conversationID, nil, app.ConversationTaskViewActive, app.PageRequest{Limit: 30})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range tasks.Items {
		if item.ID == blocked.ID {
			if item.ConversationDeliveryBlockedReason != "privacy_context_blocked" || item.Result != "" {
				t.Fatalf("blocked project task leaked: %+v", item)
			}
			return
		}
	}
	t.Fatal("blocked project task missing from task list")
}

func TestConversationAggregatedReplyHidesAllSourcesWhenOneTaskBlocked(t *testing.T) {
	f := newResultAggregationFixture(t)
	ctx := context.Background()
	first := f.createTask(t, f.ownerID, "first objective")
	second := f.createTask(t, f.ownerID, "second objective")
	if !f.complete(t, &first, "first private source") || !f.complete(t, &second, "second visible source") {
		t.Fatal("fixture did not queue task results")
	}
	f.runNextReview(t)
	var publishedID string
	if err := f.store.pool.QueryRow(ctx, `SELECT published_message_id FROM conversation_result_batches
 WHERE conversation_id=$1 AND state='published'`, f.conversation.ID).Scan(&publishedID); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 30})
	if err != nil || len(privacyMessageByID(t, before, publishedID).Sources) != 2 {
		t.Fatalf("fixture did not publish both sources: %+v err=%v", before, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET conversation_delivery_blocked_reason='privacy_context_blocked' WHERE id=$1`, first.ID); err != nil {
		t.Fatal(err)
	}
	after, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 30})
	if err != nil {
		t.Fatal(err)
	}
	assertPrivacyBlockedMessage(t, privacyMessageByID(t, after, publishedID), "first private source", "second visible source", resultReviewTestReply)
}
