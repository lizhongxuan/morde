package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
	"morde/server/internal/worker"
)

type routeModelClientTest struct {
	calls         atomic.Int32
	started       chan struct{}
	release       chan struct{}
	err           error
	reply         string
	secondReply   string
	thirdReply    string
	allowRepeated bool
}

type coordinatorRouteGatewayTest struct {
	t       *testing.T
	gateway *app.ModelGatewayService
}

type cancelRouteContextAfterClassification struct {
	app.ConversationRouteClassifier
	cancel context.CancelFunc
}

func (c cancelRouteContextAfterClassification) ClassifyConversationRoute(ctx context.Context, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext) (app.ConversationRouteDecision, error) {
	decision, err := c.ConversationRouteClassifier.ClassifyConversationRoute(ctx, claim, value)
	c.cancel()
	return decision, err
}

func (m coordinatorRouteGatewayTest) ResolveConversationRouteModel(ctx context.Context, claim app.ConversationRouteClaim) (string, error) {
	return m.gateway.ResolveConversationRouteModel(ctx, claim)
}

func (m coordinatorRouteGatewayTest) ClassifyConversationRoute(ctx context.Context, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext) (app.ConversationRouteDecision, error) {
	request, err := app.ConversationRouteModelRequest(value)
	if err != nil {
		return app.ConversationRouteDecision{}, err
	}
	raw := routeCoordinatorRequestRaw(m.t, value.ModelID, request.Instructions, request.Input[0].Text)
	response, err := m.gateway.CompleteConversationCoordinatorModel(ctx, claim, value,
		fmt.Sprintf("coord_session_%08d", claim.RouteAttempt), 0, raw)
	if err != nil {
		return app.ConversationRouteDecision{}, err
	}
	decision := app.ParseConversationRouteDecisionForContext(response.Text, value)
	if !decision.InvalidOutput {
		decision.ModelOutput = response.Text
	}
	return decision, nil
}

func TestConversationRouteRepairsOneInvalidOutputWithSeparateMeteredCall(t *testing.T) {
	for _, test := range []struct {
		name              string
		secondReply       string
		wantFinal         string
		wantFailureReason string
		wantRouteDone     bool
	}{
		{name: "valid repair", secondReply: `{"action":"reply","task_id":"","question":"","reply":"你好。"}`, wantFinal: "routed", wantRouteDone: true},
		{name: "second invalid output fails without asking for clarification", secondReply: "still not json",
			wantFinal: "failed", wantFailureReason: "routing_action_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &routeModelClientTest{reply: "not json", secondReply: test.secondReply}
			store, gateway, _, claim, _ := routeModelFixture(t, false, client)
			if err := store.ReleaseConversationRoute(context.Background(), claim); err != nil {
				t.Fatal(err)
			}
			routeWorker, err := worker.NewConversationRouteWorker(worker.ConversationRouteWorkerOptions{
				Queue: store, Actions: store, Models: gateway, WorkerID: "invalid-output-repair-test",
				LeaseDuration: time.Minute, PollInterval: time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop(),
			})
			if err != nil {
				t.Fatal(err)
			}
			for attempt := 0; attempt < 4 && client.calls.Load() < 2; attempt++ {
				if found, err := routeWorker.RunOnce(context.Background()); err != nil || !found {
					t.Fatalf("route attempt %d: found=%t err=%v", attempt+1, found, err)
				}
			}
			if calls := client.calls.Load(); calls != 2 {
				t.Fatalf("provider calls = %d, want initial plus one repair", calls)
			}
			var state, failureReason, invalidDecision string
			var attempts, settled, invalid, firstCallAttempt, lastCallAttempt int64
			if err := store.pool.QueryRow(context.Background(), `SELECT r.state,r.route_attempt,r.failure_reason,
 (SELECT c.decision::text FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.state='settled' AND c.decision->>'invalid_output'='true' ORDER BY c.attempt LIMIT 1),
 (SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.state='settled'),
 (SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.state='settled' AND c.decision->>'invalid_output'='true'),
 (SELECT min(c.attempt) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.state='settled'),
 (SELECT max(c.attempt) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.state='settled')
				FROM conversation_message_routes r WHERE r.message_id=$1`, claim.Message.ID).
				Scan(&state, &attempts, &failureReason, &invalidDecision, &settled, &invalid, &firstCallAttempt, &lastCallAttempt); err != nil {
				t.Fatal(err)
			}
			wantInvalid := 1
			if !test.wantRouteDone {
				wantInvalid = 2
			}
			if state != test.wantFinal || failureReason != test.wantFailureReason || attempts < lastCallAttempt || settled != 2 || invalid != int64(wantInvalid) || lastCallAttempt-firstCallAttempt != 1 ||
				strings.Contains(invalidDecision, "not json") {
				t.Fatalf("route repair state=%q failure_reason=%q route_attempt=%d settled=%d invalid=%d call_attempts=%d,%d, want %q/%q/two distinct calls/%d invalid",
					state, failureReason, attempts, settled, invalid, firstCallAttempt, lastCallAttempt, test.wantFinal, test.wantFailureReason, wantInvalid)
			}
		})
	}
}

func TestConversationRouteFailureExplanationUsesSeparateMeteredPhase(t *testing.T) {
	client := &routeModelClientTest{reply: "not json", secondReply: "still not json",
		thirdReply: `{"action":"reply","acknowledge":false,"reply":"我没有启动这项工作，原消息已保留。请稍后重新发送。"}`}
	store, gateway, _, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()

	first, err := gateway.ClassifyConversationRoute(ctx, claim, value)
	if err != nil || !first.InvalidOutput || first.InvalidOutputCategory != "invalid_json" {
		t.Fatalf("initial route decision = %+v err=%v", first, err)
	}
	requeued, err := store.RequeueConversationRouteAfterInvalidOutput(ctx, claim)
	if err != nil || !requeued {
		t.Fatalf("invalid route output was not requeued once: requeued=%t err=%v", requeued, err)
	}
	repairClaim, found, err := store.ClaimConversationRoute(ctx, "failure-explanation-test", time.Minute)
	if err != nil || !found || repairClaim.Message.ID != claim.Message.ID || repairClaim.RouteAttempt == claim.RouteAttempt {
		t.Fatalf("claim bounded repair route: claim=%+v found=%t err=%v", repairClaim, found, err)
	}
	repairValue, err := store.LoadConversationRouteSnapshot(ctx, repairClaim)
	if err != nil {
		t.Fatal(err)
	}
	repairValue.Context.ModelID = value.ModelID
	repairValue.Context.RouteAttempt = repairClaim.RouteAttempt
	repairValue.Context.Repair = true
	second, err := gateway.ClassifyConversationRoute(ctx, repairClaim, repairValue.Context)
	if err != nil || !second.InvalidOutput || second.InvalidOutputCategory != "invalid_json" {
		t.Fatalf("repair route decision = %+v err=%v", second, err)
	}
	diagnosis := app.ConversationRouteFailureDiagnosis{Code: "invalid_model_output", OutputCategory: second.InvalidOutputCategory}
	wrongDiagnosis := app.ConversationRouteFailureDiagnosis{Code: "invalid_model_output", OutputCategory: "action_fields_invalid"}
	wrongContext := repairValue.Context
	wrongContext.FailureDiagnosis = &wrongDiagnosis
	if _, err := gateway.ClassifyConversationRoute(ctx, repairClaim, wrongContext); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("failure explanation with an unrelated diagnosis was accepted: %v", err)
	}
	repairValue.Context.FailureDiagnosis = &diagnosis
	explanation, err := gateway.ClassifyConversationRoute(ctx, repairClaim, repairValue.Context)
	if err != nil || explanation.InvalidOutput || explanation.Action != app.ConversationRouteReply {
		t.Fatalf("DSH failure explanation decision = %+v err=%v", explanation, err)
	}
	var normalCalls, explanationCalls, allCalls int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE phase='normal'),
count(*) FILTER (WHERE phase='failure_explanation'),count(*) FROM conversation_route_model_calls WHERE message_id=$1`, claim.Message.ID).
		Scan(&normalCalls, &explanationCalls, &allCalls); err != nil {
		t.Fatal(err)
	}
	if client.calls.Load() != 3 || normalCalls != 2 || explanationCalls != 1 || allCalls != 3 {
		t.Fatalf("route failure calls collided or were duplicated: provider=%d normal=%d explanation=%d total=%d",
			client.calls.Load(), normalCalls, explanationCalls, allCalls)
	}
}

func TestConversationRouteStatusWithoutExplicitReferencePersistsAuthorizedTarget(t *testing.T) {
	client := &routeModelClientTest{}
	store, gateway, principal, initialClaim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	initialSnapshot, err := store.LoadConversationRouteSnapshot(ctx, initialClaim)
	if err != nil {
		t.Fatal(err)
	}
	initialSnapshot.Context.ModelID = value.ModelID
	if err := store.ApplyConversationRoute(ctx, initialClaim, initialSnapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatalf("create status target Task: %v", err)
	}
	var targetTaskID string
	if err := store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, initialClaim.Message.ID).Scan(&targetTaskID); err != nil {
		t.Fatal(err)
	}

	content := "这个任务目前到哪一步？"
	input := initialClaim.Input
	requestHash, err := app.ConversationReceiptHash(initialClaim.Message.ConversationID, content, input)
	if err != nil {
		t.Fatal(err)
	}
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: initialClaim.Message.OwnerID,
		ActorID: principal.UserID, ConversationID: initialClaim.Message.ConversationID, Role: conversation.RoleUser, Content: content}
	if _, _, err := store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{Message: message,
		ServiceInstanceID: initialClaim.ServiceInstanceID, ClientID: "route-status-no-reference-001", Input: input,
		RequestHash: requestHash, Authorization: initialClaim.Authorization}); err != nil {
		t.Fatalf("accept status request without explicit Task reference: %v", err)
	}
	statusClaim, found, err := store.ClaimConversationRoute(ctx, "route-status-no-reference-worker", time.Minute)
	if err != nil || !found || statusClaim.Message.ID != message.ID || statusClaim.Input.ReferenceTaskID != "" {
		t.Fatalf("claim unreferenced status request: claim=%+v found=%t err=%v", statusClaim, found, err)
	}
	statusSnapshot, err := store.LoadConversationRouteSnapshot(ctx, statusClaim)
	if err != nil || len(statusSnapshot.Context.Candidates) != 1 || statusSnapshot.Context.Candidates[0].TaskID != targetTaskID {
		t.Fatalf("authorized status candidates=%+v err=%v", statusSnapshot.Context.Candidates, err)
	}
	statusSnapshot.Context.ModelID = value.ModelID
	client.reply = fmt.Sprintf(`{"action":"status","task_id":%q,"question":""}`, targetTaskID)
	decision, err := gateway.ClassifyConversationRoute(ctx, statusClaim, statusSnapshot.Context)
	if err != nil || decision.Action != app.ConversationRouteStatus || decision.TaskID != targetTaskID ||
		decision.ExpectedRevision != statusSnapshot.Context.Candidates[0].Revision {
		t.Fatalf("status decision=%+v err=%v", decision, err)
	}
	if err := store.ApplyConversationRoute(ctx, statusClaim, statusSnapshot, decision); err != nil {
		t.Fatalf("apply unreferenced status decision: %v", err)
	}
	var stored app.ConversationRouteDecision
	if err := store.pool.QueryRow(ctx, `SELECT decision FROM conversation_route_model_calls
WHERE message_id=$1 AND state='settled' AND phase='normal'`, message.ID).Scan(&stored); err != nil ||
		stored.Action != app.ConversationRouteStatus || stored.TaskID != targetTaskID ||
		stored.ExpectedRevision != decision.ExpectedRevision {
		t.Fatalf("persisted status decision=%+v want=%+v err=%v", stored, decision, err)
	}
	var taskStatus, routeState, delivery, messageTaskID, reply string
	var taskCount, stopCount int
	if err := store.pool.QueryRow(ctx, `SELECT t.status,r.state,m.delivery_status,COALESCE(m.task_id,''),
(SELECT count(*) FROM tasks WHERE conversation_id=$2),
(SELECT count(*) FROM task_stop_requests WHERE task_id=$1),
(SELECT content FROM conversation_messages WHERE conversation_id=$2 AND role='assistant' ORDER BY sequence DESC LIMIT 1)
FROM tasks t JOIN conversation_message_routes r ON r.message_id=$3 JOIN conversation_messages m ON m.id=r.message_id
WHERE t.id=$1`, targetTaskID, message.ConversationID, message.ID).
		Scan(&taskStatus, &routeState, &delivery, &messageTaskID, &taskCount, &stopCount, &reply); err != nil {
		t.Fatal(err)
	}
	if taskStatus != string(task.StatusQueued) || routeState != "routed" || delivery != string(conversation.DeliveryApplied) ||
		messageTaskID != "" || taskCount != 1 || stopCount != 0 || reply != "该任务正在等待执行。" {
		t.Fatalf("unreferenced status outcome task=%s route=%s delivery=%s message_task=%q tasks=%d stops=%d reply=%q",
			taskStatus, routeState, delivery, messageTaskID, taskCount, stopCount, reply)
	}
}

func TestConversationRouteModelToolDecisionRoutesLookupToDSHTask(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"tool","tool_name":"morde_web_search","tool_arguments":{"query":"日本央行利率政策"}}`}
	store, gateway, principal, claim, _ := routeModelFixture(t, false, client)
	ctx := context.Background()
	if err := store.ReleaseConversationRoute(ctx, claim); err != nil {
		t.Fatal(err)
	}
	// Keep the initial decision inside the fixed aggregation window even if a
	// loaded test runner pauses briefly before the first classification.
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes
SET aggregation_started_at=statement_timestamp()+interval '1 minute',
    aggregation_deadline=statement_timestamp()+interval '1 minute 350 milliseconds'
WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	routeWorker, err := worker.NewConversationRouteWorker(worker.ConversationRouteWorkerOptions{
		Queue: store, Actions: store, Models: gateway, WorkerID: "route-direct-tool-model-test",
		LeaseDuration: time.Minute, PollInterval: time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := routeWorker.RunOnce(ctx); err != nil || !found {
		t.Fatalf("run direct-tool route: found=%t err=%v", found, err)
	}
	if calls := client.calls.Load(); calls != 1 {
		t.Fatalf("controlled model calls = %d, want 1", calls)
	}

	var firstRouteState, aggregationState, firstTaskID, firstCallID, firstCallState, firstLedgerState, firstAction string
	var nextAttempt int64
	if err := store.pool.QueryRow(ctx, `SELECT r.state,r.aggregation_state,r.route_attempt,COALESCE(m.task_id,''),c.call_id,c.state,l.state,
COALESCE(c.decision->>'Action','')
FROM conversation_message_routes r
JOIN conversation_messages m ON m.id=r.message_id
JOIN conversation_route_model_calls c ON c.message_id=r.message_id AND c.phase='normal' AND c.attempt=$2
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE r.message_id=$1`, claim.Message.ID, claim.RouteAttempt).Scan(&firstRouteState, &aggregationState, &nextAttempt, &firstTaskID,
		&firstCallID, &firstCallState, &firstLedgerState, &firstAction); err != nil {
		t.Fatal(err)
	}
	if firstRouteState != "pending" || aggregationState != "waiting" || nextAttempt != claim.RouteAttempt+1 || firstTaskID != "" ||
		firstCallID == "" || firstCallState != "settled" || firstLedgerState != "settled" || firstAction != string(app.ConversationRouteNew) {
		t.Fatalf("lookup did not settle its first classification before aggregation: route=%q/%q attempt=%d task=%q call=%q/%q ledger=%q action=%q",
			firstRouteState, aggregationState, nextAttempt, firstTaskID, firstCallID, firstCallState, firstLedgerState, firstAction)
	}
	// Advance the isolated route to the far side of that same-size window;
	// production still performs the deadline check and claims the next attempt.
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes
SET aggregation_started_at=statement_timestamp()-interval '1 second',
    aggregation_deadline=statement_timestamp()-interval '650 milliseconds'
WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if found, err := routeWorker.RunOnce(ctx); err != nil || !found {
		t.Fatalf("finalize aggregated lookup route: found=%t err=%v", found, err)
	}
	if calls := client.calls.Load(); calls != 2 {
		t.Fatalf("controlled model calls = %d, want initial plus one aggregation classification", calls)
	}

	var routeState, deliveryStatus, sourceTaskID, taskStatus string
	var routeCallID, routeCallState, ledgerState, action string
	var finalAttempt int64
	var hidden, acknowledgementRequested bool
	if err := store.pool.QueryRow(ctx, `SELECT r.state,m.delivery_status,COALESCE(m.task_id,''),c.state,l.state,
COALESCE(c.decision->>'Action',''),COALESCE(t.status,''),r.route_attempt,c.call_id,
EXISTS(SELECT 1 FROM conversation_route_internal_tool_calls hidden WHERE hidden.task_id=t.id),r.acknowledgement_requested
FROM conversation_message_routes r
JOIN conversation_messages m ON m.id=r.message_id
JOIN conversation_route_model_calls c ON c.message_id=r.message_id AND c.phase='normal' AND c.attempt=r.route_attempt
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
LEFT JOIN tasks t ON t.id=m.task_id AND t.owner_id=m.owner_id
WHERE r.message_id=$1`, claim.Message.ID).Scan(&routeState, &deliveryStatus, &sourceTaskID,
		&routeCallState, &ledgerState, &action, &taskStatus, &finalAttempt, &routeCallID, &hidden, &acknowledgementRequested); err != nil {
		t.Fatal(err)
	}
	if finalAttempt != nextAttempt || routeCallID == "" || routeCallID == firstCallID {
		t.Fatalf("aggregation classification reused or drifted from its metered attempt: first=%q final=%q attempt=%d want=%d",
			firstCallID, routeCallID, finalAttempt, nextAttempt)
	}
	if routeState != "routed" || deliveryStatus != string(conversation.DeliveryApplied) || sourceTaskID == "" ||
		routeCallState != "settled" || ledgerState != "settled" || action != string(app.ConversationRouteNew) ||
		taskStatus != string(task.StatusQueued) || hidden || !acknowledgementRequested {
		t.Fatalf("lookup was not acknowledged and routed through a normal DSH Task: route=%q delivery=%q task=%q status=%q modelCall=%q ledger=%q action=%q hidden=%t acknowledgement_requested=%t",
			routeState, deliveryStatus, sourceTaskID, taskStatus, routeCallState, ledgerState, action, hidden, acknowledgementRequested)
	}
	details, err := store.GetTask(ctx, sourceTaskID, principal.UserID)
	if err != nil || details.Task.InternalTool || details.Task.Objective != claim.Message.Content {
		t.Fatalf("load DSH lookup Task: task=%+v err=%v", details.Task, err)
	}
}

func TestConversationRouteModelPhaseUsesResultReviewRetryAttempt(t *testing.T) {
	value := app.ConversationRouteContext{ResultReview: &app.ConversationTaskResultReview{}}
	if phase := conversationRouteModelPhase(value); phase != "normal" {
		t.Fatalf("initial result review phase = %q, want normal", phase)
	}
	value.ResultReview.RetryAttempt = 2
	if phase := conversationRouteModelPhase(value); phase != "result_review_2" {
		t.Fatalf("retried result review phase = %q, want result_review_2", phase)
	}
	value = app.ConversationRouteContext{FailureDiagnosis: &app.ConversationRouteFailureDiagnosis{
		Code: "invalid_model_output", OutputCategory: "action_fields_invalid"}}
	if phase := conversationRouteModelPhase(value); phase != "failure_explanation" {
		t.Fatalf("route failure explanation phase = %q, want failure_explanation", phase)
	}
}

func TestConversationRouteRetriesConfirmedRateLimitWithNewMeteredIdentity(t *testing.T) {
	newWorker := func(t *testing.T, store *Store, classifier app.ConversationRouteClassifier) *worker.ConversationRouteWorker {
		t.Helper()
		result, err := worker.NewConversationRouteWorker(worker.ConversationRouteWorkerOptions{
			Queue: store, Actions: store, Models: classifier, WorkerID: "route-rate-limit-test",
			LeaseDuration: time.Minute, PollInterval: time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	t.Run("retries after provider delay then routes", func(t *testing.T) {
		client := &routeModelClientTest{err: &app.ModelClientError{Kind: app.ModelErrorRateLimited, Stage: "provider_status", RetryAfter: 2 * time.Second},
			reply: `{"action":"reply","task_id":"","question":"","reply":"你好。"}`}
		store, gateway, _, claim, _ := routeModelFixture(t, true, client)
		if err := store.ReleaseConversationRoute(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
		routeWorker := newWorker(t, store, gateway)
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || !found {
			t.Fatalf("rate-limited route attempt: found=%t err=%v", found, err)
		}
		var state string
		var routeAttempt int64
		var retryDelay float64
		if err := store.pool.QueryRow(context.Background(), `SELECT state,route_attempt,
EXTRACT(EPOCH FROM (available_after-clock_timestamp())) FROM conversation_message_routes WHERE message_id=$1`, claim.Message.ID).
			Scan(&state, &routeAttempt, &retryDelay); err != nil || state != "pending" || routeAttempt != claim.RouteAttempt+1 || retryDelay < 1 || retryDelay > 2.5 {
			t.Fatalf("rate-limited route retry state=%q attempt=%d delay=%f err=%v", state, routeAttempt, retryDelay, err)
		}
		var oldCallID, oldCallState, oldLedgerState string
		if err := store.pool.QueryRow(context.Background(), `SELECT c.call_id,c.state,l.state FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1 AND c.attempt=$2 AND c.phase='normal'`, claim.Message.ID, claim.RouteAttempt).
			Scan(&oldCallID, &oldCallState, &oldLedgerState); err != nil || oldCallState != "rejected" || oldLedgerState != "rejected" {
			t.Fatalf("confirmed provider rejection was not recorded: call=%q route=%q ledger=%q err=%v", oldCallID, oldCallState, oldLedgerState, err)
		}
		var projectState string
		if err := store.pool.QueryRow(context.Background(), `SELECT status FROM project_budget_ledger WHERE source='route' AND call_id=$1`, oldCallID).Scan(&projectState); err != nil || projectState != "rejected" {
			t.Fatalf("confirmed provider rejection did not release project reservation: status=%q err=%v", projectState, err)
		}
		var accountUsed int64
		var accountUnknown bool
		if err := store.pool.QueryRow(context.Background(), `SELECT COALESCE(SUM(CASE WHEN state='settled' THEN input_tokens+output_tokens WHEN state='rejected' THEN 0 ELSE reserved_tokens END),0),
COALESCE(bool_or(state='unknown'),false) FROM model_call_ledger WHERE owner_id=$1 AND source='route' AND call_id=$2 AND NOT personal_model`, claim.Message.ActorID, oldCallID).
			Scan(&accountUsed, &accountUnknown); err != nil || accountUsed != 0 || accountUnknown {
			t.Fatalf("rejected call still occupies account budget: used=%d unknown=%t err=%v", accountUsed, accountUnknown, err)
		}
		var projectReserved, projectSpent int64
		var projectUnknown bool
		if err := store.pool.QueryRow(context.Background(), `SELECT COALESCE(SUM(actual_micros) FILTER (WHERE status='settled'),0),
COALESCE(SUM(reserved_micros) FILTER (WHERE status IN ('reserved','unknown')),0),COALESCE(bool_or(status='unknown'),false)
FROM project_budget_ledger WHERE source='route' AND call_id=$1`, oldCallID).
			Scan(&projectSpent, &projectReserved, &projectUnknown); err != nil || projectSpent != 0 || projectReserved != 0 || projectUnknown {
			t.Fatalf("rejected call still occupies project budget: spent=%d reserved=%d unknown=%t err=%v", projectSpent, projectReserved, projectUnknown, err)
		}
		client.err = nil
		if _, err := store.pool.Exec(context.Background(), `UPDATE conversation_message_routes SET available_after=clock_timestamp() WHERE message_id=$1`, claim.Message.ID); err != nil {
			t.Fatal(err)
		}
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || !found {
			t.Fatalf("recovered route attempt: found=%t err=%v", found, err)
		}
		var routeState, failureReason, recoveredState, recoveredCallID string
		var persistedAttempt int64
		if err := store.pool.QueryRow(context.Background(), `SELECT r.state,r.route_attempt,r.failure_reason,
COALESCE((SELECT state FROM conversation_route_model_calls WHERE message_id=r.message_id AND attempt=$2 AND phase='normal'),'missing'),
COALESCE((SELECT call_id FROM conversation_route_model_calls WHERE message_id=r.message_id AND attempt=$2 AND phase='normal'),'')
FROM conversation_message_routes r WHERE r.message_id=$1`, claim.Message.ID, claim.RouteAttempt+1).
			Scan(&routeState, &persistedAttempt, &failureReason, &recoveredState, &recoveredCallID); err != nil || routeState != "routed" || recoveredState != "settled" || recoveredCallID == oldCallID {
			t.Fatalf("recovered route state=%q attempt=%d reason=%q model=%q call=%q old=%q providerCalls=%d err=%v",
				routeState, persistedAttempt, failureReason, recoveredState, recoveredCallID, oldCallID, client.calls.Load(), err)
		}
	})
	t.Run("context cancellation preserves confirmed retry delay", func(t *testing.T) {
		client := &routeModelClientTest{err: &app.ModelClientError{Kind: app.ModelErrorRateLimited,
			Stage: "provider_status", RetryAfter: 5 * time.Minute}}
		store, gateway, _, claim, _ := routeModelFixture(t, true, client)
		if err := store.ReleaseConversationRoute(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		classifier := cancelRouteContextAfterClassification{ConversationRouteClassifier: gateway, cancel: cancel}
		routeWorker := newWorker(t, store, classifier)
		if found, err := routeWorker.RunOnce(ctx); err != nil || !found {
			t.Fatalf("cancelled rate-limited route attempt: found=%t err=%v", found, err)
		}
		var state string
		var routeAttempt int64
		var retryDelay float64
		if err := store.pool.QueryRow(context.Background(), `SELECT state,route_attempt,
EXTRACT(EPOCH FROM (available_after-clock_timestamp())) FROM conversation_message_routes WHERE message_id=$1`, claim.Message.ID).
			Scan(&state, &routeAttempt, &retryDelay); err != nil || state != "pending" || routeAttempt != claim.RouteAttempt+1 || retryDelay < 290 || retryDelay > 301 {
			t.Fatalf("cancelled rate-limit retry state=%q attempt=%d delay=%f err=%v", state, routeAttempt, retryDelay, err)
		}
		var routeState, ledgerState string
		if err := store.pool.QueryRow(context.Background(), `SELECT c.state,l.state FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1 AND c.attempt=$2 AND c.phase='normal'`, claim.Message.ID, claim.RouteAttempt).
			Scan(&routeState, &ledgerState); err != nil || routeState != "rejected" || ledgerState != "rejected" || client.calls.Load() != 1 {
			t.Fatalf("cancelled provider rejection route=%q ledger=%q providerCalls=%d err=%v",
				routeState, ledgerState, client.calls.Load(), err)
		}
	})
	t.Run("persists long provider delay without immediate redispatch", func(t *testing.T) {
		client := &routeModelClientTest{err: &app.ModelClientError{Kind: app.ModelErrorRateLimited,
			Stage: "provider_status", RetryAfter: 5 * time.Minute}}
		store, gateway, _, claim, _ := routeModelFixture(t, true, client)
		if err := store.ReleaseConversationRoute(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
		routeWorker := newWorker(t, store, gateway)
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || !found {
			t.Fatalf("long rate-limited route attempt: found=%t err=%v", found, err)
		}
		var state string
		var routeAttempt int64
		var retryDelay float64
		if err := store.pool.QueryRow(context.Background(), `SELECT state,route_attempt,
EXTRACT(EPOCH FROM (available_after-clock_timestamp())) FROM conversation_message_routes WHERE message_id=$1`, claim.Message.ID).
			Scan(&state, &routeAttempt, &retryDelay); err != nil || state != "pending" || routeAttempt != claim.RouteAttempt+1 || retryDelay < 290 || retryDelay > 301 {
			t.Fatalf("long rate-limit retry state=%q attempt=%d delay=%f err=%v", state, routeAttempt, retryDelay, err)
		}
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || found || client.calls.Load() != 1 {
			t.Fatalf("route was redispatched before provider delay: found=%t providerCalls=%d err=%v", found, client.calls.Load(), err)
		}
		var callState, ledgerState string
		if err := store.pool.QueryRow(context.Background(), `SELECT c.state,l.state FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1 AND c.attempt=$2 AND c.phase='normal'`, claim.Message.ID, claim.RouteAttempt).
			Scan(&callState, &ledgerState); err != nil || callState != "rejected" || ledgerState != "rejected" {
			t.Fatalf("long provider rejection ledger route=%q ledger=%q err=%v", callState, ledgerState, err)
		}
	})
	t.Run("persists the exact 24 hour boundary", func(t *testing.T) {
		client := &routeModelClientTest{err: &app.ModelClientError{Kind: app.ModelErrorRateLimited,
			Stage: "provider_status", RetryAfter: 24 * time.Hour}}
		store, gateway, _, claim, _ := routeModelFixture(t, true, client)
		if err := store.ReleaseConversationRoute(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
		routeWorker := newWorker(t, store, gateway)
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || !found {
			t.Fatalf("24 hour rate-limited route attempt: found=%t err=%v", found, err)
		}
		var state string
		var routeAttempt int64
		var retryDelay float64
		if err := store.pool.QueryRow(context.Background(), `SELECT state,route_attempt,
EXTRACT(EPOCH FROM (available_after-clock_timestamp())) FROM conversation_message_routes WHERE message_id=$1`, claim.Message.ID).
			Scan(&state, &routeAttempt, &retryDelay); err != nil || state != "pending" || routeAttempt != claim.RouteAttempt+1 || retryDelay < 86399 || retryDelay > 86400 {
			t.Fatalf("24 hour rate-limit retry state=%q attempt=%d delay=%f err=%v", state, routeAttempt, retryDelay, err)
		}
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || found || client.calls.Load() != 1 {
			t.Fatalf("route was redispatched before 24 hour provider delay: found=%t providerCalls=%d err=%v", found, client.calls.Load(), err)
		}
	})
	t.Run("ends the route when provider delay exceeds durable horizon", func(t *testing.T) {
		client := &routeModelClientTest{err: &app.ModelClientError{Kind: app.ModelErrorRateLimited,
			Stage: "provider_status", RetryAfterExceedsDurableHorizon: true}}
		store, gateway, _, claim, _ := routeModelFixture(t, true, client)
		if err := store.ReleaseConversationRoute(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
		routeWorker := newWorker(t, store, gateway)
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || !found {
			t.Fatalf("over-limit rate-limited route attempt: found=%t err=%v", found, err)
		}
		var state, failureReason, routeCallState, ledgerState string
		var routeAttempt int64
		if err := store.pool.QueryRow(context.Background(), `SELECT r.state,r.route_attempt,r.failure_reason,c.state,l.state
FROM conversation_message_routes r JOIN conversation_route_model_calls c ON c.message_id=r.message_id AND c.attempt=$2 AND c.phase='normal'
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE r.message_id=$1`, claim.Message.ID, claim.RouteAttempt).
			Scan(&state, &routeAttempt, &failureReason, &routeCallState, &ledgerState); err != nil || state != "failed" ||
			routeAttempt != claim.RouteAttempt || failureReason != "model_unavailable" || routeCallState != "rejected" || ledgerState != "rejected" {
			t.Fatalf("over-limit provider delay state=%q attempt=%d reason=%q route_call=%q ledger=%q err=%v",
				state, routeAttempt, failureReason, routeCallState, ledgerState, err)
		}
		if found, err := newWorker(t, store, gateway).RunOnce(context.Background()); err != nil || found || client.calls.Load() != 1 {
			t.Fatalf("failed over-limit route was redispatched after worker restart: found=%t providerCalls=%d err=%v", found, client.calls.Load(), err)
		}
	})
	t.Run("stops after three provider rejections", func(t *testing.T) {
		client := &routeModelClientTest{err: &app.ModelClientError{Kind: app.ModelErrorRateLimited, Stage: "provider_status", RetryAfter: 5 * time.Minute}}
		store, gateway, _, claim, _ := routeModelFixture(t, false, client)
		if err := store.ReleaseConversationRoute(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
		routeWorker := newWorker(t, store, gateway)
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				if _, err := store.pool.Exec(context.Background(), `UPDATE conversation_message_routes SET available_after=clock_timestamp() WHERE message_id=$1`, claim.Message.ID); err != nil {
					t.Fatal(err)
				}
			}
			if found, err := routeWorker.RunOnce(context.Background()); err != nil || !found {
				var state, reason string
				var currentAttempt int64
				_ = store.pool.QueryRow(context.Background(), `SELECT state,route_attempt,failure_reason FROM conversation_message_routes WHERE message_id=$1`, claim.Message.ID).
					Scan(&state, &currentAttempt, &reason)
				t.Fatalf("rate-limit attempt %d: found=%t state=%q attempt=%d reason=%q err=%v", attempt+1, found, state, currentAttempt, reason, err)
			}
		}
		var routeState string
		var calls, rejected, ledgerRejected int64
		if err := store.pool.QueryRow(context.Background(), `SELECT r.state,
(SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.phase='normal'),
(SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.phase='normal' AND c.state='rejected'),
(SELECT count(*) FROM model_call_ledger l JOIN conversation_route_model_calls c ON c.actor_id=l.owner_id AND c.source=l.source AND c.call_id=l.call_id
 WHERE c.message_id=r.message_id AND c.phase='normal' AND c.state='rejected' AND l.state='rejected')
FROM conversation_message_routes r WHERE r.message_id=$1`, claim.Message.ID).Scan(&routeState, &calls, &rejected, &ledgerRejected); err != nil ||
			routeState != "failed" || calls != 3 || rejected != 3 || ledgerRejected != 3 || client.calls.Load() != 3 {
			t.Fatalf("rate-limit cap state=%q calls=%d rejected=%d ledger=%d provider=%d err=%v", routeState, calls, rejected, ledgerRejected, client.calls.Load(), err)
		}
		if found, err := routeWorker.RunOnce(context.Background()); err != nil || found || client.calls.Load() != 3 {
			t.Fatalf("route exceeded provider rejection cap: found=%t providerCalls=%d err=%v", found, client.calls.Load(), err)
		}
	})
}

func (c *routeModelClientTest) Complete(ctx context.Context, request app.ModelRequest) (app.ModelResponse, error) {
	count := c.calls.Add(1)
	if len(request.Tools) != 0 {
		return app.ModelResponse{}, errors.New("route call unexpectedly included tools")
	}
	if c.started != nil && count == 1 {
		close(c.started)
		select {
		case <-c.release:
		case <-ctx.Done():
			return app.ModelResponse{}, ctx.Err()
		}
	}
	if c.started != nil && count > 1 && !c.allowRepeated {
		return app.ModelResponse{}, errors.New("unexpected repeated provider dispatch")
	}
	if c.err != nil {
		return app.ModelResponse{}, c.err
	}
	reply := c.reply
	if count > 1 && c.secondReply != "" {
		reply = c.secondReply
	}
	if count > 2 && c.thirdReply != "" {
		reply = c.thirdReply
	}
	if reply == "" {
		reply = `{"action":"new","task_id":"","question":""}`
	}
	return app.ModelResponse{Text: reply, StopReason: "stop",
		Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}}, nil
}
func (*routeModelClientTest) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{}, errors.New("unexpected capability check")
}

func TestTaskStartPlanAppearsOnlyAtInitialDurableTaskStart(t *testing.T) {
	const plan = "先核对官方资料，再汇总结论并附来源。"
	client := &routeModelClientTest{reply: `{"action":"new","acknowledge":true,"file_delivery_intent":"none","acceptance_plan":"` + plan + `"}`}
	store, gateway, _, claim, _ := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET aggregation_state='settled',
aggregation_started_at=aggregation_deadline WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseConversationRoute(ctx, claim); err != nil {
		t.Fatal(err)
	}
	routeWorker, err := worker.NewConversationRouteWorker(worker.ConversationRouteWorkerOptions{
		Queue: store, Actions: store, Models: gateway, WorkerID: "task-start-plan-route-test",
		LeaseDuration: time.Minute, PollInterval: time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := routeWorker.RunOnce(ctx); err != nil || !found {
		t.Fatalf("route planned Task: found=%t err=%v", found, err)
	}
	var taskID, routeState, failureReason, routeAction string
	if err := store.pool.QueryRow(ctx, `SELECT COALESCE(message.task_id,''),route.state,COALESCE(route.failure_reason,''),
COALESCE(call.decision->>'Action','') FROM conversation_messages message
JOIN conversation_message_routes route ON route.message_id=message.id
LEFT JOIN conversation_route_model_calls call ON call.message_id=message.id AND call.phase='normal'
WHERE message.id=$1 ORDER BY call.attempt DESC NULLS LAST LIMIT 1`, claim.Message.ID).
		Scan(&taskID, &routeState, &failureReason, &routeAction); err != nil {
		t.Fatal(err)
	}
	if taskID == "" {
		t.Fatalf("route did not associate a Task: state=%s failure=%s action=%s calls=%d",
			routeState, failureReason, routeAction, client.calls.Load())
	}
	page, err := store.ListMessages(ctx, claim.Message.OwnerID, claim.Message.ConversationID, app.PageRequest{Limit: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].MessageKind != "" {
		t.Fatalf("queued Task exposed a plan before it started: messages=%+v err=%v", page.Items, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET status='running',lease_owner='task-start-plan-test',lease_version=1,
lease_expires_at=clock_timestamp()+interval '1 minute' WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	start := func() {
		t.Helper()
		tx, err := store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.recordTaskRevisionStartedInTx(ctx, tx, taskID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	start()
	page, err = store.ListMessages(ctx, claim.Message.OwnerID, claim.Message.ConversationID, app.PageRequest{Limit: 10})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("started Task messages = %+v err=%v", page.Items, err)
	}
	var planCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND message_kind='task_start_plan' AND content=$2`, taskID, plan).Scan(&planCount); err != nil || planCount != 1 {
		t.Fatalf("durable Task start plan count=%d err=%v", planCount, err)
	}
	var planMessage conversation.Message
	for _, message := range page.Items {
		if message.MessageKind == conversation.MessageKindTaskStartPlan {
			planMessage = message
		}
	}
	if planMessage.ID == "" || planMessage.Role != conversation.RoleAssistant || planMessage.TaskID != taskID || planMessage.Content != plan {
		t.Fatalf("durable Task start plan projection = %+v", planMessage)
	}
	var protectedPlanCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_assistant_output_records
WHERE task_id=$1 AND owner_id=$2 AND conversation_id=$3 AND output_kind='assistant_message'
 AND object_id=$4 AND task_revision=0 AND state='sealed_v2'`, taskID, claim.Message.OwnerID,
		claim.Message.ConversationID, planMessage.ID).Scan(&protectedPlanCount); err != nil || protectedPlanCount != 1 {
		t.Fatalf("protected Task start plan count=%d err=%v", protectedPlanCount, err)
	}
	start()
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND message_kind='task_start_plan'`, taskID).Scan(&planCount); err != nil || planCount != 1 {
		t.Fatalf("replaying a started revision duplicated the plan: count=%d err=%v", planCount, err)
	}
}

type routeRateTest struct{ modelID string }

func (r routeRateTest) ProjectRateSnapshot(_ context.Context, id string) (project.RateSnapshot, error) {
	return project.RateSnapshot{Provider: "test", ModelID: r.modelID, Model: "test-model", Currency: "USD", Version: 1,
		InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 1_000_000}, nil
}

func routeModelFixture(t *testing.T, useProject bool, client *routeModelClientTest) (*Store, *app.ModelGatewayService, identity.Principal, app.ConversationRouteClaim, app.ConversationRouteContext) {
	return routeModelFixtureWithMember(t, useProject, false, client)
}

func routeModelFixtureWithMember(t *testing.T, useProject, separateOwner bool, client *routeModelClientTest) (*Store, *app.ModelGatewayService, identity.Principal, app.ConversationRouteClaim, app.ConversationRouteContext) {
	return routeModelFixtureWithMemberAndContent(t, useProject, separateOwner, client, "hello route")
}

func routeModelFixtureWithMemberAndContent(t *testing.T, useProject, separateOwner bool, client *routeModelClientTest,
	content string, priorContents ...string) (*Store, *app.ModelGatewayService, identity.Principal, app.ConversationRouteClaim, app.ConversationRouteContext) {
	return routeModelFixtureWithMemberAndContentAndMode(t, useProject, separateOwner, client, "", content, priorContents...)
}

func routeModelLongFormFixture(t *testing.T, client *routeModelClientTest) (*Store, *app.ModelGatewayService,
	identity.Principal, app.ConversationRouteClaim, app.ConversationRouteContext) {
	return routeModelFixtureWithMemberAndContentAndMode(t, false, false, client, app.ConversationResponseLongForm,
		"Explain this carefully")
}

func routeModelLongFormProjectFixture(t *testing.T, client *routeModelClientTest) (*Store, *app.ModelGatewayService,
	identity.Principal, app.ConversationRouteClaim, app.ConversationRouteContext) {
	return routeModelFixtureWithMemberAndContentAndMode(t, true, false, client, app.ConversationResponseLongForm,
		"Explain this carefully")
}

func routeModelFixtureWithMemberAndContentAndMode(t *testing.T, useProject, separateOwner bool, client *routeModelClientTest,
	responseMode, content string, priorContents ...string) (*Store, *app.ModelGatewayService, identity.Principal, app.ConversationRouteClaim, app.ConversationRouteContext) {
	t.Helper()
	store, _, _, principal, modelID := modelProbeFixture(t, app.ModelUsage{Known: true, InputTokens: 1, OutputTokens: 1})
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET checked_at=clock_timestamp(),capability_text=true,capability_tools=false,
context_window_tokens=32768,context_window_override_tokens=32768,context_window_source='legacy_manual' WHERE id=$1`, modelID); err != nil {
		t.Fatal(err)
	}
	var expires time.Time
	if err := store.pool.QueryRow(ctx, `SELECT expires_at FROM tokens WHERE id=$1`, principal.TokenID).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	scopes := make([]string, 0, len(principal.Scopes))
	for _, scope := range principal.Scopes {
		scopes = append(scopes, string(scope))
	}
	value := createMainConversationForTest(t, store, principal.UserID)
	projectID := ""
	var budget *app.ProjectBudgetService
	if useProject {
		projectOwner := principal.UserID
		if separateOwner {
			projectOwner = createPreRetirementTestUser(t, store, 4, 20_000, 40_000).ID
		}
		p := createProjectStoreFixture(t, ctx, store, projectOwner, "route budget", "fixture", "route-project-create")
		if separateOwner {
			if _, err := inviteAndAcceptProjectStoreMember(t, ctx, store, projectOwner, principal.UserID, p, project.RoleMember,
				p.Version, "route-member-invite", "route-member-accept"); err != nil {
				t.Fatal(err)
			}
		}
		projectID = p.ID
		if _, err := store.SetProjectBudget(ctx, projectOwner, projectID, project.Budget{Currency: "USD", LimitMicros: 1_000_000, Version: 1}, 0, "route-project-budget"); err != nil {
			t.Fatal(err)
		}
		conversationID := mustID(t, domain.NewConversationID)
		hash := sha256.Sum256([]byte(conversationID))
		var err error
		value, _, err = store.CreateProjectConversation(ctx, projectOwner, conversation.Conversation{ID: conversationID,
			OwnerID: projectOwner, ProjectID: projectID}, app.IdempotencyRecord{OwnerID: projectOwner, Operation: "project_conversation.create",
			Key: "route-project-conversation", RequestHash: hash[:], ResourceID: conversationID})
		if err != nil {
			t.Fatal(err)
		}
		projects, err := app.NewProjectService(store)
		if err != nil {
			t.Fatal(err)
		}
		budget, err = app.NewProjectBudgetService(store, projects, routeRateTest{modelID: modelID})
		if err != nil {
			t.Fatal(err)
		}
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input := app.ConversationRoutingInput{ProjectID: projectID, ModelID: modelID, ResponseMode: responseMode,
		Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000}}
	authorization := task.Authorization{Kind: string(principal.Kind), TokenID: principal.TokenID,
		ClientInstallationID: principal.ClientInstallationID, Scopes: scopes, Version: 1, ExpiresAt: &expires}
	accept := func(messageContent, clientID string) conversation.Message {
		hash, err := app.ConversationReceiptHash(value.ID, messageContent, input)
		if err != nil {
			t.Fatal(err)
		}
		message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: value.OwnerID, ActorID: principal.UserID,
			ConversationID: value.ID, Role: conversation.RoleUser, Content: messageContent}
		if _, _, err := store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{Message: message,
			ServiceInstanceID: instanceID, ClientID: clientID, Input: input, RequestHash: hash, Authorization: authorization}); err != nil {
			t.Fatal(err)
		}
		return message
	}
	useLegacyRouteHandler := func(message conversation.Message) {
		t.Helper()
		if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET execution_version=1 WHERE message_id=$1 AND state='pending'`,
			message.ID); err != nil {
			t.Fatalf("prepare route-model fixture on the legacy handler: %v", err)
		}
	}
	for index, priorContent := range priorContents {
		prior := accept(priorContent, fmt.Sprintf("route-prior-%03d", index))
		useLegacyRouteHandler(prior)
		claimed, found, err := store.ClaimConversationRoute(ctx, "route-prior-worker", time.Minute)
		if err != nil || !found || claimed.Message.ID != prior.ID {
			t.Fatalf("claim prior route: message=%s found=%t err=%v", claimed.Message.ID, found, err)
		}
	}
	message := accept(content, "route-client-message-01")
	useLegacyRouteHandler(message)
	claim, ok, err := store.ClaimConversationRoute(ctx, "route-worker-1", time.Minute)
	if err != nil || !ok || claim.Message.ID != message.ID {
		t.Fatalf("claim route: message=%s found=%t err=%v", claim.Message.ID, ok, err)
	}
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = modelID
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	models, err := app.NewModelConnectionService(store, sealer, client, []string{"model.example"})
	if err != nil {
		t.Fatal(err)
	}
	var gateway *app.ModelGatewayService
	if budget == nil {
		gateway, err = app.NewModelGatewayService(store, models, client)
	} else {
		gateway, err = app.NewModelGatewayService(store, models, client, budget)
	}
	if err != nil {
		t.Fatal(err)
	}
	return store, gateway, principal, claim, snapshot.Context
}

func TestCoordinatorRouteRetriesConfirmedRateLimitWithNewMeteredIdentity(t *testing.T) {
	client := &routeModelClientTest{err: &app.ModelClientError{Kind: app.ModelErrorRateLimited,
		Stage: "provider_status", RetryAfter: time.Second}}
	store, gateway, _, initialClaim, _ := routeModelFixture(t, true, client)
	ctx := context.Background()
	if err := store.ReleaseConversationRoute(ctx, initialClaim); err != nil {
		t.Fatal(err)
	}
	routeWorker, err := worker.NewConversationRouteWorker(worker.ConversationRouteWorkerOptions{
		Queue: store, Actions: store, Models: coordinatorRouteGatewayTest{t: t, gateway: gateway},
		WorkerID: "coordinator-route-rate-limit-test", LeaseDuration: time.Minute,
		PollInterval: time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}

	callIDs := make(map[string]struct{}, 3)
	for attempt := int64(0); attempt < 3; attempt++ {
		if attempt > 0 {
			if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET available_after=clock_timestamp() WHERE message_id=$1`,
				initialClaim.Message.ID); err != nil {
				t.Fatal(err)
			}
		}
		if found, err := routeWorker.RunOnce(ctx); err != nil || !found {
			t.Fatalf("coordinator rate-limit attempt %d: found=%t err=%v", attempt+1, found, err)
		}

		modelAttempt := initialClaim.RouteAttempt + attempt
		var callID, routeCallState, accountState, projectState string
		var personal bool
		if err := store.pool.QueryRow(ctx, `SELECT c.call_id,c.state,l.state,l.personal_model,
COALESCE((SELECT p.status FROM project_budget_ledger p WHERE p.source='route' AND p.call_id=c.call_id),'missing')
FROM conversation_route_model_calls c JOIN model_call_ledger l
 ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1 AND c.attempt=$2 AND c.phase='normal'`, initialClaim.Message.ID, modelAttempt).
			Scan(&callID, &routeCallState, &accountState, &personal, &projectState); err != nil ||
			routeCallState != "rejected" || accountState != "rejected" || personal || projectState != "rejected" {
			t.Fatalf("coordinator rejected call attempt=%d id=%q states=%s/%s personal=%t project=%s err=%v",
				modelAttempt, callID, routeCallState, accountState, personal, projectState, err)
		}
		if _, exists := callIDs[callID]; exists {
			t.Fatalf("coordinator retry reused call identity %q", callID)
		}
		callIDs[callID] = struct{}{}

		var accountUsed int64
		var accountUnknown bool
		if err := store.pool.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN state='settled' THEN input_tokens+output_tokens
WHEN state='rejected' THEN 0 ELSE reserved_tokens END),0),COALESCE(bool_or(state='unknown'),false)
FROM model_call_ledger WHERE owner_id=$1 AND source='route' AND call_id=$2 AND NOT personal_model`,
			initialClaim.Message.ActorID, callID).Scan(&accountUsed, &accountUnknown); err != nil || accountUsed != 0 || accountUnknown {
			t.Fatalf("rejected coordinator account hold remains: used=%d unknown=%t err=%v", accountUsed, accountUnknown, err)
		}
		var projectSpent, projectReserved int64
		var projectUnknown bool
		if err := store.pool.QueryRow(ctx, `SELECT COALESCE(SUM(actual_micros) FILTER (WHERE status='settled'),0),
COALESCE(SUM(reserved_micros) FILTER (WHERE status IN ('reserved','unknown')),0),COALESCE(bool_or(status='unknown'),false)
FROM project_budget_ledger WHERE source='route' AND call_id=$1`, callID).
			Scan(&projectSpent, &projectReserved, &projectUnknown); err != nil || projectSpent != 0 || projectReserved != 0 || projectUnknown {
			t.Fatalf("rejected coordinator project hold remains: spent=%d reserved=%d unknown=%t err=%v",
				projectSpent, projectReserved, projectUnknown, err)
		}

		var routeState, failureReason string
		var persistedAttempt int64
		if err := store.pool.QueryRow(ctx, `SELECT state,route_attempt,failure_reason FROM conversation_message_routes WHERE message_id=$1`,
			initialClaim.Message.ID).Scan(&routeState, &persistedAttempt, &failureReason); err != nil {
			t.Fatal(err)
		}
		wantState, wantAttempt := "pending", initialClaim.RouteAttempt+attempt+1
		if attempt == 2 {
			wantState, wantAttempt = "failed", initialClaim.RouteAttempt+attempt
		}
		if routeState != wantState || persistedAttempt != wantAttempt || (attempt == 2 && failureReason != app.RouteRetryLadderExhaustedReason) {
			t.Fatalf("coordinator route after attempt %d: state=%q attempt=%d reason=%q, want %q/%d",
				attempt+1, routeState, persistedAttempt, failureReason, wantState, wantAttempt)
		}
	}

	var calls, rejected, distinctCalls int64
	var routeState string
	if err := store.pool.QueryRow(ctx, `SELECT r.state,
(SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.phase='normal'),
(SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.phase='normal' AND c.state='rejected'),
(SELECT count(DISTINCT c.call_id) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id AND c.phase='normal')
FROM conversation_message_routes r WHERE r.message_id=$1`, initialClaim.Message.ID).
		Scan(&routeState, &calls, &rejected, &distinctCalls); err != nil || routeState != "failed" ||
		calls != 3 || rejected != 3 || distinctCalls != 3 || len(callIDs) != 3 || client.calls.Load() != 3 {
		t.Fatalf("coordinator rate-limit cap state=%q calls=%d rejected=%d distinct=%d provider=%d ids=%d err=%v",
			routeState, calls, rejected, distinctCalls, client.calls.Load(), len(callIDs), err)
	}
}

func TestConversationRouteModelFenceAllowsPrunedCandidateSubset(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"可以。"}`}
	_, gateway, _, claim, value := routeModelFixtureWithMemberAndContent(t, false, false, client,
		"2+2 等于多少？", "first independent request", "second independent request")
	if len(value.RequestCandidates) != 2 {
		t.Fatalf("fixture prior requests = %d, want 2", len(value.RequestCandidates))
	}
	value.RequestCandidates = value.RequestCandidates[:1]
	value.CandidateSetIncomplete = true
	value.RequestCandidateSetIncomplete = true
	decision, err := gateway.ClassifyConversationRoute(context.Background(), claim, value)
	if err != nil || decision.Action != app.ConversationRouteReply || client.calls.Load() != 1 {
		t.Fatalf("bounded candidate subset was not authorized for model dispatch: decision=%+v calls=%d err=%v",
			decision, client.calls.Load(), err)
	}
}

func TestConversationRouteModelFenceAllowsPendingProcessingCandidateTransition(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"可以。"}`}
	store, gateway, _, claim, value := routeModelFixtureWithMemberAndContent(t, false, false, client,
		"帮我查一个新问题", "前一条独立请求一", "前一条独立请求二")
	if len(value.RequestCandidates) != 2 {
		t.Fatalf("fixture prior requests = %d, want 2", len(value.RequestCandidates))
	}
	value.RequestCandidates[0].DirectReply = true
	value.RequestCandidates[0].AggregationWaiting = true
	value.RequestCandidates[0].AggregationClosed = true
	messageIDs := []string{value.RequestCandidates[0].MessageID, value.RequestCandidates[1].MessageID}
	if _, err := store.pool.Exec(context.Background(), `UPDATE conversation_message_routes SET state='pending',lease_owner='',lease_expires_at=NULL
WHERE message_id=ANY($1::text[])`, messageIDs); err != nil {
		t.Fatal(err)
	}
	decision, err := gateway.ClassifyConversationRoute(context.Background(), claim, value)
	if err != nil || decision.Action != app.ConversationRouteReply || client.calls.Load() != 1 {
		t.Fatalf("route model rejected equivalent unresolved candidate states: decision=%+v calls=%d err=%v",
			decision, client.calls.Load(), err)
	}
}

func TestRouteModelCallConcurrentDispatchAndRestartRecovery(t *testing.T) {
	client := &routeModelClientTest{started: make(chan struct{}), release: make(chan struct{})}
	defer releaseRouteTestClient(client)
	store, gateway, _, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	selected, err := gateway.ResolveConversationRouteModel(ctx, claim)
	if err != nil || selected != value.ModelID {
		t.Fatalf("resolve model: %q %v", selected, err)
	}
	result := make(chan error, 1)
	go func() {
		decision, err := gateway.ClassifyConversationRoute(ctx, claim, value)
		if err == nil && decision.Action != app.ConversationRouteNew {
			err = errors.New("unexpected route decision")
		}
		result <- err
	}()
	select {
	case <-client.started:
	case err := <-result:
		t.Fatalf("route did not reach provider: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("route did not reach provider in time")
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("second worker dispatched same call: %v", err)
	}
	close(client.release)
	if err := <-result; err != nil {
		t.Fatalf("first call: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	models, err := app.NewModelConnectionService(store, sealer, client, []string{"model.example"})
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := app.NewModelGatewayService(store, models, client)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := restarted.ClassifyConversationRoute(ctx, claim, value)
	if err != nil || decision.Action != app.ConversationRouteNew || client.calls.Load() != 1 {
		t.Fatalf("recover stored route decision = %+v, calls=%d err=%v", decision, client.calls.Load(), err)
	}
	var routeState, ledgerState string
	var count int
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state,(SELECT count(*) FROM model_call_ledger WHERE source='route')
FROM conversation_route_model_calls c JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&routeState, &ledgerState, &count); err != nil || routeState != "settled" || ledgerState != "settled" || count != 1 {
		t.Fatalf("route and account ledgers = %s %s %d %v", routeState, ledgerState, count, err)
	}
}

func TestRouteModelDirectReplySettlesReplaysAndAppliesOnce(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"答案是 42。"}`}
	store, gateway, _, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()

	decision, err := gateway.ClassifyConversationRoute(ctx, claim, value)
	if err != nil || decision.Action != app.ConversationRouteReply || decision.Reply != "答案是 42。" || decision.ModelOutput != client.reply {
		t.Fatalf("settle direct reply: decision=%+v err=%v", decision, err)
	}
	if client.calls.Load() != 1 {
		t.Fatalf("direct reply model call count = %d, want 1", client.calls.Load())
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	models, err := app.NewModelConnectionService(store, sealer, client, []string{"model.example"})
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := app.NewModelGatewayService(store, models, client)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := restarted.ClassifyConversationRoute(ctx, claim, value)
	if err != nil || !reflect.DeepEqual(replayed, decision) || client.calls.Load() != 1 {
		t.Fatalf("direct reply was not replayed from the settled route receipt: replay=%+v calls=%d err=%v", replayed, client.calls.Load(), err)
	}

	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = value.ModelID
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, replayed); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, replayed); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("replayed direct reply was applied twice: %v", err)
	}
	var routeState, delivery, taskID, answer string
	var assistantCount int
	if err := store.pool.QueryRow(ctx, `SELECT r.state,m.delivery_status,COALESCE(m.task_id,''),
(SELECT count(*) FROM conversation_messages a WHERE a.conversation_id=m.conversation_id AND a.role='assistant' AND a.source_kind='conversation'),
(SELECT a.content FROM conversation_messages a WHERE a.conversation_id=m.conversation_id AND a.role='assistant' AND a.source_kind='conversation' LIMIT 1)
FROM conversation_message_routes r JOIN conversation_messages m ON m.id=r.message_id WHERE r.message_id=$1`, claim.Message.ID).
		Scan(&routeState, &delivery, &taskID, &assistantCount, &answer); err != nil {
		t.Fatal(err)
	}
	if routeState != "routed" || delivery != "applied" || taskID != "" || assistantCount != 1 || answer != "答案是 42。" {
		t.Fatalf("direct reply route result = route:%s delivery:%s task:%s answers:%d content:%q",
			routeState, delivery, taskID, assistantCount, answer)
	}
	var stored app.ConversationRouteDecision
	if err := store.pool.QueryRow(ctx, `SELECT decision FROM conversation_route_model_calls WHERE message_id=$1`, claim.Message.ID).Scan(&stored); err != nil || !reflect.DeepEqual(stored, decision) {
		t.Fatalf("durable direct reply/model output differed from replay: stored=%+v want=%+v err=%v", stored, decision, err)
	}
}

