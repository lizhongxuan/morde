package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func TestConversationForkCreatesEncryptedIndependentPersonalAndProjectBranches(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	sealer := store.operationResultSealer.Load()
	if sealer == nil {
		t.Fatal("temporary store operation result sealer is unavailable")
	}
	owner := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	member := createPreRetirementTestUser(t, store, 4, 20_000, 40_000)
	outsider := createTestUser(t, store, 4, 20_000, 40_000)

	personalSource := createConversationForkSource(t, ctx, store, owner.ID, "", "fork-personal-source")
	personalAnchor, personalMessages := insertConversationForkSourceMessages(t, ctx, store, personalSource)
	personalForkID := mustID(t, domain.NewConversationID)
	personalCommand := conversationForkCommand(owner.ID, personalSource, personalForkID, personalAnchor, personalMessages,
		"fork-personal-key-01", "personal request hash")
	personalResult, replayed, err := store.CreateConversationFork(ctx, personalCommand)
	if err != nil || replayed || personalResult.Conversation.ID != personalForkID || personalResult.CopiedMessageCount != 2 ||
		personalResult.SourceMessageID != personalAnchor.ID || personalResult.SourceVariantVersion != personalAnchor.VariantVersion {
		t.Fatalf("create personal fork = %#v replayed=%t err=%v", personalResult, replayed, err)
	}
	requireConversationForkContent(t, ctx, store, personalResult.Conversation, sealer, pool)
	personalReplay, replayed, err := store.CreateConversationFork(ctx, personalCommand)
	if err != nil || !replayed || personalReplay.Conversation.ID != personalForkID || personalReplay.CopiedMessageCount != 2 {
		t.Fatalf("replay personal fork = %#v replayed=%t err=%v", personalReplay, replayed, err)
	}
	var personalForkMessageCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE conversation_id=$1`, personalForkID).Scan(&personalForkMessageCount); err != nil || personalForkMessageCount != 2 {
		t.Fatalf("personal fork message count = %d err=%v", personalForkMessageCount, err)
	}
	var personalForkTaskCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE conversation_id=$1`, personalForkID).Scan(&personalForkTaskCount); err != nil || personalForkTaskCount != 0 {
		t.Fatalf("personal fork Task count = %d err=%v", personalForkTaskCount, err)
	}

	projectValue := createProjectStoreFixture(t, ctx, store, owner.ID, "Fork project", "Conversation fork integration", "fork-project-create-01")
	if _, err := inviteAndAcceptProjectStoreMember(t, ctx, store, owner.ID, member.ID, projectValue, project.RoleMember, 1,
		"fork-project-invite-01", "fork-project-accept-01"); err != nil {
		t.Fatal(err)
	}
	projectSource := createConversationForkSource(t, ctx, store, owner.ID, projectValue.ID, "fork-project-source")
	projectAnchor, projectMessages := insertConversationForkSourceMessages(t, ctx, store, projectSource)
	projectForkID := mustID(t, domain.NewConversationID)
	projectCommand := conversationForkCommand(member.ID, projectSource, projectForkID, projectAnchor, projectMessages,
		"fork-project-key-01", "project request hash")
	projectResult, replayed, err := store.CreateConversationFork(ctx, projectCommand)
	if err != nil || replayed || projectResult.Conversation.OwnerID != member.ID || projectResult.Conversation.ProjectID != projectValue.ID ||
		projectResult.SourceConversationID != projectSource.ID || projectResult.SourceMessageID != projectAnchor.ID {
		t.Fatalf("create project fork = %#v replayed=%t err=%v", projectResult, replayed, err)
	}
	requireConversationForkContent(t, ctx, store, projectResult.Conversation, sealer, pool)
	if _, err := store.GetProjectConversation(ctx, outsider.ID, projectValue.ID, projectForkID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("outsider read project fork error = %v", err)
	}
	currentProject, err := store.GetProject(ctx, owner.ID, projectValue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveProjectMember(ctx, owner.ID, projectValue.ID, member.ID, currentProject.Version, "fork-member-remove-01"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetProjectConversation(ctx, member.ID, projectValue.ID, projectForkID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("revoked member read project fork error = %v", err)
	}
	if _, err := store.GetConversationForkAnchorSequence(ctx, member.ID, projectValue.ID, projectSource.ID, projectAnchor.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("revoked member read fork anchor error = %v", err)
	}
	if _, err := store.GetProjectConversation(ctx, owner.ID, projectValue.ID, projectForkID); err != nil {
		t.Fatalf("remaining member cannot read project fork: %v", err)
	}
}

func createConversationForkSource(t *testing.T, ctx context.Context, store *Store, ownerID, projectID, key string) conversation.Conversation {
	t.Helper()
	conversationID := mustID(t, domain.NewConversationID)
	value := conversation.Conversation{ID: conversationID, OwnerID: ownerID, ProjectID: projectID, Title: "Source"}
	operation := "conversation.create"
	if projectID != "" {
		operation = "project_conversation.create"
	}
	request := app.IdempotencyRecord{OwnerID: ownerID, Operation: operation, Key: key, RequestHash: hashBytes(key), ResourceID: conversationID}
	var created conversation.Conversation
	var replayed bool
	var err error
	if projectID == "" {
		created, replayed, err = store.CreateConversation(ctx, value, request)
	} else {
		created, replayed, err = store.CreateProjectConversation(ctx, ownerID, value, request)
	}
	if err != nil || replayed {
		t.Fatalf("create fork source conversation = %#v replayed=%t err=%v", created, replayed, err)
	}
	return created
}

func insertConversationForkSourceMessages(t *testing.T, ctx context.Context, store *Store,
	source conversation.Conversation) (conversation.Message, []app.ConversationForkMessage) {
	t.Helper()
	userMessageID := mustID(t, domain.NewMessageID)
	assistantMessageID := mustID(t, domain.NewMessageID)
	userMessage := conversation.Message{ID: userMessageID, ConversationID: source.ID, OwnerID: source.OwnerID,
		ActorID: source.OwnerID, Role: conversation.RoleUser, Content: "source question", SourceKind: "history_import",
		DeliveryStatus: conversation.DeliveryApplied}
	assistantMessage := conversation.Message{ID: assistantMessageID, ConversationID: source.ID, OwnerID: source.OwnerID,
		ActorID: source.OwnerID, Role: conversation.RoleAssistant, Content: "protected source reply", SourceKind: "history_import",
		DeliveryStatus: conversation.DeliveryApplied}
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, userMessage); err != nil {
			return err
		}
		return insertMessage(ctx, tx, assistantMessage)
	}); err != nil {
		t.Fatal(err)
	}
	var page app.MessagePage
	var err error
	if source.ProjectID == "" {
		page, err = store.ListMessages(ctx, source.OwnerID, source.ID, app.PageRequest{Limit: 10})
	} else {
		page, err = store.ListProjectConversationMessages(ctx, source.OwnerID, source.ProjectID, source.ID, app.PageRequest{Limit: 10})
	}
	if err != nil || len(page.Items) != 2 || page.Items[0].ID != assistantMessageID || page.Items[1].ID != userMessageID {
		t.Fatalf("read source fork messages = %#v err=%v", page.Items, err)
	}
	anchor := page.Items[0]
	snapshots := make([]app.ConversationForkMessage, 0, len(page.Items))
	for index := len(page.Items) - 1; index >= 0; index-- {
		message := page.Items[index]
		snapshots = append(snapshots, app.ConversationForkMessage{SourceMessageID: message.ID, SourceSequence: message.Sequence,
			ActorID: message.ActorID, Role: message.Role, Content: message.Content, TaskID: message.TaskID,
			RelatedTaskID: message.RelatedTaskID, DuplicateOfMessageID: message.DuplicateOfMessageID,
			MessageKind: message.MessageKind, SourceKind: message.SourceKind, DeliveryStatus: message.DeliveryStatus,
			RoutingStatus: message.RoutingStatus, OutputStatus: message.OutputStatus, OutputTaskRevision: message.OutputTaskRevision,
			VariantGroupID: message.VariantGroupID, VariantVersion: message.VariantVersion,
			HasAttachments: len(message.AttachmentIDs) > 0, HasToolActivity: message.ToolActivity != nil})
	}
	return anchor, snapshots
}

