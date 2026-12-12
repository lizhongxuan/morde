package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

func TestMainAgentPrivacyRevocationRotatesOnlyAffectedSessionGeneration(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"只供主 Agent 使用的旧偏好","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 951, preference, 0)); err != nil {
		t.Fatal(err)
	}
	setting := personal.Object{ObjectType: personal.ObjectTypeSkillSetting, ObjectID: "builtin_memory",
		Body: json.RawMessage(`{"enabled":true}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 952, setting, 0)); err != nil {
		t.Fatal(err)
	}

	claim := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, f.conversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "privacy-generation-active")
	if claim.MainAgentSessionGeneration != 1 {
		t.Fatalf("initial route generation=%d, want 1", claim.MainAgentSessionGeneration)
	}
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil || len(preferences.Items) != 1 {
		t.Fatalf("load privacy-fenced preferences: count=%d err=%v", len(preferences.Items), err)
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, &preferences); err != nil {
		t.Fatal(err)
	}
	oldIdentity := app.ConversationMainAgentIdentityForClaim(claim)
	oldCheckpoint := app.StoredConversationMainAgentCheckpoint{Identity: oldIdentity, From: 0, Through: 0,
		Digest: make([]byte, 32), Ciphertext: []byte("sealed generation one")}
	oldCheckpoint.Digest[0] = 1
	if _, err := f.store.SaveConversationMainAgentCheckpoint(ctx, claim, oldCheckpoint); err != nil {
		t.Fatalf("save initial DSH checkpoint: %v", err)
	}
	oldHead, err := f.store.ReadConversationMainAgentCheckpointHead(ctx, claim, oldIdentity)
	if err != nil || oldHead.Through != 0 {
		t.Fatalf("read initial checkpoint head: %+v err=%v", oldHead, err)
	}

	// A second conversation for the same owner has a DSH session but no
	// reference to the preference being revoked. Its generation and checkpoint
	// must remain available.
	otherConversation := createMainConversationForTest(t, f.store, f.ownerID)
	other := f.receiveVersion(t, otherConversation.ID, "privacy-generation-unrelated", "普通会话上下文",
		app.ConversationRoutingInput{}, app.ConversationRouteExecutionVersionMainAgent)
	otherIdentity := app.ConversationMainAgentIdentityForClaim(other)
	otherCheckpoint := app.StoredConversationMainAgentCheckpoint{Identity: otherIdentity, From: 0, Through: 0,
		Digest: make([]byte, 32), Ciphertext: []byte("unrelated generation one")}
	otherCheckpoint.Digest[0] = 2
	if _, err := f.store.SaveConversationMainAgentCheckpoint(ctx, other, otherCheckpoint); err != nil {
		t.Fatalf("save unrelated DSH checkpoint: %v", err)
	}

	// Pause a second checkpoint write after it locks the route/session epoch.
	// The revocation must fail atomically while that transaction is in flight,
	// then succeed on retry after the write commits.
	barrier, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = barrier.Rollback(ctx) }()
	if _, err := barrier.Exec(ctx, `LOCK TABLE conversation_main_agent_checkpoint_heads IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	type saveResult struct{ err error }
	saved := make(chan saveResult, 1)
	secondCheckpoint := app.StoredConversationMainAgentCheckpoint{Identity: oldIdentity, From: 1, Through: 1,
		Digest: make([]byte, 32), Ciphertext: []byte("sealed generation one continuation")}
	secondCheckpoint.Digest[0] = 3
	go func() {
		_, saveErr := f.store.SaveConversationMainAgentCheckpoint(ctx, claim, secondCheckpoint)
		saved <- saveResult{err: saveErr}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := f.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='relation'
 AND relation='conversation_main_agent_checkpoint_heads'::regclass AND mode='RowExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case result := <-saved:
			t.Fatalf("checkpoint write did not reach barrier: %v", result.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("checkpoint write did not reach table-lock barrier")
		}
		time.Sleep(10 * time.Millisecond)
	}

	preference.Body = json.RawMessage(`{"content":"已撤回旧偏好","category":"preference"}`)
	mutation := personalContentMutationForTest(t, f.ownerID, 953, preference, 1)
	type mutationResult struct{ err error }
	mutated := make(chan mutationResult, 1)
	go func() {
		_, mutationErr := f.store.ApplyPersonalMutation(ctx, principal, mutation)
		mutated <- mutationResult{err: mutationErr}
	}()
	deadline = time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := f.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
WHERE datname=current_database() AND wait_event_type='Lock'
 AND query LIKE '%SELECT last_sequence FROM account_change_counters%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case result := <-mutated:
			t.Fatalf("privacy mutation did not wait for the in-flight checkpoint: %v", result.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("privacy mutation did not wait for the in-flight checkpoint")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := barrier.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if result := <-saved; result.err != nil {
		t.Fatalf("checkpoint write after released barrier: %v", result.err)
	}
	if result := <-mutated; result.err != nil {
		t.Fatalf("privacy mutation after checkpoint commit: %v", result.err)
	}

	var affectedGeneration, unrelatedGeneration int64
	if err := f.store.pool.QueryRow(ctx, `SELECT session_generation FROM conversation_main_agent_session_leases
WHERE conversation_id=$1`, claim.Message.ConversationID).Scan(&affectedGeneration); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT session_generation FROM conversation_main_agent_session_leases
WHERE conversation_id=$1`, other.Message.ConversationID).Scan(&unrelatedGeneration); err != nil {
		t.Fatal(err)
	}
	if affectedGeneration != 2 || unrelatedGeneration != 1 {
		t.Fatalf("privacy generations affected=%d unrelated=%d, want 2/1", affectedGeneration, unrelatedGeneration)
	}

	if _, err := f.store.ReadConversationMainAgentCheckpointHead(ctx, claim, oldIdentity); !errors.Is(err, app.ErrMainAgentReplyPrivacyChanged) {
		t.Fatalf("old claim read a pre-revocation checkpoint after generation bump: %v", err)
	}
	if _, err := f.store.SaveConversationMainAgentCheckpoint(ctx, claim, secondCheckpoint); !errors.Is(err, app.ErrMainAgentReplyPrivacyChanged) {
		t.Fatalf("old claim wrote into the pre-revocation session: %v", err)
	}
	if _, err := f.store.ReadConversationMainAgentCheckpointPage(ctx, claim, oldIdentity, 1, 1, secondCheckpoint.Digest); !errors.Is(err, app.ErrMainAgentReplyPrivacyChanged) {
		t.Fatalf("old claim read a pre-revocation checkpoint page: %v", err)
	}

	// Release the failed old route as the worker would after reporting the
	// privacy interruption, then claim a new message from the same conversation.
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET state='failed',failure_reason='privacy_context_reset_required',
lease_owner='',lease_expires_at=NULL,updated_at=clock_timestamp() WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_main_agent_session_leases SET active_message_id=NULL,
lease_owner='',lease_expires_at=NULL,updated_at=clock_timestamp() WHERE active_message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.store.ClaimConversationRoute(ctx, "privacy-generation-old-replay", time.Minute); err != nil || found {
		t.Fatalf("revoked route was replayed: found=%t err=%v", found, err)
	}
	newClaim := f.receiveMainAgent(t, "privacy-generation-clean-session", "继续处理撤权后的消息", app.ConversationRoutingInput{})
	newIdentity := app.ConversationMainAgentIdentityForClaim(newClaim)
	if newClaim.MainAgentSessionGeneration != 2 || newIdentity.Generation != 2 || newIdentity.SessionID == oldIdentity.SessionID {
		t.Fatalf("new claim did not use a clean DSH session: claim=%d identity=%+v", newClaim.MainAgentSessionGeneration, newIdentity)
	}
	currentPreferences, err := app.LoadConversationRoutePersonalPreferences(ctx, newClaim, f.store)
	if err != nil || len(currentPreferences.Items) != 1 || currentPreferences.Items[0].Content != "已撤回旧偏好" {
		t.Fatalf("new claim did not reload current personal context: %+v err=%v", currentPreferences, err)
	}
	newHead, err := f.store.ReadConversationMainAgentCheckpointHead(ctx, newClaim, newIdentity)
	if err != nil || newHead.Through != -1 || len(newHead.Digest) != 0 {
		t.Fatalf("new privacy generation reused old checkpoint: %+v err=%v", newHead, err)
	}
	newCompactionScope, err := app.ConversationMainAgentCompactionScopeForClaim(newClaim, newIdentity.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	oldCompactionScope, err := app.ConversationMainAgentCompactionScopeForClaim(claim, oldIdentity.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if newCompactionScope.ScopeID == oldCompactionScope.ScopeID || newCompactionScope.ScopeVersion != 2 ||
		oldCompactionScope.ScopeVersion != 1 {
		t.Fatalf("main Agent compaction scope did not rotate: old=%+v new=%+v", oldCompactionScope, newCompactionScope)
	}
	newCompactionHead, err := f.store.ReadConversationSummaryHeadForIdentity(ctx, newClaim, newCompactionScope)
	if err != nil || newCompactionHead.Version != 0 {
		t.Fatalf("new generation reused old compaction summary: %+v err=%v", newCompactionHead, err)
	}
	if _, err := f.store.ReadConversationSummaryHeadForIdentity(ctx, newClaim, oldCompactionScope); err == nil {
		t.Fatal("new route accepted the prior main Agent summary scope")
	}
	unchangedHead, err := f.store.ReadConversationMainAgentCheckpointHead(ctx, other, otherIdentity)
	if err != nil || unchangedHead.Through != 0 || len(unchangedHead.Digest) != 32 || unchangedHead.Digest[0] != 2 {
		t.Fatalf("unrelated conversation checkpoint changed: %+v err=%v", unchangedHead, err)
	}
	provider, closeProvider, err := newMigrationProvider(f.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 355); err == nil ||
		!strings.Contains(err.Error(), "cannot remove main Agent privacy session generations after use") {
		t.Fatalf("migration 00356 rollback did not guard used generations: %v", err)
	}
	version, latest, err := provider.GetVersions(ctx)
	if err != nil || version != 356 || latest != 356 {
		t.Fatalf("guarded migration rollback changed schema version: current=%d latest=%d err=%v", version, latest, err)
	}
}
