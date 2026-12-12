package postgres

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

type privacyTaskSSEVerifier struct {
	app.Verifier
	principal identity.Principal
}

func (v privacyTaskSSEVerifier) VerifySession(context.Context, string) (identity.Principal, error) {
	return v.principal, nil
}

func openPrivacyTaskSSE(t *testing.T, store *Store, principal identity.Principal, taskID string, cursor int64) (*bufio.Reader, func()) {
	t.Helper()
	authorization := projectConversationTestAuthorization{}
	principal.Scopes = nil
	tasks, err := app.NewTaskService(store, authorization, authorization)
	if err != nil {
		t.Fatal(err)
	}
	router, err := api.New(api.Deps{
		Hosts: unusedWorkspaceSyncHostService{}, TLSAuthorizer: unusedWorkspaceSyncTLSAuthorizer{},
		Verifier: privacyTaskSSEVerifier{principal: principal}, Auth: clientLoginHTTPAuth{}, Tasks: tasks, MCPDisabled: true,
	}, api.Options{
		Logger: zap.NewNop(), Metrics: prometheus.NewRegistry(), APIMaxBodyBytes: 1 << 20, MCPMaxBodyBytes: 1 << 20,
		SessionTTL: 12 * time.Hour, HostScheme: "https", PortalDomain: "portal.example.test",
		HostSuffix: "example-hosts.test", PreviewPortMin: 1024,
		PortalFiles: fstest.MapFS{"admin/index.html": &fstest.MapFile{Data: []byte("<html>admin</html>")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/api/tasks/%s/events?after=%d", server.URL, taskID, cursor), nil)
	if err != nil {
		server.Close()
		cancel()
		t.Fatal(err)
	}
	credential, _, err := identity.NewCredential(identity.KindSession, principal.TokenID)
	if err != nil {
		server.Close()
		cancel()
		t.Fatal(err)
	}
	request.Host = "portal.example.test"
	request.AddCookie(&http.Cookie{Name: "ch_portal", Value: credential})
	response, err := server.Client().Do(request) //nolint:bodyclose // closed by returned cleanup function
	if err != nil {
		server.Close()
		cancel()
		t.Fatalf("open Task event subscription: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		_ = response.Body.Close()
		server.Close()
		cancel()
		t.Fatalf("open Task event subscription: status=%d body=%s", response.StatusCode, body)
	}
	return bufio.NewReader(response.Body), func() { _ = response.Body.Close(); cancel(); server.Close() }
}

func TestMainAgentPrivacyRevocationsDoNotUseBusinessTriggers(t *testing.T) {
	store, _ := newTemporaryStore(t)
	var triggers, functions int
	if err := store.pool.QueryRow(context.Background(), `SELECT
 (SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace
  WHERE n.nspname=current_schema() AND NOT t.tgisinternal AND t.tgname IN
  ('main_agent_personal_privacy_revocation','main_agent_token_privacy_revocation','main_agent_project_privacy_revocation')),
 (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname=current_schema() AND p.proname IN
  ('record_main_agent_personal_privacy_revocation','record_main_agent_token_privacy_revocation','record_main_agent_project_privacy_revocation'))`).
		Scan(&triggers, &functions); err != nil || triggers != 0 || functions != 0 {
		t.Fatalf("privacy business triggers=%d functions=%d err=%v", triggers, functions, err)
	}
}

func TestPrivacyBlockHelperIsAtomicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	submission := newTestTaskSubmission(t, f.ownerID, "", "privacy-helper-task", "测试任务")
	submission.Task.ConversationID, submission.Message.ConversationID = f.conversation.ID, f.conversation.ID
	created, err := f.store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.ID
	var previousEvent, before int64
	if err := f.store.pool.QueryRow(ctx, `SELECT event_seq FROM tasks WHERE id=$1`, taskID).Scan(&previousEvent); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT last_sequence FROM account_change_counters WHERE service_instance_id=$1::uuid AND owner_id=$2`,
		f.instanceID, f.ownerID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	rolledBack := errors.New("test rollback")
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, f.conversation.ID); err != nil {
			return err
		}
		changed, err := markTaskConversationDeliveryBlockedInTx(ctx, tx, taskID, f.ownerID)
		if err != nil || !changed {
			t.Fatalf("first block: changed=%t err=%v", changed, err)
		}
		return rolledBack
	}); !errors.Is(err, rolledBack) {
		t.Fatalf("privacy block did not roll back: %v", err)
	}
	var reason, status string
	var sequence int64
	if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(conversation_delivery_blocked_reason,''),status,event_seq FROM tasks WHERE id=$1`, taskID).
		Scan(&reason, &status, &sequence); err != nil || reason != "" || status != "queued" || sequence != previousEvent {
		t.Fatalf("rollback left Task state reason=%q status=%q event=%d err=%v", reason, status, sequence, err)
	}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, f.conversation.ID); err != nil {
			return err
		}
		changed, err := markTaskConversationDeliveryBlockedInTx(ctx, tx, taskID, f.ownerID)
		if err != nil || !changed {
			t.Fatalf("commit privacy block: changed=%t err=%v", changed, err)
		}
		changed, err = markTaskConversationDeliveryBlockedInTx(ctx, tx, taskID, f.ownerID)
		if err != nil || changed {
			t.Fatalf("replayed privacy block: changed=%t err=%v", changed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var events, changes int
	if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(t.conversation_delivery_blocked_reason,''),t.status,t.event_seq,
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.sequence=$2+1 AND e.event_type='task.status'
 AND e.payload=jsonb_build_object('status','queued','reason','privacy_context_blocked')),
(SELECT count(*) FROM account_change_log c WHERE c.service_instance_id=$3::uuid AND c.owner_id=$4
 AND c.object_type='task' AND c.object_id=t.id AND c.change_sequence>$5) FROM tasks t WHERE t.id=$1`,
		taskID, previousEvent, f.instanceID, f.ownerID, before).Scan(&reason, &status, &sequence, &events, &changes); err != nil ||
		reason != "privacy_context_blocked" || status != "queued" || sequence != previousEvent+1 || events != 1 || changes != 1 {
		t.Fatalf("commit reason=%q status=%q event=%d events=%d changes=%d err=%v", reason, status, sequence, events, changes, err)
	}
}

// Stage/delivery rows and the legacy source-kind are synthetic here. They
// exercise an exact persisted message-id reference, not the current product's
// ability to put an ordinary MA10 fragment into a Task context.
func TestPrivacyRevocationMaterializesOnlyInheritedLiveTasksAndSyncsAtomically(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"原始偏好","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 901, preference, 0)); err != nil {
		t.Fatal(err)
	}
	submit := func(key string) string {
		t.Helper()
		submission := newTestTaskSubmission(t, f.ownerID, "", key, "测试任务")
		submission.Task.ConversationID = f.conversation.ID
		submission.Message.ConversationID = f.conversation.ID
		result, err := f.store.SubmitTask(ctx, submission)
		if err != nil {
			t.Fatal(err)
		}
		return result.Task.ID
	}
	unrelatedID := submit("privacy-unrelated-task")
	claim := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, f.conversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "privacy-source-turn")
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, &preferences); err != nil {
		t.Fatal(err)
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	stageID, replyID := "reply_"+strings.Repeat("a", 64), mustID(t, domain.NewMessageID)
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, conversation.Message{ID: replyID, OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleAssistant, Content: "已经发布的结果片段",
			SourceKind: "legacy_instant", DeliveryStatus: conversation.DeliveryApplied}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO main_agent_reply_stages
(stage_id,service_instance_id,owner_id,actor_id,conversation_id,message_id,session_id,agent_id,agent_generation,
 authorization_version,checkpoint_through,checkpoint_digest,source_bytes,source_digest,state,next_chunk,total_bytes,chain_digest,
 verified_receipt,next_delivery_chunk,next_delivery_batch,delivered_bytes)
VALUES ($1,$2::uuid,$3,$3,$4,$5,$6,$7,$8,1,0,decode(repeat('11',32),'hex'),20,decode(repeat('12',32),'hex'),
 'delivering',1,20,decode(repeat('13',32),'hex'),decode(repeat('14',29),'hex'),1,1,20)`, stageID,
			f.instanceID, f.ownerID, f.conversation.ID, claim.Message.ID, identity.SessionID, identity.AgentID, identity.Generation)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO main_agent_reply_stage_deliveries
(stage_id,batch_index,first_chunk,next_chunk,content_bytes,content_digest,message_id)
VALUES ($1,0,0,1,20,decode(repeat('15',32),'hex'),$2)`, stageID, replyID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	relatedID := submit("privacy-inherited-task")
	completedID := submit("privacy-completed-task")
	var eventCursor int64
	if err := f.store.pool.QueryRow(ctx, `SELECT event_seq FROM tasks WHERE id=$1`, relatedID).Scan(&eventCursor); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='completed',finished_at=clock_timestamp() WHERE id=$1`, completedID); err != nil {
		t.Fatal(err)
	}
	var included bool
	if err := f.store.pool.QueryRow(ctx, `SELECT payload->'conversation_context'->'message_ids' @> jsonb_build_array($2::text)
FROM task_events WHERE task_id=$1 AND sequence=1`, relatedID, replyID).Scan(&included); err != nil || !included {
		t.Fatalf("Task did not inherit the delivered fragment: included=%t err=%v", included, err)
	}
	var before int64
	if err := f.store.pool.QueryRow(ctx, `SELECT last_sequence FROM account_change_counters WHERE service_instance_id=$1::uuid AND owner_id=$2`,
		f.instanceID, f.ownerID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	preference.Body = json.RawMessage(`{"content":"替换偏好","category":"preference"}`)
	mutation := personalContentMutationForTest(t, f.ownerID, 902, preference, 1)
	taskLock, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taskLock.Rollback(ctx) }()
	if _, err := taskLock.Exec(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, relatedID); err != nil {
		t.Fatal(err)
	}
	_, err = f.store.ApplyPersonalMutation(ctx, principal, mutation)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("contended Task did not roll back privacy mutation: %v", err)
	}
	var revoked int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM main_agent_turn_privacy_revocations WHERE message_id=$1`, claim.Message.ID).
		Scan(&revoked); err != nil || revoked != 0 {
		t.Fatalf("failed mutation left a revocation: count=%d err=%v", revoked, err)
	}
	if err := taskLock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	stream, closeStream := openPrivacyTaskSSE(t, f.store, principal, relatedID, eventCursor)
	defer closeStream()
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		t.Fatalf("same mutation was not idempotent: %v", err)
	}
	var frame strings.Builder
	for {
		line, err := stream.ReadString('\n')
		if err != nil {
			t.Fatalf("read subscribed Task status event: %v", err)
		}
		frame.WriteString(line)
		if line == "\n" {
			break
		}
	}
	if !strings.Contains(frame.String(), "event: task.status\n") ||
		!strings.Contains(frame.String(), fmt.Sprintf(`"sequence":%d`, eventCursor+1)) ||
		!strings.Contains(frame.String(), `"payload":{}`) || strings.Contains(frame.String(), "原始偏好") {
		t.Fatalf("subscription did not receive a safe status change: %q", frame.String())
	}
	for _, item := range []struct {
		id      string
		blocked bool
	}{{relatedID, true}, {unrelatedID, false}, {completedID, false}} {
		var reason string
		var changes, events int
		if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(t.conversation_delivery_blocked_reason,''),
(SELECT count(*) FROM account_change_log c WHERE c.service_instance_id=$2::uuid AND c.owner_id=$3
 AND c.object_type='task' AND c.object_id=t.id AND c.change_sequence>$4),
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.event_type='task.status' AND e.payload->>'reason'='privacy_context_blocked')
 FROM tasks t WHERE t.id=$1`, item.id, f.instanceID, f.ownerID, before).Scan(&reason, &changes, &events); err != nil {
			t.Fatal(err)
		}
		if item.blocked != (reason == "privacy_context_blocked") || changes != boolInt(item.blocked) || events != boolInt(item.blocked) {
			t.Fatalf("Task %s blocked=%q sync changes=%d status events=%d", item.id, reason, changes, events)
		}
	}
	page, err := f.store.GetTaskEventPage(ctx, f.ownerID, relatedID, eventCursor, 10)
	if err != nil || page.Status != "queued" || page.ConversationDeliveryBlockedReason != "privacy_context_blocked" ||
		page.CurrentSequence != eventCursor+1 || len(page.Items) != 1 || page.Items[0].Type != "task.status" ||
		page.Items[0].Sequence != eventCursor+1 || string(page.Items[0].Payload) != "{}" {
		t.Fatalf("subscribed Task cannot read a safe change at its prior cursor: page=%+v err=%v", page, err)
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func TestPrivacyRevocationMaterializesOnlyExactHandoffTask(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"原始偏好","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 911, preference, 0)); err != nil {
		t.Fatal(err)
	}
	submit := func(key string) string {
		t.Helper()
		submission := newTestTaskSubmission(t, f.ownerID, "", key, "测试任务")
		submission.Task.ConversationID, submission.Message.ConversationID = f.conversation.ID, f.conversation.ID
		result, err := f.store.SubmitTask(ctx, submission)
		if err != nil {
			t.Fatal(err)
		}
		return result.Task.ID
	}
	relatedID, unrelatedID, completedID := submit("handoff-privacy-related"), submit("handoff-privacy-unrelated"), submit("handoff-privacy-completed")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='completed',finished_at=clock_timestamp() WHERE id=$1`, completedID); err != nil {
		t.Fatal(err)
	}
	claim := privacyFenceTestClaim(t, f.store, f.instanceID, f.ownerID, f.ownerID, f.conversation.ID,
		f.authorization, app.ConversationRoutingInput{}, "handoff-privacy-turn")
	preferences, err := app.LoadConversationRoutePersonalPreferences(ctx, claim, f.store)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.BeginMainAgentTurnPrivacyFence(ctx, claim, &preferences); err != nil {
		t.Fatal(err)
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	candidates, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || candidates.SnapshotID == "" {
		t.Fatalf("capture handoff candidates: %v", err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.store.pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	modelID := "handoff-privacy-model"
	exec(`INSERT INTO model_call_ledger(owner_id,source,call_id,request_digest,model_id,provider_model,reserved_tokens,state)
VALUES ($1,'route',$2,decode(repeat('01',32),'hex'),'p1234567','test',10,'dispatched')`, f.ownerID, modelID)
	exec(`INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
 call_id,request_digest,model_id,model_version,state,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest)
