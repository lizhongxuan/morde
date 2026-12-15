package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

type progressRealDSHModel struct {
	calls atomic.Int32
	parts []string
}

var progressRealDSHFragments = []string{
	`{"action":"reply","reply":"`, "这是一段", "已经验证", "并保留", "的回复", `。"}`,
}

func (m *progressRealDSHModel) Complete(_ context.Context, _ app.ModelRequest) (app.ModelResponse, error) {
	index := int(m.calls.Add(1)) - 1
	if index >= len(m.parts) {
		return app.ModelResponse{}, errors.New("unexpected model dispatch")
	}
	reason := "length"
	if index == len(m.parts)-1 {
		reason = "stop"
	}
	return app.ModelResponse{Text: m.parts[index], StopReason: reason,
		ProviderReportedModel: "local-fixture",
		Usage:                 app.ModelUsage{Known: true, InputTokens: 12, OutputTokens: 4}}, nil
}

func (*progressRealDSHModel) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{}, errors.New("not used")
}

func sendProgressRealDSHModel(t *testing.T, process *handoffNodeProcess,
	identity app.ConversationMainAgentIdentity, id string, response app.ModelResponse) {
	t.Helper()
	chunks := []map[string]any{
		{"type": "block-start", "index": 0, "blockType": "text"},
		{"type": "text-delta", "index": 0, "text": response.Text},
		{"type": "block-end", "index": 0, "block": map[string]any{"type": "text", "text": response.Text}},
		{"type": "usage", "usage": map[string]any{"inputTokens": response.Usage.InputTokens, "outputTokens": response.Usage.OutputTokens}},
	}
	reason := "stop"
	marker := map[string]any{"morde_main_conversation_call_id": id}
	if app.ValidTaskModelTextTruncation(response) {
		reason = "max-tokens"
		marker = map[string]any{"morde_task_text_truncated": true, "morde_task_call_id": id}
	}
	chunks = append(chunks, map[string]any{"type": "finish", "reason": map[string]any{"kind": reason},
		"replayState": map[string]any{"response": marker}})
	for index, chunk := range chunks {
		frame := handoffResponse(identity, "model_chunk", id)
		frame["index"], frame["chunk"] = index, chunk
		process.send(t, frame)
	}
	frame := handoffResponse(identity, "model_end", id)
	frame["ok"] = true
	process.send(t, frame)
}

func TestMainAgentRealDSHPostgresRecoversAndFinalizesProgressSegments(t *testing.T) {
	runMainAgentRealDSHPostgresProgressSegments(t, false, false)
}

func TestMainAgentRealDSHPostgresStagesAndDeliversProgressReply(t *testing.T) {
	runMainAgentRealDSHPostgresProgressSegments(t, true, false)
}

func TestMainAgentRealDSHPrivacyRevocationBeforeStageBlocksRestart(t *testing.T) {
	runMainAgentRealDSHPostgresProgressSegments(t, false, true)
}

