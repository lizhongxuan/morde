package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type evidenceFixtureTool struct{ output string }

func (*evidenceFixtureTool) Definition() app.AgentToolDefinition {
	return app.AgentToolDefinition{ModelTool: app.ModelTool{Name: app.CloudDSHMainConversationTasksToolName,
		Description: "Test task evidence", Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}},"required":["action"],"additionalProperties":false}`)}, RequiredScope: identity.ScopeTaskRead}
}
func (tool *evidenceFixtureTool) Execute(context.Context, app.ConversationRouteClaim, app.ModelToolCall) (app.AgentToolResult, error) {
	return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: tool.output}, nil
}

// Deliver a settled, encrypted tool receipt through the same broker and DSH
// checkpoint ledger used by a main Agent. The result is deliberately fixture
// data so the resolver must still recheck every Task authorization and row.
func setupMainTaskEvidence(t *testing.T, f routeActionsTestFixture, claim app.ConversationRouteClaim,
	taskID, objective string, status task.Status, revision int64, checkpointResult bool, snapshotID ...string) {
	t.Helper()
	ctx := context.Background()
	identityValue := app.ConversationMainAgentIdentityForClaim(claim)
	checkpoints, err := app.NewConversationMainAgentCheckpointService(f.store, f.store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	save := func(sequence int64, event map[string]any) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"header": map[string]any{"id": identityValue.SessionID},
			"from_seq": sequence, "events": []any{event}})
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(payload)
		_, err = checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identityValue,
			From: sequence, Through: sequence, Payload: payload, Digest: digest[:]})
		if err != nil {
			t.Fatal(err)
		}
	}
	save(0, map[string]any{"seq": 0, "type": "tool/call", "data": map[string]any{"callId": "tasks_call_1"}})
	call := app.ModelToolCall{CallID: "tasks_call_1", Name: app.CloudDSHMainConversationTasksToolName, Arguments: `{"action":"candidates"}`}
	digest, err := app.MainConversationToolRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	modelID := "evidence_model_call"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.store.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO model_call_ledger(owner_id,source,call_id,request_digest,model_id,provider_model,reserved_tokens,state)
VALUES ($1,'route',$2,decode(repeat('01',32),'hex'),'p1234567','test',10,'dispatched')`, f.ownerID, modelID)
	exec(`INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
 call_id,request_digest,model_id,model_version,state,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest)
VALUES ($1,$2::uuid,$3,$3,$4,$5,0,1,$6,decode(repeat('01',32),'hex'),'p1234567',clock_timestamp(),
 'settled','model-worker',1,decode('01','hex'),decode(repeat('02',32),'hex'))`, claim.Message.ID, f.instanceID,
		f.ownerID, f.conversation.ID, identityValue.SessionID, modelID)
	exec(`INSERT INTO conversation_main_agent_issued_tool_calls
(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		claim.Message.ID, identityValue.SessionID, f.ownerID, call.CallID, modelID, call.Name, digest)
	resultFields := map[string]any{"status": "ok", "tool_call_id": call.CallID, "selection_required": true, "incomplete": false,
		"candidates": []any{map[string]any{"task_id": taskID, "objective": objective, "status": status, "desired_revision": revision}}}
	if len(snapshotID) != 0 {
		resultFields["snapshot_id"] = snapshotID[0]
	}
	output, err := json.Marshal(resultFields)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewMainConversationToolBroker(f.store, f.store.operationResultSealer.Load(), &evidenceFixtureTool{output: string(output)})
	if err != nil {
		t.Fatal(err)
	}
	result, err := broker.Execute(ctx, app.MainConversationToolCall{Claim: claim, Identity: identityValue, ThroughSequence: 0, Call: call})
	if err != nil || result.Output != string(output) {
		t.Fatalf("deliver task tool result: %+v %v", result, err)
	}
	if checkpointResult {
		save(1, map[string]any{"seq": 1, "type": "tool/result", "surfaceOp": "append", "sourceEventSeqs": []int{0},
			"data": map[string]any{"message": map[string]any{"role": "tool", "toolCallId": call.CallID, "isError": false,
				"source":  map[string]any{"kind": "tool", "callId": call.CallID},
				"content": []any{map[string]any{"type": "text", "text": result.Output}}}}})
	}
}

func resolveTaskEvidenceForTest(t *testing.T, f routeActionsTestFixture, claim app.ConversationRouteClaim,
	current app.ConversationRouteContext, taskID string, revision int64) (app.ConversationRouteCandidate, error) {
	t.Helper()
	text := fmt.Sprintf(`{"action":"resume","task_id":%q,"expected_revision":%d,"tool_evidence_call_id":"tasks_call_1"}`, taskID, revision)
	decision := app.ParseMainConversationRouteDecisionForContext(text, current)
	if decision.Action != app.ConversationRouteResume {
		t.Fatalf("evidence decision = %+v", decision)
	}
	var candidate app.ConversationRouteCandidate
	err := f.store.WithTx(context.Background(), func(tx pgx.Tx) error {
		hostID, err := prepareMainConversationEvidenceTargetInTx(context.Background(), tx, claim, taskID)
		if err != nil {
			return err
		}
		if err = lockMainAgentCheckpointClaim(context.Background(), tx, claim); err != nil {
			return err
		}
		if _, _, _, err = loadLiveConversationTaskCandidatesInTx(context.Background(), tx, claim, true); err != nil {
			return err
		}
		candidate, err = f.store.resolveMainConversationTaskEvidenceInTx(context.Background(), tx, claim, current, decision, hostID)
		return err
	})
	return candidate, err
}

func TestMainConversationTaskEvidenceRequiresCheckpointAndCurrentRevision(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	target := creator.createTask(t, f.ownerID, "prepare the release report")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, target.ID); err != nil {
		t.Fatal(err)
	}
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-evidence-current-001",
		"继续任务 "+target.ID, app.ConversationRoutingInput{}))
	current := app.ConversationRouteContext{ActorID: claim.Message.ActorID, Content: claim.Message.Content}
	setupMainTaskEvidence(t, f, claim, target.ID, "prepare the release report", task.StatusPaused, 0, false)
	if _, err := resolveTaskEvidenceForTest(t, f, claim, current, target.ID, 0); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("missing result checkpoint accepted: %v", err)
	}
	// Checkpoint the previously settled output, as the runtime does before a
	// model can observe it and choose the Task.
	identityValue := app.ConversationMainAgentIdentityForClaim(claim)
	service, err := app.NewConversationMainAgentCheckpointService(f.store, f.store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	output := fmt.Sprintf(`{"candidates":[{"desired_revision":0,"objective":"prepare the release report","status":"paused","task_id":%q}],"incomplete":false,"selection_required":true,"status":"ok","tool_call_id":"tasks_call_1"}`, target.ID)
	payload, _ := json.Marshal(map[string]any{"header": map[string]any{"id": identityValue.SessionID}, "from_seq": 1,
		"events": []any{map[string]any{"seq": 1, "type": "tool/result", "surfaceOp": "append", "sourceEventSeqs": []int{0},
			"data": map[string]any{"message": map[string]any{"role": "tool", "toolCallId": "tasks_call_1", "isError": false,
				"source":  map[string]any{"kind": "tool", "callId": "tasks_call_1"},
				"content": []any{map[string]any{"type": "text", "text": output}}}}}}})
	digest := sha256.Sum256(payload)
	if _, err := service.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: identityValue,
		From: 1, Through: 1, Payload: payload, Digest: digest[:]}); err != nil {
		t.Fatal(err)
	}
	got, err := resolveTaskEvidenceForTest(t, f, claim, current, target.ID, 0)
	if err != nil || got.TaskID != target.ID || got.Status != task.StatusPaused {
		t.Fatalf("checkpointed target=%+v err=%v", got, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=desired_revision+1 WHERE id=$1`, target.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveTaskEvidenceForTest(t, f, claim, current, target.ID, 0); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("changed revision accepted: %v", err)
	}
}

