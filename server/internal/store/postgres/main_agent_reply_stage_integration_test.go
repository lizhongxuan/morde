package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestMainAgentReplyStageIsEncryptedFencedAndReplayable(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	clientID := "reply-stage-message"
	hash := sha256.Sum256([]byte(clientID))
	input := app.ConversationRoutingInput{ModelID: "p1234567"}
	metadata, _ := json.Marshal(input)
	authorization, _ := json.Marshal(f.authorization)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
		ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: "Stage the reply.",
		ModelID: input.ModelID, SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,
 execution_version,main_agent_tools_enabled,progress_contract_version)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,2,true,1)`, f.instanceID, f.ownerID, f.conversation.ID,
			message.ID, clientID, hash[:], metadata, authorization)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	claim, found, err := f.store.ClaimConversationRoute(ctx, "reply-stage-worker", time.Minute)
	if err != nil || !found || claim.Message.ID != message.ID || claim.ProgressContractVersion != 1 {
		t.Fatalf("claim=%+v found=%t err=%v", claim, found, err)
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, nil); err != nil {
		t.Fatal(err)
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	sealer := f.store.operationResultSealer.Load()
	checkpoints, err := app.NewConversationMainAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	save := func(sequence int64) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"header": map[string]any{"id": identity.SessionID},
			"from_seq": sequence, "events": []any{map[string]any{"type": "test", "seq": sequence}}})
		digest := sha256.Sum256(payload)
		if _, err := checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identity,
			From: sequence, Through: sequence, Payload: payload, Digest: digest[:]}); err != nil {
			t.Fatal(err)
		}
	}
	save(0)
	head, err := checkpoints.Head(ctx, claim, identity)
	if err != nil {
		t.Fatal(err)
	}
	staging, err := app.NewMainAgentReplyStageService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	rawSource := []byte(`{"action":"reply","reply":"local synthetic response"}`)
	rawDigest := sha256.Sum256(rawSource)
	stage, err := staging.Begin(ctx, claim, identity, head,
		app.MainAgentReplySource{Bytes: int64(len(rawSource)), Digest: rawDigest[:]})
	if err != nil {
		t.Fatalf("begin stage: %v", err)
	}
	content := []byte("本地加密分片，尚未交付。")
	if replayed, err := staging.Append(ctx, stage, 0, content); err != nil || replayed {
		t.Fatalf("append first chunk replay=%t err=%v", replayed, err)
	}
	if _, err := staging.Append(ctx, stage, 2, []byte("out of order")); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("out-of-order chunk was accepted: %v", err)
	}
	if _, err := staging.Append(ctx, stage, 0, []byte("different")); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed chunk reused identity: %v", err)
	}
	var stored app.MainAgentReplyStageChunk
	stored.Index = 0
	if err := f.store.pool.QueryRow(ctx, `SELECT content_bytes,content_digest,ciphertext
FROM main_agent_reply_stage_chunks WHERE stage_id=$1 AND chunk_index=0`, stage.ID).
		Scan(&stored.Bytes, &stored.Digest, &stored.Ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored.Ciphertext, content) {
		t.Fatal("staged reply was stored as plaintext")
	}
	if result, err := staging.Read(ctx, stage, 0); err != nil || !bytes.Equal(result, content) {
		t.Fatalf("read staged content=%q err=%v", result, err)
	}
	const workers = 4
	results := make(chan error, workers)
	var group sync.WaitGroup
	for index := 0; index < workers; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := staging.Append(ctx, stage, 1, []byte("concurrent chunk"))
			results <- err
		}()
	}
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("concurrent replay failed: %v", err)
		}
	}
	var next, storedBytes int64
	var state string
	if err := f.store.pool.QueryRow(ctx, `SELECT state,next_chunk,total_bytes FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).
		Scan(&state, &next, &storedBytes); err != nil || state != "staging" || next != 2 ||
		storedBytes != int64(len(content)+len("concurrent chunk")) {
		t.Fatalf("stage state=%q chunks=%d bytes=%d err=%v", state, next, storedBytes, err)
	}
	var visible int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE conversation_id=$1 AND role='assistant'`, f.conversation.ID).
		Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("unverified chunks became visible: count=%d err=%v", visible, err)
	}
	save(1)
	if _, err := staging.Read(ctx, stage, 0); err == nil {
		t.Fatal("stale checkpoint read staged output")
	}
	newHead, err := checkpoints.Head(ctx, claim, identity)
	if err != nil {
		t.Fatal(err)
	}
	newStage, err := staging.Begin(ctx, claim, identity, newHead,
		app.MainAgentReplySource{Bytes: int64(len(rawSource)), Digest: rawDigest[:]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.OpenMainAgentReplyStageChunk(sealer, newStage, stored); err == nil {
		t.Fatal("ciphertext from another checkpoint was accepted")
	}
	if _, err := staging.Append(ctx, newStage, 0, []byte("new checkpoint")); err != nil {
		t.Fatal(err)
	}
	if _, err := staging.Read(ctx, newStage, 0); err != nil {
		t.Fatalf("current stage was not readable before revocation: %v", err)
	}
	if err := f.store.RevokeToken(ctx, claim.Authorization.TokenID, f.ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := staging.Read(ctx, newStage, 0); err == nil {
		t.Fatal("revoked credential read staged output")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=NULL WHERE id=$1`, claim.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := staging.Read(ctx, newStage, 0); err == nil {
		t.Fatal("restoring a revoked credential reopened staged output")
	}
	provider, closeProvider, err := newMigrationProvider(f.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 350); err == nil {
		t.Fatal("rollback silently deleted unpublished staged chunks")
	}
}
