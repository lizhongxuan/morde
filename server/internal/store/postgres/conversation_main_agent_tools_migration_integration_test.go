package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestMainAgentToolsMigrationPinsExistingAndNewReceiptContracts(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	processing := f.receiveMainAgent(t, "tools-migration-processing", "Previously running message", app.ConversationRoutingInput{})
	accept := func(clientID string) (conversation.Message, app.ConversationMessageReceipt) {
		t.Helper()
		hash := sha256.Sum256([]byte(clientID))
		receipt := app.ConversationMessageReceipt{
			Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
				ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: clientID},
			ServiceInstanceID: f.instanceID, ClientID: clientID, RequestHash: hash[:],
			Input: app.ConversationRoutingInput{ModelID: "p1234567"}, Authorization: f.authorization,
		}
		message, replay, err := f.store.AcceptConversationMessage(ctx, receipt)
		if err != nil || replay {
			t.Fatalf("accept %s: replay=%t err=%v", clientID, replay, err)
		}
		return message, receipt
	}
	pending, _ := accept("tools-migration-pending")
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET main_agent_tools_enabled=false WHERE message_id IN ($1,$2)`, processing.Message.ID, pending.ID); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err := newMigrationProvider(f.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 343); err != nil {
		t.Fatalf("restore pre-tools schema: %v", err)
	}
	if _, err := provider.UpTo(ctx, 344); err != nil {
		t.Fatalf("migrate tools contract: %v", err)
	}
	assertContract := func(id, state string, enabled bool) {
		t.Helper()
		var gotState string
		var version int16
		var gotEnabled bool
		if err := f.store.pool.QueryRow(ctx, `SELECT state,execution_version,main_agent_tools_enabled FROM conversation_message_routes WHERE message_id=$1`, id).
			Scan(&gotState, &version, &gotEnabled); err != nil || gotState != state || version != app.ConversationRouteExecutionVersionMainAgent || gotEnabled != enabled {
			t.Fatalf("route contract=%s state=%q version=%d enabled=%t err=%v", id, gotState, version, gotEnabled, err)
		}
	}
	assertContract(processing.Message.ID, "processing", false)
	assertContract(pending.ID, "pending", false)

	// The old binary can still accept during the migration window; it omits
	// the flag and must persist the old contract even on a newer schema.
	clientID := "tools-migration-old-binary"
	hash := sha256.Sum256([]byte(clientID))
	legacyInput := app.ConversationRoutingInput{ModelID: "p1234567"}
	metadata, err := json.Marshal(legacyInput)
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := json.Marshal(f.authorization)
	if err != nil {
		t.Fatal(err)
	}
	legacy := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
		ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: clientID,
		ModelID: legacyInput.ModelID, SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, legacy); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,execution_version)
VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,2)`, f.instanceID, f.ownerID, f.ownerID,
			f.conversation.ID, legacy.ID, clientID, hash[:], metadata, authorization)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertContract(legacy.ID, "pending", false)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	replayed, duplicate, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
		Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: clientID},
		ServiceInstanceID: f.instanceID, ClientID: clientID, RequestHash: hash[:], Input: legacyInput, Authorization: f.authorization,
	})
	if err != nil || !duplicate || replayed.ID != legacy.ID {
		t.Fatalf("old replay=%s duplicate=%t err=%v", replayed.ID, duplicate, err)
	}
	assertContract(legacy.ID, "pending", false)
	newMessage, newReceipt := accept("tools-migration-new-binary")
	assertContract(newMessage.ID, "pending", true)
	_, duplicate, err = f.store.AcceptConversationMessage(ctx, newReceipt)
	if err != nil || !duplicate {
		t.Fatalf("new replay duplicate=%t err=%v", duplicate, err)
	}
	assertContract(newMessage.ID, "pending", true)
	if _, err := provider.DownTo(ctx, 343); err == nil {
		t.Fatal("rollback accepted a live new-contract receipt")
	}
}