func TestDSHCoordinatorDirectReplyUsesNoToolsModelAndAppliesOnce(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"答案是 42。"}`}
	store, gateway, _, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	var toolsSupported bool
	if err := store.pool.QueryRow(ctx, `SELECT capability_tools FROM model_connections WHERE id=$1`, value.ModelID).Scan(&toolsSupported); err != nil || toolsSupported {
		t.Fatalf("fixture must exercise a model without tool support: tools=%t err=%v", toolsSupported, err)
	}
	selected, err := gateway.ResolveConversationRouteModel(ctx, claim)
	if err != nil || selected != value.ModelID {
		t.Fatalf("resolve coordinator model: model=%q err=%v", selected, err)
	}
	routeRequest, err := app.ConversationRouteModelRequest(value)
	if err != nil || len(routeRequest.Input) != 1 {
		t.Fatalf("build authorized text route request: %+v err=%v", routeRequest, err)
	}
	raw, err := json.Marshal(map[string]any{
		"provider": "morde", "model": value.ModelID,
		"messages": []any{
			map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": routeRequest.Instructions}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": routeRequest.Input[0].Text}}},
		},
		"tools": []any{}, "max_tokens": routeRequest.MaxOutputTokens,
	})
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "coord_session_12345678"
	response, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, sessionID, 0, raw)
	if err != nil || response.Text != client.reply || len(response.ToolCalls) != 0 || !response.Usage.Known ||
		response.Usage.InputTokens != 8 || response.Usage.OutputTokens != 3 || client.calls.Load() != 1 {
		t.Fatalf("coordinator model response=%+v provider_calls=%d err=%v", response, client.calls.Load(), err)
	}
	replayed, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, sessionID, 0, raw)
	if err != nil || replayed.Text != response.Text || client.calls.Load() != 1 {
		t.Fatalf("coordinator model retry did not reuse its settled output: response=%+v calls=%d err=%v",
			replayed, client.calls.Load(), err)
	}
	decision := app.ParseConversationRouteDecisionForContext(response.Text, value)
	if !decision.InvalidOutput {
		decision.ModelOutput = response.Text
	}
	if decision.Action != app.ConversationRouteReply || decision.Reply != "答案是 42。" {
		t.Fatalf("coordinator direct reply decision = %+v", decision)
	}
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = value.ModelID
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatalf("apply coordinator direct reply: %v", err)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("coordinator direct reply was applied twice: %v", err)
	}
	var routeState, delivery, taskID, answer string
	var assistantCount, routeCallCount int
	if err := store.pool.QueryRow(ctx, `SELECT r.state,m.delivery_status,COALESCE(m.task_id,''),
