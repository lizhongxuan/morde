package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"

	"github.com/jackc/pgx/v5"
)

func TestPostgresTaskTerminalDeliveryFactsAreAuthorizedSummaries(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET model_id='p1234567' WHERE id=$1`, f.request.Fence.TaskID); err != nil {
		t.Fatalf("set test Task model identity: %v", err)
	}
	commitTaskTerminalDeliveryFailure(t, f)
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-facts-reader", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim terminal delivery source: claims=%+v err=%v", claims, err)
	}
	claim := claims[0]
	facts, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, claim)
	if err != nil || !found || !app.ValidTaskTerminalDeliverySourceFacts(claim, facts) {
		t.Fatalf("read verified Task terminal delivery facts: facts=%+v found=%t err=%v", facts, found, err)
	}
	if facts.TaskStatus != "failed" || facts.FailureCode != "provider_unavailable" || facts.ModelID == "" ||
		facts.StepCounts.Total != 1 || facts.StepCounts.Failed != 1 || facts.StepCounts.Succeeded != 0 ||
		bytes.Contains([]byte(facts.ObjectiveSummary), []byte("Task stopped after a model error.")) {
		t.Fatalf("source facts included an unexpected value: %+v", facts)
	}
	modelRequest, err := app.BuildTaskTerminalDeliveryDSHModelRequest(facts.ModelID, facts)
	if err != nil {
		t.Fatal(err)
	}
	for _, privateIdentity := range []string{claim.OwnerID, claim.ConversationID, claim.TaskID, "source_sha256", "objective_sha256"} {
		if bytes.Contains(modelRequest, []byte(privateIdentity)) {
			t.Fatalf("model input contains internal identity %q: %s", privateIdentity, modelRequest)
		}
	}
	digest, err := app.TaskTerminalDeliveryFactsDigest(facts)
	if err != nil || !bytes.Equal(digest, facts.FactsSHA256) {
		t.Fatalf("facts summary digest mismatch: digest=%x stored=%x err=%v", digest, facts.FactsSHA256, err)
	}

	if _, err := f.store.pool.Exec(ctx, `UPDATE task_events SET payload=payload||'{"reason":"changed"}'::jsonb
WHERE task_id=$1 AND sequence=$2`, claim.TaskID, claim.SourceEventSequence); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, claim); err != nil || found {
		t.Fatalf("tampered source event remained readable: found=%t err=%v", found, err)
	}
	var state string
	if err := f.store.pool.QueryRow(ctx, `SELECT state FROM task_terminal_delivery_outbox WHERE id=$1`, claim.DeliveryID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != TaskTerminalDeliveryStateInvalidated {
		t.Fatalf("tampered source state=%q, want invalidated", state)
	}
}

func TestPostgresTaskTerminalDeliveryMessageAndPublishedMarkerAreAtomicAndIdempotent(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	var originalConversationID string
	if err := f.store.pool.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1`,
		f.request.Fence.TaskID).Scan(&originalConversationID); err != nil {
		t.Fatal(err)
	}
	sideConversationID, err := domain.NewConversationID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO conversations (id,owner_id,title) VALUES ($1,$2,$3)`,
		sideConversationID, f.request.Fence.OwnerID, "Another conversation"); err != nil {
		t.Fatal(err)
	}
	commitTaskTerminalDeliveryFailure(t, f)
	reply := "系统状态说明：任务执行状态为失败。原因：" + app.TaskTerminalDeliveryFailureExplanation("provider_unavailable")
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-publisher", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim terminal delivery source: claims=%+v err=%v", claims, err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x2a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claims[0], app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState,
		Text: reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], ciphertext)
	if err != nil || !changed || ready.State != app.TaskTerminalDeliveryStateReplyReady {
		t.Fatalf("persist fallback reply-ready: ready=%+v changed=%t err=%v", ready, changed, err)
	}
	if _, err := f.store.pool.Exec(ctx, `CREATE FUNCTION test_reject_terminal_delivery_publish() RETURNS trigger
LANGUAGE plpgsql AS $$ BEGIN
  IF OLD.state='reply_ready' AND NEW.state='published' THEN
    RAISE EXCEPTION 'forced terminal delivery publish marker failure';
  END IF;
  RETURN NEW;
END $$`); err != nil {
		t.Fatalf("create terminal delivery publish trigger function: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `CREATE TRIGGER test_reject_terminal_delivery_publish
