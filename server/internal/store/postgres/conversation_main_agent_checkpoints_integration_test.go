package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestConversationMainAgentCheckpointPagesAreEncryptedContiguousAndIdempotent(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "main-agent-checkpoint-pages-001",
		"Continue the main Agent session", app.ConversationRoutingInput{}))
	identity := conversationMainAgentCheckpointIdentity(claim)
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewConversationMainAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}

	empty, err := service.Head(ctx, claim, identity)
	if err != nil || empty.Through != -1 || len(empty.Digest) != 0 {
		t.Fatalf("empty main Agent checkpoint head = %+v, err=%v", empty, err)
	}

	firstPayload := []byte(`{"events":[{"seq":0,"text":"secret checkpoint text"}]}`)
	firstDigest := sha256.Sum256(firstPayload)
	first := app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identity, From: 0, Through: 0,
		Digest: firstDigest[:], Payload: firstPayload}
	if replayed, err := service.Save(ctx, first); err != nil || replayed {
		t.Fatalf("save first main Agent checkpoint: replayed=%t err=%v", replayed, err)
	}
	var ciphertext []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT ciphertext FROM conversation_main_agent_checkpoint_pages
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5 AND from_sequence=0`,
		identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, firstPayload) {
		t.Fatal("main Agent checkpoint payload was stored without encryption")
	}
	if replayed, err := service.Save(ctx, first); err != nil || !replayed {
		t.Fatalf("replay same main Agent checkpoint: replayed=%t err=%v", replayed, err)
	}

	changedPayload := []byte(`{"events":[{"seq":0,"text":"changed checkpoint text"}]}`)
	changedDigest := sha256.Sum256(changedPayload)
	changed := first
	changed.Payload, changed.Digest = changedPayload, changedDigest[:]
	if _, err := service.Save(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("rewrite an existing checkpoint sequence = %v", err)
	}
	outOfOrder := app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identity, From: 2, Through: 2,
		Digest: changedDigest[:], Payload: changedPayload}
	if _, err := service.Save(ctx, outOfOrder); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("save non-contiguous checkpoint = %v", err)
	}

	secondPayload := []byte(`{"events":[{"seq":1,"text":"next page"}]}`)
	secondDigest := sha256.Sum256(secondPayload)
	second := app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identity, From: 1, Through: 1,
		Digest: secondDigest[:], Payload: secondPayload}
	if replayed, err := service.Save(ctx, second); err != nil || replayed {
		t.Fatalf("save contiguous main Agent checkpoint: replayed=%t err=%v", replayed, err)
	}
	head, err := service.Head(ctx, claim, identity)
	if err != nil || head.Through != 1 || !bytes.Equal(head.Digest, secondDigest[:]) {
		t.Fatalf("advanced main Agent checkpoint head = %+v err=%v", head, err)
	}
	page, err := service.ReadPage(ctx, app.ConversationMainAgentCheckpointPageRequest{Claim: claim, Identity: identity,
		From: 0, Through: head.Through, ThroughDigest: head.Digest})
	if err != nil || page.From != 0 || page.Through != 0 || !bytes.Equal(page.Payload, firstPayload) {
		t.Fatalf("read first main Agent checkpoint page = %+v err=%v", page, err)
	}
	page, err = service.ReadPage(ctx, app.ConversationMainAgentCheckpointPageRequest{Claim: claim, Identity: identity,
		From: 1, Through: head.Through, ThroughDigest: head.Digest})
	if err != nil || page.From != 1 || page.Through != 1 || !bytes.Equal(page.Payload, secondPayload) {
		t.Fatalf("read second main Agent checkpoint page = %+v err=%v", page, err)
	}
	if _, err := service.ReadPage(ctx, app.ConversationMainAgentCheckpointPageRequest{Claim: claim, Identity: identity,
		From: 0, Through: head.Through, ThroughDigest: firstDigest[:]}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("read checkpoint page with stale head digest = %v", err)
	}
}

func TestConversationMainAgentCheckpointRequiresCurrentRouteAndSessionLeases(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T, f routeActionsTestFixture, claim *app.ConversationRouteClaim)
	}{
		{
			name: "stale route lease",
			mutate: func(t *testing.T, f routeActionsTestFixture, claim *app.ConversationRouteClaim) {
				if _, err := f.store.pool.Exec(context.Background(), `UPDATE conversation_message_routes
SET lease_version=lease_version+1 WHERE message_id=$1`, claim.Message.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "stale session lease version",
			mutate: func(_ *testing.T, _ routeActionsTestFixture, claim *app.ConversationRouteClaim) {
				claim.MainAgentSessionLeaseVersion++
			},
		},
		{
			name: "expired session lease",
			mutate: func(t *testing.T, f routeActionsTestFixture, claim *app.ConversationRouteClaim) {
				if _, err := f.store.pool.Exec(context.Background(), `UPDATE conversation_main_agent_session_leases
SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4`,
					claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "route execution version changed",
			mutate: func(t *testing.T, f routeActionsTestFixture, claim *app.ConversationRouteClaim) {
				if _, err := f.store.pool.Exec(context.Background(), `UPDATE conversation_message_routes SET execution_version=1 WHERE message_id=$1`,
					claim.Message.ID); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newRouteActionsTestFixture(t)
			clientMessageID := "main-agent-lease-" + strings.ReplaceAll(test.name, " ", "_")
			claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, clientMessageID,
				"Use the current main Agent lease", app.ConversationRoutingInput{}))
			test.mutate(t, f, &claim)
			_, err := f.store.ReadConversationMainAgentCheckpointHead(context.Background(), claim,
				conversationMainAgentCheckpointIdentity(claim))
			if domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("checkpoint head read with invalid lease = %v, want conflict", err)
			}
		})
	}
}

func TestConversationMainAgentCheckpointLeaseBindsActorAndConversation(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	first := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "main-agent-scope-first-001",
		"First conversation message", app.ConversationRoutingInput{}))
	secondConversation := createMainConversationForTest(t, f.store, f.ownerID)
	second := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveVersion(t, secondConversation.ID,
		"main-agent-scope-second-001", "Second conversation message", app.ConversationRoutingInput{},
		app.ConversationRouteExecutionVersionMainAgent))
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewConversationMainAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Head(ctx, second, conversationMainAgentCheckpointIdentity(first)); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("checkpoint identity crossed conversations: %v", err)
	}
	if _, err := service.Head(ctx, first, conversationMainAgentCheckpointIdentity(second)); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("checkpoint identity crossed route actor: %v", err)
	}
}

func prepareConversationMainAgentCheckpointClaim(t *testing.T, f routeActionsTestFixture,
	claim app.ConversationRouteClaim) app.ConversationRouteClaim {
	t.Helper()
	ctx := context.Background()
	var executionVersion int16
	if err := f.store.pool.QueryRow(ctx, `SELECT execution_version FROM conversation_message_routes WHERE message_id=$1`,
		claim.Message.ID).Scan(&executionVersion); err != nil {
		t.Fatal(err)
	}
	if executionVersion != app.ConversationRouteExecutionVersionMainAgent {
		t.Fatalf("route execution version=%d, want main Agent version %d", executionVersion, app.ConversationRouteExecutionVersionMainAgent)
	}
	claim.ExecutionVersion = executionVersion
	leaseVersion := claim.MainAgentSessionLeaseVersion
	if leaseVersion < 1 {
		leaseVersion = 1
	}
	_, err := f.store.pool.Exec(ctx, `INSERT INTO conversation_main_agent_session_leases
(service_instance_id,owner_id,actor_id,conversation_id,active_message_id,lease_owner,lease_version,lease_expires_at)
SELECT service_instance_id,owner_id,actor_id,conversation_id,message_id,$2,$3,lease_expires_at
FROM conversation_message_routes WHERE message_id=$1 AND state='processing' AND lease_owner=$2 AND lease_version=$4
ON CONFLICT (service_instance_id,owner_id,actor_id,conversation_id) DO NOTHING`, claim.Message.ID, claim.LeaseOwner,
		leaseVersion, claim.LeaseVersion)
	if err != nil {
		t.Fatalf("insert main Agent session lease fixture: %v", err)
	}
	var activeMessageID, leaseOwner string
	var currentVersion int64
	var leaseActive bool
	if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(active_message_id,''),lease_owner,lease_version,
lease_expires_at>clock_timestamp()
FROM conversation_main_agent_session_leases
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4`,
		claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).
		Scan(&activeMessageID, &leaseOwner, &currentVersion, &leaseActive); err != nil {
		t.Fatal(err)
	}
	if activeMessageID != claim.Message.ID || leaseOwner != claim.LeaseOwner || !leaseActive {
		t.Fatalf("fixture session lease does not match claimed route: message=%q owner=%q active=%t", activeMessageID, leaseOwner, leaseActive)
	}
	claim.MainAgentSessionLeaseVersion = currentVersion
	return claim
}

func conversationMainAgentCheckpointIdentity(claim app.ConversationRouteClaim) app.ConversationMainAgentIdentity {
	return app.ConversationMainAgentIdentity{ServiceInstanceID: claim.ServiceInstanceID, OwnerID: claim.Message.OwnerID,
		ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID,
		AgentID: "main-agent-identity", Generation: 1, SessionID: "main-agent-session"}
}

func TestConversationMainAgentCheckpointStoreRejectsOversizedCiphertext(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "main-agent-checkpoint-size-001",
		"Reject oversized ciphertext", app.ConversationRoutingInput{}))
	identity := conversationMainAgentCheckpointIdentity(claim)
	tooLarge := app.StoredConversationMainAgentCheckpoint{Identity: identity, From: 0, Through: 0,
		Digest: make([]byte, 32), Ciphertext: make([]byte, maxConversationMainAgentCheckpointCiphertextBytes+1)}
	if _, err := f.store.SaveConversationMainAgentCheckpoint(context.Background(), claim, tooLarge); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("oversized main Agent checkpoint ciphertext = %v", err)
	}
}
