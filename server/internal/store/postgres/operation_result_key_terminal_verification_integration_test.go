package postgres

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type historicalTerminalKeyFixture struct {
	store *Store
	claim app.TaskTerminalDeliveryClaim
}

func newHistoricalTerminalSystemKeyFixture(t *testing.T) historicalTerminalKeyFixture {
	t.Helper()
	ctx := context.Background()
	f := newAgentLifecycleFixture(t)
	commitTaskTerminalDeliveryFailure(t, f)
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-key-worker", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim real terminal delivery: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claims[0], app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState, Text: "Synthetic failure explanation."})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], ciphertext)
	if err != nil || !changed {
		t.Fatalf("persist real terminal fallback: changed=%t err=%v", changed, err)
	}
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_operation_result_key_bootstrap SET state='unverified',verification_ciphertext=NULL WHERE singleton=true`); err != nil {
		t.Fatal(err)
	}
	return historicalTerminalKeyFixture{store: f.store, claim: ready}
}

func TestFirstKeyUpgradeAuthenticatesTerminalSystemResponse(t *testing.T) {
	f := newHistoricalTerminalSystemKeyFixture(t)
	ctx := context.Background()
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(f.store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	if err := wrong.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong key accepted existing terminal response: %v", err)
	}
	var guards int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&guards); err != nil || guards != 0 {
		t.Fatalf("wrong key changed first-key guard: guards=%d err=%v", guards, err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("correct key could not authenticate retained terminal response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.OpenTaskTerminalDeliveryReply(sealer, f.claim); err != nil {
		t.Fatalf("existing terminal response no longer opens: %v", err)
	}
}

func newHistoricalTerminalModelKeyFixture(t *testing.T) terminalDeliveryModelIntegrationFixture {
	t.Helper()
	ctx := context.Background()
	f := newTerminalDeliveryModelIntegrationFixture(t)
	// Store assistant outputs and model responses share the production data key.
	// The common terminal-delivery fixture initializes its Store key first, so
	// reuse it here rather than introduce a second key for this retained response.
	f.sealer = f.store.operationResultSealer.Load()
	client := &terminalDeliveryModelClientIntegration{response: app.ModelResponse{Text: "Synthetic provider explanation.",
		StopReason: "stop", ProviderReportedModel: "test-model", Usage: app.ModelUsage{Known: true, InputTokens: 24, OutputTokens: 12}}}
	gateway, err := app.NewModelGatewayService(f.store, terminalDeliveryModelResolverIntegration{version: f.modelVersion}, client, f.projectBudgets)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.SetModelResponseSealer(f.sealer); err != nil {
		t.Fatal(err)
	}
	_, disposition, err := gateway.CompleteTaskTerminalDeliveryDSHModel(ctx, f.fence, f.modelID, f.rawRequest)
	if err != nil || disposition != app.TaskTerminalDeliveryModelReplyReady || client.calls != 1 {
		t.Fatalf("persist real terminal model response: disposition=%q calls=%d err=%v", disposition, client.calls, err)
	}
	// The common fixture contains a placeholder model key; make it a real
	// ciphertext under the same key as the response, as in the running server.
	ciphertext, err := f.sealer.Seal([]byte("synthetic model credential"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE model_connections SET api_key_cipher=$2 WHERE id=$1`, f.modelID, ciphertext); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_operation_result_key_bootstrap SET state='unverified',verification_ciphertext=NULL WHERE singleton=true`); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFirstKeyUpgradeAuthenticatesTerminalModelResponse(t *testing.T) {
	f := newHistoricalTerminalModelKeyFixture(t)
	ctx := context.Background()
	store := New(f.store.pool)
	if err := store.SetOperationResultSealer(f.sealer); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("correct key could not authenticate retained terminal model response: %v", err)
	}
	ready, found, err := f.store.GetTaskTerminalDeliveryReplyReady(ctx, f.claim.ID)
	if err != nil || !found || ready.ResponseKind != app.TaskTerminalDeliveryResponseModel {
		t.Fatalf("terminal response changed during verification: found=%t err=%v", found, err)
	}
}

func TestFirstKeyUpgradeAuthenticatesLegacyTerminalModelResponse(t *testing.T) {
	f := newHistoricalTerminalModelKeyFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_terminal_delivery_outbox SET response_kind='legacy' WHERE id=$1`, f.claim.ID); err != nil {
		t.Fatal(err)
	}
	store := New(f.store.pool)
	if err := store.SetOperationResultSealer(f.sealer); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("correct key could not authenticate legacy terminal model response: %v", err)
	}
}