BEFORE UPDATE ON task_terminal_delivery_outbox FOR EACH ROW EXECUTE FUNCTION test_reject_terminal_delivery_publish()`); err != nil {
		t.Fatalf("create terminal delivery publish trigger: %v", err)
	}
	if _, _, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply); err == nil {
		t.Fatal("message publication committed without the source marker")
	}
	if _, err := f.store.pool.Exec(ctx, `DROP TRIGGER test_reject_terminal_delivery_publish ON task_terminal_delivery_outbox`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `DROP FUNCTION test_reject_terminal_delivery_publish()`); err != nil {
		t.Fatal(err)
	}
	var assistantMessages int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE task_id=$1 AND role='assistant'`,
		ready.TaskID).Scan(&assistantMessages); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.store.pool.QueryRow(ctx, `SELECT state FROM task_terminal_delivery_outbox WHERE id=$1`, ready.DeliveryID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if assistantMessages != 0 || state != TaskTerminalDeliveryStateReplyReady {
		t.Fatalf("failed transaction was partially committed: assistant_messages=%d state=%q", assistantMessages, state)
	}

	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("publish terminal delivery: published=%t message=%q err=%v", published, messageID, err)
	}
	replayed, replayMessageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || replayed || replayMessageID != messageID {
		t.Fatalf("replayed terminal delivery: published=%t message=%q err=%v", replayed, replayMessageID, err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE id=$1 AND task_id=$2 AND role='assistant' AND content=$3`, messageID, ready.TaskID,
		reply).Scan(&assistantMessages); err != nil {
		t.Fatal(err)
	}
	if assistantMessages != 1 {
		t.Fatalf("published assistant messages=%d, want one", assistantMessages)
	}
	var originalReplies, misplacedReplies int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE conversation_id=$1),
       count(*) FILTER (WHERE conversation_id<>$1)
FROM conversation_messages WHERE owner_id=$2 AND role='assistant' AND (task_id=$3 OR content=$4)`,
		originalConversationID, f.request.Fence.OwnerID, ready.TaskID, reply).Scan(&originalReplies, &misplacedReplies); err != nil {
		t.Fatal(err)
	}
	if originalReplies != 1 || misplacedReplies != 0 {
		t.Fatalf("assistant reply location after replay: original=%d misplaced=%d; want 1/0", originalReplies, misplacedReplies)
	}
	var storedState, storedMessageID string
	if err := f.store.pool.QueryRow(ctx, `SELECT state,published_message_id FROM task_terminal_delivery_outbox WHERE id=$1`,
		ready.DeliveryID).Scan(&storedState, &storedMessageID); err != nil {
		t.Fatal(err)
	}
	if storedState != TaskTerminalDeliveryStatePublished || storedMessageID != messageID {
		t.Fatalf("published source identity changed: state=%q message=%q", storedState, storedMessageID)
	}

	receipt := app.ConversationDeliveryReceipt{ConversationID: originalConversationID,
		TaskID: ready.TaskID, MessageID: messageID, TaskRevision: &ready.TaskRevision, Surface: "pc"}
	record := func(actor string, value app.ConversationDeliveryReceipt, wantMatched, wantRecorded bool) {
		t.Helper()
		matched, recorded, err := f.store.RecordConversationDeliveryReceipt(ctx, actor, value)
		if err != nil || matched != wantMatched || recorded != wantRecorded {
			t.Fatalf("receipt matched=%t recorded=%t err=%v; want %t/%t", matched, recorded, err, wantMatched, wantRecorded)
		}
	}
	wrongChat := receipt
	wrongChat.ConversationID = sideConversationID
	record(f.request.Fence.OwnerID, wrongChat, false, false)
	record("u0000000", receipt, false, false)
	wrongRevision := receipt
	otherRevision := ready.TaskRevision + 1
	wrongRevision.TaskRevision = &otherRevision
	record(f.request.Fence.OwnerID, wrongRevision, false, false)
	wrongMessage := receipt
	wrongMessage.MessageID = "m0000000"
	if wrongMessage.MessageID == messageID {
		wrongMessage.MessageID = "m0000001"
	}
	record(f.request.Fence.OwnerID, wrongMessage, false, false)
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=$2 WHERE id=$1`, receipt.TaskID, otherRevision); err != nil {
		t.Fatal(err)
	}
	record(f.request.Fence.OwnerID, receipt, false, false)
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=$2 WHERE id=$1`, receipt.TaskID, ready.TaskRevision); err != nil {
		t.Fatal(err)
	}
	record(f.request.Fence.OwnerID, receipt, true, true)
	record(f.request.Fence.OwnerID, receipt, true, false)
	receipt.Surface = "ios"
	record(f.request.Fence.OwnerID, receipt, true, true)
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_delivery_receipts WHERE task_id=$1 AND message_id=$2`,
		receipt.TaskID, receipt.MessageID).Scan(&assistantMessages); err != nil || assistantMessages != 2 {
		t.Fatalf("native surface receipts=%d err=%v; want exactly two", assistantMessages, err)
	}
}

func TestPostgresTaskTerminalDeliveryCannotPublishAfterFinalOutcome(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	commitTaskTerminalDeliveryFailure(t, f)
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-final-outcome-fence", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim terminal delivery source: claims=%+v err=%v", claims, err)
	}
	reply := "系统状态说明：任务执行状态为失败。"
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x3b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claims[0], app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState, Text: reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], ciphertext)
	if err != nil || !changed {
		t.Fatalf("persist terminal response: changed=%t err=%v", changed, err)
	}
	finalMessageID := mustID(t, domain.NewMessageID)
	finalContent := "Task 修订的正式结果已经发布。"
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		publication, err := claimTaskOutcomePublicationSlotInTx(ctx, tx, ready.OwnerID, ready.TaskID, ready.TaskRevision,
			taskOutcomePublicationFinal, "conversation_result_review", "prior-final-result", finalMessageID, finalContent)
		if err != nil || publication.Disposition != taskOutcomePublicationClaimed {
			return fmt.Errorf("seed final Task outcome slot: publication=%+v err=%w", publication, err)
		}
		return insertMessage(ctx, tx, conversation.Message{ID: finalMessageID, OwnerID: ready.OwnerID, ActorID: ready.InitiatorID,
			ConversationID: ready.ConversationID, Role: conversation.RoleAssistant, Content: finalContent,
			SourceKind: "conversation", DeliveryStatus: conversation.DeliveryApplied})
	}); err != nil {
		t.Fatal(err)
	}
	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || published || messageID != "" {
		t.Fatalf("terminal response after final outcome = published:%t message:%q err:%v; want suppressed", published, messageID, err)
	}
	var deliveryState, slotKind, slotMessageID string
	if err := f.store.pool.QueryRow(ctx, `SELECT delivery.state,slot.publication_kind,slot.message_id
