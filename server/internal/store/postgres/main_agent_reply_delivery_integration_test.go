package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

// The receipt below is a synthetic Store fixture. The separate real DSH test
// verifies that only matching checkpoint/model evidence can produce a receipt.
func TestMainAgentReplyDeliveryBatchesResumeAndPreserveAuthorization(t *testing.T) {
	runMainAgentReplyDeliveryFixture(t, false, false, false)
}

func TestMainAgentReplyDeliveryStopsWhenPersonalPreferenceChanges(t *testing.T) {
	runMainAgentReplyDeliveryFixture(t, true, false, false)
}

func TestMainAgentReplyDeliveryStopsAfterAuthorizationRevoked(t *testing.T) {
	runMainAgentReplyDeliveryFixture(t, false, true, false)
}

func TestMainAgentReplyVerifiedStageBlocksWhenPreferenceChangesBeforeFirstBatch(t *testing.T) {
	runMainAgentReplyDeliveryFixture(t, true, false, true)
}

func runMainAgentReplyDeliveryFixture(t *testing.T, withPreference, revokeAuthorization, beforeDelivery bool) {
	t.Helper()
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"请优先说明结果。","category":"preference"}`)}
	if withPreference {
		if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 841, preference, 0)); err != nil {
			t.Fatal(err)
		}
	}
	clientID := "reply-delivery-message"
	hash := sha256.Sum256([]byte(clientID))
	input := app.ConversationRoutingInput{ModelID: "p1234567"}
	metadata, _ := json.Marshal(input)
	authorization, _ := json.Marshal(f.authorization)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
		ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: "Deliver the complete result.",
		ModelID: input.ModelID, SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,
 execution_version,main_agent_tools_enabled,progress_contract_version)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,2,true,1)`, f.instanceID, f.ownerID, f.conversation.ID,
			message.ID, clientID, hash[:], metadata, authorization)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var existingTaskID string
	if withPreference {
		submission := newTestTaskSubmission(t, f.ownerID, "", "privacy-pending-task", "已有任务")
		submission.Task.ConversationID = message.ConversationID
		submission.Message.ConversationID = message.ConversationID
		created, err := f.store.SubmitTask(ctx, submission)
		if err != nil {
			t.Fatalf("create Task before privacy interruption: %v", err)
		}
		existingTaskID = created.Task.ID
	}
	claim, found, err := f.store.ClaimConversationRoute(ctx, "reply-delivery-worker", time.Minute)
	if err != nil || !found || claim.Message.ID != message.ID {
		t.Fatalf("claim: found=%t err=%v", found, err)
	}
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	if withPreference {
		preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
		if err != nil || len(preferences.Items) != 1 {
			t.Fatalf("load used preference: %v", err)
		}
		snapshot.Context.ConversationID = claim.Message.ConversationID
		snapshot.Context.PersonalPreferences = &preferences
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, snapshot.Context.PersonalPreferences); err != nil {
		t.Fatal(err)
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	sealer := f.store.operationResultSealer.Load()
	checkpoints, err := app.NewConversationMainAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"header": map[string]any{"id": identity.SessionID},
		"from_seq": 0, "events": []any{map[string]any{"type": "test", "seq": 0}}})
	checkpointDigest := sha256.Sum256(payload)
	if _, err := checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identity,
		From: 0, Through: 0, Payload: payload, Digest: checkpointDigest[:]}); err != nil {
		t.Fatal(err)
	}
	head, err := checkpoints.Head(ctx, claim, identity)
	if err != nil {
		t.Fatal(err)
	}
	staging, err := app.NewMainAgentReplyStageService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	source := []byte(`{"action":"reply","reply":"synthetic delivery fixture"}`)
	sourceDigest := sha256.Sum256(source)
	stage, err := staging.Begin(ctx, claim, identity, head,
		app.MainAgentReplySource{Bytes: int64(len(source)), Digest: sourceDigest[:]})
	if err != nil {
		t.Fatal(err)
	}
	replyHash := sha256.New()
	const count = 70
	for index := 0; index < count; index++ {
		prefix := []byte(fmt.Sprintf("part-%02d:", index))
		chunk := append(prefix, bytes.Repeat([]byte{byte('a' + index%26)}, (32<<10)-len(prefix))...)
		_, _ = replyHash.Write(chunk)
		if _, err := staging.Append(ctx, stage, int64(index), chunk); err != nil {
			t.Fatalf("stage chunk %d: %v", index, err)
		}
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE main_agent_reply_stages SET next_evidence=1,final_observed=true WHERE stage_id=$1`, stage.ID); err != nil {
		t.Fatal(err)
	}
	state, err := f.store.ReadMainAgentReplyStageState(ctx, stage)
	if err != nil {
		t.Fatal(err)
	}
	receipt := app.MainAgentReplyVerification{StageID: stage.ID, ChunkCount: count, TotalBytes: state.TotalBytes,
		ChunkChain: state.ChunkChain, EvidenceCount: 1, ReplyDigest: replyHash.Sum(nil)}
	plain, _ := json.Marshal(receipt)
	aad, _ := json.Marshal(struct{ Purpose, Stage string }{"main-agent-reply-verification-v1", stage.ID})
	cipher, err := sealer.SealWithAAD(plain, aad)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.CommitMainAgentReplyVerification(ctx, stage, receipt, cipher); err != nil {
		t.Fatal(err)
	}
	if withPreference {
		lockTx, err := f.store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lockTx.Rollback(ctx) }()
		var locked string
		if err := lockTx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, message.ConversationID).
			Scan(&locked); err != nil {
			t.Fatal(err)
		}
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, 3*time.Second)
		_, found, err := f.store.ClaimNextTask(attemptCtx, "privacy-busy-task-worker", time.Minute)
		cancelAttempt()
		if err == nil || found || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("busy conversation did not fail fast and preserve the Task: found=%t err=%v", found, err)
		}
		var taskState string
		if err := f.store.pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id=$1`, existingTaskID).Scan(&taskState); err != nil || taskState != "queued" {
			t.Fatalf("lock conflict changed Task state: state=%s err=%v", taskState, err)
		}
		if err := lockTx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		claimedTask, found, err := f.store.ClaimNextTask(ctx, "privacy-retry-task-worker", time.Minute)
		if err != nil || !found || claimedTask.ID != existingTaskID {
			t.Fatalf("Task claim did not recover after transient contention: found=%t err=%v", found, err)
		}
		snapshot, err = f.store.LoadConversationRouteSnapshot(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Context.ConversationID = claim.Message.ConversationID
		snapshot.Context.PersonalPreferences = &preferences
	}
	if beforeDelivery {
		preference.Body = json.RawMessage(`{"content":"请改用新的摘要方式。","category":"preference"}`)
		if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 843, preference, 1)); err != nil {
			t.Fatal(err)
		}
		if err := f.store.BeginMainAgentReplyDelivery(ctx, claim, snapshot, stage.ID); err == nil {
			t.Fatal("stale preference permitted a verified stage to be delivered")
		}
		if blocked, err := f.store.BlockMainAgentReplyDelivery(ctx, claim, stage.ID, app.MainAgentReplyPrivacyChanged); err != nil || !blocked {
			t.Fatalf("verified stage was not invalidated: blocked=%t err=%v", blocked, err)
		}
		var state, reason string
		var batches int
		if err := f.store.pool.QueryRow(ctx, `SELECT r.state,r.failure_reason,
(SELECT count(*) FROM main_agent_reply_stage_deliveries d WHERE d.stage_id=$2)
FROM conversation_message_routes r WHERE r.message_id=$1`, message.ID, stage.ID).Scan(&state, &reason, &batches); err != nil ||
			state != "failed" || reason != "partial_reply_interrupted" || batches != 0 {
			t.Fatalf("stale verified stage became visible: state=%s reason=%s batches=%d err=%v", state, reason, batches, err)
		}
		return
	}
	staleSnapshot := snapshot
	staleSnapshot.Context.Content += " changed"
	if err := f.store.BeginMainAgentReplyDelivery(ctx, claim, staleSnapshot, stage.ID); !errors.Is(err, app.ErrMainAgentReplySnapshotChanged) {
		t.Fatalf("ordinary snapshot conflict was not classified as recoverable: %v", err)
	}
	var fenceState, stageState string
	if err := f.store.pool.QueryRow(ctx, `SELECT f.state,s.state FROM main_agent_turn_privacy_fences f
JOIN main_agent_reply_stages s ON s.message_id=f.message_id WHERE f.message_id=$1 AND s.stage_id=$2`, message.ID, stage.ID).
		Scan(&fenceState, &stageState); err != nil || fenceState != "active" || stageState != "verified" {
		t.Fatalf("ordinary snapshot conflict blocked the session: fence=%q stage=%q err=%v", fenceState, stageState, err)
	}
	if err := f.store.BeginMainAgentReplyDelivery(ctx, claim, snapshot, stage.ID); err != nil {
		t.Fatalf("begin delivery: %v", err)
	}
	if found, complete, err := f.store.DeliverNextMainAgentReply(ctx, claim); err != nil || !found || complete {
		t.Fatalf("first batch: found=%t complete=%t err=%v", found, complete, err)
	}
	var routeState, status string
	if err := f.store.pool.QueryRow(ctx, `SELECT r.state,m.delivery_status FROM conversation_message_routes r
JOIN conversation_messages m ON m.id=r.message_id WHERE r.message_id=$1`, message.ID).Scan(&routeState, &status); err != nil ||
		routeState != "processing" || status != "pending" {
		t.Fatalf("partial reply prematurely completed: route=%s status=%s err=%v", routeState, status, err)
	}
	if withPreference {
		var fence []byte
		if err := f.store.pool.QueryRow(ctx, `SELECT preference_fence_ciphertext FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).
			Scan(&fence); err != nil || len(fence) == 0 || bytes.Contains(fence, []byte("请优先说明结果")) || bytes.Contains(fence, []byte("global")) {
			t.Fatalf("preference fence was not stored privately: %v", err)
		}
		preference.Body = json.RawMessage(`{"content":"请直接给出摘要。","category":"preference"}`)
		if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 842, preference, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if revokeAuthorization {
		if err := f.store.RevokeToken(ctx, claim.Authorization.TokenID, f.ownerID); err != nil {
			t.Fatal(err)
		}
	}
	if withPreference || revokeAuthorization {
		if _, _, err := f.store.DeliverNextMainAgentReply(ctx, claim); !errors.Is(err, app.ErrMainAgentReplyDeliveryInterrupted) {
			t.Fatalf("changed authorization did not interrupt delivery: %v", err)
		}
		if revokeAuthorization {
			if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=NULL WHERE id=$1`, claim.Authorization.TokenID); err != nil {
				t.Fatal(err)
			}
		}
		var batches int
		var stageState, failureReason string
		if err := f.store.pool.QueryRow(ctx, `SELECT state FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).
			Scan(&stageState); err != nil || stageState != "blocked" {
			t.Fatalf("old reply was not permanently blocked: state=%s err=%v", stageState, err)
		}
		if err := f.store.pool.QueryRow(ctx, `SELECT state,failure_reason FROM conversation_message_routes WHERE message_id=$1`, message.ID).
			Scan(&routeState, &failureReason); err != nil || routeState != "failed" || failureReason != "partial_reply_interrupted" {
			t.Fatalf("interrupted route is not visible: state=%s reason=%s err=%v", routeState, failureReason, err)
		}
		if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM main_agent_reply_stage_deliveries WHERE stage_id=$1`, stage.ID).
			Scan(&batches); err != nil || batches != 1 {
			t.Fatalf("changed authorization published another batch: %d err=%v", batches, err)
		}
		eligibility, err := f.store.GetConversationMessageRetryEligibility(ctx, principal, "", message.ConversationID, message.ID, f.instanceID)
		if err != nil || eligibility.Eligible || eligibility.Reason != app.ConversationMessageRetryReasonPartialReplyInterrupted {
			t.Fatalf("interrupted reply was retryable: %+v err=%v", eligibility, err)
		}
		if err := f.store.RetryConversationRoute(ctx, principal, "", message.ConversationID, message.ID, f.instanceID,
			"interrupted-retry-key"); err == nil {
			t.Fatal("interrupted reply accepted a retry under renewed authorization")
		}
		if withPreference {
			if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE id=$1 AND owner_id=$2`, existingTaskID, f.ownerID); err != nil {
				t.Fatal(err)
			}
			resumedTask, found, err := f.store.ClaimNextTask(ctx, "privacy-blocked-task-worker", time.Minute)
			if err != nil || found || resumedTask.ID != "" {
				t.Fatalf("Task resumed contaminated history: found=%t err=%v", found, err)
			}
			var taskState string
			if err := f.store.pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id=$1`, existingTaskID).Scan(&taskState); err != nil || taskState == "running" {
				t.Fatalf("contaminated Task stayed runnable: state=%s err=%v", taskState, err)
			}
			submission := newTestTaskSubmission(t, f.ownerID, "", "privacy-new-task", "不要读取旧上下文")
			submission.Task.ConversationID = message.ConversationID
			submission.Message.ConversationID = message.ConversationID
			if _, err := f.store.SubmitTask(ctx, submission); domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("new Task captured contaminated history: %v", err)
			}
		}
		anchor := message
		anchor.Sequence, anchor.VariantGroupID, anchor.VariantVersion = 1, message.ID, 1
		forkInput := []app.ConversationForkMessage{{SourceMessageID: message.ID, SourceSequence: 1,
			ActorID: f.ownerID, Role: conversation.RoleUser, Content: message.Content,
			VariantGroupID: message.ID, VariantVersion: 1}}
		for index, serviceID := range []string{"", f.instanceID} {
			branchID := mustID(t, domain.NewConversationID)
			command := conversationForkCommand(f.ownerID, f.conversation, branchID, anchor, forkInput,
				fmt.Sprintf("blocked-fork-%d", index), "blocked source")
			command.ServiceInstanceID = serviceID
			if _, _, err := f.store.CreateConversationFork(ctx, command); domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("contaminated history was forked: service=%q err=%v", serviceID, err)
			}
			var created bool
			if err := f.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversations WHERE id=$1)`, branchID).
				Scan(&created); err != nil || created {
				t.Fatalf("contaminated fork created a branch: %t err=%v", created, err)
			}
		}
		enqueue := func(conversationID, client string) string {
			t.Helper()
			id := mustID(t, domain.NewMessageID)
			requestHash := sha256.Sum256([]byte(client))
			pending := conversation.Message{ID: id, OwnerID: f.ownerID, ActorID: f.ownerID,
				ConversationID: conversationID, Role: conversation.RoleUser, Content: "请重新回答。",
				ModelID: input.ModelID, SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
			if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
				if err := insertMessage(ctx, tx, pending); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,
 execution_version,main_agent_tools_enabled,progress_contract_version)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,2,true,1)`, f.instanceID, f.ownerID, conversationID,
					id, client, requestHash[:], metadata, authorization)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return id
		}
		oldConversationMessage := enqueue(message.ConversationID, "blocked-conversation-followup")
		if _, found, err := f.store.ClaimConversationRoute(ctx, "blocked-followup-worker", time.Minute); err != nil || found {
			t.Fatalf("contaminated conversation dispatched a new turn: found=%t err=%v", found, err)
		}
		if err := f.store.pool.QueryRow(ctx, `SELECT state,failure_reason FROM conversation_message_routes WHERE message_id=$1`, oldConversationMessage).
			Scan(&routeState, &failureReason); err != nil || routeState != "failed" || failureReason != "privacy_context_reset_required" {
			t.Fatalf("contaminated follow-up has no safe status: state=%s reason=%s err=%v", routeState, failureReason, err)
		}
		eligibility, err = f.store.GetConversationMessageRetryEligibility(ctx, principal, "", message.ConversationID,
			oldConversationMessage, f.instanceID)
		if err != nil || eligibility.Eligible || eligibility.Reason != app.ConversationMessageRetryReasonPrivacyResetRequired {
			t.Fatalf("contaminated follow-up was retryable: %+v err=%v", eligibility, err)
		}
		freshConversation := createMainConversationForTest(t, f.store, f.ownerID)
		freshMessage := enqueue(freshConversation.ID, "fresh-conversation-followup")
		freshClaim, found, err := f.store.ClaimConversationRoute(ctx, "fresh-conversation-worker", time.Minute)
		if err != nil || !found || freshClaim.Message.ID != freshMessage ||
			app.ConversationMainAgentIdentityForClaim(freshClaim).SessionID == identity.SessionID {
			t.Fatalf("fresh conversation was blocked or reused the old session: found=%t err=%v", found, err)
		}
		return
	}
	// Simulate the process dying after committing a batch. A new worker owns
	// both leases and resumes from the durable batch cursor.
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE message_id=$1`, message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_main_agent_session_leases SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE active_message_id=$1`, message.ID); err != nil {
		t.Fatal(err)
	}
	resumed, found, err := f.store.ClaimConversationRoute(ctx, "reply-delivery-recovery", time.Minute)
	if err != nil || !found || resumed.Message.ID != message.ID {
		t.Fatalf("reclaim: found=%t err=%v", found, err)
	}
	if _, _, err := f.store.DeliverNextMainAgentReply(ctx, claim); err == nil {
		t.Fatal("expired worker continued delivery")
	}
	if found, complete, err := f.store.DeliverNextMainAgentReply(ctx, resumed); err != nil || !found || complete {
		t.Fatalf("recovered second batch: found=%t complete=%t err=%v", found, complete, err)
	}
	if found, complete, err := f.store.DeliverNextMainAgentReply(ctx, resumed); err != nil || !found || !complete {
		t.Fatalf("recovered final batch: found=%t complete=%t err=%v", found, complete, err)
	}
	var batchCount int
	var delivered string
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*),string_agg(m.content,'' ORDER BY d.batch_index)
FROM main_agent_reply_stage_deliveries d JOIN conversation_messages m ON m.id=d.message_id WHERE d.stage_id=$1`, stage.ID).
		Scan(&batchCount, &delivered); err != nil || batchCount != 3 || len(delivered) <= 2<<20 {
		t.Fatalf("delivery batches=%d bytes=%d err=%v", batchCount, len(delivered), err)
	}
	deliveredDigest := sha256.Sum256([]byte(delivered))
	if !bytes.Equal(deliveredDigest[:], receipt.ReplyDigest) {
		t.Fatal("recovered delivery lost or repeated content")
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT r.state,m.delivery_status FROM conversation_message_routes r
JOIN conversation_messages m ON m.id=r.message_id WHERE r.message_id=$1`, message.ID).Scan(&routeState, &status); err != nil ||
		routeState != "routed" || status != "applied" {
		t.Fatalf("final reply state: route=%s status=%s err=%v", routeState, status, err)
	}
}