(SELECT count(*) FROM conversation_messages a WHERE a.conversation_id=m.conversation_id AND a.role='assistant' AND a.source_kind='conversation'),
(SELECT a.content FROM conversation_messages a WHERE a.conversation_id=m.conversation_id AND a.role='assistant' AND a.source_kind='conversation' LIMIT 1),
(SELECT count(*) FROM model_call_ledger WHERE source='route')
FROM conversation_message_routes r JOIN conversation_messages m ON m.id=r.message_id WHERE r.message_id=$1`, claim.Message.ID).
		Scan(&routeState, &delivery, &taskID, &assistantCount, &answer, &routeCallCount); err != nil {
		t.Fatal(err)
	}
	if routeState != "routed" || delivery != "applied" || taskID != "" || assistantCount != 1 ||
		answer != "答案是 42。" || routeCallCount != 1 || client.calls.Load() != 1 {
		t.Fatalf("coordinator route outcome: state=%s delivery=%s task=%s answers=%d content=%q calls=%d provider_calls=%d",
			routeState, delivery, taskID, assistantCount, answer, routeCallCount, client.calls.Load())
	}
}

func TestConversationRouteRetryUsesAttemptScopedSettledModelCall(t *testing.T) {
	client := &routeModelClientTest{}
	store, gateway, principal, claim, _ := routeModelFixture(t, false, client)
	ctx := context.Background()
	if err := store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RetryConversationRoute(ctx, principal, "", claim.Message.ConversationID, claim.Message.ID, instanceID, "route-attempt-retry-001"); err != nil {
		t.Fatal(err)
	}
	retry, found, err := store.ClaimConversationRoute(ctx, "route-attempt-test-worker", time.Minute)
	if err != nil || !found || retry.Message.ID != claim.Message.ID || retry.RouteAttempt != claim.RouteAttempt+1 {
		t.Fatalf("retry claim=%+v found=%t err=%v", retry, found, err)
	}
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, retry)
	if err != nil || snapshot.Context.RouteAttempt != retry.RouteAttempt {
		t.Fatalf("retry context attempt=%d claim=%d err=%v", snapshot.Context.RouteAttempt, retry.RouteAttempt, err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if _, err := gateway.ClassifyConversationRoute(ctx, retry, snapshot.Context); err != nil {
		t.Fatalf("classify retried route: %v (message=%q actor=%q/%q model=%q input_model=%q attempt=%d/%d lease=%q/%d)",
			err, retry.Message.ID, snapshot.Context.ActorID, retry.Message.ActorID, snapshot.Context.ModelID,
			retry.Input.ModelID, snapshot.Context.RouteAttempt, retry.RouteAttempt, retry.LeaseOwner, retry.LeaseVersion)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, retry, snapshot.Context); err != nil || client.calls.Load() != 1 {
		t.Fatalf("same attempt dispatched twice: calls=%d err=%v", client.calls.Load(), err)
	}
	var storedAttempt int64
	var calls, ledgerEntries int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT attempt FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal'),
(SELECT count(*) FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal'),
(SELECT count(*) FROM model_call_ledger WHERE owner_id=$2 AND source='route')`, claim.Message.ID, principal.UserID).
		Scan(&storedAttempt, &calls, &ledgerEntries); err != nil || storedAttempt != retry.RouteAttempt || calls != 1 || ledgerEntries != 1 {
		t.Fatalf("attempt ledger did not settle exactly once: attempt=%d calls=%d ledger=%d err=%v", storedAttempt, calls, ledgerEntries, err)
	}
}

