package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"
	"morde/server/internal/worker"
)

func receiveCausalMessage(t *testing.T, store *Store, claim app.ConversationRouteClaim, clientID, previousID, content string, reference ...string) conversation.Message {
	t.Helper()
	input := app.ConversationRoutingInput{ProjectID: claim.Input.ProjectID, ModelID: claim.Input.ModelID, PreviousClientMessageID: previousID,
		Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000}}
	if len(reference) != 0 {
		input.ReferenceTaskID = reference[0]
	}
	digest, err := app.ConversationReceiptHash(claim.Message.ConversationID, content, input)
	if err != nil {
		t.Fatal(err)
	}
	message, _, err := store.AcceptConversationMessage(context.Background(), app.ConversationMessageReceipt{
		Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: claim.Message.OwnerID,
			ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID, Role: conversation.RoleUser, Content: content},
		ServiceInstanceID: claim.ServiceInstanceID, ClientID: clientID, Input: input, RequestHash: digest, Authorization: claim.Authorization,
	})
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func claimCausalMessage(t *testing.T, store *Store, expected string) app.ConversationRouteClaim {
	t.Helper()
	claim, found, err := store.ClaimConversationRoute(context.Background(), "causal-route-worker", time.Minute)
	if err != nil || !found || claim.Message.ID != expected {
		t.Fatalf("claim causal message: id=%s found=%t err=%v", claim.Message.ID, found, err)
	}
	return claim
}