func TestMainConversationTaskEvidenceRejectsAmbiguityAndUnobservedTarget(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	first := creator.createTask(t, f.ownerID, "prepare release report")
	second := creator.createTask(t, f.ownerID, "prepare test summary")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=ANY($1::text[])`, []string{first.ID, second.ID}); err != nil {
		t.Fatal(err)
	}
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-evidence-ambiguous-001",
		"继续", app.ConversationRoutingInput{}))
	current := app.ConversationRouteContext{ActorID: claim.Message.ActorID, Content: claim.Message.Content}
	setupMainTaskEvidence(t, f, claim, first.ID, "prepare release report", task.StatusPaused, 0, true)
	if _, err := resolveTaskEvidenceForTest(t, f, claim, current, first.ID, 0); !errors.Is(err, errMainConversationTaskTargetAmbiguous) {
		t.Fatalf("ambiguous target accepted: %v", err)
	}
	if _, err := resolveTaskEvidenceForTest(t, f, claim, current, second.ID, 0); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unobserved target accepted: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveTaskEvidenceForTest(t, f, claim, current, first.ID, 0); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("revoked token accepted: %v", err)
	}
}

func TestMainConversationTaskEvidenceHostRevocationWaitsForDecision(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	otherOwner := createPreRetirementTestUser(t, f.store, 4, 20_000, 40_000)
	hostValue := createTestHost(t, ctx, f.store, otherOwner.ID, app.Capacity{CPUMilli: 10_000, MemMiB: 20_000}, nil)
	grant := host.Member{HostID: hostValue.ID, OwnerID: otherOwner.ID, UserID: f.ownerID,
		Permissions: []host.Permission{host.PermissionDesktopControl}}
	if _, err := f.store.UpsertHostMember(ctx, grant); err != nil {
		t.Fatal(err)
	}
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	target := creator.createTask(t, f.ownerID, "shared host work")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused',host_id=$2 WHERE id=$1`, target.ID, hostValue.ID); err != nil {
		t.Fatal(err)
	}
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-evidence-host-001",
		"继续任务 "+target.ID, app.ConversationRoutingInput{}))
	current := app.ConversationRouteContext{ActorID: claim.Message.ActorID, Content: claim.Message.Content}
	setupMainTaskEvidence(t, f, claim, target.ID, "shared host work", task.StatusPaused, 0, true)
	decision := app.ParseMainConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"resume","task_id":%q,"expected_revision":0,"tool_evidence_call_id":"tasks_call_1"}`, target.ID), current)
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	hostID, err := prepareMainConversationEvidenceTargetInTx(ctx, tx, claim, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := loadLiveConversationTaskCandidatesInTx(ctx, tx, claim, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.resolveMainConversationTaskEvidenceInTx(ctx, tx, claim, current, decision, hostID); err != nil {
		t.Fatal(err)
	}

	// A concurrent direct grant revocation must wait for the original decision,
	// even if it does not go through the normal Host-first revocation API.
	otherTx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer otherTx.Rollback(ctx)
	if _, err := otherTx.Exec(ctx, `SET LOCAL lock_timeout='150ms'`); err != nil {
		t.Fatal(err)
	}
	_, err = otherTx.Exec(ctx, `UPDATE host_members SET revoked_at=clock_timestamp() WHERE host_id=$1 AND user_id=$2`, hostValue.ID, f.ownerID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("concurrent revocation did not wait for decision: %v", err)
	}
	if err := otherTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RevokeHostMember(ctx, hostValue.ID, otherOwner.ID, f.ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveTaskEvidenceForTest(t, f, claim, current, target.ID, 0); err == nil {
		t.Fatal("revoked Host access accepted")
	}
}

func TestMainConversationTaskEvidenceExplicitTargetBeyondCandidateLimit(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	target := creator.createTask(t, f.ownerID, "specific paused work")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, target.ID); err != nil {
		t.Fatal(err)
	}
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-evidence-live-overflow-001",
		"继续任务 "+target.ID, app.ConversationRoutingInput{}))
	// Simulate the target becoming visible after receipt: the old route
	// snapshot is temporal, while an observed tool result is current evidence.
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET created_at=$2 WHERE id=$1`, target.ID, claim.Message.CreatedAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM conversation_messages WHERE id=$1`, target.UserMessageID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxConversationTaskHandoffCandidates; i++ {
		creator.createTask(t, f.ownerID, "other work")
	}
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range snapshot.Context.Candidates {
		if candidate.TaskID == target.ID {
			t.Fatal("fixture target unexpectedly appeared in historical route snapshot")
		}
	}
	setupMainTaskEvidence(t, f, claim, target.ID, "specific paused work", task.StatusPaused, 0, true)
	got, err := resolveTaskEvidenceForTest(t, f, claim, snapshot.Context, target.ID, 0)
	if err != nil || got.TaskID != target.ID {
		t.Fatalf("explicit live target beyond snapshot: %+v %v", got, err)
	}
	decision := app.ParseMainConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"resume","task_id":%q,"expected_revision":0,"tool_evidence_call_id":"tasks_call_1"}`, target.ID), snapshot.Context)
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatalf("apply checkpointed target beyond route snapshot: %v", err)
	}
	var status, route string
	var events int
	if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT status FROM tasks WHERE id=$1),
 (SELECT state FROM conversation_message_routes WHERE message_id=$2),
 (SELECT count(*) FROM task_events WHERE task_id=$1 AND payload->>'action'='resume')`, target.ID, claim.Message.ID).
		Scan(&status, &route, &events); err != nil || status != "queued" || route != "routed" || events != 1 {
		t.Fatalf("resume beyond snapshot status=%q route=%q events=%d err=%v", status, route, events, err)
	}
}

func TestMainConversationTaskEvidenceNeverStopsOnStatusQuestion(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	target := creator.createTask(t, f.ownerID, "status question work")
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-evidence-status-not-stop-001",
		"任务 "+target.ID+" 状态怎么样？", app.ConversationRoutingInput{}))
	current := app.ConversationRouteContext{ActorID: claim.Message.ActorID, Content: claim.Message.Content}
	setupMainTaskEvidence(t, f, claim, target.ID, "status question work", task.StatusQueued, 0, true)
	decision := app.ParseMainConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"stop","task_id":%q,"expected_revision":0,"tool_evidence_call_id":"tasks_call_1"}`, target.ID), current)
	err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		hostID, err := prepareMainConversationEvidenceTargetInTx(ctx, tx, claim, target.ID)
		if err != nil {
			return err
		}
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		if _, _, _, err := loadLiveConversationTaskCandidatesInTx(ctx, tx, claim, true); err != nil {
			return err
		}
		_, err = f.store.resolveMainConversationTaskEvidenceInTx(ctx, tx, claim, current, decision, hostID)
		return err
	})
	if !errors.Is(err, errMainConversationTaskTargetAmbiguous) {
		t.Fatalf("status question authorized stop: %v", err)
	}
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var status string
	var route string
	if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT status FROM tasks WHERE id=$1),
 (SELECT state FROM conversation_message_routes WHERE message_id=$2)`, target.ID, claim.Message.ID).Scan(&status, &route); err != nil || status != "queued" || route != "waiting_user" {
		t.Fatalf("status question mutated Task or failed to clarify: status=%q route=%q err=%v", status, route, err)
	}
}

func TestMainConversationTaskEvidenceRejectsOtherConversation(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	otherConversation := createMainConversationForTest(t, f.store, f.ownerID)
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: otherConversation}
	target := creator.createTask(t, f.ownerID, "other conversation work")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, target.ID); err != nil {
		t.Fatal(err)
	}
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-evidence-cross-conversation-001",
		"继续任务 "+target.ID, app.ConversationRoutingInput{}))
	current := app.ConversationRouteContext{ActorID: claim.Message.ActorID, Content: claim.Message.Content}
	// Even an authenticated but malformed tool result cannot broaden scope.
	setupMainTaskEvidence(t, f, claim, target.ID, "other conversation work", task.StatusPaused, 0, true)
	if _, err := resolveTaskEvidenceForTest(t, f, claim, current, target.ID, 0); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Task from another conversation accepted: %v", err)
	}
}

func TestMainConversationTaskEvidencePauseDoesNotCancel(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	target := creator.createTask(t, f.ownerID, "paused work")
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-evidence-pause-not-cancel-001",
		"能不能帮我暂停 "+target.ID+"？", app.ConversationRoutingInput{}))
	setupMainTaskEvidence(t, f, claim, target.ID, "paused work", task.StatusQueued, 0, true)
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	decision := app.ParseMainConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"stop","task_id":%q,"expected_revision":0,"tool_evidence_call_id":"tasks_call_1"}`, target.ID), snapshot.Context)
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var status, route string
	var cancellationEvents int
	if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT status FROM tasks WHERE id=$1),
 (SELECT state FROM conversation_message_routes WHERE message_id=$2),
 (SELECT count(*) FROM task_events WHERE task_id=$1 AND payload->>'action' IN ('cancel','stop'))`, target.ID, claim.Message.ID).
		Scan(&status, &route, &cancellationEvents); err != nil || status != "queued" || route != "waiting_user" || cancellationEvents != 0 {
		t.Fatalf("pause was treated as cancellation: status=%q route=%q events=%d err=%v", status, route, cancellationEvents, err)
	}
}

func TestMainConversationControlWithoutToolEvidenceUsesIntentGuard(t *testing.T) {
	tests := []struct {
		name, message, action, initial, wantStatus, wantRoute string
		wantRevision                                          int64
	}{
		{"status is not stop", "这个任务状态怎么样？", "stop", "running", "running", "waiting_user", 0},
		{"pause is not cancel", "能不能帮我暂停这个任务？", "stop", "running", "running", "waiting_user", 0},
		{"explicit pause", "能不能帮我暂停这个任务？", "pause", "running", "pausing", "routed", 0},
		{"explicit stop", "请停止这个任务", "stop", "running", "cancelling", "routed", 0},
		{"explicit resume", "请继续这个任务", "resume", "paused", "queued", "routed", 0},
		{"explicit update", "请把任务的结果修改为 PDF", "update", "running", "pausing", "waiting_adjustment", 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newRouteActionsTestFixture(t)
			ctx := context.Background()
			target := createConversationRouteActionTask(t, f, "intent-guard-original-001", "Prepare a report")
			if test.initial == "running" {
				claimConversationRouteActionTask(t, f, target, "intent-guard-worker")
			} else if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, target); err != nil {
				t.Fatal(err)
			}
			claim := f.receiveMainAgent(t, "intent-guard-request-001", test.message, app.ConversationRoutingInput{ReferenceTaskID: target})
			if !claim.MainAgentToolsEnabled {
				t.Fatal("fixture did not choose new tools contract")
			}
			snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
			if err != nil {
				t.Fatal(err)
			}
			output := fmt.Sprintf(`{"action":%q,"task_id":%q}`, test.action, target)
			decision := app.ParseConversationRouteDecisionForContext(output, snapshot.Context)
			if string(decision.Action) != test.action {
				t.Fatalf("fixture decision: %+v", decision)
			}
			if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
				t.Fatal(err)
			}
			var status, route string
			var revision int64
			if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT status FROM tasks WHERE id=$1),
 (SELECT state FROM conversation_message_routes WHERE message_id=$2),
 (SELECT desired_revision FROM tasks WHERE id=$1)`, target, claim.Message.ID).Scan(&status, &route, &revision); err != nil ||
				status != test.wantStatus || route != test.wantRoute || revision != test.wantRevision {
				t.Fatalf("action result status=%q route=%q revision=%d err=%v", status, route, revision, err)
			}
		})
	}
}

