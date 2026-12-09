package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type scriptedMainAgentModel struct{ calls atomic.Int32 }

func (client *scriptedMainAgentModel) Complete(_ context.Context, request app.ModelRequest) (app.ModelResponse, error) {
	if len(request.Tools) != 1 || request.Tools[0].Name != "morde_web_search" || request.JSONMode {
		return app.ModelResponse{}, errors.New("main Agent model tool contract changed")
	}
	if client.calls.Add(1) == 1 {
		return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: "search_call_1", Name: "morde_web_search",
			Arguments: `{"query":"official docs"}`}}, StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}}, nil
	}
	return app.ModelResponse{Text: `{"action":"reply","task_id":"","question":"","reply":"A confirmed answer."}`,
		StopReason: "stop", Usage: app.ModelUsage{Known: true, InputTokens: 10, OutputTokens: 4}}, nil
}
func (*scriptedMainAgentModel) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{}, errors.New("not used")
}

func TestMainAgentModelLedgerMultipleCallsAndReplay(t *testing.T) {
	for _, useProject := range []bool{false, true} {
		name := "personal conversation"
		if useProject {
			name = "project conversation"
		}
		t.Run(name, func(t *testing.T) { testMainAgentModelLedgerMultipleCallsAndReplay(t, useProject) })
	}
}

func testMainAgentModelLedgerMultipleCallsAndReplay(t *testing.T, useProject bool) {
	ctx := context.Background()
	store, _, _, legacy, _ := routeModelFixture(t, useProject, &routeModelClientTest{})
	if err := store.ReleaseConversationRoute(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET execution_version=2,main_agent_tools_enabled=true WHERE message_id=$1`, legacy.Message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET capability_tools=true WHERE id=$1`, legacy.Input.ModelID); err != nil {
		t.Fatal(err)
	}
	claim, found, err := store.ClaimConversationRoute(ctx, "main-model-test", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim main turn found=%v err=%v", found, err)
	}
	value, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	value.Context.ModelID = claim.Input.ModelID
	identityValue := app.ConversationMainAgentIdentityForClaim(claim)
	sealer := store.operationResultSealer.Load()
	checkpoints, err := app.NewConversationMainAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	save := func(sequence int64) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"header": map[string]any{"id": identityValue.SessionID}, "from_seq": sequence,
			"events": []any{map[string]any{"type": "test", "seq": sequence}}})
		digest := sha256.Sum256(payload)
		if _, err := checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identityValue,
			From: sequence, Through: sequence, Payload: payload, Digest: digest[:]}); err != nil {
			t.Fatal(err)
		}
	}
	save(0)
	client := &scriptedMainAgentModel{}
	models, err := app.NewModelConnectionService(store, sealer, client, []string{"model.example"})
	if err != nil {
		t.Fatal(err)
	}
	var projectBudgets []*app.ProjectBudgetService
	if useProject {
		projects, err := app.NewProjectService(store)
		if err != nil {
			t.Fatal(err)
		}
		budget, err := app.NewProjectBudgetService(store, projects, routeRateTest{modelID: claim.Input.ModelID})
		if err != nil {
			t.Fatal(err)
		}
		projectBudgets = append(projectBudgets, budget)
	}
	gateway, err := app.NewModelGatewayService(store, models, client, projectBudgets...)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.SetModelResponseSealer(sealer); err != nil {
		t.Fatal(err)
	}
	definition := (&mainAgentLedgerTool{}).Definition()
	input, err := app.ConversationRouteMainAgentModelRequest(value.Context)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"provider": "morde", "model": value.Context.ModelID,
		"messages": []any{map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": input.Instructions}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": input.Input[0].Text}}}},
		"tools": []any{map[string]any{"name": definition.Name, "description": definition.Description, "parameters": definition.Parameters}}, "max_tokens": 256})
	if err != nil {
		t.Fatal(err)
	}
	definitions := []app.AgentToolDefinition{definition}
	first, err := gateway.CompleteMainConversationModel(ctx, claim, value.Context, identityValue, 0, raw, definitions)
	if err != nil || len(first.ToolCalls) != 1 || first.ToolCalls[0].CallID != "search_call_1" {
		t.Fatalf("initial result=%+v err=%v", first, err)
	}
	replay, err := gateway.CompleteMainConversationModel(ctx, claim, value.Context, identityValue, 0, raw, definitions)
	if err != nil || len(replay.ToolCalls) != 1 || client.calls.Load() != 1 {
		t.Fatalf("model replay=%+v calls=%d err=%v", replay, client.calls.Load(), err)
	}
	changed := append(append(json.RawMessage(nil), raw...), '\n')
	if _, err := gateway.CompleteMainConversationModel(ctx, claim, value.Context, identityValue, 0, changed, definitions); domain.CodeOf(err) != domain.CodeIdempotencyConflict || client.calls.Load() != 1 {
		t.Fatalf("changed model request reused call identity: calls=%d err=%v", client.calls.Load(), err)
	}
	var issued int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_main_agent_issued_tool_calls WHERE message_id=$1 AND session_id=$2 AND call_id='search_call_1'`,
		claim.Message.ID, identityValue.SessionID).Scan(&issued); err != nil || issued != 1 {
		t.Fatalf("issued evidence=%d err=%v", issued, err)
	}
	save(1)
	final, err := gateway.CompleteMainConversationModel(ctx, claim, value.Context, identityValue, 1, raw, definitions)
	if err != nil || final.StopReason != "stop" || client.calls.Load() != 2 {
		t.Fatalf("second result=%+v calls=%d err=%v", final, client.calls.Load(), err)
	}
	recovered, err := gateway.RecoverMainConversationModelOutput(ctx, claim, value.Context, identityValue)
	if err != nil || recovered.Text != final.Text || client.calls.Load() != 2 {
		t.Fatalf("final recovery=%+v err=%v", recovered, err)
	}
	var settled int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_main_agent_model_calls WHERE message_id=$1 AND state='settled'`, claim.Message.ID).Scan(&settled); err != nil || settled != 2 {
		t.Fatalf("settled model calls=%d err=%v", settled, err)
	}
	if useProject {
		var projectSettled int
		if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM project_budget_ledger WHERE project_id=$1 AND source='route' AND status='settled'`, claim.Input.ProjectID).
			Scan(&projectSettled); err != nil || projectSettled != 2 {
			t.Fatalf("settled project charges=%d err=%v", projectSettled, err)
		}
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.RecoverMainConversationModelOutput(ctx, claim, value.Context, identityValue); err == nil || client.calls.Load() != 2 {
		t.Fatalf("revoked token recovered model output or redispatched: calls=%d err=%v", client.calls.Load(), err)
	}
}