func runMainAgentRealDSHPostgresProgressSegments(t *testing.T, deliverStaged, revokeBeforeStage bool) {
	t.Helper()
	parts := progressRealDSHFragments
	replyText := "这是一段已经验证并保留的回复。"
	if deliverStaged {
		replyText = strings.Repeat("a", 8000) + strings.Repeat("b", 8000) + strings.Repeat("c", 8000)
		parts = []string{`{"action":"reply","reply":"` + strings.Repeat("a", 8000),
			strings.Repeat("b", 8000), strings.Repeat("c", 8000) + `"}`}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	f := newRouteActionsTestFixture(t)
	prior := f.receive(t, "progress-real-prior", "Keep the answer concise.", app.ConversationRoutingInput{})
	priorSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	priorSnapshot.Context.ModelID = prior.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, prior, priorSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "Understood."}); err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"旧的私密偏好","category":"preference"}`)}
	if revokeBeforeStage {
		if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 861, preference, 0)); err != nil {
			t.Fatal(err)
		}
	}
	clientID := "progress-real-current"
	requestHash := sha256.Sum256([]byte(clientID))
	input := app.ConversationRoutingInput{ModelID: "p1234567"}
	metadata, _ := json.Marshal(input)
	authorization, _ := json.Marshal(f.authorization)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
		ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: "Give a concise answer.",
		ModelID: input.ModelID, SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,
 execution_version,main_agent_tools_enabled,progress_contract_version)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,2,true,1)`, f.instanceID, f.ownerID, f.conversation.ID,
			message.ID, clientID, requestHash[:], metadata, authorization)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	claim, found, err := f.store.ClaimConversationRoute(ctx, "progress-real-worker", time.Minute)
	if err != nil || !found || claim.Message.ID != message.ID || claim.ProgressContractVersion != 1 {
		t.Fatalf("claim new contract: found=%t claim=%+v err=%v", found, claim, err)
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if revokeBeforeStage {
		preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
		if err != nil || len(preferences.Items) != 1 {
			t.Fatalf("load preference before model admission: %v", err)
		}
		snapshot.Context.ConversationID = claim.Message.ConversationID
		snapshot.Context.PersonalPreferences = &preferences
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, snapshot.Context.PersonalPreferences); err != nil {
		t.Fatal(err)
	}
	inputRequest, err := app.ConversationRouteMainAgentToolModelRequest(snapshot.Context)
	if err != nil {
		t.Fatal(err)
	}
	envelope, _ := json.Marshal(map[string]string{"route_policy": inputRequest.Instructions,
		"authorized_route_context": inputRequest.Input[0].Text})
	sealer := f.store.operationResultSealer.Load()
	checkpoints, err := app.NewConversationMainAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err = checkpoints.BindTurnInput(ctx, claim, identity, envelope)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := sealer.Seal([]byte("synthetic-local-key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE model_connections SET capability_tools=true,api_key_cipher=$2,base_url='https://model.example/v1',
context_window_tokens=32768,context_window_override_tokens=32768,context_window_source='legacy_manual' WHERE id=$1`, claim.Input.ModelID, cipher); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE model_account_budgets SET token_limit=50000,max_concurrent=4 WHERE owner_id=$1`, f.ownerID); err != nil {
		t.Fatal(err)
	}
	model := &progressRealDSHModel{parts: parts}
	models, err := app.NewModelConnectionService(f.store, sealer, model, []string{"model.example"})
	if err != nil {
		t.Fatal(err)
	}
	gateway, err := app.NewModelGatewayService(f.store, models, model)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.SetModelResponseSealer(sealer); err != nil {
		t.Fatal(err)
	}
	start := func(process *handoffNodeProcess, head app.ConversationMainAgentCheckpointHead) {
		frame := handoffIdentity(identity)
		frame["type"], frame["version"], frame["progress_contract_version"] = "start", 1, 1
		frame["message_id"], frame["authorization_version"], frame["model"] = message.ID, claim.Authorization.Version, claim.Input.ModelID
		frame["max_tokens"], frame["context_window_tokens"], frame["tools"] = 256, 32768, []any{}
		frame["system_prompt"] = "Return a final answer."
		frame["initial_message"] = map[string]any{"message_id": message.ID, "content": string(envelope), "attachment_ids": []string{}}
		frame["resume"] = head.Through >= 0
		if head.Through >= 0 {
			frame["checkpoint_through_seq"], frame["checkpoint_sha256"] = head.Through, hex.EncodeToString(head.Digest)
		}
		process.send(t, frame)
	}
	var describedBytes int64
	var describedDigest string
	run := func(process *handoffNodeProcess, interrupt bool) string {
		for {
			frame := process.next(t, ctx)
			kind, id := handoffFrameString(frame, "type"), handoffFrameString(frame, "id")
			switch kind {
			case "checkpoint":
				digest, err := hex.DecodeString(handoffFrameString(frame, "sha256"))
				if err != nil {
					t.Fatal(err)
				}
				through := handoffFrameInt(frame, "through_seq")
				if _, err := checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identity,
					From: handoffFrameInt(frame, "from_seq"), Through: through, Digest: digest,
					Payload: []byte(handoffFrameString(frame, "payload"))}); err != nil {
					t.Fatalf("save real DSH progress checkpoint: %v", err)
				}
				ack := handoffResponse(identity, "checkpoint_ack", id)
				ack["ok"], ack["through_seq"], ack["sha256"] = true, through, hex.EncodeToString(digest)
				process.send(t, ack)
			case "checkpoint_read":
				head, err := checkpoints.Head(ctx, claim, identity)
				if err != nil {
					t.Fatal(err)
				}
				page, err := checkpoints.ReadPage(ctx, app.ConversationMainAgentCheckpointPageRequest{Claim: claim, Identity: identity,
					From: handoffFrameInt(frame, "from_seq"), Through: head.Through, ThroughDigest: head.Digest})
				if err != nil {
					t.Fatal(err)
				}
				reply := handoffResponse(identity, "checkpoint_page", id)
				reply["ok"], reply["from_seq"], reply["through_seq"] = true, page.From, page.Through
				reply["payload"], reply["sha256"] = string(page.Payload), hex.EncodeToString(page.Digest)
				process.send(t, reply)
			case "model":
				if interrupt && model.calls.Load() == 2 {
					_ = process.cmd.Process.Kill()
					<-process.done
					return "interrupted"
				}
				response, err := gateway.CompleteMainConversationModel(ctx, claim, snapshot.Context, identity,
					handoffFrameInt(frame, "through_seq"), frame["request"], nil)
				if err != nil {
					t.Fatalf("real DSH progress model admission: %v", err)
				}
				sendProgressRealDSHModel(t, process, identity, id, response)
			case "main_conversation_settled":
				if _, ok := frame["result_bytes"]; ok {
					describedBytes = handoffFrameInt(frame, "result_bytes")
					describedDigest = handoffFrameString(frame, "result_sha256")
					return "described"
				}
				return handoffFrameString(frame, "result")
			case "failed":
				t.Fatalf("real DSH progress failed: %s", frame["error"])
			}
		}
	}
	first := startHandoffNode(t, ctx)
	start(first, app.ConversationMainAgentCheckpointHead{Through: -1})
	if result := run(first, true); result != "interrupted" {
		t.Fatalf("expected interruption, got %q", result)
	}
	head, err := checkpoints.Head(ctx, claim, identity)
	if err != nil || head.Through < 0 {
		t.Fatalf("checkpoint before restart: %+v err=%v", head, err)
	}
	if revokeBeforeStage {
		preference.Body = json.RawMessage(`{"content":"已经撤回原偏好","category":"preference"}`)
		if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 862, preference, 1)); err != nil {
			t.Fatal(err)
		}
		if _, err := checkpoints.Head(ctx, claim, identity); !errors.Is(err, app.ErrMainAgentReplyPrivacyChanged) {
			t.Fatalf("revoked checkpoint remained readable: %v", err)
		}
		preference.Body = json.RawMessage(`{"content":"旧的私密偏好","category":"preference"}`)
		if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 863, preference, 2)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, message.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_main_agent_session_leases SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE active_message_id=$1`, message.ID); err != nil {
			t.Fatal(err)
		}
		if _, found, err := f.store.ClaimConversationRoute(ctx, "progress-real-restarted", time.Minute); err != nil || found {
			t.Fatalf("reclaimed revoked Turn after preference restore: found=%t err=%v", found, err)
		}
		var state, reason, failure string
		var stages int
		if err := f.store.pool.QueryRow(ctx, `SELECT f.state,f.blocked_reason,r.failure_reason,