func TestMainConversationCandidateSnapshotRejectsRevokedOrReplacedHost(t *testing.T) {
	for _, change := range []string{"revoked grant", "replaced host"} {
		t.Run(change, func(t *testing.T) {
			f := newRouteActionsTestFixture(t)
			ctx := context.Background()
			otherOwner := createPreRetirementTestUser(t, f.store, 4, 20_000, 40_000)
			capacity := app.Capacity{CPUMilli: 10_000, MemMiB: 20_000}
			firstHost := createTestHost(t, ctx, f.store, otherOwner.ID, capacity, nil)
			secondHost := createTestHost(t, ctx, f.store, otherOwner.ID, capacity, nil)
			for _, hostID := range []string{firstHost.ID, secondHost.ID} {
				_, err := f.store.UpsertHostMember(ctx, host.Member{HostID: hostID, OwnerID: otherOwner.ID,
					UserID: f.ownerID, Permissions: []host.Permission{host.PermissionDesktopControl}})
				if err != nil {
					t.Fatal(err)
				}
			}
			creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
			target := creator.createTask(t, f.ownerID, "existing shared host task")
			if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused',host_id=$2 WHERE id=$1`, target.ID, firstHost.ID); err != nil {
				t.Fatal(err)
			}
			claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, "task-candidate-host-change-001",
				"请创建一项独立任务", app.ConversationRoutingInput{}))
			snapshot, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
			if err != nil || snapshot.SnapshotID == "" || len(snapshot.Candidates) != 1 {
				t.Fatalf("capture snapshot: %+v %v", snapshot, err)
			}
			setupMainTaskEvidence(t, f, claim, target.ID, "existing shared host task", task.StatusPaused, 0, true, snapshot.SnapshotID)
			identityValue := app.ConversationMainAgentIdentityForClaim(claim)
			createCall := app.ModelToolCall{CallID: "host-change-create-001", Name: app.MainConversationCreateTaskToolName,
				Arguments: fmt.Sprintf(`{"snapshot_id":%q,"candidate_call_id":"tasks_call_1","title":"New work","objective":"Do independent work","done_when":"The result is ready"}`, snapshot.SnapshotID)}
			digest, err := app.MainConversationToolRequestDigest(createCall)
			if err != nil {
				t.Fatal(err)
			}
			modelID := "host-change-model-001"
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.store.pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO model_call_ledger(owner_id,source,call_id,request_digest,model_id,provider_model,reserved_tokens,state)
VALUES ($1,'route',$2,decode(repeat('01',32),'hex'),'p1234567','test',10,'dispatched')`, f.ownerID, modelID)
			exec(`INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
 call_id,request_digest,model_id,model_version,state,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest)