VALUES ($1,$2::uuid,$3,$3,$4,$5,1,1,$6,decode(repeat('01',32),'hex'),'p1234567',clock_timestamp(),
 'settled','model-worker',1,decode('01','hex'),decode(repeat('02',32),'hex'))`,
		claim.Message.ID, f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, modelID)
	link := func(callID, taskID string) {
		t.Helper()
		exec(`INSERT INTO conversation_main_agent_issued_tool_calls(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest)
VALUES ($1,$2,$3,$4,$5,'create_task',decode(repeat('03',32),'hex'))`, claim.Message.ID, identity.SessionID, f.ownerID, callID, modelID)
		exec(`INSERT INTO conversation_main_agent_tool_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,checkpoint_through_sequence,
 authorization_version,call_id,model_call_id,tool_name,request_digest,state,dispatch_lease_owner,dispatch_lease_version)
VALUES ($1,$2::uuid,$3,$3,$4,$5,1,1,$6,$7,'create_task',decode(repeat('03',32),'hex'),'dispatched','tool-worker',1)`,
			claim.Message.ID, f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, callID, modelID)
		exec(`INSERT INTO conversation_task_handoffs
(message_id,owner_id,actor_id,conversation_id,session_id,call_id,task_id,candidate_snapshot_id,candidate_snapshot_digest,
 task_revision,authorization_version,checkpoint_through_sequence)
