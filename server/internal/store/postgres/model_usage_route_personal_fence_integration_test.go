package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

func TestConversationRouteModelFenceValidatesPersonalProjection(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"请用中文回答。","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 871, preference, 0)); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "personal-model-projection", "你好", app.ConversationRoutingInput{ModelID: "p1234567"})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	value := snapshot.Context
	value.ModelID, value.ConversationID = claim.Input.ModelID, claim.Message.ConversationID
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil || len(preferences.Items) != 1 {
		t.Fatalf("load preference: %v", err)
	}
	value.PersonalPreferences = &preferences
	check := func(input app.ConversationRouteContext) error {
		return f.store.WithTx(ctx, func(tx pgx.Tx) error {
			return checkConversationRouteModelFence(ctx, tx, app.ConversationRouteModelFence{Claim: claim, Context: input},
				claim.Input.ModelID, f.store.operationResultSealer.Load())
		})
	}
	if err := check(value); err != nil {
		t.Fatalf("authorized transient preferences were rejected: %v", err)
	}
	changed := value
	changed.Content = "伪造的用户消息"
	if err := check(changed); err == nil {
		t.Fatal("altered user message was accepted")
	}
	changed = value
	changed.ConversationID = mustID(t, domain.NewConversationID)
	if err := check(changed); err == nil {
		t.Fatal("another conversation identity was accepted")
	}
	changed = value
	modified := preferences
	modified.Items = append([]app.ConversationRoutePersonalPreference(nil), preferences.Items...)
	modified.Items[0].Content = "未经授权的伪造内容"
	changed.PersonalPreferences = &modified
	if err := check(changed); err == nil {
		t.Fatal("forged preference content was accepted")
	}
	preference.Body = json.RawMessage(`{"content":"新偏好。","category":"preference"}`)
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 872, preference, 1)); err != nil {
		t.Fatal(err)
	}
	if err := check(value); err == nil {
		t.Fatal("old preference version was accepted")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if err := check(value); err == nil {
		t.Fatal("revoked credential was accepted")
	}
}