func classifyCausalMessage(t *testing.T, store *Store, gateway *app.ModelGatewayService, claim app.ConversationRouteClaim) (app.ConversationRouteSnapshot, app.ConversationRouteDecision) {
	t.Helper()
	ctx := context.Background()
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID, err = gateway.ResolveConversationRouteModel(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := gateway.ClassifyConversationRoute(ctx, claim, snapshot.Context)
	if err != nil {
		t.Fatalf("classify causal message: %v", err)
	}
	return snapshot, decision
}

func TestConversationRouteAppliesIndependentReplyWhilePredecessorIsProcessing(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"你好。"}`}
	store, gateway, _, predecessor, _ := routeModelFixture(t, false, client)
	followup := receiveCausalMessage(t, store, predecessor, "causal-independent-reply-001", predecessor.Message.ClientMessageID, "你好")
	claim := claimCausalMessage(t, store, followup.ID)
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil || !snapshot.Context.PreviousUnresolved || snapshot.PreviousRoutingState != "processing" {
		t.Fatalf("follow-up snapshot = %+v, err=%v; want processing predecessor", snapshot, err)
	}
	modelID, err := gateway.ResolveConversationRouteModel(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = modelID
	decision, err := gateway.ClassifyConversationRoute(ctx, claim, snapshot.Context)
	if err != nil || decision.Action != app.ConversationRouteReply {
		t.Fatalf("independent reply classification = %+v, err=%v", decision, err)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatalf("apply independent reply before predecessor route settles: %v", err)
	}
	var predecessorState, followupState string
	var replies int
	if err := store.pool.QueryRow(ctx, `SELECT
 (SELECT state FROM conversation_message_routes WHERE message_id=$1),
 (SELECT state FROM conversation_message_routes WHERE message_id=$2),
 (SELECT count(*) FROM conversation_messages WHERE conversation_id=$3 AND role='assistant' AND content='你好。')`,
		predecessor.Message.ID, followup.ID, predecessor.Message.ConversationID).Scan(&predecessorState, &followupState, &replies); err != nil {
		t.Fatal(err)
	}
	if predecessorState != "processing" || followupState != "routed" || replies != 1 {
		t.Fatalf("route states/replies = %q/%q/%d; want processing/routed/1", predecessorState, followupState, replies)
	}
}

func TestConversationRouteAppliesIndependentTaskWhilePredecessorIsProcessing(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{reply: `{"action":"new","task_id":"","question":""}`}
	store, gateway, _, predecessor, _ := routeModelFixture(t, false, client)
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, predecessor.Message.ActorID); err != nil {
		t.Fatal(err)
	}
	followup := receiveCausalMessage(t, store, predecessor, "causal-independent-task-001", predecessor.Message.ClientMessageID, "另外整理一份短报告")
	claim := claimCausalMessage(t, store, followup.ID)
	snapshot, decision := classifyCausalMessage(t, store, gateway, claim)
	if !snapshot.Context.PreviousUnresolved || snapshot.PreviousRoutingState != "processing" || decision.Action != app.ConversationRouteNew {
		t.Fatalf("independent task snapshot=%+v decision=%+v; want processing predecessor and new task", snapshot, decision)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatalf("apply independent task before predecessor route settles: %v", err)
	}
	var predecessorState, followupState, taskID string
	if err := store.pool.QueryRow(ctx, `SELECT
 (SELECT state FROM conversation_message_routes WHERE message_id=$1),
 (SELECT state FROM conversation_message_routes WHERE message_id=$2),
 (SELECT COALESCE(task_id,'') FROM conversation_messages WHERE id=$2)`,
		predecessor.Message.ID, followup.ID).Scan(&predecessorState, &followupState, &taskID); err != nil {
		t.Fatal(err)
	}
	if predecessorState != "processing" || followupState != "routed" || taskID == "" {
		t.Fatalf("route states/task = %q/%q/%q; want processing/routed/non-empty", predecessorState, followupState, taskID)
	}
}

func TestConversationRouteWorkerProcessesIndependentReplyWhenPredecessorArrivesLater(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"你好。"}`}
	store, gateway, _, firstClaim, _ := routeModelFixture(t, false, client)
	const latePredecessorID = "causal-late-predecessor-001"
	followup := receiveCausalMessage(t, store, firstClaim, "causal-out-of-order-followup-001", latePredecessorID, "你好")
	predecessor := receiveCausalMessage(t, store, firstClaim, latePredecessorID, firstClaim.Message.ClientMessageID, "独立工作")

	routeWorker, err := worker.NewConversationRouteWorker(worker.ConversationRouteWorkerOptions{
		Queue: store, Actions: store, Models: gateway, WorkerID: "causal-order-worker",
		LeaseDuration: time.Minute, PollInterval: time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	found, err := routeWorker.RunOnce(ctx)
	if err != nil || !found {
		t.Fatalf("route worker did not process out-of-order independent message: found=%t err=%v", found, err)
	}
	var followupState, predecessorState string
	var replies int
	if err := store.pool.QueryRow(ctx, `SELECT
 (SELECT state FROM conversation_message_routes WHERE message_id=$1),
 (SELECT state FROM conversation_message_routes WHERE message_id=$2),
 (SELECT count(*) FROM conversation_messages WHERE conversation_id=$3 AND role='assistant' AND content='你好。')`,
		followup.ID, predecessor.ID, firstClaim.Message.ConversationID).Scan(&followupState, &predecessorState, &replies); err != nil {
		t.Fatal(err)
	}
	if followupState != "routed" || predecessorState != "pending" || replies != 1 || client.calls.Load() != 1 {
		t.Fatalf("out-of-order route states/replies/model calls = %q/%q/%d/%d; want routed/pending/1/1",
			followupState, predecessorState, replies, client.calls.Load())
	}
}

func TestConversationRouteLatePredecessorResumesWithSeparateAccountedClassification(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{reply: `{"action":"clarify","task_id":"","question":"Need the previous message."}`}
	store, gateway, _, fixture, _ := routeModelFixture(t, false, client)
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, fixture.Message.ActorID); err != nil {
		t.Fatal(err)
	}
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}
	dependent := receiveCausalMessage(t, store, fixture, "causal-dependent-001", "causal-previous-001", "继续上面的任务")
	claim := claimCausalMessage(t, store, dependent.ID)
	snapshot, decision := classifyCausalMessage(t, store, gateway, claim)
	if !snapshot.PreviousMissing || !snapshot.Context.PreviousMissing || decision.Action != app.ConversationRouteClarify {
		t.Fatalf("missing predecessor snapshot=%+v decision=%+v", snapshot, decision)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var awaiting bool
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT state,awaiting_predecessor FROM conversation_message_routes WHERE message_id=$1`, dependent.ID).
		Scan(&state, &awaiting); err != nil || state != "waiting_user" || !awaiting {
		t.Fatalf("missing predecessor did not wait: state=%q awaiting=%t err=%v", state, awaiting, err)
	}
	independent := receiveCausalMessage(t, store, fixture, "causal-descendant-001", "causal-dependent-001", "另外写一首春天的短诗")
	independentClaim := claimCausalMessage(t, store, independent.ID)
	client.reply = `{"action":"new","task_id":"","question":""}`
	independentSnapshot, independentDecision := classifyCausalMessage(t, store, gateway, independentClaim)
	if err := store.ApplyConversationRoute(ctx, independentClaim, independentSnapshot, independentDecision); err != nil {
		t.Fatal(err)
	}
	var independentTaskID string
	if err := store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, independent.ID).Scan(&independentTaskID); err != nil {
		t.Fatal(err)
	}
	previous := receiveCausalMessage(t, store, fixture, "causal-previous-001", "", "整理一份本地合成报告")
	previousClaim := claimCausalMessage(t, store, previous.ID)
	beforePrevious, err := store.LoadConversationRouteSnapshot(ctx, previousClaim)
	if err != nil {
		t.Fatal(err)
	}
	for _, history := range beforePrevious.Context.History {
		if history.MessageID == dependent.ID || history.MessageID == independent.ID {
			t.Fatal("a direct or transitive descendant leaked into its predecessor's history")
		}
	}
	for _, candidate := range beforePrevious.Context.Candidates {
		if candidate.TaskID == independentTaskID {
			t.Fatal("a causally later Task leaked into its predecessor's candidates")
		}
	}
	client.reply = `{"action":"new","task_id":"","question":""}`
	previousSnapshot, previousDecision := classifyCausalMessage(t, store, gateway, previousClaim)
	if err := store.ApplyConversationRoute(ctx, previousClaim, previousSnapshot, previousDecision); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, previous.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	future := receiveCausalMessage(t, store, fixture, "causal-unrelated-001", "", "另外一条后到的消息")
	resumed := claimCausalMessage(t, store, dependent.ID)
	client.reply = fmt.Sprintf(`{"action":"status","task_id":%q,"question":""}`, taskID)
	snapshot, decision = classifyCausalMessage(t, store, gateway, resumed)
	if snapshot.PreviousMissing || snapshot.PreviousMessageID != previous.ID || snapshot.PreviousSequence <= dependent.Sequence ||
		decision.Action != app.ConversationRouteStatus || decision.TaskID != taskID {
		t.Fatalf("late predecessor not used as the causal target: snapshot=%+v decision=%+v", snapshot, decision)
	}
	seenPrevious := false
	for _, history := range snapshot.Context.History {
		if history.MessageID == previous.ID {
			seenPrevious = true
		}
		if history.MessageID == future.ID {
			t.Fatal("unrelated future message leaked into the routing context")
		}
	}
	if !seenPrevious {
		t.Fatal("exact late predecessor was absent from the routing context")
	}
	if err := store.ApplyConversationRoute(ctx, resumed, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var calls, settled int
	if err := store.pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE state='settled')
FROM conversation_route_model_calls WHERE message_id=$1`, dependent.ID).Scan(&calls, &settled); err != nil || calls != 2 || settled != 2 {
		t.Fatalf("causal classifications were not independently settled: calls=%d settled=%d err=%v", calls, settled, err)
	}
}

