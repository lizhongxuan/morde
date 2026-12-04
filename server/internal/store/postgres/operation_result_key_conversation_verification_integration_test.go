package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func resetConversationFirstKey(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.pool.Exec(context.Background(), `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	resetFirstKeyState(t, store, "unverified")
}

func firstKeyConversationCoordinatorFixture(t *testing.T) (*Store, *app.Sealer, app.ConversationCoordinatorIdentity, app.ConversationRouteClaim) {
	t.Helper()
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receive(t, "first-key-coordinator", "Continue the conversation", app.ConversationRoutingInput{})
	seed := "morde-dsh-coordinator-session-v1\n" + claim.ServiceInstanceID + "\n" + claim.Message.OwnerID + "\n" +
		claim.Message.ActorID + "\n" + claim.Message.ConversationID + "\n" + claim.Message.ID
	hash := sha256.Sum256([]byte(seed))
	digest := hex.EncodeToString(hash[:])
	identity := app.ConversationCoordinatorIdentity{ServiceInstanceID: claim.ServiceInstanceID, OwnerID: claim.Message.OwnerID,
		ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID, MessageID: claim.Message.ID,
		AgentID: "coord_" + digest[:32], Generation: 1, AuthorizationVersion: claim.Authorization.Version,
		SessionID: "coord_session_" + digest[:40], Purpose: "conversation"}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	credential, err := sealer.Seal([]byte("synthetic model credential"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE model_connections SET api_key_cipher=$1`, credential); err != nil {
		t.Fatal(err)
	}
	service, err := app.NewConversationCoordinatorCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"events":[{"seq":0}]}`)
	pageDigest := sha256.Sum256(payload)
	contextDigest := sha256.Sum256([]byte("authorized route context"))
	if _, err := service.Save(ctx, app.ConversationCoordinatorCheckpointCommand{Claim: claim, Identity: identity,
		ContextDigest: contextDigest[:], From: 0, Through: 0, Digest: pageDigest[:], Payload: payload}); err != nil {
		t.Fatal(err)
	}
	payload = []byte(`{"events":[{"seq":1}]}`)
	pageDigest = sha256.Sum256(payload)
	if _, err := service.Save(ctx, app.ConversationCoordinatorCheckpointCommand{Claim: claim, Identity: identity,
		ContextDigest: contextDigest[:], From: 1, Through: 1, Digest: pageDigest[:], Payload: payload}); err != nil {
		t.Fatal(err)
	}
	return f.store, sealer, identity, claim
}

func firstKeyConversationCompactionFixture(t *testing.T, project bool) (*Store, app.ConversationSummaryModelFence, string) {
	t.Helper()
	client := &routeModelClientTest{reply: "The user prefers morning meetings."}
	store, gateway, _, claim, routeContext := routeModelFixture(t, project, client)
	gateway = summaryModelGateway(t, gateway)
	fence, callID := prepareConversationSummaryModelFence(t, store, claim)
	if _, err := gateway.CompleteConversationSummaryModel(context.Background(), fence, routeContext.ModelID, summaryModelRequest()); err != nil {
		t.Fatal(err)
	}
	if client.calls.Load() != 1 {
		t.Fatal("expected one real gateway call")
	}
	return store, fence, callID
}

func assertConversationWrongKeyPreservesDatabase(t *testing.T, store *Store, table string) {
	t.Helper()
	ctx := context.Background()
	resetConversationFirstKey(t, store)
	var before []byte
	query := "SELECT ciphertext FROM conversation_coordinator_checkpoint_pages LIMIT 1"
	if table == "compaction" {
		query = "SELECT response_ciphertext FROM conversation_compaction_operations WHERE octet_length(response_ciphertext)>0 LIMIT 1"
	}
	if err := store.pool.QueryRow(ctx, query).Scan(&before); err != nil {
		t.Fatal(err)
	}
	key, err := app.NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(store.pool)
	if err := wrong.SetOperationResultSealer(key); err != nil {
		t.Fatal(err)
	}
	if err := wrong.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong key accepted: %v", err)
	}
	count, err := wrong.BackfillLegacyMCPOperationResults(ctx, 1)
	if domain.CodeOf(err) != domain.CodeInvalidState || count != 0 {
		t.Fatalf("wrong key ran backfill: %d %v", count, err)
	}
	var guards int
	var after []byte
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&guards); err != nil {
		t.Fatal(err)
	}
	if err := store.pool.QueryRow(ctx, query).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if guards != 0 || !bytes.Equal(before, after) {
		t.Fatal("failed verification changed the guard or ciphertext")
	}
}

func TestFirstKeyConversationCoordinatorRealPage(t *testing.T) {
	store, _, _, _ := firstKeyConversationCoordinatorFixture(t)
	assertConversationWrongKeyPreservesDatabase(t, store, "coordinator")
	if err := store.EnsureOperationResultSealerIdentity(context.Background()); err != nil {
		t.Fatalf("valid coordinator page blocks old database upgrade: %v", err)
	}
}

func TestFirstKeyConversationCoordinatorHeadWithoutPages(t *testing.T) {
	store, sealer, identity, claim := firstKeyConversationCoordinatorFixture(t)
	ctx := context.Background()
	seed := "morde-dsh-coordinator-session-v1\n" + claim.ServiceInstanceID + "\n" + claim.Message.OwnerID + "\n" +
		claim.Message.ActorID + "\n" + claim.Message.ConversationID + "\n" + claim.Message.ID + "\nroute-attempt:1"
	hash := sha256.Sum256([]byte(seed))
	suffix := hex.EncodeToString(hash[:])
	identity.AgentID, identity.SessionID = "coord_"+suffix[:32], "coord_session_"+suffix[:40]
	service, err := app.NewConversationCoordinatorCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"events":[{"seq":0,"retry":true}]}`)
	pageDigest, contextDigest := sha256.Sum256(payload), sha256.Sum256([]byte("authorized retry context"))
	if _, err := service.Save(ctx, app.ConversationCoordinatorCheckpointCommand{Claim: claim, Identity: identity,
		ContextDigest: contextDigest[:], From: 0, Through: 0, Digest: pageDigest[:], Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `DELETE FROM conversation_coordinator_checkpoint_pages WHERE session_id=$1`, identity.SessionID); err != nil {
		t.Fatal(err)
	}
	resetConversationFirstKey(t, store)
	if err := store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("accepted an orphaned non-empty head despite another valid anchor: %v", err)
	}
	var guards, heads, pages int
	if err := store.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM task_operation_result_key_guard),
 (SELECT count(*) FROM conversation_coordinator_checkpoint_heads WHERE through_sequence>=0),
 (SELECT count(*) FROM conversation_coordinator_checkpoint_pages)`).Scan(&guards, &heads, &pages); err != nil {
		t.Fatal(err)
	}
	if guards != 0 || heads != 2 || pages != 2 {
		t.Fatalf("rejected orphan changed evidence: guards=%d heads=%d pages=%d", guards, heads, pages)
	}
	// A genuinely empty head contains no encrypted page and must not prevent
	// authentication using the other, intact checkpoint.
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_coordinator_checkpoint_heads SET through_sequence=-1,digest=''::bytea WHERE session_id=$1`, identity.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("empty head blocks another valid anchor: %v", err)
	}
}