func TestUnknownPersonalRouteCallCanRetryWithIndependentAttempt(t *testing.T) {
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, principal, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET owner_id=$1 WHERE id=$2`, principal.UserID, value.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); err == nil {
		t.Fatal("provider interruption reported a route decision")
	}
	if err := store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	eligibility, err := store.GetConversationMessageRetryEligibility(ctx, principal, "", claim.Message.ConversationID,
		claim.Message.ID, claim.ServiceInstanceID)
	if err != nil || !eligibility.Eligible || eligibility.Warning != app.ConversationMessageRetryWarningPersonalOutcomeUnknown {
		t.Fatalf("unknown personal route retry eligibility = %+v, %v; want eligible with unknown-outcome warning", eligibility, err)
	}
	var oldCallID, oldRouteState, oldLedgerState string
	var oldPersonal bool
	if err := store.pool.QueryRow(ctx, `SELECT c.call_id,c.state,l.state,l.personal_model FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&oldCallID, &oldRouteState, &oldLedgerState, &oldPersonal); err != nil ||
		oldRouteState != "unknown" || oldLedgerState != "unknown" || !oldPersonal {
		t.Fatalf("unknown personal call was not retained: route=%q ledger=%q personal=%t err=%v", oldRouteState, oldLedgerState, oldPersonal, err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RetryConversationRoute(ctx, principal, "", claim.Message.ConversationID, claim.Message.ID, instanceID,
		"route-unknown-personal-retry-001"); err != nil {
		t.Fatalf("retry unknown text-only route: %v", err)
	}
	retry, found, err := store.ClaimConversationRoute(ctx, "route-unknown-personal-worker", time.Minute)
	if err != nil || !found || retry.RouteAttempt != claim.RouteAttempt+1 {
		t.Fatalf("retry claim=%+v found=%t err=%v", retry, found, err)
	}
	retrySnapshot, err := store.LoadConversationRouteSnapshot(ctx, retry)
	if err != nil {
		t.Fatal(err)
	}
	retrySnapshot.Context.ModelID = value.ModelID
	client.err = nil
	decision, err := gateway.ClassifyConversationRoute(ctx, retry, retrySnapshot.Context)
	if err != nil || decision.Action != app.ConversationRouteNew || client.calls.Load() != 2 {
		t.Fatalf("retry classification=%+v calls=%d err=%v", decision, client.calls.Load(), err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, principal.UserID); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyConversationRoute(ctx, retry, retrySnapshot, decision); err != nil {
		t.Fatalf("apply retried route: %v", err)
	}
	var routes, tasks, ledgerEntries int
	var routeState string
	var currentAttempt int64
	if err := store.pool.QueryRow(ctx, `SELECT r.state,r.route_attempt,
 (SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id),
 (SELECT count(*) FROM tasks t WHERE t.conversation_id=r.conversation_id AND t.initiator_id=r.actor_id
   AND EXISTS (SELECT 1 FROM conversation_messages m WHERE m.id=$1 AND m.task_id=t.id)),
 (SELECT count(*) FROM model_call_ledger l WHERE l.owner_id=r.actor_id AND l.source='route' AND l.call_id IN
   (SELECT c.call_id FROM conversation_route_model_calls c WHERE c.message_id=r.message_id))
FROM conversation_message_routes r WHERE r.message_id=$1`, claim.Message.ID).
		Scan(&routeState, &currentAttempt, &routes, &tasks, &ledgerEntries); err != nil || routeState != "routed" ||
		currentAttempt != retry.RouteAttempt || routes != 2 || tasks != 1 || ledgerEntries != 2 {
		t.Fatalf("attempt evidence or route action: state=%q attempt=%d route_calls=%d tasks=%d ledgers=%d err=%v",
			routeState, currentAttempt, routes, tasks, ledgerEntries, err)
	}
	var oldState, newState, newCallID string
	if err := store.pool.QueryRow(ctx, `SELECT
 (SELECT state FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=$2),
 (SELECT state FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=$3),
 (SELECT call_id FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=$3)`,
		claim.Message.ID, claim.RouteAttempt, retry.RouteAttempt).Scan(&oldState, &newState, &newCallID); err != nil ||
		oldState != "unknown" || newState != "settled" || oldCallID == newCallID {
		t.Fatalf("retry overwrote prior unknown evidence: old=%q new=%q calls=%q/%q err=%v", oldState, newState, oldCallID, newCallID, err)
	}
}

func TestConversationRouteRetryAttemptsMigrationKeepsUnknownEvidence(t *testing.T) {
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, principal, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET owner_id=$1 WHERE id=$2`, principal.UserID, value.ModelID); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err := newMigrationProvider(store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 194); err != nil {
		t.Fatalf("roll back retry-attempt migration before exercising it: %v", err)
	}
	if _, err := provider.UpTo(ctx, 195); err != nil {
		t.Fatalf("reapply retry-attempt migration: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("restore current schema before exercising the route worker: %v", err)
	}
	messageID := claim.Message.ID
	recovered, found, err := store.ClaimConversationRoute(ctx, "route-unknown-migration-recovery", time.Minute)
	if err != nil || !found || recovered.Message.ID != messageID {
		t.Fatalf("reclaim route after execution-version migration: found=%t err=%v", found, err)
	}
	claim = recovered
	if err := store.pool.QueryRow(ctx, `SELECT aggregation_started_at,aggregation_deadline,aggregation_state
FROM conversation_message_routes WHERE message_id=$1`, messageID).
		Scan(&claim.AggregationStartedAt, &claim.AggregationDeadline, &claim.AggregationState); err != nil {
		t.Fatalf("reload the migrated route claim: %v", err)
	}

	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); err == nil {
		t.Fatal("first provider interruption reported a route decision")
	}
	if err := store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RetryConversationRoute(ctx, principal, "", claim.Message.ConversationID, claim.Message.ID, instanceID,
		"route-unknown-migration-retry-001"); err != nil {
		t.Fatalf("retry first unknown call: %v", err)
	}
	retry, found, err := store.ClaimConversationRoute(ctx, "route-unknown-migration-worker", time.Minute)
	if err != nil || !found || retry.RouteAttempt != claim.RouteAttempt+1 {
		t.Fatalf("retry claim=%+v found=%t err=%v", retry, found, err)
	}
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, retry)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = value.ModelID
	if _, err := gateway.ClassifyConversationRoute(ctx, retry, snapshot.Context); err == nil {
		t.Fatal("second provider interruption reported a route decision")
	}
	if err := store.FailConversationRoute(ctx, retry, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	var unknown int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_route_model_calls WHERE message_id=$1 AND state='unknown'`,
		claim.Message.ID).Scan(&unknown); err != nil || unknown != 2 {
		t.Fatalf("unknown route evidence count=%d, want 2: %v", unknown, err)
	}
	if _, err := provider.DownTo(ctx, 194); err == nil || !strings.Contains(err.Error(), "cannot restore single unresolved route call") {
		t.Fatalf("rollback discarded retry evidence: %v", err)
	}
}

func TestUnknownSharedProjectRouteRetryIsRejectedUntilReconciled(t *testing.T) {
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, principal, claim, value := routeModelFixture(t, true, client)
	ctx := context.Background()
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); err == nil {
		t.Fatal("provider interruption reported a route decision")
	}
	if err := store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	var callID string
	if err := store.pool.QueryRow(ctx, `SELECT call_id FROM conversation_route_model_calls WHERE message_id=$1 AND state='unknown'`, claim.Message.ID).Scan(&callID); err != nil {
		t.Fatal(err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	eligibility, err := store.GetConversationMessageRetryEligibility(ctx, principal, claim.Input.ProjectID, claim.Message.ConversationID,
		claim.Message.ID, instanceID)
	if err != nil || eligibility.Eligible || eligibility.Reason != app.ConversationMessageRetryReasonReconciliationRequired {
		t.Fatalf("unknown shared project route retry eligibility = %+v, %v; want reconciliation_required", eligibility, err)
	}
	if err := store.RetryConversationRoute(ctx, principal, claim.Input.ProjectID, claim.Message.ConversationID, claim.Message.ID,
		instanceID, "route-unknown-shared-retry-001"); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unknown shared model usage was blindly retried: %v", err)
	}
	var routeState, accountState, projectState string
	var attempt int64
	if err := store.pool.QueryRow(ctx, `SELECT r.state,r.route_attempt,l.state,p.status
FROM conversation_message_routes r JOIN conversation_route_model_calls c ON c.message_id=r.message_id
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
JOIN project_budget_ledger p ON p.project_id=c.project_id AND p.source=c.source AND p.call_id=c.call_id
WHERE r.message_id=$1`, claim.Message.ID).Scan(&routeState, &attempt, &accountState, &projectState); err != nil ||
		routeState != "failed" || attempt != claim.RouteAttempt || accountState != "unknown" || projectState != "unknown" || client.calls.Load() != 1 {
		t.Fatalf("blocked retry changed execution or budget evidence: route=%q attempt=%d account=%q project=%q calls=%d err=%v",
			routeState, attempt, accountState, projectState, client.calls.Load(), err)
	}
	if _, err := store.ReconcileUnknownModelCall(ctx, principal, app.ModelUsageReconcileCommand{OwnerID: principal.UserID,
		Source: app.ModelCallRoute, CallID: callID, InputTokens: 8, OutputTokens: 3, Evidence: "synthetic provider usage confirmed"}); err != nil {
		t.Fatalf("reconcile synthetic route usage: %v", err)
	}
	if err := store.RetryConversationRoute(ctx, principal, claim.Input.ProjectID, claim.Message.ConversationID, claim.Message.ID,
		instanceID, "route-unknown-shared-retry-001"); err != nil {
		t.Fatalf("retry reconciled route: %v", err)
	}
}

func TestUnknownSharedPlatformRouteRetryIsRejectedUntilReconciled(t *testing.T) {
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, principal, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); err == nil {
		t.Fatal("provider interruption reported a route decision")
	}
	if err := store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RetryConversationRoute(ctx, principal, "", claim.Message.ConversationID, claim.Message.ID,
		instanceID, "route-unknown-platform-retry-001"); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unknown shared platform usage was blindly retried: %v", err)
	}
	var routeState, accountState string
	var attempt int64
	var personal bool
	if err := store.pool.QueryRow(ctx, `SELECT r.state,r.route_attempt,l.state,l.personal_model
FROM conversation_message_routes r JOIN conversation_route_model_calls c ON c.message_id=r.message_id
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE r.message_id=$1`, claim.Message.ID).Scan(&routeState, &attempt, &accountState, &personal); err != nil ||
		routeState != "failed" || attempt != claim.RouteAttempt || accountState != "unknown" || personal || client.calls.Load() != 1 {
		t.Fatalf("blocked platform retry changed route or usage evidence: route=%q attempt=%d account=%q personal=%t calls=%d err=%v",
			routeState, attempt, accountState, personal, client.calls.Load(), err)
	}
}