func TestConversationRouteMissingPredecessorAllowsOnlyVerifiedIndependentWork(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{}
	store, gateway, _, fixture, _ := routeModelFixture(t, false, client)
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, fixture.Message.ActorID); err != nil {
		t.Fatal(err)
	}
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}
	message := receiveCausalMessage(t, store, fixture, "causal-independent-001", "causal-never-arrived", "写一首关于春天的短诗")
	claim := claimCausalMessage(t, store, message.ID)
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil || !snapshot.PreviousMissing {
		t.Fatalf("missing predecessor not detected: %+v %v", snapshot, err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err == nil {
		t.Fatal("unclassified work created a Task with an unknown predecessor")
	}
	snapshot, decision := classifyCausalMessage(t, store, gateway, claim)
	if decision.Action != app.ConversationRouteNew {
		t.Fatalf("independence classification = %+v", decision)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := store.pool.QueryRow(ctx, `SELECT COALESCE(task_id,'') FROM conversation_messages WHERE id=$1`, message.ID).Scan(&taskID); err != nil || taskID == "" {
		t.Fatalf("independent request did not create a task: %q %v", taskID, err)
	}
}

func TestConversationRouteMissingPredecessorPublishesOnlySettledIndependentReply(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"答案是 4。"}`}
	store, gateway, _, fixture, _ := routeModelFixture(t, false, client)
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}

	message := receiveCausalMessage(t, store, fixture, "causal-reply-001", "causal-reply-never-arrived", "2+2 等于多少？")
	claim := claimCausalMessage(t, store, message.ID)
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil || !snapshot.PreviousMissing {
		t.Fatalf("missing predecessor snapshot=%+v err=%v", snapshot, err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	unverified := app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "答案是 4。"}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, unverified); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unverified independent reply was allowed: %v", err)
	}

	snapshot, decision := classifyCausalMessage(t, store, gateway, claim)
	if decision.Action != app.ConversationRouteReply || decision.Reply != "答案是 4。" {
		t.Fatalf("valid independent reply was not classified: %+v", decision)
	}
	_, replayed := classifyCausalMessage(t, store, gateway, claim)
	if replayed.Action != decision.Action || replayed.Reply != decision.Reply || client.calls.Load() != 1 {
		t.Fatalf("independent reply was not safely replayed: %+v calls=%d", replayed, client.calls.Load())
	}
	modified := decision
	modified.Reply = "答案是 5。"
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, modified); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("modified independent reply was allowed: %v", err)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("independent reply could be applied twice: %v", err)
	}

	var state, delivery, taskID, answer string
	var answers, tasks int
	if err := store.pool.QueryRow(ctx, `SELECT r.state,m.delivery_status,COALESCE(m.task_id,''),
COALESCE((SELECT max(a.content) FROM conversation_messages a WHERE a.variant_group_id=m.id AND a.role='assistant'),''),
(SELECT count(*) FROM conversation_messages a WHERE a.variant_group_id=m.id AND a.role='assistant'),
(SELECT count(*) FROM tasks t WHERE t.conversation_id=m.conversation_id)
FROM conversation_message_routes r JOIN conversation_messages m ON m.id=r.message_id WHERE r.message_id=$1`, message.ID).
		Scan(&state, &delivery, &taskID, &answer, &answers, &tasks); err != nil || state != "routed" || delivery != "applied" ||
		taskID != "" || answer != "答案是 4。" || answers != 1 || tasks != 0 {
		t.Fatalf("independent reply was not persisted once without a Task: route=%s delivery=%s task=%q answer=%q answers=%d tasks=%d err=%v",
			state, delivery, taskID, answer, answers, tasks, err)
	}
}

func TestConversationRouteRejectsCyclicPredecessors(t *testing.T) {
	ctx := context.Background()
	store, _, _, fixture, _ := routeModelFixture(t, false, &routeModelClientTest{})
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}
	first := receiveCausalMessage(t, store, fixture, "causal-cycle-first", "causal-cycle-second", "第一条")
	receiveCausalMessage(t, store, fixture, "causal-cycle-second", "causal-cycle-first", "第二条")
	claim := claimCausalMessage(t, store, first.ID)
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil || !snapshot.PreviousCycle {
		t.Fatalf("cyclic predecessor was not detected: %+v %v", snapshot, err)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err == nil {
		t.Fatal("cyclic predecessor created a Task")
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteClarify, Question: "消息顺序存在循环，请重新发送。"}); err != nil {
		t.Fatal(err)
	}
	var state string
	var awaiting bool
	if err := store.pool.QueryRow(ctx, `SELECT state,awaiting_predecessor FROM conversation_message_routes WHERE message_id=$1`, first.ID).
		Scan(&state, &awaiting); err != nil || state != "waiting_user" || awaiting {
		t.Fatalf("cycle state=%q awaiting=%t err=%v", state, awaiting, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET state='routed'
WHERE client_message_id='causal-cycle-second' AND conversation_id=$1`, fixture.Message.ConversationID); err != nil {
		t.Fatal(err)
	}
	descendant := receiveCausalMessage(t, store, fixture, "causal-cycle-descendant", "causal-cycle-first", "循环链之后的消息")
	descendantClaim := claimCausalMessage(t, store, descendant.ID)
	descendantSnapshot, err := store.LoadConversationRouteSnapshot(ctx, descendantClaim)
	if err != nil || !descendantSnapshot.PreviousCycle {
		t.Fatalf("cycle inside predecessor history was not detected: %+v %v", descendantSnapshot, err)
	}
}

