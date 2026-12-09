package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/task"
)

func TestPostgresConversationRoutePersonalPreferencesUseCurrentAuthorizedVersions(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 3, 4000, 8192)
	principal := createPersonalReadSessionPrincipal(t, store, owner.ID)
	expiresAt := time.Now().Add(time.Hour)
	claim := app.ConversationRouteClaim{
		Message: conversation.Message{ID: "m1234567", ConversationID: "c1234567", OwnerID: owner.ID, ActorID: owner.ID,
			Role: conversation.RoleUser, Content: "这次请详细说明。", Sequence: 1},
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: principal.TokenID, Version: 1,
			ExpiresAt: &expiresAt, Scopes: []string{string(identity.ScopeTaskRead), string(identity.ScopeTaskSubmit)}},
	}

	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"默认先给结论。","category":"preference"}`)}
	created, err := store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, owner.ID, 801, preference, 0))
	if err != nil || created.ResultRevision != 1 {
		t.Fatalf("create explicit preference = %+v, %v", created, err)
	}
	initial, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, store)
	if err != nil || !initial.MemoryEnabled || initial.SettingsRevision != 0 || len(initial.Items) != 1 ||
		initial.Items[0].Revision != 1 || initial.Items[0].Content != "默认先给结论。" {
		t.Fatalf("route did not read the current default-enabled preference: %+v, %v", initial, err)
	}

	updatedPreference := preference
	updatedPreference.Body = json.RawMessage(`{"content":"更新后先说结论并给步骤。","category":"preference"}`)
	updated, err := store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, owner.ID, 802, updatedPreference, 1))
	if err != nil || updated.ResultRevision != 2 {
		t.Fatalf("update explicit preference = %+v, %v", updated, err)
	}
	if err := app.RevalidateConversationRoutePersonalPreferences(ctx, claim, store, initial); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("old route snapshot survived a preference revision: %v", err)
	}
	current, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, store)
	if err != nil || len(current.Items) != 1 || current.Items[0].Revision != 2 ||
		current.Items[0].Content != "更新后先说结论并给步骤。" {
		t.Fatalf("route did not load the current preference revision: %+v, %v", current, err)
	}

	setting := personal.Object{ObjectType: personal.ObjectTypeSkillSetting, ObjectID: "builtin_memory",
		Body: json.RawMessage(`{"enabled":false}`)}
	disabled, err := store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, owner.ID, 803, setting, 0))
	if err != nil || disabled.ResultRevision != 1 {
		t.Fatalf("disable memory setting = %+v, %v", disabled, err)
	}
	optedOut, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, store)
	if err != nil || optedOut.MemoryEnabled || optedOut.SettingsRevision != 1 || len(optedOut.Items) != 0 {
		t.Fatalf("disabled memory setting leaked preferences: %+v, %v", optedOut, err)
	}

	setting.Body = json.RawMessage(`{"enabled":true}`)
	enabled, err := store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, owner.ID, 804, setting, 1))
	if err != nil || enabled.ResultRevision != 2 {
		t.Fatalf("re-enable memory setting = %+v, %v", enabled, err)
	}
	beforeDelete, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, store)
	if err != nil || len(beforeDelete.Items) != 1 {
		t.Fatalf("load preference before delete = %+v, %v", beforeDelete, err)
	}
	deletePreference := updatedPreference
	deleteMutation := personalContentMutationForTest(t, owner.ID, 805, deletePreference, 2)
	deleteMutation.Delete, deleteMutation.Body = true, nil
	deleteMutation.RequestHash, err = personal.HashMutationContent(deleteMutation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyPersonalMutation(ctx, principal, deleteMutation); err != nil {
		t.Fatalf("delete explicit preference: %v", err)
	}
	if err := app.RevalidateConversationRoutePersonalPreferences(ctx, claim, store, beforeDelete); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("deleted preference remained available to the in-flight route: %v", err)
	}
	afterDelete, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, store)
	if err != nil || len(afterDelete.Items) != 0 {
		t.Fatalf("deleted preference reappeared in a fresh route: %+v, %v", afterDelete, err)
	}

	if err := store.RevokeToken(ctx, principal.TokenID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, store); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("revoked route credential retained access to personal preferences: %v", err)
	}
}

func TestPostgresConversationRouteApplyRejectsChangedPersonalPreference(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: f.authorization.TokenID}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"先给结论。","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 811, preference, 0)); err != nil {
		t.Fatalf("create route preference: %v", err)
	}
	claim := f.receive(t, "route-preference-fence-001", "讲个笑话", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	snapshot.Context.ConversationID = claim.Message.ConversationID
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil || len(preferences.Items) != 1 || preferences.Items[0].Revision != 1 {
		t.Fatalf("load route preference snapshot = %+v, %v", preferences, err)
	}
	snapshot.Context.PersonalPreferences = &preferences

	preference.Body = json.RawMessage(`{"content":"先讲个简短笑话。","category":"preference"}`)
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 812, preference, 1)); err != nil {
		t.Fatalf("update route preference before delivery: %v", err)
	}
	answer := "程序员最怕什么冷？缓存没有预热。"
	decision := app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: answer,
		ModelOutput: `{"action":"reply","task_id":"","question":"","reply":"程序员最怕什么冷？缓存没有预热。"}`}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale personal preference reached route delivery: %v", err)
	}
	var assistantMessages int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE conversation_id=$1 AND role='assistant'`,
		claim.Message.ConversationID).Scan(&assistantMessages); err != nil || assistantMessages != 0 {
		t.Fatalf("stale preference produced %d assistant messages, err=%v", assistantMessages, err)
	}
}

