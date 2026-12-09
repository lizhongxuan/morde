package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestConversationExecutionVersionMigrationKeepsAcceptedVersions(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	processing := f.receive(t, "cutover-processing-001", "old worker is processing", app.ConversationRoutingInput{})
	accept := func(clientID string) (conversation.Message, app.ConversationMessageReceipt) {
		t.Helper()
		hash := sha256.Sum256([]byte(clientID))
		receipt := app.ConversationMessageReceipt{
			Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
				ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: clientID},
			ServiceInstanceID: f.instanceID, ClientID: clientID, RequestHash: hash[:],
			Input:         app.ConversationRoutingInput{ModelID: "p1234567", Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000}},
			Authorization: f.authorization,
		}
		message, replayed, err := f.store.AcceptConversationMessage(ctx, receipt)
		if err != nil || replayed {
			t.Fatalf("accept %s: replayed=%t err=%v", clientID, replayed, err)
		}
		return message, receipt
	}
	pending, _ := accept("cutover-pending-001")
	routed, _ := accept("cutover-routed-001")
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET state='routed' WHERE message_id=$1`, routed.ID); err != nil {
		t.Fatal(err)
	}
	// These fixtures stand in for messages accepted by the old binary before
	// the tools-enabled contract existed, not live new-contract messages.
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET main_agent_tools_enabled=false
WHERE message_id IN ($1,$2,$3)`, processing.Message.ID, pending.ID, routed.ID); err != nil {
		t.Fatal(err)
	}

	provider, closeProvider, err := newMigrationProvider(f.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 341); err != nil {
		t.Fatalf("restore previous schema: %v", err)
	}
	if _, err := provider.UpTo(ctx, 342); err != nil {
		t.Fatalf("apply main Agent migration: %v", err)
	}

	assertRoute := func(messageID, wantState string, wantVersion int16) {
		t.Helper()
		var state string
		var version int16
		if err := f.store.pool.QueryRow(ctx, `SELECT state,execution_version FROM conversation_message_routes WHERE message_id=$1`, messageID).
			Scan(&state, &version); err != nil || state != wantState || version != wantVersion {
			t.Fatalf("route %s = %q version %d, want %q version %d: %v", messageID, state, version, wantState, wantVersion, err)
		}
	}
	assertRoute(processing.Message.ID, "processing", 1)
	assertRoute(pending.ID, "pending", 1)
	assertRoute(routed.ID, "routed", 1)
	var owner string
	var version int64
	var expires time.Time
	if err := f.store.pool.QueryRow(ctx, `SELECT lease_owner,lease_version,lease_expires_at
FROM conversation_message_routes WHERE message_id=$1`, processing.Message.ID).Scan(&owner, &version, &expires); err != nil ||
		owner != processing.LeaseOwner || version != processing.LeaseVersion || !expires.Equal(processing.LeaseExpiresAt) {
		t.Fatalf("migration altered live legacy lease: owner=%q version=%d expires=%v err=%v", owner, version, expires, err)
	}

	// Mimic the previous binary, which did not include execution_version in its INSERT.
	legacyClientID := "cutover-previous-binary-001"
	legacyHash := sha256.Sum256([]byte(legacyClientID))
	legacyInput := app.ConversationRoutingInput{ModelID: "p1234567", Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000}}
	metadata, err := json.Marshal(legacyInput)
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := json.Marshal(f.authorization)
	if err != nil {
		t.Fatal(err)
	}
	legacy := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
		ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: legacyClientID,
		ModelID: legacyInput.ModelID, SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, legacy); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,
 previous_client_message_id,reference_task_id,request_hash,request_metadata,authorization_snapshot)
SELECT instance_id,$1,$2,$3,$4,$5,NULL,NULL,$6,$7::jsonb,$8::jsonb
FROM service_identity WHERE singleton=true`, legacy.OwnerID, legacy.ActorID, legacy.ConversationID,
			legacy.ID, legacyClientID, legacyHash[:], metadata, authorization)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertRoute(legacy.ID, "pending", 1)
	// New code reads later migration columns; bring those back after creating
	// the old-binary receipt so its replay uses the actual current schema.
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("restore current schema: %v", err)
	}
	legacyReplay, replayed, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
		Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: legacyClientID},
		ServiceInstanceID: f.instanceID, ClientID: legacyClientID, RequestHash: legacyHash[:],
		Input: legacyInput, Authorization: f.authorization,
	})
	if err != nil || !replayed || legacyReplay.ID != legacy.ID {
		t.Fatalf("legacy receipt replay = %s replayed=%t err=%v", legacyReplay.ID, replayed, err)
	}
	assertRoute(legacy.ID, "pending", 1)

	newMessage, newReceipt := accept("cutover-new-binary-001")
	assertRoute(newMessage.ID, "pending", app.ConversationRouteExecutionVersionMainAgent)
	newReplay, replayed, err := f.store.AcceptConversationMessage(ctx, newReceipt)
	if err != nil || !replayed || newReplay.ID != newMessage.ID {
		t.Fatalf("new receipt replay = %s replayed=%t err=%v", newReplay.ID, replayed, err)
	}
	assertRoute(newMessage.ID, "pending", app.ConversationRouteExecutionVersionMainAgent)

	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser,
		Kind: identity.KindSession, TokenID: f.authorization.TokenID}
	variant := createAttachmentVariantForTest(t, f, principal, processing.Message.ID, 1,
		app.ConversationMessageVariantEditResend, "cutover-variant-001", "new variant")
	assertRoute(variant.UserMessageID, "pending", app.ConversationRouteExecutionVersionMainAgent)

	// A failed receipt transaction must leave neither a message nor its route behind.
	rollbackID := mustID(t, domain.NewMessageID)
	rollbackHash := sha256.Sum256([]byte("cutover-rollback-001"))
	rollbackReceipt := app.ConversationMessageReceipt{
		Message: conversation.Message{ID: rollbackID, OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: "rollback"},
		ServiceInstanceID: f.instanceID, ClientID: "cutover-rollback-001", RequestHash: rollbackHash[:],
		Input: legacyInput, Authorization: f.authorization,
	}
	rollbackErr := errors.New("force receipt rollback")
	err = f.store.WithTx(ctx, func(tx pgx.Tx) error {
		var result conversation.Message
		var duplicate bool
		if err := f.store.acceptConversationMessageInTx(ctx, tx, rollbackReceipt, nil, authorization, &result, &duplicate); err != nil {
			return err
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("rollback receipt transaction: %v", err)
	}
	var messageCount, routeCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM conversation_messages WHERE id=$1),
(SELECT count(*) FROM conversation_message_routes WHERE message_id=$1)`, rollbackID).Scan(&messageCount, &routeCount); err != nil ||
		messageCount != 0 || routeCount != 0 {
		t.Fatalf("rollback persisted message=%d route=%d err=%v", messageCount, routeCount, err)
	}
}