func TestConversationRouteAcceptsLongAcyclicPredecessorChain(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{reply: `{"action":"reply","task_id":"","question":"","reply":"你好，答案是 4。"}`}
	store, gateway, _, fixture, _ := routeModelFixture(t, false, client)
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}

	previousID := ""
	const chainLength = 130
	for sequence := 1; sequence <= chainLength; sequence++ {
		clientID := fmt.Sprintf("causal-long-chain-%03d", sequence)
		receiveCausalMessage(t, store, fixture, clientID, previousID, fmt.Sprintf("历史消息 %03d", sequence))
		previousID = clientID
	}
	message := receiveCausalMessage(t, store, fixture, "causal-long-chain-current", previousID, "2+2 等于多少？")
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET state='routed'
WHERE service_instance_id=$1::uuid AND actor_id=$2 AND conversation_id=$3
 AND client_message_id LIKE 'causal-long-chain-%' AND client_message_id<>$4`,
		fixture.ServiceInstanceID, fixture.Message.ActorID, fixture.Message.ConversationID, "causal-long-chain-current"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_messages SET created_at=clock_timestamp()-interval '31 minutes'
WHERE id IN (SELECT message_id FROM conversation_message_routes
 WHERE service_instance_id=$1::uuid AND actor_id=$2 AND conversation_id=$3
  AND client_message_id LIKE 'causal-long-chain-%' AND client_message_id<>$4)`,
		fixture.ServiceInstanceID, fixture.Message.ActorID, fixture.Message.ConversationID, "causal-long-chain-current"); err != nil {
		t.Fatal(err)
	}
	claim := claimCausalMessage(t, store, message.ID)
	snapshot, decision := classifyCausalMessage(t, store, gateway, claim)
	if snapshot.PreviousCycle {
		t.Fatal("a long acyclic predecessor chain was classified as a cycle")
	}
	if decision.Action != app.ConversationRouteReply || decision.Reply != "你好，答案是 4。" {
		t.Fatalf("long conversation did not reach direct reply routing: %+v", decision)
	}
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatalf("apply direct reply after long acyclic chain: %v", err)
	}
}