func TestPostgresConversationRouteApplyRejectsMemorySettingOffOn(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: f.authorization.TokenID}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"先给结论。","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 821, preference, 0)); err != nil {
		t.Fatalf("create route preference: %v", err)
	}
	claim := f.receive(t, "route-preference-setting-fence-001", "讲个笑话", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	snapshot.Context.ConversationID = claim.Message.ConversationID
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil || preferences.SettingsRevision != 0 || len(preferences.Items) != 1 {
		t.Fatalf("load default-enabled preference snapshot = %+v, %v", preferences, err)
	}
	snapshot.Context.PersonalPreferences = &preferences

	setting := personal.Object{ObjectType: personal.ObjectTypeSkillSetting, ObjectID: "builtin_memory",
		Body: json.RawMessage(`{"enabled":false}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 822, setting, 0)); err != nil {
		t.Fatalf("turn memory off: %v", err)
	}
	setting.Body = json.RawMessage(`{"enabled":true}`)
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 823, setting, 1)); err != nil {
		t.Fatalf("turn memory on: %v", err)
	}
	answer := "程序员最怕什么冷？缓存没有预热。"
	decision := app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: answer,
		ModelOutput: `{"action":"reply","task_id":"","question":"","reply":"程序员最怕什么冷？缓存没有预热。"}`}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("old preference setting revision reached route delivery: %v", err)
	}
	var assistantMessages int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE conversation_id=$1 AND role='assistant'`,
		claim.Message.ConversationID).Scan(&assistantMessages); err != nil || assistantMessages != 0 {
		t.Fatalf("old setting revision produced %d assistant messages, err=%v", assistantMessages, err)
	}
}

func TestPostgresConversationRouteApplyAcceptsUnchangedPersonalProjection(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: f.authorization.TokenID}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"先给结论。","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 831, preference, 0)); err != nil {
		t.Fatal(err)
	}
	claim := f.receive(t, "route-preference-current-001", "讲个笑话", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil || len(preferences.Items) != 1 {
		t.Fatalf("load current preferences: %v", err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	snapshot.Context.ConversationID = claim.Message.ConversationID
	snapshot.Context.PersonalPreferences = &preferences
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "结果已核对。"}); err != nil {
		t.Fatalf("unchanged personal projection prevented the reply: %v", err)
	}
	var state, answer string
	if err := f.store.pool.QueryRow(ctx, `SELECT r.state,m.content FROM conversation_message_routes r
JOIN conversation_messages m ON m.conversation_id=r.conversation_id AND m.owner_id=r.owner_id
 AND m.role='assistant' WHERE r.message_id=$1 ORDER BY m.sequence DESC LIMIT 1`, claim.Message.ID).
		Scan(&state, &answer); err != nil || state != "routed" || answer != "结果已核对。" {
		t.Fatalf("reply was not delivered: state=%q answer=%q err=%v", state, answer, err)
	}
}

func TestConversationRoutePersonalProjectionNormalizationKeepsContentAndIdentity(t *testing.T) {
	claim := app.ConversationRouteClaim{Message: conversation.Message{OwnerID: "u1234567", ActorID: "u1234567", ConversationID: "c1234567"},
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567", Version: 3}}
	current := app.ConversationRouteSnapshot{Context: app.ConversationRouteContext{Content: "original"}}
	projection := current
	projection.Context.ConversationID = claim.Message.ConversationID
	projection.Context.PersonalPreferences = &app.ConversationRoutePersonalPreferenceSnapshot{OwnerID: claim.Message.OwnerID,
		ConversationID: claim.Message.ConversationID, CredentialKind: identity.KindSession, TokenID: claim.Authorization.TokenID,
		AuthorizationVersion: claim.Authorization.Version}
	if !conversationRouteSnapshotsMatchAfterPersonalFence(claim, projection, current) {
		t.Fatal("matching transient projection was rejected")
	}
	changed := projection
	changed.Context.Content = "changed"
	if conversationRouteSnapshotsMatchAfterPersonalFence(claim, changed, current) {
		t.Fatal("changed message content was ignored")
	}
	wrong := *projection.Context.PersonalPreferences
	wrong.TokenID = "t7654321"
	changed = projection
	changed.Context.PersonalPreferences = &wrong
	if conversationRouteSnapshotsMatchAfterPersonalFence(claim, changed, current) {
		t.Fatal("changed preference authorization was ignored")
	}
}
