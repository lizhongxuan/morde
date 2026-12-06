package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestCoordinatorCompactPriorRequestsKeepAuthorizationAndIdempotency(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","reply":"可以。"}`}
	oldContent := strings.Repeat("较早的任务要求和细节。", 90)
	store, gateway, _, claim, initial := routeModelFixtureWithMemberAndContent(t, false, false, client, "简单问题", oldContent)
	if len(initial.RequestCandidates) != 1 {
		t.Fatalf("prior request count = %d", len(initial.RequestCandidates))
	}
	ctx := context.Background()
	priorID := initial.RequestCandidates[0].MessageID
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes
SET authorization_snapshot=jsonb_set(authorization_snapshot, '{Version}', '2'::jsonb)
WHERE message_id=$1`, priorID); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	value := snapshot.Context
	value.ModelID = initial.ModelID
	value.CompactPriorRequestPreviews = true
	if len(value.RequestCandidates) != 1 || value.RequestCandidates[0].SameAuthorization {
		t.Fatal("fixture did not create the intended authorization mismatch")
	}
	request, err := app.ConversationRouteModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		HistoryIncomplete bool `json:"history_incomplete"`
		PriorRequests     []struct {
			Content   string `json:"content"`
			Truncated bool   `json:"content_truncated"`
			Joinable  bool   `json:"joinable"`
		} `json:"prior_requests"`
	}
	if err := json.Unmarshal([]byte(request.Input[0].Text), &input); err != nil {
		t.Fatal(err)
	}
	if !input.HistoryIncomplete || len(input.PriorRequests) != 1 || !input.PriorRequests[0].Truncated ||
		input.PriorRequests[0].Joinable || len(input.PriorRequests[0].Content) > 1024 || value.RequestCandidates[0].Content != oldContent {
		t.Fatal("compact projection lost the original or did not mark the preview")
	}
	raw := routeCoordinatorRequestRaw(t, value.ModelID, request.Instructions, request.Input[0].Text)
	const sessionID = "coord_session_compact_test"
	for i := 0; i < 2; i++ {
		response, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, sessionID, 0, raw)
		if err != nil || response.Text != client.reply || client.calls.Load() != 1 {
			t.Fatalf("compact model call or replay %d: calls=%d err=%v", i, client.calls.Load(), err)
		}
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_messages SET content='changed' WHERE id=$1`, priorID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, sessionID, 0, raw); domain.CodeOf(err) != domain.CodeConflict || client.calls.Load() != 1 {
		t.Fatalf("changed prior context was accepted or redispatched: calls=%d err=%v", client.calls.Load(), err)
	}
}