func conversationForkCommand(actorID string, source conversation.Conversation, branchID string, anchor conversation.Message,
	messages []app.ConversationForkMessage, key, hash string) app.CreateConversationForkStoreCommand {
	return app.CreateConversationForkStoreCommand{Branch: conversation.Conversation{ID: branchID, OwnerID: actorID,
		ProjectID: source.ProjectID, Title: "Fork", ModelID: source.ModelID}, Source: source, AnchorMessageID: anchor.ID,
		AnchorVariantGroupID: anchor.VariantGroupID, AnchorVariantVersion: anchor.VariantVersion,
		AnchorSequence: anchor.Sequence, Messages: messages, Idempotency: app.IdempotencyRecord{OwnerID: actorID,
			Operation: "conversation.fork", Key: key, RequestHash: hashBytes(hash), ResourceID: branchID}}
}

func requireConversationForkContent(t *testing.T, ctx context.Context, store *Store, branch conversation.Conversation,
	sealer *app.Sealer, pool interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}) {
	t.Helper()
	var stored string
	if err := pool.QueryRow(ctx, `SELECT message.content FROM conversation_messages message
JOIN conversation_fork_message_contents protected ON protected.branch_message_id=message.id
WHERE message.conversation_id=$1 AND message.role='assistant'`, branch.ID).Scan(&stored); err != nil || stored == "protected source reply" {
		t.Fatalf("stored branch assistant content = %q err=%v", stored, err)
	}
	var page app.MessagePage
	var err error
	if branch.ProjectID == "" {
		page, err = store.ListMessages(ctx, branch.OwnerID, branch.ID, app.PageRequest{Limit: 10})
	} else {
		page, err = store.ListProjectConversationMessages(ctx, branch.OwnerID, branch.ProjectID, branch.ID, app.PageRequest{Limit: 10})
	}
	if err != nil || len(page.Items) != 2 || page.Items[0].Content != "protected source reply" {
		t.Fatalf("read fork messages = %#v err=%v", page.Items, err)
	}
	var contextMessages []task.ConversationContextMessage
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		contextMessages, err = readTaskConversationContextMessages(ctx, tx, branch.OwnerID, branch.ID, 2, nil, false, sealer)
		return err
	}); err != nil || len(contextMessages) != 2 || contextMessages[1].Content != "protected source reply" {
		t.Fatalf("read fork Task context = %#v err=%v", contextMessages, err)
	}
}
