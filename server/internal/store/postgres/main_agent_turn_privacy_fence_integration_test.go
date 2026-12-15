package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func privacyFenceTestClaim(t *testing.T, store *Store, instanceID, ownerID, actorID, conversationID string,
	authorization task.Authorization, input app.ConversationRoutingInput, clientID string) app.ConversationRouteClaim {
	t.Helper()
	ctx := context.Background()
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: ownerID, ActorID: actorID,
		ConversationID: conversationID, Role: conversation.RoleUser, Content: "测试隐私恢复。",
		SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	metadata, _ := json.Marshal(input)
	auth, _ := json.Marshal(authorization)
	digest := sha256.Sum256([]byte(clientID))
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,
 execution_version,main_agent_tools_enabled,progress_contract_version)
VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,2,true,1)`, instanceID, ownerID, actorID, conversationID,
			message.ID, clientID, digest[:], metadata, auth)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	claim, found, err := store.ClaimConversationRoute(ctx, "privacy-fence-worker", time.Minute)
	if err != nil || !found || claim.Message.ID != message.ID {
		t.Fatalf("claim privacy fence: found=%t err=%v", found, err)
	}
	return claim
}

func assertPrivacyRevocationBlocksRetry(t *testing.T, store *Store, claim app.ConversationRouteClaim, kind string) {
	t.Helper()
	ctx := context.Background()
	var count int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM main_agent_turn_privacy_revocations WHERE message_id=$1 AND kind=$2`,
		claim.Message.ID, kind).Scan(&count); err != nil || count != 1 {
		t.Fatalf("privacy revocation %s count=%d err=%v", kind, count, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_main_agent_session_leases SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE active_message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.ClaimConversationRoute(ctx, "privacy-fence-restart", time.Minute); err != nil || found {
		t.Fatalf("revoked context was reclaimed: found=%t err=%v", found, err)
	}
	var state, failure string
	if err := store.pool.QueryRow(ctx, `SELECT f.state,r.failure_reason FROM main_agent_turn_privacy_fences f
JOIN conversation_message_routes r ON r.message_id=f.message_id WHERE f.message_id=$1`, claim.Message.ID).
		Scan(&state, &failure); err != nil || state != "blocked" || failure != "privacy_context_reset_required" {
		t.Fatalf("privacy fence state=%q failure=%q err=%v", state, failure, err)
	}
}

func TestMainAgentTokenRevocationSerializesAndSurvivesRestore(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	claim := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, f.conversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "privacy-token-turn")
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, nil); err != nil {
		t.Fatal(err)
	}
	lock, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, claim.Message.ConversationID); err != nil {
		t.Fatal(err)
	}
	err = f.store.RevokeToken(ctx, claim.Authorization.TokenID, f.ownerID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("concurrent revocation did not fail safely: %v", err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RevokeToken(ctx, claim.Authorization.TokenID, f.ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=NULL WHERE id=$1`, claim.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CheckExistingMainAgentTurnPrivacyFence(ctx, claim); !errors.Is(err, app.ErrMainAgentReplyAuthorizationChanged) {
		t.Fatalf("restored token reused the revoked fence: %v", err)
	}
	assertPrivacyRevocationBlocksRetry(t, f.store, claim, "token_authorization_changed")
}

func TestMainAgentMemorySettingRevocationSurvivesRestore(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"旧偏好","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 881, preference, 0)); err != nil {
		t.Fatal(err)
	}
	claim := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, f.conversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "privacy-setting-turn")
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil || len(preferences.Items) != 1 {
		t.Fatalf("load used preferences: %v", err)
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, &preferences); err != nil {
		t.Fatal(err)
	}
	setting := personal.Object{ObjectType: personal.ObjectTypeSkillSetting, ObjectID: "builtin_memory",
		Body: json.RawMessage(`{"enabled":false}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 882, setting, 0)); err != nil {
		t.Fatal(err)
	}
	setting.Body = json.RawMessage(`{"enabled":true}`)
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 883, setting, 1)); err != nil {
		t.Fatal(err)
	}
	assertPrivacyRevocationBlocksRetry(t, f.store, claim, "memory_setting_changed")
}