func testHistoricalTerminalVerification(t *testing.T, store *Store, mutate func(pgx.Tx) error, valid bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if mutate != nil {
		if err := mutate(tx); err != nil {
			t.Fatal(err)
		}
	}
	count, err := store.verifyHistoricalTerminalDeliveryKeys(ctx, tx)
	if valid {
		if err != nil || count != 1 {
			t.Fatalf("valid retained terminal response rejected: count=%d err=%v", count, err)
		}
	} else if domain.CodeOf(err) != domain.CodeInvalidState || count != 0 {
		t.Fatalf("invalid retained terminal response accepted: count=%d err=%v", count, err)
	}
}

func TestHistoricalTerminalSystemKeyVerificationBoundaries(t *testing.T) {
	f := newHistoricalTerminalSystemKeyFixture(t)
	ctx := context.Background()
	cases := []struct {
		name, query string
		valid       bool
	}{
		{name: "ready", valid: true},
		{name: "pending classification", query: `UPDATE task_terminal_delivery_outbox SET state='pending' WHERE id=$1`, valid: true},
		{name: "invalidated source", query: `UPDATE task_terminal_delivery_outbox SET state='invalidated' WHERE id=$1`, valid: true},
		{name: "published", query: `UPDATE task_terminal_delivery_outbox SET state='published',published_message_id='m1234567' WHERE id=$1`, valid: true},
		{name: "claim reclaimed", query: `UPDATE task_terminal_delivery_outbox SET claim_generation=claim_generation+1 WHERE id=$1`, valid: true},
		{name: "legacy missing model candidate", query: `UPDATE task_terminal_delivery_outbox SET response_kind='legacy' WHERE id=$1`},
		{name: "response kind changed", query: `UPDATE task_terminal_delivery_outbox SET response_kind='model_response' WHERE id=$1`},
		{name: "response digest changed", query: `UPDATE task_terminal_delivery_outbox SET response_sha256=decode(repeat('44',32),'hex') WHERE id=$1`},
		{name: "ciphertext changed with digest recomputed", query: `UPDATE task_terminal_delivery_outbox SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1),response_sha256=sha256(set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1)) WHERE id=$1`},
		{name: "authenticated revision changed", query: `UPDATE task_terminal_delivery_outbox SET task_revision=task_revision+1 WHERE id=$1`},
		{name: "source payload changed", query: `UPDATE task_events SET payload='{}'::jsonb WHERE (task_id,sequence)=(SELECT task_id,source_event_sequence FROM task_terminal_delivery_outbox WHERE id=$1)`},
		{name: "initiator changed", query: `UPDATE task_terminal_delivery_outbox SET initiator_id='u1234567' WHERE id=$1`},
		{name: "stable call changed", query: `UPDATE task_terminal_delivery_outbox SET model_call_id='terminal_delivery_999999' WHERE id=$1`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mutate func(pgx.Tx) error
			if tc.query != "" {
				mutate = func(tx pgx.Tx) error { _, err := tx.Exec(ctx, tc.query, f.claim.DeliveryID); return err }
			}
			testHistoricalTerminalVerification(t, f.store, mutate, tc.valid)
		})
	}
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(f.store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	t.Run("wrong key", func(t *testing.T) { testHistoricalTerminalVerification(t, wrong, nil, false) })
}