FROM task_terminal_delivery_outbox delivery JOIN task_outcome_publication_slots slot
 ON slot.task_id=delivery.task_id AND slot.task_revision=delivery.task_revision
WHERE delivery.id=$1`, ready.DeliveryID).Scan(&deliveryState, &slotKind, &slotMessageID); err != nil {
		t.Fatal(err)
	}
	if deliveryState != TaskTerminalDeliveryStateInvalidated || slotKind != string(taskOutcomePublicationFinal) ||
		slotMessageID != finalMessageID {
		t.Fatalf("terminal/final outcome state = delivery:%q slot:%q/%q", deliveryState, slotKind, slotMessageID)
	}
	var assistantMessageCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE owner_id=$1 AND conversation_id=$2 AND role='assistant'`,
		ready.OwnerID, ready.ConversationID).Scan(&assistantMessageCount); err != nil || assistantMessageCount != 1 {
		t.Fatalf("assistant messages after suppressed stage = %d err=%v; want the existing final only", assistantMessageCount, err)
	}
}

func TestPostgresTaskTerminalDeliveryWaitingReplyPublishesOnceAfterTokenExpiry(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET model_id='p1234567' WHERE id=$1`, f.request.Fence.TaskID); err != nil {
		t.Fatalf("set Task model identity for delivery facts: %v", err)
	}
	sequence := commitTaskTerminalDeliveryWaiting(t, f, "dsh_recovery_unresolved")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET auth_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`,
		f.request.Fence.TaskID); err != nil {
		t.Fatalf("expire the Task authorization snapshot after queuing: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET expires_at=clock_timestamp()-interval '1 second' WHERE id=$1 AND owner_id=$2`,
		f.principal.TokenID, f.principal.UserID); err != nil {
		t.Fatalf("expire the original authorization token after queuing: %v", err)
	}

	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-expired-token-publisher", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim waiting delivery after token expiry: claims=%+v err=%v", claims, err)
	}
	claim := claims[0]
	if claim.SourceKind != app.TaskTerminalDeliverySourceWaiting || claim.SourceEventSequence != sequence ||
		claim.TaskID != f.request.Fence.TaskID || claim.OwnerID != f.principal.UserID || claim.InitiatorID != f.principal.UserID {
		t.Fatalf("waiting delivery identity changed after token expiry: %+v", claim)
	}
	facts, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, claim)
	if err != nil || !found || !app.ValidTaskTerminalDeliverySourceFacts(claim, facts) {
		t.Fatalf("read waiting delivery facts after token expiry: found=%t err=%v facts=%+v", found, err, facts)
	}
	if facts.WaitingReason != "reconciliation_required" {
		t.Fatalf("waiting reason was not kept within the safe public vocabulary: %q", facts.WaitingReason)
	}

	const replyText = "这次任务没有形成可核实的答复。现有记录无法确定具体的中断原因，也无法确认上一步操作是否完成。执行进度保留在任务详情中。"
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x3b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claim, app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState,
		Text: replyText,
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claim, ciphertext)
	if err != nil || !changed || ready.State != TaskTerminalDeliveryStateReplyReady {
		t.Fatalf("persist waiting explanation after token expiry: ready=%+v changed=%t err=%v", ready, changed, err)
	}
	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, replyText)
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("publish waiting explanation after token expiry: published=%t message=%q err=%v", published, messageID, err)
	}
	replayed, replayMessageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, replyText)
	if err != nil || replayed || replayMessageID != messageID {
		t.Fatalf("replay waiting explanation after token expiry: published=%t message=%q err=%v", replayed, replayMessageID, err)
	}

	var messageCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE id=$1 AND task_id=$2 AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5
  AND role='assistant' AND source_kind='task' AND delivery_status='applied' AND content=$6`,
		messageID, claim.TaskID, claim.OwnerID, claim.InitiatorID, claim.ConversationID, replyText).Scan(&messageCount); err != nil {
		t.Fatal(err)
	}
	if messageCount != 1 {
		t.Fatalf("waiting explanation messages=%d, want exactly one bound to the original conversation", messageCount)
	}
	var state, storedMessageID string
	if err := f.store.pool.QueryRow(ctx, `SELECT state,published_message_id FROM task_terminal_delivery_outbox WHERE id=$1`,
		claim.DeliveryID).Scan(&state, &storedMessageID); err != nil {
		t.Fatal(err)
	}
	if state != TaskTerminalDeliveryStatePublished || storedMessageID != messageID {
		t.Fatalf("waiting delivery state=%q message=%q, want published message %q", state, storedMessageID, messageID)
	}
}

func TestPostgresTaskTerminalDeliveryRecoveryDiagnosisReachesModelFacts(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET model_id='p1234567',objective=objective||E'\n' WHERE id=$1`, f.request.Fence.TaskID); err != nil {
		t.Fatalf("set Task model identity for recovery diagnosis: %v", err)
	}
	sequence := commitTaskTerminalDeliveryWaiting(t, f, "dsh_recovery_unresolved", []byte(`{"reason":"dsh_recovery_unresolved","detail":{"phase":"recovery","failure_stage":"model_response_validation","failure_category":"unauthorized_tool","failure_reason":"tool_not_in_task_allowlist","tool_name":"morde_mcp_private","tool_call_id":"call_private","tool_dispatched":false}}`))
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-diagnosis-reader", 30*time.Second, 1)
	if err != nil || len(claims) != 1 || claims[0].SourceEventSequence != sequence {
		t.Fatalf("claim recovery diagnosis source: claims=%+v err=%v", claims, err)
	}
	facts, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, claims[0])
	if err != nil || !found || !app.ValidTaskTerminalDeliverySourceFacts(claims[0], facts) {
		t.Fatalf("read verified recovery diagnosis facts: found=%t facts=%+v err=%v", found, facts, err)
	}
	var rawObjective string
	if err := f.store.pool.QueryRow(ctx, `SELECT objective FROM tasks WHERE id=$1`, claims[0].TaskID).Scan(&rawObjective); err != nil {
		t.Fatalf("read raw objective for digest verification: %v", err)
	}
	objectiveDigest := sha256.Sum256([]byte(rawObjective))
	if facts.ObjectiveSummary != strings.TrimSpace(rawObjective) || !bytes.Equal(facts.ObjectiveSHA256, objectiveDigest[:]) {
		t.Fatalf("objective summary did not trim chat whitespace while retaining the raw-source digest")
	}
	const expected = "模型提出了当前任务未授权的工具操作，系统在派发前已拦截。"
	if facts.RecoveryDiagnosis != expected {
		t.Fatalf("recovery diagnosis facts = %q, want %q", facts.RecoveryDiagnosis, expected)
	}
	request, err := app.BuildTaskTerminalDeliveryDSHModelRequest(facts.ModelID, facts)
	if err != nil {
		t.Fatalf("build safe recovery explanation request: %v", err)
	}
	if !bytes.Contains(request, []byte(expected)) {
		t.Fatalf("terminal explanation request omitted the diagnosis: %s", request)
	}
	for _, internalValue := range []string{"unauthorized_tool", "tool_not_in_task_allowlist", "morde_mcp_private", "call_private"} {
		if bytes.Contains(request, []byte(internalValue)) {
			t.Fatalf("terminal explanation request exposed internal value %q: %s", internalValue, request)
		}
	}
}