func TestMainAgentPreferenceRevocationOnlyBlocksAffectedActiveTurn(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"仅用于本次的偏好","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 891, preference, 0)); err != nil {
		t.Fatal(err)
	}
	active := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, f.conversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "privacy-active-turn")
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, active, f.store)
	if err != nil || len(preferences.Items) != 1 {
		t.Fatalf("load preference: %v", err)
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, active, &preferences); err != nil {
		t.Fatal(err)
	}
	otherConversation := createMainConversationForTest(t, f.store, f.ownerID)
	other := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, otherConversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "privacy-unaffected-turn")
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, other, nil); err != nil {
		t.Fatal(err)
	}
	completedConversation := createMainConversationForTest(t, f.store, f.ownerID)
	completed := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, completedConversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "privacy-completed-turn")
	completedPreferences, err := app.LoadConversationRoutePersonalPreferences(ctx, completed, f.store)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, completed, &completedPreferences); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE main_agent_turn_privacy_fences SET state='completed' WHERE message_id=$1`, completed.Message.ID); err != nil {
		t.Fatal(err)
	}
	preference.Body = json.RawMessage(`{"content":"已更新偏好","category":"preference"}`)
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 892, preference, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CheckExistingMainAgentTurnPrivacyFence(ctx, other); err != nil {
		t.Fatalf("unrelated context was blocked: %v", err)
	}
	var affected, unrelated, finished int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE message_id=$1),
count(*) FILTER (WHERE message_id=$2),count(*) FILTER (WHERE message_id=$3)
FROM main_agent_turn_privacy_revocations`, active.Message.ID, other.Message.ID, completed.Message.ID).
		Scan(&affected, &unrelated, &finished); err != nil || affected != 1 || unrelated != 0 || finished != 0 {
		t.Fatalf("revocations affected=%d unrelated=%d completed=%d err=%v", affected, unrelated, finished, err)
	}
}

func TestMainAgentProjectMembershipRevocationSerializesAndSurvivesRestore(t *testing.T) {
	ctx := context.Background()
	f := newProjectAttachmentFixture(t)
	token, err := f.store.GetTokenByID(ctx, f.member.TokenID)
	if err != nil {
		t.Fatal(err)
	}
	authorization := task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1, ExpiresAt: &token.ExpiresAt}
	claim := privacyFenceTestClaim(t, f.store, f.instanceID, f.owner.UserID, f.member.UserID, f.conversationID,
		authorization, app.ConversationRoutingInput{ProjectID: f.projectID}, "privacy-project-turn")
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, nil); err != nil {
		t.Fatal(err)
	}
	lock, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, f.conversationID); err != nil {
		t.Fatal(err)
	}
	var projectVersion int64
	if err := f.store.pool.QueryRow(ctx, `SELECT version FROM projects WHERE id=$1`, f.projectID).Scan(&projectVersion); err != nil {
		t.Fatal(err)
	}
	_, err = f.store.UpdateProjectMemberRole(ctx, f.owner.UserID, f.projectID, f.member.UserID, project.RoleViewer,
		projectVersion, "privacy-project-down-001")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("concurrent membership revocation did not fail safely: %v", err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.UpdateProjectMemberRole(ctx, f.owner.UserID, f.projectID, f.member.UserID, project.RoleViewer,
		projectVersion, "privacy-project-down-001"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.UpdateProjectMemberRole(ctx, f.owner.UserID, f.projectID, f.member.UserID, project.RoleMember,
		projectVersion+1, "privacy-project-up-001"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, f.conversationID).Scan(&id); err != nil {
			return err
		}
		blocked, err := conversationPrivacyContextBlockedForActorInTx(ctx, tx, f.owner.UserID, f.owner.UserID, f.conversationID)
		if err != nil || blocked {
			t.Fatalf("other project member was blocked: blocked=%t err=%v", blocked, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertPrivacyRevocationBlocksRetry(t, f.store, claim, "project_membership_changed")
}