SELECT $1,$2,$2,$3,$4,$5,$6,snapshot_id,candidate_digest,0,1,1
FROM conversation_task_candidate_snapshots WHERE snapshot_id=$7`, claim.Message.ID, f.ownerID, f.conversation.ID,
			identity.SessionID, callID, taskID, candidates.SnapshotID)
	}
	link("handoff-privacy-related-call", relatedID)
	link("handoff-privacy-completed-call", completedID)
	if _, err := f.store.pool.Exec(ctx, `UPDATE main_agent_turn_privacy_fences SET state='completed' WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	var before int64
	if err := f.store.pool.QueryRow(ctx, `SELECT last_sequence FROM account_change_counters WHERE service_instance_id=$1::uuid AND owner_id=$2`,
		f.instanceID, f.ownerID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	preference.Body = json.RawMessage(`{"content":"替换偏好","category":"preference"}`)
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 912, preference, 1)); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		id      string
		blocked bool
	}{{relatedID, true}, {unrelatedID, false}, {completedID, false}} {
		var reason string
		var changes, events int
		if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(t.conversation_delivery_blocked_reason,''),
(SELECT count(*) FROM account_change_log c WHERE c.service_instance_id=$2::uuid AND c.owner_id=$3
 AND c.object_type='task' AND c.object_id=t.id AND c.change_sequence>$4),
(SELECT count(*) FROM task_events e WHERE e.task_id=t.id AND e.event_type='task.status' AND e.payload->>'reason'='privacy_context_blocked')
 FROM tasks t WHERE t.id=$1`, item.id, f.instanceID, f.ownerID, before).Scan(&reason, &changes, &events); err != nil {
			t.Fatal(err)
		}
		if item.blocked != (reason == "privacy_context_blocked") || changes != boolInt(item.blocked) || events != boolInt(item.blocked) {
			t.Fatalf("Task %s blocked=%q sync changes=%d status events=%d", item.id, reason, changes, events)
		}
	}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, f.conversation.ID).Scan(&id); err != nil {
			return err
		}
		blocked, err := conversationPrivacyContextBlockedForActorInTx(ctx, tx, f.ownerID, f.ownerID, f.conversation.ID)
		if err != nil || blocked {
			t.Fatalf("completed Turn incorrectly blocked the whole conversation: blocked=%t err=%v", blocked, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPrivacyRevocationMaterializesTaskWithInheritedSummaryMemory(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID, Scopes: []identity.Scope{identity.ScopeTaskRead, identity.ScopeTaskSubmit}}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"原始偏好","category":"preference"}`)}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, f.ownerID, 921, preference, 0)); err != nil {
		t.Fatal(err)
	}
	unrelatedSubmission := newTestTaskSubmission(t, f.ownerID, "", "privacy-summary-unrelated", "无关任务")
	unrelatedSubmission.Task.ConversationID, unrelatedSubmission.Message.ConversationID = f.conversation.ID, f.conversation.ID
	unrelated, err := f.store.SubmitTask(ctx, unrelatedSubmission)
	if err != nil {
		t.Fatal(err)
	}
	prior := f.receive(t, "privacy-summary-prior", "已确认的对话内容", app.ConversationRoutingInput{})
	priorSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	priorSnapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, prior, priorSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "已收到。"}); err != nil {
		t.Fatal(err)
	}
	current := f.receive(t, "privacy-summary-task", "使用已确认内容", app.ConversationRoutingInput{})
	summaryIdentity, err := app.ConversationSummaryScopeForClaim(current)
	if err != nil {
		t.Fatal(err)
	}
	memorySource := app.ConversationSummarySource{Kind: app.ConversationSummarySourceMemory, ID: preference.ObjectID,
		ObjectType: personal.ObjectTypeMemory, Version: 1}
	memorySource.SHA256 = app.ConversationSummaryMemorySourceDigest(summaryIdentity, memorySource)
	commitRouteTestSummary(t, f, current, 0, "最初的偏好摘要", []app.ConversationSummarySource{memorySource})
	commitRouteTestSummary(t, f, current, 1, "继承历史摘要", []app.ConversationSummarySource{
		conversationSummaryMessageSource(prior.Message.ID, prior.Message.Content, prior.Message.Sequence),
	})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, current)
	if err != nil || snapshot.Summary == nil || snapshot.Summary.Version != 2 {
		t.Fatalf("load inherited summary: %v", err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, current, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var completedID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, current.Message.ID).Scan(&completedID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='completed',finished_at=clock_timestamp() WHERE id=$1`, completedID); err != nil {
		t.Fatal(err)
	}
	completedClaim := f.receive(t, "privacy-summary-completed", "根据已确认内容执行另一个任务", app.ConversationRoutingInput{})
	completedSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, completedClaim)
	if err != nil || completedSnapshot.Summary == nil || completedSnapshot.Summary.Version != 2 {
		t.Fatalf("load completed Task summary: %v", err)
	}
	completedSnapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, completedClaim, completedSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, completedClaim.Message.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	var fences int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM main_agent_turn_privacy_fences WHERE conversation_id=$1`, f.conversation.ID).
		Scan(&fences); err != nil || fences != 0 {
		t.Fatalf("summary test requires no Turn fence: count=%d err=%v", fences, err)
	}
	var before int64
	if err := f.store.pool.QueryRow(ctx, `SELECT last_sequence FROM account_change_counters WHERE service_instance_id=$1::uuid AND owner_id=$2`,
		f.instanceID, f.ownerID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	preference.Body = json.RawMessage(`{"content":"已撤回偏好","category":"preference"}`)
	mutation := personalContentMutationForTest(t, f.ownerID, 922, preference, 1)
	conversationLock, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conversationLock.Rollback(ctx) }()
	if _, err := conversationLock.Exec(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, f.conversation.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.store.ApplyPersonalMutation(ctx, principal, mutation)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("summary revocation must serialize with conversation work: %v", err)
	}
	if err := conversationLock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		t.Fatal(err)
	}
	var reason string
	var changes int
	if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(t.conversation_delivery_blocked_reason,''),
