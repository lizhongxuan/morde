package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestPostgresConcurrentConversationMessagesAcrossUsersAreDurable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	store, _ := newTemporaryStore(t)
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}

	const (
		owners                  = 16
		messagesPerConversation = 4
	)
	type target struct {
		ownerID        string
		conversationID string
	}
	targets := make([]target, owners)
	for i := range targets {
		owner := createTestUser(t, store, 2, 4000, 8192)
		value := createMainConversationForTest(t, store, owner.ID)
		targets[i] = target{ownerID: owner.ID, conversationID: value.ID}
	}
	requests := make([]app.ConversationMessageReceipt, 0, owners*messagesPerConversation)
	for ownerIndex, target := range targets {
		for messageIndex := range messagesPerConversation {
			clientID := fmt.Sprintf("load-%02d-%02d-message", ownerIndex, messageIndex)
			content := fmt.Sprintf("concurrent input owner %d message %d", ownerIndex, messageIndex)
			requestHash := sha256.Sum256([]byte(content))
			requests = append(requests, app.ConversationMessageReceipt{
				Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: target.ownerID,
					ActorID: target.ownerID, ConversationID: target.conversationID, Role: conversation.RoleUser, Content: content},
				ServiceInstanceID: instanceID, ClientID: clientID, RequestHash: requestHash[:],
				Authorization: task.Authorization{Kind: string(identity.KindSession), Version: 1},
			})
		}
	}

	type result struct {
		ownerID        string
		conversationID string
		message        conversation.Message
		replayed       bool
		err            error
	}
	start := make(chan struct{})
	results := make(chan result, len(requests))
	for _, request := range requests {
		request := request
		go func() {
			<-start
			accepted, replayed, err := store.AcceptConversationMessage(ctx, request)
			results <- result{ownerID: request.Message.OwnerID, conversationID: request.Message.ConversationID,
				message: accepted, replayed: replayed, err: err}
		}()
	}
	close(start)

	seen := make(map[string]map[string]bool, owners)
	for range len(requests) {
		select {
		case result := <-results:
			if result.err != nil || result.replayed || result.message.ID == "" || result.message.OwnerID != result.ownerID ||
				result.message.ConversationID != result.conversationID || result.message.DeliveryStatus != conversation.DeliveryPending {
				t.Fatalf("concurrent message acceptance failed or replayed unexpectedly: message=%+v replayed=%t err=%v",
					result.message, result.replayed, result.err)
			}
			if seen[result.conversationID] == nil {
				seen[result.conversationID] = make(map[string]bool, messagesPerConversation)
			}
			if seen[result.conversationID][result.message.ID] {
				t.Fatalf("conversation %s persisted duplicate message %s", result.conversationID, result.message.ID)
			}
			seen[result.conversationID][result.message.ID] = true
		case <-ctx.Done():
			t.Fatalf("timed out accepting concurrent messages: %v", ctx.Err())
		}
	}

	for _, target := range targets {
		var receipts int
		if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_message_routes WHERE conversation_id=$1`, target.conversationID).
			Scan(&receipts); err != nil || receipts != messagesPerConversation {
			t.Fatalf("conversation %s stored %d route receipts, err=%v; want %d", target.conversationID, receipts, err,
				messagesPerConversation)
		}
		page, err := store.ListMessages(ctx, target.ownerID, target.conversationID, app.PageRequest{Limit: 20})
		if err != nil || len(page.Items) != messagesPerConversation {
			t.Fatalf("conversation %s stored %d messages, err=%v; want %d", target.conversationID, len(page.Items), err,
				messagesPerConversation)
		}
		seenSequences := make(map[int64]bool, messagesPerConversation)
		for index, message := range page.Items {
			if message.Sequence != int64(messagesPerConversation-index) || message.OwnerID != target.ownerID ||
				message.ConversationID != target.conversationID || seenSequences[message.Sequence] {
				t.Fatalf("conversation %s message order/scope at index %d = %+v", target.conversationID, index, message)
			}
			seenSequences[message.Sequence] = true
		}
		for sequence := int64(1); sequence <= messagesPerConversation; sequence++ {
			if !seenSequences[sequence] {
				t.Fatalf("conversation %s is missing message sequence %d: %+v", target.conversationID, sequence, page.Items)
			}
		}
	}
}

func TestProjectConversationReceiptUsesSharedAuthorizationLocks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newProjectAttachmentFixture(t)
	projects, err := app.NewProjectService(f.store)
	if err != nil {
		t.Fatal(err)
	}
	authorization := projectConversationTestAuthorization{}
	tasks, err := app.NewTaskService(f.store, authorization, authorization, projects)
	if err != nil {
		t.Fatal(err)
	}
	conversations, err := app.NewProjectConversationService(f.store, projects, tasks)
	if err != nil {
		t.Fatal(err)
	}
	second, replayed, err := conversations.Create(ctx, f.owner, f.projectID, app.CreateProjectConversationCommand{
		Title: "Parallel authorization lock", IdempotencyKey: "project-shared-lock-chat-001",
	})
	if err != nil || replayed {
		t.Fatalf("create second project conversation: value=%+v replayed=%t err=%v", second, replayed, err)
	}

	ownerToken, err := f.store.GetTokenByID(ctx, f.owner.TokenID)
	if err != nil {
		t.Fatal(err)
	}
	memberToken, err := f.store.GetTokenByID(ctx, f.member.TokenID)
	if err != nil {
		t.Fatal(err)
	}
	makeReceipt := func(actor identity.Principal, token identity.Token, conversationID, clientID string) app.ConversationMessageReceipt {
		content := "parallel project receipt " + clientID
		hash := sha256.Sum256([]byte(content))
		return app.ConversationMessageReceipt{
			Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.owner.UserID, ActorID: actor.UserID,
				ConversationID: conversationID, Role: conversation.RoleUser, Content: content},
			ServiceInstanceID: f.instanceID, ClientID: clientID, RequestHash: hash[:],
			Input:         app.ConversationRoutingInput{ProjectID: f.projectID},
			Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1, ExpiresAt: &token.ExpiresAt},
		}
	}
	firstReceipt := makeReceipt(f.member, memberToken, f.conversationID, "project-shared-lock-first")
	secondReceipt := makeReceipt(f.owner, ownerToken, second.ID, "project-shared-lock-second")

	firstTx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = firstTx.Rollback(context.Background()) }()
	if err := lockConversationReceiptScopeInTx(ctx, firstTx, firstReceipt); err != nil {
		t.Fatalf("lock first project receipt scope: %v", err)
	}

	secondDone := make(chan error, 1)
	go func() {
		tx, err := f.store.pool.Begin(ctx)
		if err == nil {
			err = lockConversationReceiptScopeInTx(ctx, tx, secondReceipt)
			_ = tx.Rollback(context.Background())
		}
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second project receipt could not share authorization locks: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("different project conversations serialized on an exclusive project authorization lock")
	}
}