func TestConversationRouteCausalityMigrationPreservesAndProtectsLedger(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{}
	store, gateway, _, fixture, value := routeModelFixture(t, false, client)
	if _, err := gateway.ClassifyConversationRoute(ctx, fixture, value); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err := newMigrationProvider(store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_message_routes SET route_attempt=0,auto_retry_count=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE conversation_route_model_calls SET attempt=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 159); err != nil {
		t.Fatalf("roll back ordinary route history: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("restore causal routing migration: %v", err)
	}
	prior, found, err := store.ClaimConversationRoute(ctx, "causal-migration-recovery-worker", time.Minute)
	if err != nil || !found || prior.Message.ID != fixture.Message.ID {
		t.Fatalf("reclaim in-flight route after execution-version migration: id=%s found=%t err=%v", prior.Message.ID, found, err)
	}
	if err := store.FailConversationRoute(ctx, prior, "routing_action_unavailable"); err != nil {
		t.Fatalf("settle recovered pre-migration route: %v", err)
	}
	var phase, state string
	if err := store.pool.QueryRow(ctx, `SELECT phase,state FROM conversation_route_model_calls WHERE message_id=$1`, fixture.Message.ID).
		Scan(&phase, &state); err != nil || phase != "normal" || state != "settled" {
		t.Fatalf("historical route evidence changed: phase=%q state=%q err=%v", phase, state, err)
	}
	missing := receiveCausalMessage(t, store, fixture, "migration-missing-message", "migration-previous-message", "全新独立的问题")
	claim := claimCausalMessage(t, store, missing.ID)
	_, decision := classifyCausalMessage(t, store, gateway, claim)
	if decision.Action != app.ConversationRouteNew {
		t.Fatalf("independence decision=%+v", decision)
	}
	if _, err := provider.DownTo(ctx, 159); err == nil || !strings.Contains(err.Error(), "cannot discard conversation route association or retry evidence") {
		t.Fatalf("rollback discarded independence ledger: %v", err)
	}
}

func TestConversationRouteUnknownIndependenceCallCannotDispatchNextPhase(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{err: errors.New("synthetic transport failure")}
	store, gateway, _, fixture, _ := routeModelFixture(t, false, client)
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}
	message := receiveCausalMessage(t, store, fixture, "causal-unknown-message", "causal-unknown-previous", "请继续")
	claim := claimCausalMessage(t, store, message.ID)
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil || !snapshot.PreviousMissing {
		t.Fatalf("missing predecessor snapshot=%+v err=%v", snapshot, err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, snapshot.Context); err == nil {
		t.Fatal("synthetic unknown provider result was accepted")
	}
	receiveCausalMessage(t, store, fixture, "causal-unknown-previous", "", "上一条内容")
	snapshot, err = store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil || snapshot.PreviousMissing {
		t.Fatalf("late predecessor snapshot=%+v err=%v", snapshot, err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	client.err = nil
	if _, err := gateway.ClassifyConversationRoute(ctx, claim, snapshot.Context); domain.CodeOf(err) != domain.CodeInvalidState || client.calls.Load() != 1 {
		t.Fatalf("unknown independence call was dispatched again: calls=%d err=%v", client.calls.Load(), err)
	}
}

func TestConversationRouteRetryIsolatesOldUnknownFromPredecessorRequeue(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{err: errors.New("synthetic provider interruption")}
	store, gateway, principal, fixture, _ := routeModelFixture(t, false, client)
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET owner_id=$1 WHERE id=$2`, principal.UserID, fixture.Input.ModelID); err != nil {
		t.Fatal(err)
	}
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}
	message := receiveCausalMessage(t, store, fixture, "causal-retry-dependent-001", "causal-retry-previous-001", "继续这项工作")
	firstClaim := claimCausalMessage(t, store, message.ID)
	firstSnapshot, err := store.LoadConversationRouteSnapshot(ctx, firstClaim)
	if err != nil || !firstSnapshot.PreviousMissing {
		t.Fatalf("initial missing predecessor snapshot=%+v err=%v", firstSnapshot, err)
	}
	firstSnapshot.Context.ModelID = fixture.Input.ModelID
	if _, err := gateway.ClassifyConversationRoute(ctx, firstClaim, firstSnapshot.Context); err == nil {
		t.Fatal("synthetic interruption reported a classification")
	}
	if err := store.FailConversationRoute(ctx, firstClaim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RetryConversationRoute(ctx, principal, "", firstClaim.Message.ConversationID, firstClaim.Message.ID, instanceID,
		"causal-retry-unknown-attempt-001"); err != nil {
		t.Fatalf("retry unknown personal predecessor route: %v", err)
	}
	secondClaim, found, err := store.ClaimConversationRoute(ctx, "causal-retry-new-attempt", time.Minute)
	if err != nil || !found || secondClaim.Message.ID != message.ID || secondClaim.RouteAttempt != firstClaim.RouteAttempt+1 {
		t.Fatalf("second attempt claim=%+v found=%t err=%v", secondClaim, found, err)
	}
	secondSnapshot, err := store.LoadConversationRouteSnapshot(ctx, secondClaim)
	if err != nil || !secondSnapshot.PreviousMissing {
		t.Fatalf("retried missing predecessor snapshot=%+v err=%v", secondSnapshot, err)
	}
	previous := receiveCausalMessage(t, store, fixture, "causal-retry-previous-001", "", "上一条合成消息")
	requeued, err := store.RequeueConversationRouteAfterPredecessor(ctx, secondClaim, secondSnapshot)
	if err != nil || !requeued {
		t.Fatalf("old attempt unknown blocked safe predecessor requeue: requeued=%t err=%v", requeued, err)
	}
	var state, oldCallState, oldLedgerState string
	var attempt int64
	if err := store.pool.QueryRow(ctx, `SELECT r.state,r.route_attempt,c.state,l.state
FROM conversation_message_routes r JOIN conversation_route_model_calls c ON c.message_id=r.message_id
JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE r.message_id=$1 AND c.attempt=$2`, message.ID, firstClaim.RouteAttempt).
		Scan(&state, &attempt, &oldCallState, &oldLedgerState); err != nil || state != "pending" ||
		attempt != secondClaim.RouteAttempt+1 || oldCallState != "unknown" || oldLedgerState != "unknown" {
		t.Fatalf("predecessor requeue changed attempt evidence: state=%q attempt=%d old_call=%q old_ledger=%q err=%v",
			state, attempt, oldCallState, oldLedgerState, err)
	}
	thirdClaim, found, err := store.ClaimConversationRoute(ctx, "causal-retry-resumed", time.Minute)
	if err != nil || !found || thirdClaim.Message.ID != message.ID || thirdClaim.RouteAttempt != attempt {
		t.Fatalf("resumed claim=%+v found=%t err=%v", thirdClaim, found, err)
	}
	thirdSnapshot, err := store.LoadConversationRouteSnapshot(ctx, thirdClaim)
	if err != nil || thirdSnapshot.PreviousMissing || thirdSnapshot.PreviousMessageID != previous.ID {
		t.Fatalf("resumed predecessor snapshot=%+v err=%v", thirdSnapshot, err)
	}
	thirdSnapshot.Context.ModelID = fixture.Input.ModelID
	client.err = nil
	decision, err := gateway.ClassifyConversationRoute(ctx, thirdClaim, thirdSnapshot.Context)
	if err != nil || decision.Action != app.ConversationRouteNew || client.calls.Load() != 2 {
		t.Fatalf("resumed route was not a fresh classification: decision=%+v calls=%d err=%v", decision, client.calls.Load(), err)
	}
	var oldRows, newRows int
	if err := store.pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM conversation_route_model_calls WHERE message_id=$1 AND attempt=$2 AND state='unknown'),
 (SELECT count(*) FROM conversation_route_model_calls WHERE message_id=$1 AND attempt=$3 AND state='settled')`,
		message.ID, firstClaim.RouteAttempt, thirdClaim.RouteAttempt).Scan(&oldRows, &newRows); err != nil || oldRows != 1 || newRows != 1 {
		t.Fatalf("attempt ledger rows old=%d new=%d err=%v", oldRows, newRows, err)
	}
}

func TestConversationRoutePredecessorArrivalFencesModelDispatch(t *testing.T) {
	for _, scenario := range []string{"reserved", "begin_conflict", "dispatched", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			client := &routeModelClientTest{}
			store, _, _, fixture, _ := routeModelFixture(t, true, client)
			if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
				t.Fatal(err)
			}
			message := receiveCausalMessage(t, store, fixture, "race-dependent-message", "race-previous-message", "请继续")
			claim := claimCausalMessage(t, store, message.ID)
			snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
			if err != nil || !snapshot.PreviousMissing {
				t.Fatalf("missing predecessor snapshot=%+v err=%v", snapshot, err)
			}
			snapshot.Context.ModelID = claim.Input.ModelID
			call := prepareRouteTestReservation(t, store, claim, snapshot.Context)
			if scenario == "dispatched" || scenario == "unknown" {
				if err := store.BeginConversationRouteModelCall(ctx, call); err != nil {
					t.Fatal(err)
				}
			}
			receiveCausalMessage(t, store, fixture, "race-previous-message", "", "上一条合成消息")
			if scenario == "begin_conflict" {
				if err := store.BeginConversationRouteModelCall(ctx, call); domain.CodeOf(err) != domain.CodeConflict {
					t.Fatalf("changed predecessor did not fence model dispatch: %v", err)
				}
			}
			if scenario == "unknown" {
				if err := store.SettleConversationRouteModelCall(ctx, call, nil, app.ModelUsage{}, true); err != nil {
					t.Fatal(err)
				}
			}
			requeued, err := store.RequeueConversationRouteAfterPredecessor(ctx, claim, snapshot)
			wantRequeued := scenario == "reserved" || scenario == "begin_conflict"
			if err != nil || requeued != wantRequeued || client.calls.Load() != 0 {
				t.Fatalf("predecessor race requeued=%t want=%t calls=%d err=%v", requeued, wantRequeued, client.calls.Load(), err)
			}
			var routeState string
			var calls, account, projectCalls int
			if err := store.pool.QueryRow(ctx, `SELECT r.state,
 (SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id),
 (SELECT count(*) FROM model_call_ledger l WHERE l.source='route' AND l.call_id=$2),
 (SELECT count(*) FROM project_budget_ledger p WHERE p.source='route' AND p.call_id=$2)
FROM conversation_message_routes r WHERE r.message_id=$1`, message.ID, call.CallID).
				Scan(&routeState, &calls, &account, &projectCalls); err != nil {
				t.Fatal(err)
			}
			if wantRequeued && (routeState != "pending" || calls != 0 || account != 0 || projectCalls != 0) {
				t.Fatalf("undispatched reservation was not released: state=%s route=%d account=%d project=%d", routeState, calls, account, projectCalls)
			}
			if !wantRequeued && (routeState != "processing" || calls != 1 || account != 1 || projectCalls != 1) {
				t.Fatalf("dispatched evidence was discarded: state=%s route=%d account=%d project=%d", routeState, calls, account, projectCalls)
			}
		})
	}
}

