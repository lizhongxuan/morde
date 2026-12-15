package postgres

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"morde/server/internal/app"
)

func TestMainAgentTurnInputPersistsFirstEnvelopeAndAuthorization(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "main-input-binding-001", "Preserve the original message", app.ConversationRoutingInput{})
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	service, err := app.NewConversationMainAgentCheckpointService(f.store, f.store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	candidates := [][]byte{[]byte(`{"route_policy":"first","authorized_route_context":"original history"}`),
		[]byte(`{"route_policy":"later","authorized_route_context":"different history projection"}`)}
	var wg sync.WaitGroup
	output := make([][]byte, len(candidates))
	failures := make([]error, len(candidates))
	start := make(chan struct{})
	for i := range candidates {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			output[i], failures[i] = service.BindTurnInput(ctx, claim, identity, candidates[i])
		}(i)
	}
	close(start)
	wg.Wait()
	if failures[0] != nil || failures[1] != nil || !bytes.Equal(output[0], output[1]) ||
		(!bytes.Equal(output[0], candidates[0]) && !bytes.Equal(output[0], candidates[1])) {
		t.Fatalf("concurrent binding outputs=%q/%q errors=%v/%v", output[0], output[1], failures[0], failures[1])
	}
	var ciphertext []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT envelope_ciphertext FROM conversation_main_agent_turn_inputs WHERE message_id=$1`, claim.Message.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, output[0]) {
		t.Fatal("Turn input stored in plaintext")
	}
	changed := claim
	changed.Message.Content = "changed user message"
	if _, err := service.BindTurnInput(ctx, changed, identity, candidates[0]); err == nil {
		t.Fatal("changed accepted message reused input")
	}
	changed = claim
	changed.Authorization.Version++
	if _, err := service.BindTurnInput(ctx, changed, identity, candidates[0]); err == nil {
		t.Fatal("changed authorization reused input")
	}
	wrongKey, err := app.NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrongService, err := app.NewConversationMainAgentCheckpointService(f.store, wrongKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrongService.BindTurnInput(ctx, claim, identity, candidates[0]); err == nil {
		t.Fatal("wrong encryption key recovered input")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindTurnInput(ctx, claim, identity, candidates[0]); err == nil {
		t.Fatal("revoked token recovered input")
	}
}