(SELECT count(*) FROM account_change_log c WHERE c.service_instance_id=$2::uuid AND c.owner_id=$3
 AND c.object_type='task' AND c.object_id=t.id AND c.change_sequence>$4) FROM tasks t WHERE t.id=$1`,
		taskID, f.instanceID, f.ownerID, before).Scan(&reason, &changes); err != nil || reason != "privacy_context_blocked" || changes != 1 {
		t.Fatalf("summary-inherited Task blocked=%q sync changes=%d err=%v", reason, changes, err)
	}
	for _, id := range []string{unrelated.Task.ID, completedID} {
		if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(conversation_delivery_blocked_reason,'') FROM tasks WHERE id=$1`, id).
			Scan(&reason); err != nil || reason != "" {
			t.Fatalf("unrelated or completed Task was blocked: id=%s reason=%q err=%v", id, reason, err)
		}
	}
}

func TestPrivacySummaryRevocationSerializesWithRealTaskAdmission(t *testing.T) {
	ctx := context.Background()
	route := newRouteActionsTestFixture(t)
	principal := identity.Principal{UserID: route.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: route.authorization.TokenID}
	preference := personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global",
		Body: json.RawMessage(`{"content":"原始偏好","category":"preference"}`)}
	if _, err := route.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, route.ownerID, 931, preference, 0)); err != nil {
		t.Fatal(err)
	}
	setting := personal.Object{ObjectType: personal.ObjectTypeSkillSetting, ObjectID: "builtin_memory",
		Body: json.RawMessage(`{"enabled":true}`)}
	if _, err := route.store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, route.ownerID, 930, setting, 0)); err != nil {
		t.Fatal(err)
	}
	claim := route.receive(t, "privacy-admission-summary", "记录偏好", app.ConversationRoutingInput{})
	summaryIdentity, err := app.ConversationSummaryScopeForClaim(claim)
	if err != nil {
		t.Fatal(err)
	}
	source := app.ConversationSummarySource{Kind: app.ConversationSummarySourceMemory, ID: preference.ObjectID,
		ObjectType: personal.ObjectTypeMemory, Version: 1}
	source.SHA256 = app.ConversationSummaryMemorySourceDigest(summaryIdentity, source)
	commitRouteTestSummary(t, route, claim, 0, "已记录偏好", []app.ConversationSummarySource{source})
	snapshot, err := route.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := route.store.ApplyConversationRoute(ctx, claim, snapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "已记录。"}); err != nil {
		t.Fatal(err)
	}
	taskClaim := route.receive(t, "privacy-summary-admission-task", "执行独立任务", app.ConversationRoutingInput{})
	taskSnapshot, err := route.store.LoadConversationRouteSnapshot(ctx, taskClaim)
	if err != nil || taskSnapshot.Summary == nil || taskSnapshot.Summary.Version != 1 {
		t.Fatalf("load the Task summary: %v", err)
	}
	taskSnapshot.Context.ModelID = "p1234567"
	if err := route.store.ApplyConversationRoute(ctx, taskClaim, taskSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var submittedID *string
	if err := route.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, taskClaim.Message.ID).
		Scan(&submittedID); err != nil || submittedID == nil {
		t.Fatalf("summary-backed request did not create a Task: id=%v err=%v", submittedID, err)
	}
	claimed, found, err := route.store.ClaimNextTask(ctx, "privacy-summary-worker", time.Minute)
	if err != nil || !found {
		var state, result string
		_ = route.store.pool.QueryRow(ctx, `SELECT status,COALESCE(result,'') FROM tasks WHERE id=$1`, *submittedID).
			Scan(&state, &result)
		t.Fatalf("claim summary-backed Task: found=%t status=%q result=%q err=%v", found, state, result, err)
	}
	key := make([]byte, 32)
	key[0] = 0x53
	authenticator, err := app.NewAgentStopAuthenticator("privacy-summary-supervisor", key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(route.store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	nonce[0] = 0x39
	lease, replayed, err := instances.Start(ctx, app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		AgentInstanceID: "privacy-summary-agent", AgentSessionID: "privacy-summary-session", SupervisorID: "privacy-summary-supervisor",
		LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version, AuthorizationVersion: claimed.Authorization.Version,
		EngineVersion: "0.2.0-rc.2", ProfileVersion: "v1",
	}, SupervisorNonce: nonce, LeaseDuration: app.MaxAgentLease})
	if err != nil || replayed {
		t.Fatalf("start summary-backed Task: replayed=%t err=%v", replayed, err)
	}
	modelFence := app.ModelTaskFence{TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		AgentInstanceID: lease.Fence.AgentInstanceID, AgentGeneration: lease.Fence.AgentGeneration,
		AgentSessionID: lease.Fence.AgentSessionID, AgentRootSessionID: lease.Fence.AgentSessionID,
		LeaseOwner: lease.Fence.LeaseOwner, LeaseVersion: lease.Fence.LeaseVersion,
		AuthorizationVersion: lease.Fence.AuthorizationVersion, ThroughSequence: 0,
		EngineVersion: lease.Fence.EngineVersion, ProfileVersion: lease.Fence.ProfileVersion}
	f := s03AgentTaskFixture{route: route, task: claimed, fence: lease.Fence, modelFence: modelFence}
	saveS03RootCheckpoint(t, f, 0, 0, nil)
	var summaryVersion int64
	var fences int
	if err := route.store.pool.QueryRow(ctx, `SELECT (payload#>>'{conversation_context,summary,version}')::bigint,
(SELECT count(*) FROM main_agent_turn_privacy_fences WHERE conversation_id=$2)
FROM task_events WHERE task_id=$1 AND sequence=1`, f.task.ID, f.task.ConversationID).
		Scan(&summaryVersion, &fences); err != nil || summaryVersion != 1 || fences != 0 {
		t.Fatalf("Task did not pin the summary without a Turn fence: version=%d fences=%d err=%v", summaryVersion, fences, err)
	}
	// SHARE permits reads but pauses the actual admission INSERT after its
	// transaction has taken the conversation privacy lock.
	barrier, err := route.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = barrier.Rollback(ctx) }()
	if _, err := barrier.Exec(ctx, `LOCK TABLE task_agent_tool_call_admissions IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	type admissionResult struct {
		admission app.AgentToolCallAdmission
		err       error
	}
	done := make(chan admissionResult, 1)
	go func() {
		admission, err := route.store.AdmitAgentToolCall(ctx, f.call("summary-privacy-race", "web_search", `{"query":"public"}`), false)
		done <- admissionResult{admission: admission, err: err}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := route.store.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='relation'
 AND relation='task_agent_tool_call_admissions'::regclass AND mode='RowExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("Task admission did not reach the transaction barrier: %+v", result)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("Task admission did not reach the transaction barrier")
		}
		time.Sleep(10 * time.Millisecond)
	}
	preference.Body = json.RawMessage(`{"content":"已撤回偏好","category":"preference"}`)
	mutation := personalContentMutationForTest(t, route.ownerID, 932, preference, 1)
	_, err = route.store.ApplyPersonalMutation(ctx, principal, mutation)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("revocation did not serialize with actual Task admission: %v", err)
	}
	stored, err := route.store.GetPersonalObject(ctx, principal, personal.ObjectTypeMemory, preference.ObjectID)
	if err != nil || stored.Revision != 1 || !strings.Contains(string(stored.Body), "原始偏好") {
		t.Fatalf("failed revocation modified memory: revision=%d err=%v", stored.Revision, err)
	}
	if err := barrier.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err != nil || result.admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("admission did not finish after releasing its barrier: %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Task admission did not finish after releasing its barrier")
	}
	if _, err := route.store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		t.Fatalf("retrying the same memory mutation failed: %v", err)
	}
	var reason string
	if err := route.store.pool.QueryRow(ctx, `SELECT COALESCE(conversation_delivery_blocked_reason,'') FROM tasks WHERE id=$1`, f.task.ID).
		Scan(&reason); err != nil || reason != "privacy_context_blocked" {
		t.Fatalf("retried revocation did not block the inherited Task: reason=%q err=%v", reason, err)
	}
	if _, err := route.store.AdmitAgentToolCall(ctx, f.call("summary-privacy-after", "web_search", `{"query":"public"}`), false); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("a new Task call was admitted after summary revocation: %v", err)
	}
}