VALUES ($1,$2::uuid,$3,$3,$4,$5,1,1,$6,decode(repeat('01',32),'hex'),'p1234567',clock_timestamp(),
 'settled','model-worker',1,decode('01','hex'),decode(repeat('02',32),'hex'))`, claim.Message.ID, f.instanceID,
				f.ownerID, f.conversation.ID, identityValue.SessionID, modelID)
			exec(`INSERT INTO conversation_main_agent_issued_tool_calls
(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
				claim.Message.ID, identityValue.SessionID, f.ownerID, createCall.CallID, modelID, createCall.Name, digest)
			dispatch := app.MainConversationToolCall{Claim: claim, Identity: identityValue, ThroughSequence: 1,
				ModelCallID: modelID, Call: createCall, RequestDigest: digest}
			if _, err := f.store.PrepareMainConversationToolCall(ctx, dispatch); err != nil {
				t.Fatal(err)
			}
			if err := f.store.BeginMainConversationToolCall(ctx, dispatch); err != nil {
				t.Fatal(err)
			}
			if change == "revoked grant" {
				exec(`UPDATE host_members SET revoked_at=clock_timestamp() WHERE host_id=$1 AND user_id=$2`, firstHost.ID, f.ownerID)
			} else {
				exec(`UPDATE tasks SET host_id=$2 WHERE id=$1`, target.ID, secondHost.ID)
			}
			if err := f.store.ValidateConversationTaskCandidateSnapshot(ctx, claim, snapshot.SnapshotID); err == nil {
				t.Fatal("stale or revoked Host snapshot validated")
			}
			command, err := app.ParseMainConversationCreateTaskCommand(claim, createCall)
			if err != nil {
				t.Fatal(err)
			}
			if created, err := f.store.CreateConversationTaskHandoff(ctx, command); err == nil {
				t.Fatalf("stale or revoked Host snapshot created Task: %+v", created)
			}
			var count int
			if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE conversation_id=$1`, f.conversation.ID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("rejected handoff created work: count=%d err=%v", count, err)
			}
		})
	}
}