(SELECT count(*) FROM main_agent_reply_stages WHERE message_id=f.message_id)
FROM main_agent_turn_privacy_fences f JOIN conversation_message_routes r ON r.message_id=f.message_id WHERE f.message_id=$1`, message.ID).
			Scan(&state, &reason, &failure, &stages); err != nil || state != "blocked" || reason != "privacy_context_changed" ||
			failure != "privacy_context_reset_required" || stages != 0 {
			t.Fatalf("pre-stage block state=%q reason=%q failure=%q stages=%d err=%v", state, reason, failure, stages, err)
		}
		if _, err := checkpoints.Head(ctx, claim, identity); err == nil {
			t.Fatal("blocked checkpoint became readable after recording the failure")
		}
		return
	}
	second := startHandoffNode(t, ctx)
	start(second, head)
	result := run(second, false)
	expected := strings.Join(parts, "")
	descriptorValid := deliverStaged && result == "described" && describedBytes == int64(len(expected)) &&
		cloudDSHTestDigest(expected) == describedDigest
	if !descriptorValid && (deliverStaged || result != expected) || model.calls.Load() != int32(len(parts)) {
		t.Fatalf("recovered progress output=%q model_calls=%d", result, model.calls.Load())
	}
	head, err = checkpoints.Head(ctx, claim, identity)
	if err != nil {
		t.Fatal(err)
	}
	staging, err := app.NewMainAgentReplyStageService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	sourceDigest := sha256.Sum256([]byte(expected))
	stage, err := staging.Begin(ctx, claim, identity, head,
		app.MainAgentReplySource{Bytes: int64(len(expected)), Digest: sourceDigest[:]})
	if err != nil {
		t.Fatal(err)
	}
	var observed []app.MainConversationModelSegmentEvidence
	for from := int64(0); from <= head.Through; {
		page, err := checkpoints.ReadPage(ctx, app.ConversationMainAgentCheckpointPageRequest{
			Claim: claim, Identity: identity, From: from, Through: head.Through, ThroughDigest: head.Digest,
		})
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Events []struct {
				Type string `json:"type"`
				Seq  int64  `json:"seq"`
				Data struct {
					Message struct {
						Source struct {
							ReplayState struct {
								Response map[string]json.RawMessage `json:"response"`
							} `json:"replayState"`
						} `json:"source"`
					} `json:"message"`
				} `json:"data"`
			} `json:"events"`
		}
		if err := json.Unmarshal(page.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		for _, event := range payload.Events {
			marker := event.Data.Message.Source.ReplayState.Response
			var callID string
			for _, key := range []string{"morde_task_call_id", "morde_main_conversation_call_id"} {
				if raw, ok := marker[key]; ok {
					if err := json.Unmarshal(raw, &callID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if event.Type != "assistant/message" || callID == "" {
				continue
			}
			record, err := f.store.ReadMainConversationModelSegment(ctx, claim, snapshot.Context, identity, callID)
			if err != nil {
				t.Fatal(err)
			}
			segment, err := app.VerifyMainAgentReplySegment(sealer, identity, claim.Message.ID, record, page, event.Seq)
			if err != nil {
				t.Fatalf("verify observed source: %v", err)
			}
			observed = append(observed, segment.Evidence)
		}
		from = page.Through + 1
	}
	if len(observed) != len(parts) {
		t.Fatalf("checkpoint contains %d source segments", len(observed))
	}
	if _, err := staging.RecordEvidence(ctx, stage, snapshot.Context, 1, observed[1]); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("out-of-order model observation was accepted: %v", err)
	}
	for index, evidence := range observed {
		if replayed, err := staging.RecordEvidence(ctx, stage, snapshot.Context, int64(index), evidence); err != nil || replayed {
			t.Fatalf("stage source %d: replay=%t err=%v", index, replayed, err)
		}
	}
	if replayed, err := staging.RecordEvidence(ctx, stage, snapshot.Context, 0, observed[0]); err != nil || !replayed {
		t.Fatalf("source evidence was not replayable: replay=%t err=%v", replayed, err)
	}
	tampered := observed[0]
	tampered.ResponseDigest = bytes.Repeat([]byte{0x7f}, 32)
	if _, err := staging.RecordEvidence(ctx, stage, snapshot.Context, 0, tampered); err == nil {
		t.Fatal("changed model receipt was accepted")
	}
	var evidenceCount int64
	var finalObserved bool
	if err := f.store.pool.QueryRow(ctx, `SELECT next_evidence,final_observed FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).
		Scan(&evidenceCount, &finalObserved); err != nil || evidenceCount != int64(len(observed)) || !finalObserved {
		t.Fatalf("source evidence count=%d final=%t err=%v", evidenceCount, finalObserved, err)
	}
	var chunkIndex int64
	manifest, err := app.StreamMainAgentLongReply(strings.NewReader(expected), func(chunk []byte) error {
		_, err := staging.Append(ctx, stage, chunkIndex, chunk)
		chunkIndex++
		return err
	})
	if err != nil || manifest.Bytes != int64(len(replyText)) {
		t.Fatalf("stage decoded reply: bytes=%d err=%v", manifest.Bytes, err)
	}
	verification, err := staging.Verify(ctx, stage, snapshot.Context)
	if err != nil || verification.TotalBytes != manifest.Bytes || !bytes.Equal(verification.ReplyDigest, manifest.SHA256[:]) {
		t.Fatalf("verify staged reply: receipt=%+v err=%v", verification, err)
	}
	if replay, err := staging.Verify(ctx, stage, snapshot.Context); err != nil ||
		!bytes.Equal(replay.ReplyDigest, verification.ReplyDigest) {
		t.Fatalf("verified reply was not replayable: %+v err=%v", replay, err)
	}
	automatic, autoReceipt, err := staging.StageFromCheckpoint(ctx, claim, snapshot.Context, identity, head,
		app.MainAgentReplySource{Bytes: int64(len(expected)), Digest: sourceDigest[:]}, checkpoints)
	if err != nil || automatic.ID != stage.ID || !bytes.Equal(autoReceipt.ReplyDigest, verification.ReplyDigest) {
		t.Fatalf("checkpoint-driven staging was not recoverable: stage=%s receipt=%+v err=%v", automatic.ID, autoReceipt, err)
	}
	wrongDigest := sha256.Sum256([]byte("different model source"))
	wrongStage, err := staging.Begin(ctx, claim, identity, head,
		app.MainAgentReplySource{Bytes: int64(len(expected)), Digest: wrongDigest[:]})
	if err != nil {
		t.Fatal(err)
	}
	for index, evidence := range observed {
		if _, err := staging.RecordEvidence(ctx, wrongStage, snapshot.Context, int64(index), evidence); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := staging.Append(ctx, wrongStage, 0, []byte("这是一段已经验证并保留的回复。")); err != nil {
		t.Fatal(err)
	}
	if _, err := staging.Verify(ctx, wrongStage, snapshot.Context); err == nil {
		t.Fatal("staged reply with a forged model source digest was verified")
	}
	var wrongState string
	if err := f.store.pool.QueryRow(ctx, `SELECT state FROM main_agent_reply_stages WHERE stage_id=$1`, wrongStage.ID).
		Scan(&wrongState); err != nil || wrongState != "staging" {
		t.Fatalf("unverified source state=%q err=%v", wrongState, err)
	}
	if _, err := gateway.FinalizeMainConversationModelOutput(ctx, claim, snapshot.Context, identity, head.Through,
		expected+"tampered", checkpoints); err == nil {
		t.Fatal("tampered assembled output was accepted")
	}
	if deliverStaged {
		if err := f.store.BeginMainAgentReplyDelivery(ctx, claim, snapshot, stage.ID); err != nil {
			t.Fatalf("begin real DSH reply delivery: %v", err)
		}
		found, complete, err := f.store.DeliverNextMainAgentReply(ctx, claim)
		if err != nil || !found || !complete {
			t.Fatalf("deliver real DSH reply: found=%t complete=%t err=%v", found, complete, err)
		}
		var content string
		if err := f.store.pool.QueryRow(ctx, `SELECT m.content FROM main_agent_reply_stage_deliveries d
JOIN conversation_messages m ON m.id=d.message_id WHERE d.stage_id=$1 AND d.batch_index=0`, stage.ID).Scan(&content); err != nil ||
			content != replyText {
			t.Fatalf("real DSH reply differs from verified output: %v", err)
		}
	} else {
		decision, err := gateway.FinalizeMainConversationModelOutput(ctx, claim, snapshot.Context, identity, head.Through, expected, checkpoints)
		if err != nil || decision.Action != app.ConversationRouteReply || decision.Reply != replyText {
			t.Fatalf("finalize verified progress output: decision=%+v err=%v", decision, err)
		}
		if _, err := gateway.FinalizeMainConversationModelOutput(ctx, claim, snapshot.Context, identity, head.Through, expected, checkpoints); err != nil {
			t.Fatalf("repeat finalization is not idempotent: %v", err)
		}
		if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
			t.Fatalf("deliver verified progress output: %v", err)
		}
	}
}

func cloudDSHTestDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