func TestPostgresTaskTerminalDeliveryBudgetDiagnosisCountsOnlyCurrentRevisionSuccessfulWebCalls(t *testing.T) {
	for _, tc := range []struct {
		name, stage, category, reason, want string
	}{
		{"adaptive budget stage minimum", "model_call_reservation", "quota_exhausted", app.TaskModelBudgetStageMinimumReason, "后续模型请求在发送前被拦截：可用额度不足以满足这一步的最低预算预留"},
		{"budget reservation", "model_call_reservation", "task_budget_exhausted", "task_budget_reservation_exceeded", "后续模型请求在派发前被任务预算检查拦截"},
		{"tool output truncation", "model_response_validation", "truncated_response", app.TaskModelToolBatchTruncatedReason, "这一批工具没有执行"},
		{"output limit without result", "model_response_validation", "truncated_response", app.TaskModelOutputLimitNoVisibleResultReason, "没有生成可使用的答复或工具操作"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testTaskTerminalDeliveryWebCallEvidence(t, tc.stage, tc.category, tc.reason, tc.want)
		})
	}
}

func testTaskTerminalDeliveryWebCallEvidence(t *testing.T, stage, category, reason, want string) {
	t.Helper()
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	if _, _, err := f.service.Start(ctx, f.request); err != nil {
		t.Fatalf("start root Agent session for tool evidence: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET model_id='p1234567' WHERE id=$1`, f.request.Fence.TaskID); err != nil {
		t.Fatalf("set Task model identity for budget diagnosis: %v", err)
	}
	var currentRevision int64
	if err := f.store.pool.QueryRow(ctx, `SELECT current_revision FROM tasks WHERE id=$1`, f.request.Fence.TaskID).Scan(&currentRevision); err != nil {
		t.Fatal(err)
	}
	var nextSequence int64
	if err := f.store.pool.QueryRow(ctx, `SELECT COALESCE(max(sequence),0)+1 FROM task_steps WHERE task_id=$1`,
		f.request.Fence.TaskID).Scan(&nextSequence); err != nil {
		t.Fatal(err)
	}
	evidence := []struct {
		toolName string
		status   string
		revision int64
		key      string
		summary  string
	}{
		{toolName: "morde_web_search", status: "succeeded", revision: currentRevision, key: "search-success-1",
			summary: "private query: current news; URL: https://private.example/news; result: private result 1"},
		{toolName: "morde_web_search", status: "succeeded", revision: currentRevision, key: "search-success-2",
			summary: "private query: private search 2; URL: https://private.example/second; result: private result 2"},
		{toolName: "morde_web_read", status: "succeeded", revision: currentRevision, key: "read-success-1",
			summary: "private query: private read; URL: https://private.example/read; result: private page output"},
		{toolName: "morde_web_search", status: "failed", revision: currentRevision, key: "search-failed",
			summary: "failed search must not count"},
		{toolName: "morde_web_read", status: "running", revision: currentRevision, key: "read-unconfirmed",
			summary: "unconfirmed read must not count"},
		{toolName: "morde_private_tool", status: "succeeded", revision: currentRevision, key: "non-allowlisted-tool",
			summary: "non-allowlisted success must not count"},
		{toolName: "morde_web_search", status: "succeeded", revision: currentRevision + 1, key: "other-revision-search",
			summary: "other revision search must not count"},
		{toolName: "morde_web_read", status: "succeeded", revision: currentRevision + 1, key: "other-revision-read",
			summary: "other revision read must not count"},
	}
	for index, item := range evidence {
		stepID := mustID(t, domain.NewStepID)
		requestDigest := sha256.Sum256([]byte(item.key))
		if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_steps
(id,task_id,sequence,kind,status,title,summary,agent_session_id,task_revision,tool_call_key,tool_name,request_digest,phase,detail_state)
VALUES ($1,$2,$3,'tool',$4,'Web tool call',$5,$6,$7,$8,$9,$10,'execute','available')`,
			stepID, f.request.Fence.TaskID, nextSequence+int64(index), item.status, item.summary,
			f.request.Fence.AgentSessionID, item.revision, item.key, item.toolName, requestDigest[:]); err != nil {
			t.Fatalf("insert %s tool evidence: %v", item.key, err)
		}
	}
	event := []byte(fmt.Sprintf(`{"reason":"dsh_recovery_unresolved","detail":{"phase":"recovery","failure_stage":%q,"failure_category":%q,"failure_reason":%q,"query":"private event query","url":"https://private.example/event","result":"private event result","tool_call_id":"private-event-call"}}`, stage, category, reason))
	sequence := commitTaskTerminalDeliveryWaiting(t, f, "dsh_recovery_unresolved", event)
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-budget-facts-reader", 30*time.Second, 1)
	if err != nil || len(claims) != 1 || claims[0].SourceEventSequence != sequence {
		t.Fatalf("claim budget diagnosis source: claims=%+v err=%v", claims, err)
	}
	claim := claims[0]
	facts, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, claim)
	if err != nil || !found || !app.ValidTaskTerminalDeliverySourceFacts(claim, facts) {
		t.Fatalf("read verified budget diagnosis facts: found=%t facts=%+v err=%v", found, facts, err)
	}
	if facts.ReadOnlyToolExecution.SuccessfulWebSearchCalls != 2 || facts.ReadOnlyToolExecution.SuccessfulWebReadCalls != 1 {
		t.Fatalf("read-only call counts included failed, unconfirmed, non-allowlisted, or stale revision evidence: %+v",
			facts.ReadOnlyToolExecution)
	}
	if !strings.Contains(facts.RecoveryDiagnosis, "此前有2 次网页搜索和 1 次网页读取调用记录为成功") ||
		!strings.Contains(facts.RecoveryDiagnosis, want) ||
		!strings.Contains(facts.RecoveryDiagnosis, "不能证明网页信息已核实或答复已完成") {
		t.Fatalf("budget diagnosis does not distinguish earlier calls from unverified synthesis: %q", facts.RecoveryDiagnosis)
	}
	request, err := app.BuildTaskTerminalDeliveryDSHModelRequest(facts.ModelID, facts)
	if err != nil {
		t.Fatalf("build safe budget explanation request: %v", err)
	}
	for _, privateValue := range []string{"morde_web_search", "morde_web_read", "morde_private_tool", "private query", "private search 2",
		"https://private.example/news", "https://private.example/second", "https://private.example/read", "private page output",
		"private event query", "https://private.example/event", "private event result", "private-event-call",
		claim.TaskID, claim.OwnerID, claim.ConversationID, "source_sha256", reason} {
		if bytes.Contains(request, []byte(privateValue)) {
			t.Fatalf("model input leaked tool detail or identity %q: %s", privateValue, request)
		}
	}
	// Persist the safe explanation against that exact source and replay
	// publication to prove it stays in the initiating chat once.
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x61}, 32))
	if err != nil {
		t.Fatal(err)
	}
	reply := "这次任务没有形成可核实的答复。" + facts.RecoveryDiagnosis
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claim, app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState, Text: reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claim, ciphertext)
	if err != nil || !changed {
		t.Fatalf("persist recovery explanation: changed=%t err=%v", changed, err)
	}
	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("publish recovery explanation: published=%t message=%q err=%v", published, messageID, err)
	}
	published, replayID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || published || replayID != messageID {
		t.Fatalf("replay recovery explanation: published=%t message=%q err=%v", published, replayID, err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND owner_id=$2 AND conversation_id=$3 AND actor_id=$4 AND role='assistant' AND content=$5`,
		claim.TaskID, claim.OwnerID, claim.ConversationID, claim.InitiatorID, reply).Scan(&count); err != nil || count != 1 {
		t.Fatalf("explanation not unique in originating chat: count=%d err=%v", count, err)
	}
}

func TestPostgresTaskTerminalDeliveryStillInvalidatesAfterInstallationRevocation(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	commitTaskTerminalDeliveryWaiting(t, f, "dsh_recovery_unresolved")
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-revoked-installation", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim waiting delivery before revocation: claims=%+v err=%v", claims, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE client_installations SET revoked_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2`, f.principal.ClientInstallationID, f.principal.UserID); err != nil {
		t.Fatalf("revoke the task's client installation: %v", err)
	}
	if _, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, claims[0]); err != nil || found {
		t.Fatalf("delivery remained authorized after installation revocation: found=%t err=%v", found, err)
	}
	var state string
	if err := f.store.pool.QueryRow(ctx, `SELECT state FROM task_terminal_delivery_outbox WHERE id=$1`, claims[0].DeliveryID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != TaskTerminalDeliveryStateInvalidated {
		t.Fatalf("delivery state after installation revocation=%q, want invalidated", state)
	}
}

func TestPostgresTaskTerminalDeliveryWaitsForLaterRouteClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		revision  bool
		wantState string
	}{
		{name: "progress query resumes prepared reply", wantState: TaskTerminalDeliveryStatePublished},
		{name: "revision invalidates prepared reply", revision: true, wantState: TaskTerminalDeliveryStateInvalidated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgentLifecycleFixture(t)
			ctx := context.Background()
			commitTaskTerminalDeliveryFailure(t, f)
			claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-route-fence", 30*time.Second, 1)
			if err != nil || len(claims) != 1 {
				t.Fatalf("claim terminal delivery source: claims=%+v err=%v", claims, err)
			}
			ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], []byte("synthetic encrypted reply"))
			if err != nil || !changed {
				t.Fatalf("persist terminal reply-ready: changed=%t err=%v", changed, err)
			}
			messageID := mustID(t, domain.NewMessageID)
			if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
				return insertMessage(ctx, tx, conversation.Message{ID: messageID, OwnerID: ready.OwnerID,
					ActorID: ready.InitiatorID, ConversationID: ready.ConversationID, Role: conversation.RoleUser,
					Content: "How is the task going?", SourceKind: "conversation",
					DeliveryStatus: conversation.DeliveryPending})
			}); err != nil {
				t.Fatalf("insert later pending user input: %v", err)
			}
			if _, err := f.store.pool.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot)
SELECT instance_id,$1,$2,$3,$4,'later-input-0001',$5,'{}'::jsonb,'{}'::jsonb FROM service_identity WHERE singleton=true`,
				ready.OwnerID, ready.InitiatorID, ready.ConversationID, messageID, bytes.Repeat([]byte{0x44}, 32)); err != nil {
				t.Fatalf("insert pending conversation route: %v", err)
			}
			published, publishedID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready,
				"The terminal reply waits until the later route is classified.")
			if err != nil || published || publishedID != "" {
				t.Fatalf("reply published before later route settled: published=%t message=%q err=%v", published, publishedID, err)
			}
			var state string
			if err := f.store.pool.QueryRow(ctx, `SELECT state FROM task_terminal_delivery_outbox WHERE id=$1`, ready.DeliveryID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if state != "pending" {
				t.Fatalf("deferred source state=%q, want pending", state)
			}
			if readyItems, err := f.store.ListTaskTerminalDeliveryReplyReady(ctx, 1); err != nil || len(readyItems) != 0 {
				t.Fatalf("deferred reply remained in ready scan: items=%+v err=%v", readyItems, err)
			}

			if tc.revision {
				var sequence int64
				if err := f.store.pool.QueryRow(ctx, `SELECT sequence FROM conversation_messages WHERE id=$1`, messageID).Scan(&sequence); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_revision_intents
(message_id,task_id,owner_id,initiator_id,conversation_id,message_sequence,expected_revision,state)
VALUES ($1,$2,$3,$4,$5,$6,0,'pending')`, messageID, ready.TaskID, ready.OwnerID,
					ready.InitiatorID, ready.ConversationID, sequence); err != nil {
					t.Fatalf("record later revision intent: %v", err)
				}
				if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET state='waiting_adjustment' WHERE message_id=$1`, messageID); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_messages SET delivery_status='applied' WHERE id=$1`, messageID); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET state='routed' WHERE message_id=$1`, messageID); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
				return wakeDeferredTaskTerminalDeliveriesForConversationRouteInTx(ctx, tx,
					ready.OwnerID, ready.InitiatorID, ready.ConversationID)
			}); err != nil {
				t.Fatalf("reconcile deferred delivery after route settled: %v", err)
			}
			if err := f.store.pool.QueryRow(ctx, `SELECT state FROM task_terminal_delivery_outbox WHERE id=$1`, ready.DeliveryID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if tc.revision {
				if state != tc.wantState {
					t.Fatalf("revision source state=%q, want %q", state, tc.wantState)
				}
				return
			}
			if state != "reply_ready" {
				t.Fatalf("progress route did not resume prepared reply: state=%q", state)
			}
			readyAfterRoute, found, err := f.store.GetTaskTerminalDeliveryReplyReady(ctx, ready.DeliveryID)
			if err != nil || !found {
				t.Fatalf("load reply after progress route: found=%t err=%v", found, err)
			}
			published, publishedID, err = f.store.PublishTaskTerminalDeliveryReply(ctx, readyAfterRoute,
				"The terminal outcome remains available after the progress query.")
			if err != nil || !published || !domain.ValidMessageID(publishedID) {
				t.Fatalf("publish resumed terminal reply: published=%t message=%q err=%v", published, publishedID, err)
			}
		})
	}
}