func TestConversationRouteContextChangeRequeuesOnlyBeforeDispatch(t *testing.T) {
	for _, scenario := range []string{"no_call", "reserved", "dispatched", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			client := &routeModelClientTest{}
			store, _, _, claim, value := routeModelFixture(t, false, client)
			var call app.ModelCallReservation
			if scenario != "no_call" {
				call = prepareRouteTestReservation(t, store, claim, value)
				if scenario == "dispatched" || scenario == "unknown" {
					if err := store.BeginConversationRouteModelCall(ctx, call); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "unknown" {
					if err := store.SettleConversationRouteModelCall(ctx, call, nil, app.ModelUsage{}, true); err != nil {
						t.Fatal(err)
					}
				}
			}

			requeued, err := store.RequeueConversationRouteAfterContextChange(ctx, claim)
			wantRequeued := scenario == "no_call" || scenario == "reserved"
			if err != nil || requeued != wantRequeued {
				t.Fatalf("context-change requeue=%t want=%t err=%v", requeued, wantRequeued, err)
			}
			var state string
			var routeAttempt int64
			var routeCalls, ledgerCalls int
			if err := store.pool.QueryRow(ctx, `SELECT r.state,r.route_attempt,
 (SELECT count(*) FROM conversation_route_model_calls c WHERE c.message_id=r.message_id),
 (SELECT count(*) FROM model_call_ledger l WHERE l.source='route' AND l.call_id=$2)
FROM conversation_message_routes r WHERE r.message_id=$1`, claim.Message.ID, call.CallID).
				Scan(&state, &routeAttempt, &routeCalls, &ledgerCalls); err != nil {
				t.Fatal(err)
			}
			if wantRequeued && (state != "pending" || routeAttempt != claim.RouteAttempt+1 || (scenario == "reserved" && (routeCalls != 0 || ledgerCalls != 0))) {
				t.Fatalf("safe context requeue state=%s attempt=%d routeCalls=%d ledgerCalls=%d", state, routeAttempt, routeCalls, ledgerCalls)
			}
			if !wantRequeued && (state != "processing" || routeAttempt != claim.RouteAttempt || routeCalls != 1 || ledgerCalls != 1) {
				t.Fatalf("dispatched evidence changed state=%s attempt=%d routeCalls=%d ledgerCalls=%d", state, routeAttempt, routeCalls, ledgerCalls)
			}
		})
	}
}