func TestConversationExecutionVersionMigrationKeepsInFlightModelRecovery(t *testing.T) {
	client := &routeModelClientTest{started: make(chan struct{}), release: make(chan struct{})}
	defer releaseRouteTestClient(client)
	store, gateway, _, oldClaim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	oldResult := make(chan error, 1)
	go func() {
		_, err := gateway.ClassifyConversationRoute(ctx, oldClaim, value)
		oldResult <- err
	}()
	select {
	case <-client.started:
	case err := <-oldResult:
		t.Fatalf("old model call did not reach provider: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("old model call did not reach provider")
	}
	// The simulated call was accepted by a binary predating this flag.
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET main_agent_tools_enabled=false WHERE message_id=$1`, oldClaim.Message.ID); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err := newMigrationProvider(store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 341); err != nil {
		t.Fatalf("restore previous schema: %v", err)
	}
	if _, err := provider.UpTo(ctx, 342); err != nil {
		t.Fatalf("apply main Agent migration: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("restore current schema: %v", err)
	}
	if _, found, err := store.ClaimConversationRoute(ctx, "cutover-before-expiry", time.Minute); err != nil || found {
		t.Fatalf("live legacy lease was reclaimed: found=%t err=%v", found, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, oldClaim.Message.ID); err != nil {
		t.Fatal(err)
	}
	newClaim, found, err := store.ClaimConversationRoute(ctx, "cutover-after-expiry", time.Minute)
	if err != nil || !found || newClaim.ExecutionVersion != 1 || newClaim.LeaseVersion <= oldClaim.LeaseVersion {
		t.Fatalf("legacy takeover = version %d lease %d found=%t err=%v", newClaim.ExecutionVersion, newClaim.LeaseVersion, found, err)
	}
	if err := store.ReleaseConversationRoute(ctx, oldClaim); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("old worker retained an expired lease: %v", err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, newClaim, value); domain.CodeOf(err) != domain.CodeInvalidState || client.calls.Load() != 1 {
		t.Fatalf("takeover repeated unresolved model call: err=%v calls=%d", err, client.calls.Load())
	}
	var routeState, ledgerState string
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1`, oldClaim.Message.ID).Scan(&routeState, &ledgerState); err != nil ||
		routeState != "unknown" || ledgerState != "unknown" {
		t.Fatalf("takeover lost unknown receipt: route=%q ledger=%q err=%v", routeState, ledgerState, err)
	}
	close(client.release)
	if err := <-oldResult; err != nil {
		t.Fatalf("late provider result did not settle: %v", err)
	}
	decision, err := gateway.ClassifyConversationRoute(ctx, newClaim, value)
	if err != nil || decision.Action != app.ConversationRouteNew || client.calls.Load() != 1 {
		t.Fatalf("late provider result recovery = %+v calls=%d err=%v", decision, client.calls.Load(), err)
	}
}

func TestConversationResultReviewCreatesMainAgentVersion(t *testing.T) {
	f := newResultAggregationFixture(t)
	ctx := context.Background()
	result := f.createTask(t, f.ownerID, "return a result")
	other := f.createTask(t, f.ownerID, "hold the review")
	if !f.complete(t, &result, "synthetic result") {
		t.Fatal("result was not queued")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='failed' WHERE id=$1`, other.ID); err != nil {
		t.Fatal(err)
	}
	if count, err := f.store.QueueReadyConversationResultReviews(ctx, 10); err != nil || count != 1 {
		t.Fatalf("queue result review: count=%d err=%v", count, err)
	}
	var version int16
	if err := f.store.pool.QueryRow(ctx, `SELECT r.execution_version FROM conversation_result_batches b
JOIN conversation_message_routes r ON r.message_id=b.trigger_message_id WHERE b.conversation_id=$1`, f.conversation.ID).
		Scan(&version); err != nil || version != app.ConversationRouteExecutionVersionMainAgent {
		t.Fatalf("result review execution version = %d, err=%v", version, err)
	}
}