func TestPostgresTaskTerminalDeliverySurvivesRoutedIndependentTask(t *testing.T) {
	t.Run("independent root", func(t *testing.T) { verifyTaskTerminalDeliveryAfterNewRoute(t, false) })
	t.Run("root references original task", func(t *testing.T) { verifyTaskTerminalDeliveryAfterNewRoute(t, true) })
}

func verifyTaskTerminalDeliveryAfterNewRoute(t *testing.T, referencesOriginal bool) {
	t.Helper()
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	commitTaskTerminalDeliveryFailure(t, f)
	claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "terminal-independent-route", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim terminal delivery source: claims=%+v err=%v", claims, err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], []byte("synthetic encrypted reply"))
	if err != nil || !changed {
		t.Fatalf("persist terminal reply-ready: changed=%t err=%v", changed, err)
	}
	instanceID, err := f.store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	token, err := f.store.GetTokenByID(ctx, f.principal.TokenID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher,capability_text,checked_at)
VALUES ('p1234567',$1,'route test','http://127.0.0.1','test',decode(repeat('01',29),'hex'),true,clock_timestamp())`, ready.OwnerID); err != nil {
		t.Fatal(err)
	}
	routes := routeActionsTestFixture{store: f.store, ownerID: ready.OwnerID, instanceID: instanceID,
		authorization: task.Authorization{Kind: string(identity.KindClient), TokenID: token.ID,
			ClientInstallationID: token.ClientInstallationID, Version: 1, ExpiresAt: &token.ExpiresAt}}
	input := app.ConversationRoutingInput{}
	if referencesOriginal {
		input.ReferenceTaskID = ready.TaskID
	}
	claim := routes.receiveInConversation(t, ready.ConversationID, "terminal-independent-0001", "Start a different task.", input)
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew, ExplicitNew: true}); err != nil {
		t.Fatal(err)
	}
	var independentTaskID, routeState, deliveryStatus string
	if err := f.store.pool.QueryRow(ctx, `SELECT message.task_id,route.state,message.delivery_status
FROM conversation_messages message JOIN conversation_message_routes route ON route.message_id=message.id
WHERE message.id=$1 AND message.conversation_id=$2`,
		claim.Message.ID, ready.ConversationID).Scan(&independentTaskID, &routeState, &deliveryStatus); err != nil ||
		!domain.ValidTaskID(independentTaskID) || independentTaskID == ready.TaskID ||
		routeState != "routed" || deliveryStatus != string(conversation.DeliveryApplied) {
		t.Fatalf("expected a second routed Task in the same conversation: task=%q route=%q delivery=%q err=%v",
			independentTaskID, routeState, deliveryStatus, err)
	}
	const reply = "The first task stopped before it could verify the results."
	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if referencesOriginal {
		if err != nil || published || messageID != "" {
			t.Fatalf("reply published despite explicit reference to the source Task: published=%t message=%q err=%v",
				published, messageID, err)
		}
		var state string
		if err := f.store.pool.QueryRow(ctx, `SELECT state FROM task_terminal_delivery_outbox WHERE id=$1`,
			ready.DeliveryID).Scan(&state); err != nil || state != TaskTerminalDeliveryStateInvalidated {
			t.Fatalf("source after explicitly referenced input state=%q, want invalidated; err=%v", state, err)
		}
		return
	}
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("independent routed Task suppressed the first reply: published=%t message=%q err=%v", published, messageID, err)
	}
	if published, replayID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply); err != nil || published || replayID != messageID {
		t.Fatalf("publication replay=%t id=%q want=%q err=%v", published, replayID, messageID, err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE conversation_id=$1 AND task_id=$2 AND role='assistant' AND content=$3`,
		ready.ConversationID, ready.TaskID, reply).Scan(&count); err != nil || count != 1 {
		t.Fatalf("first Task reply count=%d err=%v", count, err)
	}
}