func TestHistoricalTerminalModelKeyVerificationBoundaries(t *testing.T) {
	f := newHistoricalTerminalModelKeyFixture(t)
	ctx := context.Background()
	store := New(f.store.pool)
	if err := store.SetOperationResultSealer(f.sealer); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, query string
		valid       bool
	}{
		{name: "settled", valid: true},
		{name: "legacy model authenticated", query: `UPDATE task_terminal_delivery_outbox SET response_kind='legacy' WHERE id=$1`, valid: true},
		{name: "claim reclaimed after dispatch", query: `UPDATE task_terminal_delivery_outbox SET claim_generation=claim_generation+1 WHERE id=$1`, valid: true},
		{name: "request digest changed", query: `UPDATE model_call_ledger SET request_digest=decode(repeat('55',32),'hex') WHERE terminal_delivery_id=$1`},
		{name: "wrong recorded usage", query: `UPDATE model_call_ledger SET input_tokens=input_tokens+1 WHERE terminal_delivery_id=$1`},
		{name: "dispatch marker missing", query: `UPDATE model_call_ledger SET terminal_delivery_dispatch_started=false WHERE terminal_delivery_id=$1`},
		{name: "future ledger generation", query: `UPDATE model_call_ledger SET terminal_delivery_claim_generation=terminal_delivery_claim_generation+1 WHERE terminal_delivery_id=$1`},
		{name: "ciphertext changed with digest recomputed", query: `UPDATE task_terminal_delivery_outbox SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1),response_sha256=sha256(set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1)) WHERE id=$1`},
		{name: "source payload changed", query: `UPDATE task_events SET payload='{}'::jsonb WHERE (task_id,sequence)=(SELECT task_id,source_event_sequence FROM task_terminal_delivery_outbox WHERE id=$1)`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mutate func(pgx.Tx) error
			if tc.query != "" {
				mutate = func(tx pgx.Tx) error { _, err := tx.Exec(ctx, tc.query, f.claim.ID); return err }
			}
			testHistoricalTerminalVerification(t, store, mutate, tc.valid)
		})
	}
	// A fallback and a later settled model ledger can coexist. The old kind
	// does not decide which one won; both original AADs must be tried.
	systemCiphertext, err := app.SealTaskTerminalDeliveryReply(f.sealer, appTaskTerminalDeliveryClaim(f.claim),
		app.TaskTerminalDeliveryReply{Kind: app.TaskTerminalDeliveryReplySystemState, Text: "Synthetic fallback."})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("legacy system with settled model candidate", func(t *testing.T) {
		testHistoricalTerminalVerification(t, store, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE task_terminal_delivery_outbox SET response_kind='legacy',response_ciphertext=$2,response_sha256=sha256($2::bytea) WHERE id=$1`, f.claim.ID, systemCiphertext)
			return err
		}, true)
	})
	t.Run("legacy model missing reconstructible ledger", func(t *testing.T) {
		testHistoricalTerminalVerification(t, store, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE task_terminal_delivery_outbox SET response_kind='legacy' WHERE id=$1`, f.claim.ID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE model_call_ledger SET terminal_delivery_dispatch_started=false WHERE terminal_delivery_id=$1`, f.claim.ID)
			return err
		}, false)
	})
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(f.store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	t.Run("wrong key", func(t *testing.T) { testHistoricalTerminalVerification(t, wrong, nil, false) })
}

func TestFirstKeyTerminalUpgradeRejectsCorruptionWithoutPinning(t *testing.T) {
	f := newHistoricalTerminalSystemKeyFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_terminal_delivery_outbox
SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1),
response_sha256=sha256(set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1)) WHERE id=$1`, f.claim.DeliveryID); err != nil {
		t.Fatal(err)
	}
	var before, after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM task_terminal_delivery_outbox WHERE id=$1`, f.claim.DeliveryID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("corrupt authenticated response accepted: %v", err)
	}
	var guards int
	var bootstrapState string
	if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM task_operation_result_key_guard),
(SELECT state FROM task_operation_result_key_bootstrap WHERE singleton=true),response_ciphertext
FROM task_terminal_delivery_outbox WHERE id=$1`, f.claim.DeliveryID).Scan(&guards, &bootstrapState, &after); err != nil {
		t.Fatal(err)
	}
	if guards != 0 || bootstrapState != "unverified" || !bytes.Equal(before, after) {
		t.Fatal("failed verification changed the guard, bootstrap, or retained response")
	}
}

func TestFirstKeyTerminalUpgradeSerializesConflictingKeys(t *testing.T) {
	f := newHistoricalTerminalSystemKeyFixture(t)
	ctx := context.Background()
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(f.store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	correctResult, wrongResult := make(chan error, 1), make(chan error, 1)
	go func() { <-start; correctResult <- f.store.EnsureOperationResultSealerIdentity(ctx) }()
	go func() { <-start; wrongResult <- wrong.EnsureOperationResultSealerIdentity(ctx) }()
	close(start)
	if err := <-correctResult; err != nil {
		t.Fatalf("correct concurrent key rejected: %v", err)
	}
	if err := <-wrongResult; domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong concurrent key accepted: %v", err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("concurrent initialization left %d guards: %v", count, err)
	}
}