func TestConversationRouteLateRevisionsReachRealNodeInCausalOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &routeModelClientTest{}
	store, gateway, _, fixture, _ := routeModelFixture(t, false, client)
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, fixture.Message.ActorID); err != nil {
		t.Fatal(err)
	}
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}
	seed := receiveCausalMessage(t, store, fixture, "causal-revision-seed", "", "整理收入报告")
	seedClaim := claimCausalMessage(t, store, seed.ID)
	seedSnapshot, seedDecision := classifyCausalMessage(t, store, gateway, seedClaim)
	if err := store.ApplyConversationRoute(ctx, seedClaim, seedSnapshot, seedDecision); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, seed.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	second := receiveCausalMessage(t, store, fixture, "causal-revision-second", "causal-revision-first", "再只看净利润", taskID)
	secondClaim := claimCausalMessage(t, store, second.ID)
	client.reply = `{"action":"clarify","task_id":"","question":"Wait for the previous update."}`
	secondSnapshot, secondDecision := classifyCausalMessage(t, store, gateway, secondClaim)
	if err := store.ApplyConversationRoute(ctx, secondClaim, secondSnapshot, secondDecision); err != nil {
		t.Fatal(err)
	}
	first := receiveCausalMessage(t, store, fixture, "causal-revision-first", "", "只看收入", taskID)
	firstClaim := claimCausalMessage(t, store, first.ID)
	client.reply = fmt.Sprintf(`{"action":"update","task_id":%q,"question":""}`, taskID)
	firstSnapshot, firstDecision := classifyCausalMessage(t, store, gateway, firstClaim)
	if firstDecision.Action != app.ConversationRouteUpdate {
		t.Fatalf("first revision decision=%+v", firstDecision)
	}
	if err := store.ApplyConversationRoute(ctx, firstClaim, firstSnapshot, firstDecision); err != nil {
		t.Fatal(err)
	}
	secondClaim = claimCausalMessage(t, store, second.ID)
	secondSnapshot, secondDecision = classifyCausalMessage(t, store, gateway, secondClaim)
	if secondSnapshot.PreviousRoutingState != "waiting_adjustment" || secondDecision.Action != app.ConversationRouteUpdate || secondDecision.ExpectedRevision != 1 {
		t.Fatalf("second causal revision snapshot=%+v decision=%+v", secondSnapshot, secondDecision)
	}
	if err := store.ApplyConversationRoute(ctx, secondClaim, secondSnapshot, secondDecision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_stop_requests SET safe_after=clock_timestamp()-interval '1 second' WHERE task_id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	stop, found, err := store.ClaimNextTaskStop(ctx, "causal-stop-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim causal stop: found=%t err=%v", found, err)
	}
	if _, err := store.CompleteTaskStop(ctx, taskID, stop.Request.ID, stop.Request.LeaseOwner, stop.Request.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	if applied, err := store.ApplyNextConversationTaskRevision(ctx); err != nil || !applied {
		t.Fatalf("apply causal revisions: applied=%t err=%v", applied, err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "causal-task-worker", time.Minute)
	if err != nil || !found || claimed.ID != taskID {
		t.Fatalf("claim causal Task: found=%t err=%v", found, err)
	}
	model := &revisionBlockingModel{started: make(chan struct{})}
	executor := revisionTestExecutor(t, store, model)
	done := make(chan error, 1)
	go func() { done <- executor.ExecuteTask(ctx, claimed) }()
	select {
	case <-model.started:
	case err := <-done:
		t.Fatalf("causal Agent exited before model: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("causal Agent did not reach the local model")
	}
	model.mu.Lock()
	raw := append([]byte(nil), model.calls[0].RawRequest...)
	model.mu.Unlock()
	var request struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	var ordered []string
	for _, message := range request.Messages {
		if message.ID == first.ID || message.ID == second.ID {
			ordered = append(ordered, message.ID)
		}
	}
	if len(ordered) != 2 || ordered[0] != first.ID || ordered[1] != second.ID {
		t.Fatalf("causal revisions reached the model in the wrong order: %v", ordered)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("causal Agent stop error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("causal Agent did not stop")
	}
}

func TestConversationRouteLateRevisionPreservesInitialTaskContext(t *testing.T) {
	ctx := context.Background()
	client := &routeModelClientTest{reply: `{"action":"clarify","task_id":"","question":"Wait for the previous message."}`}
	store, gateway, _, fixture, _ := routeModelFixture(t, false, client)
	if _, err := store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, fixture.Message.ActorID); err != nil {
		t.Fatal(err)
	}
	if err := store.FailConversationRoute(ctx, fixture, "routing_action_unavailable"); err != nil {
		t.Fatal(err)
	}
	revision := receiveCausalMessage(t, store, fixture, "late-root-revision", "late-root-original", "只看收入")
	revisionClaim := claimCausalMessage(t, store, revision.ID)
	snapshot, decision := classifyCausalMessage(t, store, gateway, revisionClaim)
	if err := store.ApplyConversationRoute(ctx, revisionClaim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	original := receiveCausalMessage(t, store, fixture, "late-root-original", "", "整理报告")
	originalClaim := claimCausalMessage(t, store, original.ID)
	client.reply = `{"action":"new","task_id":"","question":""}`
	snapshot, decision = classifyCausalMessage(t, store, gateway, originalClaim)
	if err := store.ApplyConversationRoute(ctx, originalClaim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, original.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	revisionClaim = claimCausalMessage(t, store, revision.ID)
	client.reply = fmt.Sprintf(`{"action":"update","task_id":%q,"question":""}`, taskID)
	snapshot, decision = classifyCausalMessage(t, store, gateway, revisionClaim)
	if decision.Action != app.ConversationRouteUpdate {
		t.Fatalf("late revision decision=%+v", decision)
	}
	if err := store.ApplyConversationRoute(ctx, revisionClaim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_stop_requests SET safe_after=clock_timestamp()-interval '1 second' WHERE task_id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	stop, found, err := store.ClaimNextTaskStop(ctx, "late-root-stop", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim stopped revision: found=%t err=%v", found, err)
	}
	if _, err := store.CompleteTaskStop(ctx, taskID, stop.Request.ID, stop.Request.LeaseOwner, stop.Request.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	if applied, err := store.ApplyNextConversationTaskRevision(ctx); err != nil || !applied {
		t.Fatalf("apply late revision: applied=%t err=%v", applied, err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "late-root-task", time.Minute)
	if err != nil || !found || claimed.ID != taskID || claimed.ConversationContext == nil {
		t.Fatalf("late revision invalidated original context: found=%t task=%s err=%v", found, claimed.ID, err)
	}
	for _, message := range claimed.ConversationContext.Messages {
		if message.ID == revision.ID {
			t.Fatal("later revision leaked into the original Task context")
		}
	}
}