func TestFirstKeyConversationCompactionRealResponse(t *testing.T) {
	for _, project := range []bool{false, true} {
		t.Run(fmt.Sprintf("project_%t", project), func(t *testing.T) {
			store, _, _ := firstKeyConversationCompactionFixture(t, project)
			assertConversationWrongKeyPreservesDatabase(t, store, "compaction")
			if err := store.EnsureOperationResultSealerIdentity(context.Background()); err != nil {
				t.Fatalf("valid compaction response blocks old database upgrade: %v", err)
			}
		})
	}
}

func TestFirstKeyConversationCoordinatorCorruptionAndLegacy(t *testing.T) {
	store, sealer, _, _ := firstKeyConversationCoordinatorFixture(t)
	ctx := context.Background()
	for name, mutation := range map[string]string{
		"ciphertext":             `UPDATE conversation_coordinator_checkpoint_pages SET ciphertext=set_byte(ciphertext,0,get_byte(ciphertext,0) # 1)`,
		"page_digest":            `UPDATE conversation_coordinator_checkpoint_pages SET digest=decode(repeat('01',32),'hex')`,
		"missing_context":        `UPDATE conversation_coordinator_checkpoint_pages SET context_digest=NULL`,
		"head_agent":             `UPDATE conversation_coordinator_checkpoint_heads SET agent_id='coord_changed'`,
		"head_digest":            `UPDATE conversation_coordinator_checkpoint_heads SET digest=decode(repeat('02',32),'hex')`,
		"head_sequence":          `UPDATE conversation_coordinator_checkpoint_heads SET through_sequence=through_sequence+1`,
		"second_page_ciphertext": `UPDATE conversation_coordinator_checkpoint_pages SET ciphertext=set_byte(ciphertext,0,get_byte(ciphertext,0) # 1) WHERE from_sequence=1`,
		"missing_first_page":     `DELETE FROM conversation_coordinator_checkpoint_pages WHERE from_sequence=0`,
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, mutation); err != nil {
				t.Fatal(err)
			}
			if _, err := store.verifyHistoricalConversationCoordinatorKeys(ctx, tx); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("corrupted checkpoint accepted: %v", err)
			}
		})
	}
	t.Run("legacy_exact_identity_shape", func(t *testing.T) {
		tx, err := store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var ciphertext []byte
		if err := tx.QueryRow(ctx, `SELECT ciphertext FROM conversation_coordinator_checkpoint_pages WHERE from_sequence=0`).Scan(&ciphertext); err != nil {
			t.Fatal(err)
		}
		plain, err := sealer.Open(ciphertext)
		if err != nil {
			t.Fatal(err)
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(plain, &envelope); err != nil {
			t.Fatal(err)
		}
		var identity map[string]json.RawMessage
		if err := json.Unmarshal(envelope["identity"], &identity); err != nil {
			t.Fatal(err)
		}
		delete(identity, "Purpose")
		delete(identity, "OperationID")
		identityJSON, err := json.Marshal(identity)
		if err != nil {
			t.Fatal(err)
		}
		envelope["identity"] = identityJSON
		legacy, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		ciphertext, err = sealer.Seal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE conversation_coordinator_checkpoint_pages SET ciphertext=$1 WHERE from_sequence=0`, ciphertext); err != nil {
			t.Fatal(err)
		}
		count, err := store.verifyHistoricalConversationCoordinatorKeys(ctx, tx)
		if err != nil || count != 2 {
			t.Fatalf("historical coordinator shape: count=%d err=%v", count, err)
		}
		for _, malformed := range []string{"Purpose", "purpose"} {
			identity[malformed] = json.RawMessage(`"conversation"`)
			identityJSON, err = json.Marshal(identity)
			if err != nil {
				t.Fatal(err)
			}
			envelope["identity"] = identityJSON
			legacy, err = json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			ciphertext, err = sealer.Seal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `UPDATE conversation_coordinator_checkpoint_pages SET ciphertext=$1 WHERE from_sequence=0`, ciphertext); err != nil {
				t.Fatal(err)
			}
			if _, err := store.verifyHistoricalConversationCoordinatorKeys(ctx, tx); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("incomplete or noncanonical historical identity %q accepted: %v", malformed, err)
			}
			delete(identity, malformed)
		}
	})
}

func TestFirstKeyConversationCompactionCoordinatorPage(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receive(t, "first-key-compaction-checkpoint", "Summarize the conversation", app.ConversationRoutingInput{})
	head, err := f.store.ReadConversationSummaryHead(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	operationID := mustID(t, domain.NewOperationID)
	input := sha256.Sum256([]byte("compaction input"))
	op, _, err := f.store.ClaimConversationSummaryOperation(ctx, app.ClaimConversationSummaryOperation{
		Claim: claim, OperationID: operationID, InputSHA256: input[:], BaselineVersion: head.Version,
		LeaseOwner: "test-compaction-worker", LeaseDuration: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	seed := sha256.Sum256([]byte("morde-dsh-summary-session-v1\n" + claim.Message.ConversationID + "\n" + operationID))
	suffix := hex.EncodeToString(seed[:])
	identity := app.ConversationCoordinatorIdentity{ServiceInstanceID: claim.ServiceInstanceID, OwnerID: claim.Message.OwnerID,
		ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID, MessageID: claim.Message.ID,
		AgentID: "summary_" + suffix[:32], Generation: 1, AuthorizationVersion: claim.Authorization.Version,
		SessionID: "summary_session_" + suffix[:40], Purpose: "compaction", OperationID: operationID}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewConversationCoordinatorCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte(`{"events":[{"seq":0}]}`)
	contextDigest, digest := sha256.Sum256([]byte("authorized compaction context")), sha256.Sum256(content)
	if _, err := service.Save(ctx, app.ConversationCoordinatorCheckpointCommand{Claim: claim, Identity: identity,
		ContextDigest: contextDigest[:], From: 0, Through: 0, Digest: digest[:], Payload: content}); err != nil {
		t.Fatal(err)
	}
	check := func(want int, valid bool) {
		t.Helper()
		tx, err := f.store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		count, err := f.store.verifyHistoricalConversationCoordinatorKeys(ctx, tx)
		if valid && (err != nil || count != want) || !valid && domain.CodeOf(err) != domain.CodeInvalidState {
			t.Fatalf("compaction page verified=%t count=%d err=%v", valid, count, err)
		}
	}
	check(0, false) // The page can precede its operation link after a crash.
	if _, err := f.store.SaveConversationSummaryCheckpoint(ctx, app.ConversationSummaryCheckpoint{Claim: claim, OperationID: operationID,
		LeaseOwner: op.LeaseOwner, LeaseVersion: op.LeaseVersion, SessionID: identity.SessionID, Through: 0, SHA256: digest[:]}); err != nil {
		t.Fatal(err)
	}
	check(1, true)
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE conversation_compaction_operations SET checkpoint_digest=decode(repeat('03',32),'hex')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.verifyHistoricalConversationCoordinatorKeys(ctx, tx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("mismatched compaction checkpoint accepted: %v", err)
	}
}

func TestFirstKeyConversationSourceLocks(t *testing.T) {
	store, _, _, _ := firstKeyConversationCoordinatorFixture(t)
	ctx := context.Background()
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, operationResultKeySourceLock); err != nil {
		t.Fatal(err)
	}
	blocked, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := store.pool.Exec(blocked, `UPDATE conversation_coordinator_checkpoint_heads SET updated_at=clock_timestamp()`); err == nil || blocked.Err() == nil {
		t.Fatalf("checkpoint head was not locked during historical key verification: %v", err)
	}
}

func TestFirstKeyConversationCompactionCorruption(t *testing.T) {
	store, _, _ := firstKeyConversationCompactionFixture(t, false)
	ctx := context.Background()
	for name, mutation := range map[string]string{
		"ciphertext":      `UPDATE conversation_compaction_operations SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1)`,
		"response_digest": `UPDATE conversation_compaction_operations SET response_digest=decode(repeat('01',32),'hex')`,
		"authorization":   `UPDATE conversation_compaction_operations SET authorization_version=authorization_version+1`,
		"missing_ledger":  `UPDATE conversation_compaction_operations SET model_call_id='other-call-1234'`,
		"provider":        `UPDATE conversation_compaction_operations SET provider_model='different-model'`,
		"request_digest":  `UPDATE model_call_ledger SET request_digest=decode(repeat('02',32),'hex') WHERE source='compaction'`,
		"usage":           `UPDATE model_call_ledger SET input_tokens=input_tokens+1 WHERE source='compaction'`,
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, mutation); err != nil {
				t.Fatal(err)
			}
			if _, err := store.verifyHistoricalConversationCompactionKeys(ctx, tx); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("corrupted compaction result accepted: %v", err)
			}
		})
	}
}