func TestLateRouteModelResultCannotOverrideRetryAttempt(t *testing.T) {
	client := &routeModelClientTest{started: make(chan struct{}), release: make(chan struct{}),
		reply:         `{"action":"new","task_id":"","question":""}`,
		secondReply:   `{"action":"reply","task_id":"","question":"","reply":"新 attempt 的答复"}`,
		allowRepeated: true}
	defer releaseRouteTestClient(client)
	store, gateway, principal, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET owner_id=$1 WHERE id=$2`, principal.UserID, value.ModelID); err != nil {
		t.Fatal(err)
	}
	oldSnapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	oldSnapshot.Context.ModelID = value.ModelID
	type routeResult struct {
		decision app.ConversationRouteDecision
		err      error
	}
	lateResult := make(chan routeResult, 1)
	go func() {
		decision, err := gateway.ClassifyConversationRoute(ctx, claim, value)
		lateResult <- routeResult{decision: decision, err: err}
	}()
	select {
	case <-client.started:
	case result := <-lateResult:
		t.Fatalf("original route did not reach the synthetic provider: decision=%+v err=%v", result.decision, result.err)
	case <-time.After(10 * time.Second):
		t.Fatal("original route did not reach the synthetic provider")
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	newLease, found, err := store.ClaimConversationRoute(ctx, "route-retry-race-takeover", time.Minute)
	if err != nil || !found || newLease.LeaseVersion <= claim.LeaseVersion {
		t.Fatalf("take over original attempt: claim=%+v found=%t err=%v", newLease, found, err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, newLease, value); domain.CodeOf(err) != domain.CodeInvalidState || client.calls.Load() != 1 {
		t.Fatalf("takeover repeated an uncertain provider call: calls=%d err=%v", client.calls.Load(), err)
	}
	if err := store.FailConversationRoute(ctx, newLease, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RetryConversationRoute(ctx, principal, "", claim.Message.ConversationID, claim.Message.ID, instanceID,
		"route-late-result-retry-001"); err != nil {
		t.Fatalf("retry unknown pure-text route: %v", err)
	}
	retry, found, err := store.ClaimConversationRoute(ctx, "route-retry-race-next", time.Minute)
	if err != nil || !found || retry.RouteAttempt != claim.RouteAttempt+1 {
		t.Fatalf("retry claim=%+v found=%t err=%v", retry, found, err)
	}
	retrySnapshot, err := store.LoadConversationRouteSnapshot(ctx, retry)
	if err != nil {
		t.Fatal(err)
	}
	retrySnapshot.Context.ModelID = value.ModelID
	decision, err := gateway.ClassifyConversationRoute(ctx, retry, retrySnapshot.Context)
	if err != nil || decision.Action != app.ConversationRouteReply || client.calls.Load() != 2 {
		t.Fatalf("new attempt classification=%+v calls=%d err=%v", decision, client.calls.Load(), err)
	}
	if err := store.ApplyConversationRoute(ctx, retry, retrySnapshot, decision); err != nil {
		t.Fatalf("apply new attempt response: %v", err)
	}
	close(client.release)
	late := <-lateResult
	if late.err != nil || late.decision.Action != app.ConversationRouteNew {
		t.Fatalf("old provider response did not settle its original attempt: decision=%+v err=%v", late.decision, late.err)
	}
	if err := store.ApplyConversationRoute(ctx, claim, oldSnapshot, late.decision); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("late response applied to the newer route attempt: %v", err)
	}
	var routeState, latestAnswer string
	var taskID *string
	var attempt int64
	if err := store.pool.QueryRow(ctx, `SELECT r.state,r.route_attempt,m.task_id,
 (SELECT content FROM conversation_messages a WHERE a.conversation_id=m.conversation_id AND a.role='assistant'
  AND a.source_kind='conversation' ORDER BY a.sequence DESC LIMIT 1)
FROM conversation_message_routes r JOIN conversation_messages m ON m.id=r.message_id WHERE r.message_id=$1`, claim.Message.ID).
		Scan(&routeState, &attempt, &taskID, &latestAnswer); err != nil || routeState != "routed" || attempt != retry.RouteAttempt ||
		taskID != nil || latestAnswer != "新 attempt 的答复" {
		t.Fatalf("late result changed current route: state=%q attempt=%d task=%v answer=%q err=%v",
			routeState, attempt, taskID, latestAnswer, err)
	}
	var oldState, newState, oldCallID, newCallID string
	if err := store.pool.QueryRow(ctx, `SELECT
 (SELECT state FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=$2),
 (SELECT state FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=$3),
 (SELECT call_id FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=$2),
 (SELECT call_id FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=$3)`,
		claim.Message.ID, claim.RouteAttempt, retry.RouteAttempt).Scan(&oldState, &newState, &oldCallID, &newCallID); err != nil ||
		oldState != "settled" || newState != "settled" || oldCallID == newCallID {
		t.Fatalf("route attempts did not retain separate settlement evidence: old=%q new=%q calls=%q/%q err=%v",
			oldState, newState, oldCallID, newCallID, err)
	}
}

func TestRepeatedToolRequestReclassifiesOriginalDirectReplyAsOneTask(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"上次只提供了文字答复。"}`}
	store, gateway, principal, root, contextValue := routeModelFixtureWithMemberAndContent(t, false, false, client, "分析一下 Morde 项目")
	ctx := context.Background()
	initial, err := gateway.ClassifyConversationRoute(ctx, root, contextValue)
	if err != nil || initial.Action != app.ConversationRouteReply {
		t.Fatalf("initial direct response=%+v err=%v", initial, err)
	}
	rootSnapshot, err := store.LoadConversationRouteSnapshot(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	rootSnapshot.Context.ModelID = contextValue.ModelID
	if err := store.ApplyConversationRoute(ctx, root, rootSnapshot, initial); err != nil {
		t.Fatal(err)
	}

	hash, err := app.ConversationReceiptHash(root.Message.ConversationID, root.Message.Content, root.Input)
	if err != nil {
		t.Fatal(err)
	}
	message, _, err := store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
		ServiceInstanceID: root.ServiceInstanceID,
		Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: root.Message.OwnerID, ActorID: principal.UserID,
			ConversationID: root.Message.ConversationID, Role: conversation.RoleUser, Content: root.Message.Content},
		ClientID: "route-direct-reply-duplicate", RequestHash: hash, Input: root.Input, Authorization: root.Authorization,
	})
	if err != nil {
		t.Fatal(err)
	}
	duplicate, found, err := store.ClaimConversationRoute(ctx, "route-direct-reply-test", time.Minute)
	if err != nil || !found || duplicate.Message.ID != message.ID {
		t.Fatalf("claim repeated request=%+v found=%t err=%v", duplicate, found, err)
	}
	duplicateSnapshot, err := store.LoadConversationRouteSnapshot(ctx, duplicate)
	if err != nil || len(duplicateSnapshot.Context.RequestCandidates) != 1 ||
		duplicateSnapshot.Context.RequestCandidates[0].MessageID != root.Message.ID {
		t.Fatalf("duplicate candidates=%+v err=%v", duplicateSnapshot.Context.RequestCandidates, err)
	}
	if err := store.ApplyConversationRoute(ctx, duplicate, duplicateSnapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteJoin, TargetMessageID: root.Message.ID,
	}); err != nil {
		t.Fatal(err)
	}
	var rootState, rootDelivery, duplicateOf, duplicateDelivery string
	var rootAttempt int64
	if err := store.pool.QueryRow(ctx, `SELECT root.state,root.route_attempt,original.delivery_status,
COALESCE(duplicate.duplicate_of_message_id,''),repeated.delivery_status
FROM conversation_message_routes root
JOIN conversation_messages original ON original.id=root.message_id
JOIN conversation_message_routes duplicate ON duplicate.message_id=$2
JOIN conversation_messages repeated ON repeated.id=duplicate.message_id
WHERE root.message_id=$1`, root.Message.ID, duplicate.Message.ID).
		Scan(&rootState, &rootAttempt, &rootDelivery, &duplicateOf, &duplicateDelivery); err != nil ||
		rootState != "pending" || rootAttempt != root.RouteAttempt+1 || rootDelivery != "pending" ||
		duplicateOf != root.Message.ID || duplicateDelivery != "pending" {
		t.Fatalf("direct reply was not reopened with its duplicate: root=%s/%d delivery=%s link=%s duplicate=%s err=%v",
			rootState, rootAttempt, rootDelivery, duplicateOf, duplicateDelivery, err)
	}
	resumed, found, err := store.ClaimConversationRoute(ctx, "route-direct-reply-test", time.Minute)
	if err != nil || !found || resumed.Message.ID != root.Message.ID || resumed.RouteAttempt != rootAttempt {
		t.Fatalf("reclassification claim=%+v found=%t err=%v", resumed, found, err)
	}
	resumedSnapshot, err := store.LoadConversationRouteSnapshot(ctx, resumed)
	if err != nil {
		t.Fatal(err)
	}
	resumedSnapshot.Context.ModelID = contextValue.ModelID
	client.reply = `{"action":"new","task_id":"","question":"","dependency_task_ids":[]}`
	newDecision, err := gateway.ClassifyConversationRoute(ctx, resumed, resumedSnapshot.Context)
	if err != nil || newDecision.Action != app.ConversationRouteNew {
		t.Fatalf("reclassified request=%+v err=%v", newDecision, err)
	}
	resumedSnapshot.Context.ModelID = contextValue.ModelID
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, principal.UserID); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyConversationRoute(ctx, resumed, resumedSnapshot, newDecision); err != nil {
		t.Fatalf("apply resumed task classification: %v", err)
	}
	var taskCount, oldReplyCount int
	var rootTaskID, duplicateTaskID, relatedTaskID, rootTaskDelivery, duplicateTaskDelivery string
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM tasks WHERE conversation_id=$3),
COALESCE((SELECT task_id FROM conversation_messages WHERE id=$1),''),
COALESCE((SELECT task_id FROM conversation_messages WHERE id=$2),''),
COALESCE((SELECT original.task_id FROM conversation_message_routes duplicate
 JOIN conversation_messages original ON original.id=duplicate.duplicate_of_message_id WHERE duplicate.message_id=$2),''),
