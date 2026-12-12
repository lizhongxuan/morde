package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type mainAgentLedgerTool struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (*mainAgentLedgerTool) Definition() app.AgentToolDefinition {
	return app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "morde_web_search", Description: "Search public sources",
		Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)}, RequiredScope: identity.ScopeTaskRead}
}
func (tool *mainAgentLedgerTool) Execute(ctx context.Context, _ app.ConversationRouteClaim, _ app.ModelToolCall) (app.AgentToolResult, error) {
	if tool.calls.Add(1) == 1 {
		close(tool.started)
	}
	select {
	case <-tool.release:
		return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: "Public source: https://example.test/article"}, nil
	case <-ctx.Done():
		return app.AgentToolResult{}, ctx.Err()
	}
}

func TestMainAgentToolLedgerFencesReplayAndCheckpointEvidence(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "main-tool-ledger-001", "Find a public source", app.ConversationRoutingInput{}))
	if !claim.MainAgentToolsEnabled {
		t.Fatal("newly accepted main Agent turn did not select the tool contract")
	}
	identityValue := app.ConversationMainAgentIdentityForClaim(claim)
	sealer := f.store.operationResultSealer.Load()
	checkpoints, err := app.NewConversationMainAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	save := func(from int64, payload []byte) {
		t.Helper()
		digest := sha256.Sum256(payload)
		if _, err := checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identityValue,
			From: from, Through: from, Payload: payload, Digest: digest[:]}); err != nil {
			t.Fatal(err)
		}
	}
	initial, _ := json.Marshal(map[string]any{"header": map[string]any{"id": identityValue.SessionID}, "from_seq": 0,
		"events": []any{map[string]any{"seq": 0, "type": "tool/call", "data": map[string]any{"callId": "search_call_1"}}}})
	save(0, initial)
	toolCall := app.ModelToolCall{CallID: "search_call_1", Name: "morde_web_search", Arguments: `{"query":"public documentation"}`}
	requestDigest, err := app.MainConversationToolRequestDigest(toolCall)
	if err != nil {
		t.Fatal(err)
	}
	modelCallID := "model_call_001"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.store.pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO model_call_ledger(owner_id,source,call_id,request_digest,model_id,provider_model,reserved_tokens,state)
VALUES ($1,'route',$2,decode(repeat('01',32),'hex'),'p1234567','test',10,'dispatched')`, f.ownerID, modelCallID)
	exec(`INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
 call_id,request_digest,model_id,model_version,state,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest)
VALUES ($1,$2::uuid,$3,$3,$4,$5,0,1,$6,decode(repeat('01',32),'hex'),'p1234567',clock_timestamp(),
 'settled','model-worker',1,decode('01','hex'),decode(repeat('02',32),'hex'))`, claim.Message.ID, f.instanceID,
		f.ownerID, f.conversation.ID, identityValue.SessionID, modelCallID)
	issue := func(call app.ModelToolCall, digest []byte) {
		t.Helper()
		exec(`INSERT INTO conversation_main_agent_issued_tool_calls
(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			claim.Message.ID, identityValue.SessionID, f.ownerID, call.CallID, modelCallID, call.Name, digest)
	}
	issue(toolCall, requestDigest)
	implementation := &mainAgentLedgerTool{started: make(chan struct{}), release: make(chan struct{})}
	broker, err := app.NewMainConversationToolBroker(f.store, sealer, implementation)
	if err != nil {
		t.Fatal(err)
	}
	call := app.MainConversationToolCall{Claim: claim, Identity: identityValue, ThroughSequence: 0, Call: toolCall}
	var wg sync.WaitGroup
	wg.Add(1)
	var first app.AgentToolResult
	var firstErr error
	done := make(chan struct{})
	go func() { defer wg.Done(); defer close(done); first, firstErr = broker.Execute(ctx, call) }()
	select {
	case <-implementation.started:
	case <-done:
		t.Fatalf("initial tool did not dispatch: %+v %v", first, firstErr)
	case <-time.After(10 * time.Second):
		t.Fatal("initial tool dispatch timed out")
	}
	if _, err := broker.Execute(ctx, call); err != nil && domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("concurrent replay of dispatched call = %v", err)
	}
	close(implementation.release)
	wg.Wait()
	if firstErr != nil || first.Status != app.AgentToolSucceeded || implementation.calls.Load() != 1 {
		t.Fatalf("first dispatch status=%s calls=%d err=%v", first.Status, implementation.calls.Load(), firstErr)
	}
	replay, err := broker.Execute(ctx, call)
	if err != nil || replay.Status != first.Status || replay.Output != first.Output || implementation.calls.Load() != 1 {
		t.Fatalf("settled replay = %+v %v", replay, err)
	}
	changed := call
	changed.Call.Arguments = `{"query":"different request"}`
	if _, err := broker.Execute(ctx, changed); domain.CodeOf(err) != domain.CodeForbidden && domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed arguments reused call identity: %v", err)
	}
	var encrypted []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM conversation_main_agent_tool_calls
