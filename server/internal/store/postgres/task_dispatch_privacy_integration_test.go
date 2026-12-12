package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func insertBlockedTaskConversationStage(t *testing.T, ctx context.Context, tx pgx.Tx, fixture routeActionsTestFixture, conversationID string) {
	t.Helper()
	var messageID string
	if err := tx.QueryRow(ctx, `SELECT id FROM conversation_messages WHERE conversation_id=$1 AND owner_id=$2 AND actor_id=$2
ORDER BY sequence LIMIT 1`, conversationID, fixture.ownerID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	digest := bytes.Repeat([]byte{0x34}, 32)
	_, err := tx.Exec(ctx, `INSERT INTO main_agent_reply_stages(stage_id,service_instance_id,owner_id,actor_id,conversation_id,message_id,
session_id,agent_id,agent_generation,authorization_version,checkpoint_through,checkpoint_digest,source_bytes,source_digest,state,chain_digest,verified_receipt,blocked_reason,blocked_at)
VALUES($1,$2::uuid,$3,$3,$4,$5,'privacy-session','privacy-agent',1,1,0,$6,1,$6,'blocked',$6,$7,'privacy_context_changed',clock_timestamp())`,
		"reply_"+strings.Repeat("a", 64), fixture.instanceID, fixture.ownerID, conversationID, messageID, digest, bytes.Repeat([]byte{1}, 29))
	if err != nil {
		t.Fatalf("insert blocked privacy fixture: %v", err)
	}
	attachTaskPrivacyFixtureContext(t, ctx, tx, fixture.ownerID, conversationID, messageID)
}

func insertBlockedTaskConversationTurnFence(t *testing.T, ctx context.Context, tx pgx.Tx, fixture routeActionsTestFixture, conversationID string) {
	t.Helper()
	var messageID string
	if err := tx.QueryRow(ctx, `SELECT id FROM conversation_messages WHERE conversation_id=$1 AND owner_id=$2 AND actor_id=$2
ORDER BY sequence LIMIT 1`, conversationID, fixture.ownerID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	_, err := tx.Exec(ctx, `INSERT INTO main_agent_turn_privacy_fences(message_id,service_instance_id,owner_id,actor_id,conversation_id,
session_id,agent_id,agent_generation,authorization_version,authorization_digest,authorization_token_id,state,blocked_reason,blocked_at)
VALUES($1,$2::uuid,$3,$3,$4,'privacy-session','privacy-agent',1,1,$5,'privacy-test-token','blocked','privacy_context_changed',clock_timestamp())`,
		messageID, fixture.instanceID, fixture.ownerID, conversationID, bytes.Repeat([]byte{0x34}, 32))
	if err != nil {
		t.Fatalf("insert blocked Turn privacy fixture: %v", err)
	}
	attachTaskPrivacyFixtureContext(t, ctx, tx, fixture.ownerID, conversationID, messageID)
}

func attachTaskPrivacyFixtureContext(t *testing.T, ctx context.Context, tx pgx.Tx, ownerID, conversationID, messageID string) {
	t.Helper()
	if _, err := tx.Exec(ctx, `UPDATE task_events e SET payload=jsonb_set(e.payload,'{conversation_context}',
COALESCE(e.payload->'conversation_context','{}'::jsonb)||jsonb_build_object('message_ids',jsonb_build_array($3::text)),true)
WHERE e.sequence=1 AND e.task_id IN (SELECT t.id FROM tasks t WHERE t.owner_id=$1 AND t.conversation_id=$2)`,
		ownerID, conversationID, messageID); err != nil {
		t.Fatalf("bind exact Task privacy context fixture: %v", err)
	}
}

func TestTaskToolDispatchRechecksBlockedConversationAndAllowsSettlement(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "privacy-task-tool", true)
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	old := fixture.call("privacy-old-call", "terminal_exec", `{"command":"old"}`)
	pending := fixture.call("privacy-pending-call", "terminal_exec", `{"command":"pending"}`)
	for _, call := range []app.ModelToolCall{old, pending} {
		if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("initial admission: status=%q err=%v", admission.Status, err)
		}
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, old, app.AgentToolCallUsageDispatched, app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatal(err)
	}
	if err := fixture.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertBlockedTaskConversationStage(t, ctx, tx, fixture.route, fixture.task.ConversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, pending, app.AgentToolCallUsageDispatched, app.AgentToolUsageEvidenceWorkerDispatch); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("already admitted call was dispatched after privacy block: %v", err)
	}
	var state string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT state FROM task_agent_tool_call_usage WHERE task_id=$1 AND operation_key=$2`,
		fixture.task.ID, app.AgentOperationKey(pending.CallID)).Scan(&state); err != nil || state != "reserved" {
		t.Fatalf("blocked call changed state: %q err=%v", state, err)
	}
	if _, err := fixture.route.store.AdmitAgentToolCall(ctx, fixture.call("privacy-new-call", "terminal_exec", `{}`), false); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("new call was admitted after privacy block: %v", err)
	}
	if _, err := fixture.route.store.AdmitAgentToolCall(ctx, pending, true); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("merely reserved call bypassed the privacy gate as recovery: %v", err)
	}
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, old, true); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("already dispatched call could not be re-admitted for reconciliation: %q %v", admission.Status, err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, old, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceWorkerResult); err != nil {
		t.Fatalf("previously dispatched call could not be settled: %v", err)
	}
}

func TestTaskModelDispatchRechecksBlockedConversationAndFailsFastOnLock(t *testing.T) {
	f, _, _, fence, modelCall := revisionGatewayFixture(t)
	ctx := context.Background()
	var modelName string
	var updated time.Time
	if err := f.store.pool.QueryRow(ctx, `SELECT model_name,updated_at FROM model_connections WHERE id='p1234567'`).Scan(&modelName, &updated); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("privacy model reservation"))
	reservation := app.ModelCallReservation{Source: app.ModelCallTask, Task: &fence, OwnerID: f.ownerID, ModelID: "p1234567",
		PersonalModel: true, ProviderEndpoint: "https://model.example/v1", ProviderModel: modelName,
		ConnectionVersion: updated, CallID: modelCall.CallID, RequestDigest: digest[:], ReservedTokens: 16}
	if err := f.store.ReserveModelCall(ctx, reservation); err != nil {
		t.Fatalf("reserve before privacy block: %v", err)
	}
	blockTx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blockTx.Rollback(ctx) }()
	var conversationID string
	if err := blockTx.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1`, fence.TaskID).Scan(&conversationID); err != nil {
		t.Fatal(err)
	}
	if _, err := blockTx.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, conversationID); err != nil {
		t.Fatal(err)
	}
	insertBlockedTaskConversationStage(t, ctx, blockTx, f, conversationID)
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err = f.store.BeginModelCallDispatch(probeCtx, reservation)
	cancel()
	if domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("model dispatch did not fail fast while privacy block held its conversation lock: %v", err)
	}
	if err := blockTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.store.BeginModelCallDispatch(ctx, reservation); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("previously reserved model call was dispatched after privacy block: %v", err)
	}
	other := reservation
	other.CallID = fmt.Sprintf("privacy_next_%s", modelCall.CallID)
	if err := f.store.ReserveModelCall(ctx, other); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("new model call was reserved after privacy block: %v", err)
	}
	if err := f.store.AbandonModelCallReservation(ctx, reservation); err != nil {
		t.Fatalf("undispatched model reservation could not be reconciled: %v", err)
	}
}

func TestTaskToolDispatchIgnoresDifferentBlockedConversation(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "privacy-isolated-task", true)
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	other := createMainConversationForTest(t, fixture.route.store, fixture.task.OwnerID)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: fixture.task.OwnerID,
		ActorID: fixture.task.InitiatorID, ConversationID: other.ID, Role: conversation.RoleUser,
		Content: "A different conversation.", ModelID: "p1234567", SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := fixture.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		insertBlockedTaskConversationStage(t, ctx, tx, fixture.route, other.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	call := fixture.call("other-conversation-call", "terminal_exec", `{}`)
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("another conversation blocked this Task: status=%q err=%v", admission.Status, err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageDispatched, app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatalf("another conversation blocked this Task dispatch: %v", err)
	}
}

func TestTaskToolDispatchRejectsBlockedTurnWithoutReplyStage(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "privacy-blocked-turn-task", true)
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	if err := fixture.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertBlockedTaskConversationTurnFence(t, ctx, tx, fixture.route, fixture.task.ConversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	call := fixture.call("blocked-turn-call", "terminal_exec", `{}`)
	if _, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("blocked Turn without a reply stage allowed Task dispatch: %v", err)
	}
}