(SELECT delivery_status FROM conversation_messages WHERE id=$1),
(SELECT delivery_status FROM conversation_messages WHERE id=$2),
(SELECT count(*) FROM conversation_messages WHERE conversation_id=$3 AND role='assistant' AND content='上次只提供了文字答复。')`,
		root.Message.ID, duplicate.Message.ID, root.Message.ConversationID).
		Scan(&taskCount, &rootTaskID, &duplicateTaskID, &relatedTaskID, &rootTaskDelivery, &duplicateTaskDelivery, &oldReplyCount); err != nil ||
		taskCount != 1 || rootTaskID == "" || duplicateTaskID != "" || relatedTaskID != rootTaskID ||
		rootTaskDelivery != "pending" || duplicateTaskDelivery != rootTaskDelivery || oldReplyCount != 1 {
		t.Fatalf("reclassified direct reply: tasks=%d root=%s duplicate_task=%s related=%s delivery=%s/%s old_replies=%d err=%v",
			taskCount, rootTaskID, duplicateTaskID, relatedTaskID, rootTaskDelivery, duplicateTaskDelivery, oldReplyCount, err)
	}
}

func TestCoordinatorResumesSettledLegacyRouteDecisionWithoutRedispatch(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"答案是 42。"}`}
	store, gateway, _, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET route_attempt=0 WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatalf("prepare legacy route receipt: %v", err)
	}
	claim.RouteAttempt = 0
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = value.ModelID
	value = snapshot.Context

	legacyDecision, err := gateway.ClassifyConversationRoute(ctx, claim, value)
	if err != nil || legacyDecision.Action != app.ConversationRouteReply || legacyDecision.ModelOutput != client.reply {
		t.Fatalf("settle legacy route decision: %+v %v", legacyDecision, err)
	}
	legacyRequest, err := app.ConversationRouteModelRequest(value)
	if err != nil || len(legacyRequest.Input) != 1 {
		t.Fatalf("build legacy coordinator model request: %+v %v", legacyRequest, err)
	}
	request, err := json.Marshal(map[string]any{
		"provider": "morde", "model": value.ModelID,
		"messages": []any{
			map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": legacyRequest.Instructions}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": legacyRequest.Input[0].Text}}},
		},
		"tools": []any{}, "max_tokens": legacyRequest.MaxOutputTokens,
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, "coord_session_12345678", 0, request)
	if err != nil || response.Text != client.reply || client.calls.Load() != 1 {
		t.Fatalf("resume prior route decision through coordinator: response=%+v calls=%d err=%v", response, client.calls.Load(), err)
	}
}

func TestCoordinatorReusesSettledAttemptZeroCallAfterRequestUpgrade(t *testing.T) {
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"已保存的旧结果"}`}
	store, gateway, _, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET route_attempt=0 WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatalf("prepare legacy route receipt: %v", err)
	}
	claim.RouteAttempt = 0
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = value.ModelID
	value = snapshot.Context

	firstRequest := routeCoordinatorRequestRaw(t, value.ModelID, "legacy route prompt", `{"message":"hello route","history":[],"active_tasks":[]}`)
	first, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, "coord_session_upgrade_123", 0, firstRequest)
	if err != nil || first.Text != client.reply || client.calls.Load() != 1 {
		t.Fatalf("settle attempt-zero coordinator call: response=%+v calls=%d err=%v", first, client.calls.Load(), err)
	}

	changedRequest := routeCoordinatorRequestRaw(t, value.ModelID, "upgraded prompt with prior_requests", `{"message":"hello route","prior_requests":[],"history":[],"active_tasks":[]}`)
	second, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, "coord_session_upgrade_123", 0, changedRequest)
	if err != nil || second.Text != first.Text || client.calls.Load() != 1 {
		t.Fatalf("upgrade redispatched or replaced settled attempt-zero output: first=%+v second=%+v calls=%d err=%v",
			first, second, client.calls.Load(), err)
	}
	var calls, ledgerRows int
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=0),
(SELECT state FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=0),
(SELECT count(*) FROM model_call_ledger WHERE owner_id=$2 AND source='route')`, claim.Message.ID, claim.Message.ActorID).
		Scan(&calls, &state, &ledgerRows); err != nil || calls != 1 || state != "settled" || ledgerRows != 1 {
		t.Fatalf("attempt-zero billing evidence was duplicated: calls=%d state=%q ledger=%d err=%v", calls, state, ledgerRows, err)
	}
}

func TestUnknownLegacyAttemptZeroCoordinatorCallDoesNotBlockFreshRetry(t *testing.T) {
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, principal, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET owner_id=$1 WHERE id=$2`, principal.UserID, value.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET route_attempt=0 WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatalf("prepare legacy route receipt: %v", err)
	}
	claim.RouteAttempt = 0
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = value.ModelID
	value = snapshot.Context
	legacyRequest := routeCoordinatorRequestRaw(t, value.ModelID, "legacy route prompt", `{"message":"hello route","history":[],"active_tasks":[]}`)
	if _, err := gateway.CompleteConversationCoordinatorModel(ctx, claim, value, "coord_session_unknown_123", 0, legacyRequest); err == nil || client.calls.Load() != 1 {
		t.Fatalf("synthetic interruption was not recorded as unknown: calls=%d err=%v", client.calls.Load(), err)
	}
	if err := store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RetryConversationRoute(ctx, principal, "", claim.Message.ConversationID, claim.Message.ID, instanceID,
		"route-legacy-unknown-retry-001"); err != nil {
		t.Fatalf("retry isolated personal-model unknown: %v", err)
	}
	retry, found, err := store.ClaimConversationRoute(ctx, "route-legacy-unknown-worker", time.Minute)
	if err != nil || !found || retry.RouteAttempt != 1 {
		t.Fatalf("fresh attempt claim=%+v found=%t err=%v", retry, found, err)
	}
	retrySnapshot, err := store.LoadConversationRouteSnapshot(ctx, retry)
	if err != nil {
		t.Fatal(err)
	}
	retrySnapshot.Context.ModelID = value.ModelID
	client.err = nil
	decision, err := gateway.ClassifyConversationRoute(ctx, retry, retrySnapshot.Context)
	if err != nil || decision.Action != app.ConversationRouteNew || client.calls.Load() != 2 {
		t.Fatalf("fresh route attempt was blocked by old unknown: decision=%+v calls=%d err=%v", decision, client.calls.Load(), err)
	}
	var oldState, newState string
	var oldAttempts, newAttempts int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT state FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=0),
(SELECT state FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal' AND attempt=1),
(SELECT count(*) FROM model_call_ledger WHERE owner_id=$2 AND source='route'),
(SELECT count(*) FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal')`, claim.Message.ID, claim.Message.ActorID).
		Scan(&oldState, &newState, &oldAttempts, &newAttempts); err != nil || oldState != "unknown" || newState != "settled" ||
		oldAttempts != 2 || newAttempts != 2 {
		t.Fatalf("legacy unknown evidence was overwritten: old=%q new=%q ledger=%d calls=%d err=%v", oldState, newState, oldAttempts, newAttempts, err)
	}
}

func routeCoordinatorRequestRaw(t *testing.T, modelID, instructions, userText string) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"provider": "morde", "model": modelID,
		"messages": []any{
			map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": instructions}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": userText}}},
		},
		"tools": []any{}, "max_tokens": 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestRouteModelLeaseTakeoverHoldsAndRecoversLateResult(t *testing.T) {
	client := &routeModelClientTest{started: make(chan struct{}), release: make(chan struct{})}
	defer releaseRouteTestClient(client)
	store, gateway, _, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	result := make(chan error, 1)
	go func() { _, err := gateway.ClassifyConversationRoute(ctx, claim, value); result <- err }()
	select {
	case <-client.started:
	case err := <-result:
		t.Fatalf("route did not reach provider: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("route did not reach provider in time")
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	newClaim, found, err := store.ClaimConversationRoute(ctx, "route-worker-2", time.Minute)
	if err != nil || !found || newClaim.LeaseVersion <= claim.LeaseVersion {
		t.Fatalf("take over route: found=%t err=%v", found, err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, newClaim, value); domain.CodeOf(err) != domain.CodeInvalidState || client.calls.Load() != 1 {
		t.Fatalf("takeover repeated uncertain call: %v calls=%d", err, client.calls.Load())
	}
	var routeState, ledgerState string
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id WHERE c.message_id=$1`, claim.Message.ID).
		Scan(&routeState, &ledgerState); err != nil || routeState != "unknown" || ledgerState != "unknown" {
		t.Fatalf("takeover did not retain unknown hold: %s %s %v", routeState, ledgerState, err)
	}
	close(client.release)
	if err := <-result; err != nil {
		t.Fatalf("late result could not settle: %v", err)
	}
	decision, err := gateway.ClassifyConversationRoute(ctx, newClaim, value)
	if err != nil || decision.Action != app.ConversationRouteNew || client.calls.Load() != 1 {
		t.Fatalf("late result recovery = %+v, calls=%d err=%v", decision, client.calls.Load(), err)
	}
}

func TestRouteModelRejectsForgedHistoryAndRevokedCredential(t *testing.T) {
	client := &routeModelClientTest{}
	store, gateway, principal, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	value.History = []app.ConversationRouteHistory{{MessageID: "m1234567", Sequence: 1, Role: conversation.RoleUser, Content: "foreign"}}
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); err == nil || client.calls.Load() != 0 {
		t.Fatalf("forged history reached provider: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, principal.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ResolveConversationRouteModel(ctx, claim); domain.CodeOf(err) != domain.CodeUnauthenticated || client.calls.Load() != 0 {
		t.Fatalf("revoked route authorization accepted: %v", err)
	}
}

func TestRouteModelSelectionUsesAuthorizedTextPreferenceAndDefault(t *testing.T) {
	store, gateway, actor, claim, value := routeModelFixture(t, false, &routeModelClientTest{})
	ctx := context.Background()
	claim.Input.ModelID = ""
	metadata, err := json.Marshal(claim.Input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET request_metadata=$2::jsonb WHERE message_id=$1`, claim.Message.ID, metadata); err != nil {
		t.Fatal(err)
	}
	const otherModel = "p7654321"
	if _, err := store.pool.Exec(ctx, `INSERT INTO model_connections(id,owner_id,name,base_url,model_name,api_key_cipher,checked_at,capability_text,capability_tools)
 SELECT $2,NULL,'other route model',base_url,model_name,api_key_cipher,checked_at,true,false FROM model_connections WHERE id=$1`, value.ModelID, otherModel); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE admin_model_defaults SET model_connection_id=$1,version=1 WHERE id=1`, otherModel); err != nil {
		t.Fatal(err)
	}
	selected, err := gateway.ResolveConversationRouteModel(ctx, claim)
	if err != nil || selected != otherModel {
		t.Fatalf("platform default = %q %v", selected, err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO user_preferences(user_id,selected_model_id) VALUES ($1,$2)
ON CONFLICT (user_id) DO UPDATE SET selected_model_id=EXCLUDED.selected_model_id`, actor.UserID, value.ModelID); err != nil {
		t.Fatal(err)
	}
	selected, err = gateway.ResolveConversationRouteModel(ctx, claim)
	if err != nil || selected != value.ModelID {
		t.Fatalf("user preference = %q %v", selected, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET checked_at=NULL,capability_text=false WHERE id=$1`, value.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ResolveConversationRouteModel(ctx, claim); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unchecked preference silently fell back: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE user_preferences SET selected_model_id='' WHERE user_id=$1`, actor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE admin_model_defaults SET model_connection_id=NULL WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	selected, err = gateway.ResolveConversationRouteModel(ctx, claim)
	if err != nil || selected != otherModel {
		t.Fatalf("sole checked text model = %q %v", selected, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET checked_at=clock_timestamp(),capability_text=true WHERE id=$1`, value.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ResolveConversationRouteModel(ctx, claim); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("ambiguous models were silently selected: %v", err)
	}
}

func TestRouteModelExpiredDispatchAppearsForAdminReconciliation(t *testing.T) {
	client := &routeModelClientTest{started: make(chan struct{}), release: make(chan struct{})}
	defer releaseRouteTestClient(client)
	store, gateway, admin, claim, value := routeModelFixture(t, false, client)
	ctx := context.Background()
	result := make(chan error, 1)
	go func() { _, err := gateway.ClassifyConversationRoute(ctx, claim, value); result <- err }()
	select {
	case <-client.started:
	case err := <-result:
		t.Fatalf("route did not reach provider: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("route did not reach provider in time")
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListUnknownModelCalls(ctx, admin, admin.UserID, 100)
	if err != nil || len(items) != 1 || items[0].Source != app.ModelCallRoute {
		t.Fatalf("expired dispatched route is not visible to admin: %+v %v", items, err)
	}
	_, err = store.ReconcileUnknownModelCall(ctx, admin, app.ModelUsageReconcileCommand{OwnerID: admin.UserID, Source: app.ModelCallRoute,
		CallID: items[0].CallID, InputTokens: 8, OutputTokens: 3, Evidence: "provider usage confirmed"})
	if err != nil {
		t.Fatalf("reconcile expired route usage: %v", err)
	}
	close(client.release)
	if err := <-result; err == nil {
		t.Fatal("late provider result replaced an administratively reconciled unknown decision")
	}
	var routeState, accountState string
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id WHERE c.message_id=$1`, claim.Message.ID).
		Scan(&routeState, &accountState); err != nil || routeState != "unknown" || accountState != "settled" {
		t.Fatalf("reconciled route was invented: %s %s %v", routeState, accountState, err)
	}
}

func releaseRouteTestClient(client *routeModelClientTest) {
	select {
	case <-client.release:
	default:
		close(client.release)
	}
}

func prepareRouteTestReservation(t *testing.T, store *Store, claim app.ConversationRouteClaim, value app.ConversationRouteContext) app.ModelCallReservation {
	t.Helper()
	ctx := context.Background()
	var version time.Time
	if err := store.pool.QueryRow(ctx, `SELECT updated_at FROM model_connections WHERE id=$1`, value.ModelID).Scan(&version); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("route-test-reservation"))
	call := app.ModelCallReservation{Source: app.ModelCallRoute, OwnerID: claim.Message.ActorID, ProjectID: claim.Input.ProjectID,
		ModelID: value.ModelID, ProviderModel: "test-model", ConnectionVersion: version, CallID: "route-test-reservation",
		RequestDigest: digest[:], ReservedTokens: 100, Route: &app.ConversationRouteModelFence{Claim: claim, Context: value}}
	var projectCall *app.ProjectModelReservation
	if call.ProjectID != "" {
		usage := project.Usage{InputTokens: 80, OutputTokens: 20}
		rate, err := (routeRateTest{modelID: call.ModelID}).ProjectRateSnapshot(ctx, call.ModelID)
		if err != nil {
			t.Fatal(err)
		}
		cost, err := rate.EstimateTokenCost(usage)
		if err != nil {
			t.Fatal(err)
		}
		projectDigest := sha256.Sum256([]byte("route-test-project-reservation"))
		projectCall = &app.ProjectModelReservation{ProjectID: call.ProjectID, ActorID: call.OwnerID, Source: call.Source,
			CallID: call.CallID, ModelID: call.ModelID, Usage: usage, ReservedTokens: call.ReservedTokens, Rate: rate,
			ReservedMicros: cost, RequestDigest: projectDigest[:], AccountCall: call}
	}
	if prior, err := store.PrepareConversationRouteModelCall(ctx, call, projectCall); err != nil || prior != nil {
		t.Fatalf("prepare route reservation: prior=%v err=%v", prior, err)
	}
	return call
}

func TestRouteModelRejectsGenericLedgerLifecycle(t *testing.T) {
	store, _, _, claim, value := routeModelFixture(t, false, &routeModelClientTest{})
	ctx := context.Background()
	call := prepareRouteTestReservation(t, store, claim, value)
	if err := store.ReserveModelCall(ctx, call); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("generic route reservation accepted: %v", err)
	}
	if err := store.BeginModelCallDispatch(ctx, call); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("generic route dispatch accepted: %v", err)
	}
	if err := store.SettleModelCall(ctx, app.ModelCallSettlement{OwnerID: call.OwnerID, Source: call.Source, CallID: call.CallID,
		Usage: app.ModelUsage{Known: true, InputTokens: 1, OutputTokens: 1}}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("generic route settlement accepted: %v", err)
	}
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT state FROM conversation_route_model_calls WHERE message_id=$1`, claim.Message.ID).Scan(&state); err != nil || state != "reserved" {
		t.Fatalf("generic entry changed the route state: %q %v", state, err)
	}
}

func TestProjectRouteMemberRevokedBeforeDispatchReleasesBothReservations(t *testing.T) {
	client := &routeModelClientTest{}
	store, _, actor, claim, value := routeModelFixtureWithMember(t, true, true, client)
	ctx := context.Background()
	call := prepareRouteTestReservation(t, store, claim, value)
	var accountOwner, projectActor, conversationOwner string
	if err := store.pool.QueryRow(ctx, `SELECT l.owner_id,p.actor_id,c.owner_id FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
JOIN project_budget_ledger p ON p.project_id=c.project_id AND p.source=c.source AND p.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&accountOwner, &projectActor, &conversationOwner); err != nil ||
		accountOwner != actor.UserID || projectActor != actor.UserID || conversationOwner == actor.UserID {
		t.Fatalf("project route attribution: account=%q actor=%q owner=%q err=%v", accountOwner, projectActor, conversationOwner, err)
	}
	current, err := store.GetProject(ctx, conversationOwner, claim.Input.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveProjectMember(ctx, conversationOwner, claim.Input.ProjectID, actor.UserID, current.Version, "route-member-remove"); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginConversationRouteModelCall(ctx, call); err == nil || client.calls.Load() != 0 {
		t.Fatalf("revoked project member dispatched model: %v", err)
	}
	if _, err := store.MarkStaleModelCallsUnknown(ctx); err != nil {
		t.Fatal(err)
	}
	var routes, accounts, projects int
	if err := store.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM conversation_route_model_calls),
 (SELECT count(*) FROM model_call_ledger WHERE source='route'),(SELECT count(*) FROM project_budget_ledger WHERE source='route')`).
		Scan(&routes, &accounts, &projects); err != nil || routes != 0 || accounts != 0 || projects != 0 {
		t.Fatalf("undispatched revoked reservation remained: route=%d account=%d project=%d err=%v", routes, accounts, projects, err)
	}
}

func TestRouteRecoveryReleasesExpiredUndispatchedReservation(t *testing.T) {
	client := &routeModelClientTest{}
	store, gateway, _, claim, value := routeModelFixture(t, true, client)
	ctx := context.Background()
	prepareRouteTestReservation(t, store, claim, value)
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if marked, err := store.MarkStaleModelCallsUnknown(ctx); err != nil || marked != 0 {
		t.Fatalf("undispatched call marked unknown: %d %v", marked, err)
	}
	var routes, accounts, projects int
	if err := store.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM conversation_route_model_calls),
 (SELECT count(*) FROM model_call_ledger WHERE source='route'),(SELECT count(*) FROM project_budget_ledger WHERE source='route')`).
		Scan(&routes, &accounts, &projects); err != nil || routes != 0 || accounts != 0 || projects != 0 {
		t.Fatalf("expired undispatched reservation remained: route=%d account=%d project=%d err=%v", routes, accounts, projects, err)
	}
	newClaim, found, err := store.ClaimConversationRoute(ctx, "route-worker-recovered", time.Minute)
	if err != nil || !found {
		t.Fatalf("reclaim released route: found=%t err=%v", found, err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, newClaim, value); err != nil || client.calls.Load() != 1 {
		t.Fatalf("released route did not run once: calls=%d err=%v", client.calls.Load(), err)
	}
}