WHERE message_id=$1 AND call_id=$2`, claim.Message.ID, toolCall.CallID).Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encrypted, []byte(first.Output)) {
		t.Fatal("tool output was stored in plaintext")
	}
	evidence := func() (app.AgentToolResult, error) {
		t.Helper()
		tx, err := f.store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		return f.store.mainConversationToolResultInTx(ctx, tx, claim, toolCall.CallID, toolCall.Name)
	}
	if _, err := evidence(); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("missing checkpoint evidence = %v", err)
	}
	resultPayload, _ := json.Marshal(map[string]any{"header": map[string]any{"id": identityValue.SessionID}, "from_seq": 1,
		"events": []any{map[string]any{"seq": 1, "type": "tool/result", "surfaceOp": "append", "sourceEventSeqs": []int{0},
			"data": map[string]any{"message": map[string]any{"role": "tool", "toolCallId": toolCall.CallID, "isError": false,
				"source":  map[string]any{"kind": "tool", "callId": toolCall.CallID},
				"content": []any{map[string]any{"type": "text", "text": first.Output}}}}}}})
	save(1, resultPayload)
	confirmed, err := evidence()
	if err != nil || confirmed.Output != first.Output {
		t.Fatalf("checkpointed evidence = %+v %v", confirmed, err)
	}
	interrupted := app.ModelToolCall{CallID: "search_interrupted", Name: toolCall.Name, Arguments: `{"query":"interrupted request"}`}
	interruptedDigest, _ := app.MainConversationToolRequestDigest(interrupted)
	issue(interrupted, interruptedDigest)
	interruptedCall := app.MainConversationToolCall{Claim: claim, Identity: identityValue, ThroughSequence: 1,
		Call: interrupted, RequestDigest: interruptedDigest}
	receipt, err := f.store.PrepareMainConversationToolCall(ctx, interruptedCall)
	if err != nil {
		t.Fatal(err)
	}
	interruptedCall.ModelCallID = receipt.ModelCallID
	if err := f.store.BeginMainConversationToolCall(ctx, interruptedCall); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE conversation_message_routes SET lease_owner='main-restart',lease_version=lease_version+1 WHERE message_id=$1`, claim.Message.ID)
	exec(`UPDATE conversation_main_agent_session_leases SET lease_owner='main-restart',lease_version=lease_version+1
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4`,
		claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID)
	claim.LeaseOwner, claim.LeaseVersion, claim.MainAgentSessionLeaseVersion = "main-restart", claim.LeaseVersion+1, claim.MainAgentSessionLeaseVersion+1
	call.Claim, interruptedCall.Claim = claim, claim
	resumed, err := broker.Execute(ctx, call)
	if err != nil || resumed.Output != first.Output || implementation.calls.Load() != 1 {
		t.Fatalf("restart did not replay settled result: %+v calls=%d err=%v", resumed, implementation.calls.Load(), err)
	}
	unknown, err := broker.Execute(ctx, interruptedCall)
	if err != nil || unknown.Status != app.AgentToolFailed || !strings.Contains(unknown.Output, "unconfirmed") || implementation.calls.Load() != 1 {
		t.Fatalf("interrupted operation was repeated or hidden: %+v calls=%d err=%v", unknown, implementation.calls.Load(), err)
	}
	var state string
	if err := f.store.pool.QueryRow(ctx, `SELECT state FROM conversation_main_agent_tool_calls WHERE message_id=$1 AND call_id=$2`,
		claim.Message.ID, interrupted.CallID).Scan(&state); err != nil || state != "unknown" {
		t.Fatalf("interrupted operation state=%q err=%v", state, err)
	}
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := conversationMainAgentRetryRequiresReconciliationInTx(ctx, tx, claim.Message.ID, claim.Message.ActorID)
	_ = tx.Rollback(ctx)
	if err != nil || !pending {
		t.Fatalf("unknown operation retry gate=%v err=%v", pending, err)
	}
	exec(`UPDATE conversation_main_agent_tool_checkpoint_results SET rendered_result_digest=decode(repeat('ab',32),'hex') WHERE message_id=$1 AND call_id=$2`,
		claim.Message.ID, toolCall.CallID)
	if _, err := evidence(); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("tampered checkpoint evidence accepted: %v", err)
	}
	closedCall := app.ModelToolCall{CallID: "search_call_2", Name: toolCall.Name, Arguments: `{"query":"another topic"}`}
	closedDigest, _ := app.MainConversationToolRequestDigest(closedCall)
	issue(closedCall, closedDigest)
	exec(`UPDATE conversation_message_routes SET main_agent_dispatch_closed=true WHERE message_id=$1`, claim.Message.ID)
	call.Call = closedCall
	call.ThroughSequence = 1
	if _, err := broker.Execute(ctx, call); !errors.Is(err, app.ErrMainAgentDispatchClosed) {
		t.Fatalf("closed dispatch accepted: %v", err)
	}
	if implementation.calls.Load() != 1 {
		t.Fatal("closed fence dispatched another operation")
	}
	exec(`UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID)
	call.Call, call.ThroughSequence = toolCall, 0
	if _, err := broker.Execute(ctx, call); err == nil || implementation.calls.Load() != 1 {
		t.Fatalf("revoked authorization recovered a saved output or dispatched: calls=%d err=%v", implementation.calls.Load(), err)
	}
}