func TestRouteRecoveryFencesConcurrentDispatchAndLateResult(t *testing.T) {
	client := &routeModelClientTest{started: make(chan struct{}), release: make(chan struct{})}
	defer releaseRouteTestClient(client)
	store, gateway, _, claim, value := routeModelFixture(t, true, client)
	ctx := context.Background()
	result := make(chan error, 1)
	go func() { _, err := gateway.ClassifyConversationRoute(ctx, claim, value); result <- err }()
	select {
	case <-client.started:
	case err := <-result:
		t.Fatalf("route did not reach provider: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("route did not reach provider in time")
	}
	if _, err := store.pool.Exec(ctx, `UPDATE model_call_ledger SET created_at=clock_timestamp()-interval '3 minutes' WHERE owner_id=$1 AND source='route'`, claim.Message.ActorID); err != nil {
		t.Fatal(err)
	}
	if marked, err := store.MarkStaleModelCallsUnknown(ctx); err != nil || marked != 0 {
		t.Fatalf("live route was recovered by age: marked=%d err=%v", marked, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID); err != nil {
		t.Fatal(err)
	}
	if marked, err := store.MarkStaleModelCallsUnknown(ctx); err != nil || marked != 1 {
		t.Fatalf("expired route dispatch not held: marked=%d err=%v", marked, err)
	}
	var routeState, accountState, projectState string
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state,p.status FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
JOIN project_budget_ledger p ON p.project_id=c.project_id AND p.source=c.source AND p.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&routeState, &accountState, &projectState); err != nil ||
		routeState != "unknown" || accountState != "unknown" || projectState != "unknown" {
		t.Fatalf("expired route holds: %s %s %s err=%v", routeState, accountState, projectState, err)
	}
	close(client.release)
	if err := <-result; err != nil {
		t.Fatalf("late provider result did not settle: %v", err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state,p.status FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
JOIN project_budget_ledger p ON p.project_id=c.project_id AND p.source=c.source AND p.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&routeState, &accountState, &projectState); err != nil ||
		routeState != "settled" || accountState != "settled" || projectState != "settled" || client.calls.Load() != 1 {
		t.Fatalf("late route settlement: %s %s %s calls=%d err=%v", routeState, accountState, projectState, client.calls.Load(), err)
	}
}

func TestProjectRouteBudgetFailureDoesNotReserveEitherLedger(t *testing.T) {
	client := &routeModelClientTest{}
	store, gateway, _, claim, value := routeModelFixture(t, true, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE project_budgets SET limit_micros=1 WHERE project_id=$1`, claim.Input.ProjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); domain.CodeOf(err) != domain.CodeQuotaExceeded || client.calls.Load() != 0 {
		t.Fatalf("route ignored project budget: %v calls=%d", err, client.calls.Load())
	}
	var accountCount, projectCount int
	if err := store.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM model_call_ledger WHERE source='route'),
 (SELECT count(*) FROM project_budget_ledger WHERE source='route')`).Scan(&accountCount, &projectCount); err != nil || accountCount != 0 || projectCount != 0 {
		t.Fatalf("budget failure left partial reservations: account=%d project=%d err=%v", accountCount, projectCount, err)
	}
}

func TestProjectRouteUnknownUsageReconcilesBothLedgersWithoutDecision(t *testing.T) {
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, admin, claim, value := routeModelFixture(t, true, client)
	ctx := context.Background()
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); err == nil {
		t.Fatal("provider interruption reported a decision")
	}
	var callID, routeState, accountState, projectState string
	if err := store.pool.QueryRow(ctx, `SELECT c.call_id,c.state,l.state,p.status FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
JOIN project_budget_ledger p ON p.project_id=c.project_id AND p.source=c.source AND p.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&callID, &routeState, &accountState, &projectState); err != nil ||
		routeState != "unknown" || accountState != "unknown" || projectState != "unknown" {
		t.Fatalf("unknown route holds = %s %s %s %v", routeState, accountState, projectState, err)
	}
	if _, err := store.ReconcileUnknownModelCall(ctx, admin, app.ModelUsageReconcileCommand{OwnerID: admin.UserID, Source: app.ModelCallRoute,
		CallID: callID, InputTokens: 8, OutputTokens: 3, Evidence: "provider usage confirmed"}); err != nil {
		t.Fatalf("reconcile route usage: %v", err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state,p.status FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
JOIN project_budget_ledger p ON p.project_id=c.project_id AND p.source=c.source AND p.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&routeState, &accountState, &projectState); err != nil ||
		routeState != "unknown" || accountState != "settled" || projectState != "settled" {
		t.Fatalf("reconciled route states = %s %s %s %v", routeState, accountState, projectState, err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); domain.CodeOf(err) != domain.CodeInvalidState || client.calls.Load() != 1 {
		t.Fatalf("reconciliation triggered another route call: %v calls=%d", err, client.calls.Load())
	}
}

func TestProjectRoutePersonalModelReconcilesOnlyActorLedger(t *testing.T) {
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, admin, claim, value := routeModelFixtureWithMember(t, true, true, client)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET owner_id=$1 WHERE id=$2`, admin.UserID, value.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, value); err == nil {
		t.Fatal("personal model interruption reported a decision")
	}
	var callID, accountState, routeState string
	var personal bool
	var projectCount int
	if err := store.pool.QueryRow(ctx, `SELECT c.call_id,c.state,l.state,l.personal_model,
 (SELECT count(*) FROM project_budget_ledger WHERE source='route') FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&callID, &routeState, &accountState, &personal, &projectCount); err != nil ||
		routeState != "unknown" || accountState != "unknown" || !personal || projectCount != 0 {
		t.Fatalf("personal project route attribution: route=%s account=%s personal=%t project=%d err=%v", routeState, accountState, personal, projectCount, err)
	}
	if _, err := store.ReconcileUnknownModelCall(ctx, admin, app.ModelUsageReconcileCommand{OwnerID: admin.UserID, Source: app.ModelCallRoute,
		CallID: callID, InputTokens: 8, OutputTokens: 3, Evidence: "provider usage confirmed"}); err != nil {
		t.Fatalf("reconcile personal project route usage: %v", err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT c.state,l.state FROM conversation_route_model_calls c
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1`, claim.Message.ID).Scan(&routeState, &accountState); err != nil || routeState != "unknown" || accountState != "settled" {
		t.Fatalf("personal project route reconciliation: route=%s account=%s err=%v", routeState, accountState, err)
	}
}

func TestTaskModelDispatchRejectsPendingRevision(t *testing.T) {
	store, principal, reservation := modelUsageFixture(t)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, principal.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO conversations(id,owner_id,title) VALUES ('c1234567',$1,'test')`, principal.UserID); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("revision checkpoint"))
	if _, err := store.pool.Exec(ctx, `INSERT INTO tasks(id,owner_id,conversation_id,model_id,objective,status,auth_kind,auth_token_id,
 auth_client_installation_id,budget_active_seconds,budget_tool_calls,budget_model_tokens,usage_model_tokens,
 lease_owner,lease_version,lease_expires_at,execution_location,auth_version,auth_expires_at,agent_instance_id,
 agent_generation,agent_session_id,agent_engine_version,agent_profile_version,checkpoint_through_seq,checkpoint_digest)
 VALUES ('q1234567',$1,'c1234567','p1234567','test','running','client',$2,$3,600,10,125,0,
 'worker-1',3,clock_timestamp()+interval '1 hour','server',7,clock_timestamp()+interval '1 hour',
 'agent-1',2,'session-1','engine','profile',0,$4)`, principal.UserID, principal.TokenID, principal.ClientInstallationID, digest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_agent_sessions(task_id,owner_id,session_id,checkpoint_through_seq,checkpoint_digest)
VALUES ('q1234567',$1,'session-1',0,$2)`, principal.UserID, digest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_agent_instances
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,engine_version,profile_version,supervisor_id,
 stop_nonce_digest,lease_owner,lease_version,auth_version,initial_lease_ms,lease_expires_at,state)
VALUES ('q1234567',$1,'agent-1',2,'session-1','engine','profile','supervisor-1',$2,'worker-1',3,7,30000,
 clock_timestamp()+interval '30 seconds','active')`, principal.UserID, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_agent_checkpoints(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,
 from_seq,through_seq,digest,ciphertext,engine_version,profile_version,auth_version,lease_version)
 VALUES ('q1234567',$1,'agent-1',2,'session-1','session-1',0,0,$2,decode('01','hex'),'engine','profile',7,3)`, principal.UserID, digest[:]); err != nil {
		t.Fatal(err)
	}
	fence := app.ModelTaskFence{TaskID: "q1234567", OwnerID: principal.UserID, InitiatorID: principal.UserID, LeaseOwner: "worker-1", LeaseVersion: 3,
		AgentInstanceID: "agent-1", AgentGeneration: 2, AgentSessionID: "session-1", AuthorizationVersion: 7, ThroughSequence: 0,
		EngineVersion: "engine", ProfileVersion: "profile"}
	reservation.Source, reservation.Task, reservation.Principal = app.ModelCallTask, &fence, identity.Principal{}
	var err error
	reservation.CallID, err = app.DSHModelCallID(fence.TaskID, fence.AgentSessionID, fence.ThroughSequence)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveModelCall(ctx, reservation); err != nil {
		t.Fatalf("reserve current revision: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=1 WHERE id=$1`, fence.TaskID); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginModelCallDispatch(ctx, reservation); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("old revision was dispatched: %v", err)
	}
	if err := store.AbandonModelCallReservation(ctx, reservation); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveModelCall(ctx, reservation); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("old revision reserved another call: %v", err)
	}
}
