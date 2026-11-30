package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const terminalBudgetOutboxTaskModelID = "p1234567"

func TestTaskTerminalDeliveryKnownBudgetRefusalPublishesWithoutModel(t *testing.T) {
	requireT07LocalPostgres(t)
	for _, tc := range []struct {
		name, category, reason, explanation string
	}{
		{"hard_reservation", "task_budget_exhausted", "task_budget_reservation_exceeded", "派发前被任务预算检查拦截"},
		{"stage_minimum_after_tool", "quota_exhausted", app.TaskModelBudgetStageMinimumReason, "发送前被拦截：可用额度不足"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testKnownBudgetRefusalPublishesWithoutModel(t, tc.category, tc.reason, tc.explanation)
		})
	}
}

func testKnownBudgetRefusalPublishesWithoutModel(t *testing.T, category, reason, explanation string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatalf("enable local synthetic Task execution: %v", err)
	}

	audit, err := app.NewAuditService(store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(store, store, store, audit, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 5, LoginWindow: time.Minute,
	}, f01DefaultHosts{})
	if err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, createF01Session(t, ctx, store, owner.ID))
	if err != nil || principal.Kind != identity.KindSession || principal.UserID != owner.ID {
		t.Fatalf("verify local synthetic Task session: kind=%q owner_matches=%t err=%v", principal.Kind, principal.UserID == owner.ID, err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	submitted, err := tasks.Submit(ctx, principal, app.SubmitTaskCommand{
		ModelID: terminalBudgetOutboxTaskModelID, Objective: "看看今天有什么新闻。",
		Budget:         task.Budget{ActiveSeconds: 60, ToolCalls: 2, ModelTokens: 1},
		IdempotencyKey: "terminal-budget-outbox-e2e-001",
	})
	if err != nil {
		t.Fatalf("submit local synthetic Task: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "terminal-budget-outbox-task-worker", time.Minute)
	if err != nil || !found || claimed.ID != submitted.Task.ID || claimed.ConversationID != submitted.Conversation.ID {
		t.Fatalf("claim local synthetic Task: found=%t task_matches=%t conversation_matches=%t err=%v",
			found, claimed.ID == submitted.Task.ID, claimed.ConversationID == submitted.Conversation.ID, err)
	}
	var revision int64
	if err := pool.QueryRow(ctx, `SELECT current_revision FROM tasks WHERE id=$1`, claimed.ID).Scan(&revision); err != nil {
		t.Fatalf("read current Task revision: %v", err)
	}
	stepID, err := domain.NewStepID()
	if err != nil {
		t.Fatal(err)
	}
	agentSessionID, err := domain.NewCodexSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_agent_sessions(task_id,owner_id,session_id)
VALUES ($1,$2,$3)`, claimed.ID, owner.ID, agentSessionID); err != nil {
		t.Fatalf("persist local synthetic root Agent Session: %v", err)
	}
	// This is a local synthetic search-call record only. It contains no URL,
	// query, or result and is never treated as a verified source or final answer.
	searchCallDigest := sha256.Sum256([]byte("local synthetic successful web-search invocation; no source material"))
	searchStep := task.Step{ID: stepID, TaskID: claimed.ID, Sequence: 1, Kind: "tool", Status: task.StepSucceeded,
		Title: "Local synthetic web search", Summary: "Synthetic search call recorded as successful; no source was verified.",
		AgentSessionID: agentSessionID, TaskRevision: &revision, ToolCallKey: "terminal_budget_search_1",
		ToolName: "morde_web_search", RequestDigest: searchCallDigest[:], Phase: "execute", DetailState: "not_recorded"}
	budgetRefusal, err := json.Marshal(map[string]any{
		"reason": "dsh_recovery_unresolved",
		"detail": map[string]string{"phase": "recovery", "failure_stage": "model_call_reservation",
			"failure_category": category, "failure_reason": reason},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusWaitingUser, CurrentStep: stepID, WaitingReason: "dsh_recovery_unresolved", Usage: claimed.Usage,
		Steps: []task.Step{searchStep},
		Event: task.Event{TaskID: claimed.ID, Type: "task.waiting_user", Payload: budgetRefusal},
	}); err != nil {
		t.Fatalf("persist successful search record and pre-dispatch budget refusal: %v", err)
	}
	var matchingSearchCalls int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM task_steps
WHERE task_id=$1 AND task_revision=$2 AND kind='tool' AND status='succeeded' AND tool_name='morde_web_search'`,
		claimed.ID, revision).Scan(&matchingSearchCalls); err != nil || matchingSearchCalls != 1 {
		t.Fatalf("current revision successful search records=%d, want 1; err=%v", matchingSearchCalls, err)
	}

	sealer, err := app.NewSealer([]byte(strings.Repeat("a", 32)))
	if err != nil {
		t.Fatal(err)
	}
	// A known refusal needs no explanation model. A missing recovery service
	// must not strand this already verified source or cause another model call.
	modelErr := errors.New("synthetic terminal model recovery unavailable")
	gateway := &taskTerminalDeliveryGatewayStub{resolveErr: modelErr, completeErr: modelErr}
	gateway.recoveries = append(gateway.recoveries, struct {
		response app.ModelResponse
		found    bool
		err      error
	}{err: modelErr})
	worker, err := NewTaskTerminalDeliveryWorker(TaskTerminalDeliveryWorkerOptions{
		Store: store, Models: gateway, ReplySealer: sealer, WorkerID: "terminal-budget-outbox-delivery-worker",
		LeaseDuration: 30 * time.Second, PollInterval: time.Second, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}

	worked, err := worker.RunOnce(ctx)
	if !worked || err != nil {
		t.Fatalf("run terminal delivery Worker: worked=%t err=%v", worked, err)
	}
	if gateway.recoverCalls != 0 || gateway.resolveCalls != 0 || gateway.completeCalls != 0 {
		t.Fatalf("budget outcome depended on a model: recover=%d resolve=%d complete=%d",
			gateway.recoverCalls, gateway.resolveCalls, gateway.completeCalls)
	}

	var assistantMessageID, ownerID, actorID, conversationID, role, sourceKind, deliveryStatus, content, taskID string
	err = pool.QueryRow(ctx, `SELECT id,owner_id,actor_id,conversation_id,role,source_kind,delivery_status,content,task_id
FROM conversation_messages WHERE task_id=$1 AND role='assistant' AND delivery_status='applied'`, claimed.ID).
		Scan(&assistantMessageID, &ownerID, &actorID, &conversationID, &role, &sourceKind, &deliveryStatus, &content, &taskID)
	if err != nil {
		t.Fatalf("read published terminal reply: %v", err)
	}
	if !domain.ValidMessageID(assistantMessageID) || ownerID != owner.ID || actorID != owner.ID ||
		conversationID != submitted.Conversation.ID || role != "assistant" || sourceKind != "task" ||
		deliveryStatus != "applied" || taskID != claimed.ID {
		t.Fatalf("terminal reply escaped its original conversation/task fence: owner_matches=%t actor_matches=%t conversation_matches=%t role=%q source=%q delivery=%q task_matches=%t",
			ownerID == owner.ID, actorID == owner.ID, conversationID == submitted.Conversation.ID, role, sourceKind,
			deliveryStatus, taskID == claimed.ID)
	}
	for _, required := range []string{"未完成最终交付", "可在任务详情查看已记录的执行进度", "1 次网页搜索调用记录为成功", "不能证明网页信息已核实", explanation, "无需你补充信息或批准操作", "不会自动重试"} {
		if !strings.Contains(content, required) {
			t.Fatalf("terminal reply omitted required fact/action status %q: %q", required, content)
		}
	}
	for _, forbidden := range []string{"https://", "synthetic-search-result-must-not-leak", "private.example", "这是新闻结论", "已核实新闻"} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("terminal reply fabricated or exposed search evidence %q: %q", forbidden, content)
		}
	}

	var activeApprovals, activeClarifications, publishedSources, matchingMessages int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM task_pending_requests WHERE task_id=$1 AND status='pending'),
  (SELECT count(*) FROM task_clarification_requests WHERE task_id=$1 AND status='pending'),
  (SELECT count(*) FROM task_terminal_delivery_outbox WHERE task_id=$1 AND state='published' AND response_kind='system_state' AND published_message_id=$2),
  (SELECT count(*) FROM conversation_messages WHERE task_id=$1 AND conversation_id=$3 AND role='assistant' AND delivery_status='applied')`,
		claimed.ID, assistantMessageID, submitted.Conversation.ID).Scan(
		&activeApprovals, &activeClarifications, &publishedSources, &matchingMessages); err != nil {
		t.Fatalf("verify terminal reply, pending actions, and source cardinality: %v", err)
	}
	if activeApprovals != 0 || activeClarifications != 0 || publishedSources != 1 || matchingMessages != 1 {
		t.Fatalf("terminal delivery result counts: approvals=%d clarifications=%d published_sources=%d assistant_messages=%d",
			activeApprovals, activeClarifications, publishedSources, matchingMessages)
	}

	worked, err = worker.RunOnce(ctx)
	if worked || err != nil {
		t.Fatalf("second Worker pass replayed a published source: worked=%t err=%v", worked, err)
	}
	if gateway.recoverCalls != 0 || gateway.resolveCalls != 0 || gateway.completeCalls != 0 {
		t.Fatal("second Worker pass made an explanation model call")
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND conversation_id=$2 AND role='assistant' AND delivery_status='applied'`, claimed.ID, submitted.Conversation.ID).
		Scan(&matchingMessages); err != nil || matchingMessages != 1 {
		t.Fatalf("second Worker pass duplicated the original-conversation reply: messages=%d err=%v", matchingMessages, err)
	}
	page, err := store.ListMessages(ctx, owner.ID, submitted.Conversation.ID, app.PageRequest{Limit: 25})
	if err != nil {
		t.Fatalf("read original conversation after delivery: %v", err)
	}
	visible := 0
	for _, message := range page.Items {
		if message.Role == conversation.RoleAssistant && message.TaskID == claimed.ID {
			visible++
			if message.ID != assistantMessageID || message.Content != content {
				t.Fatalf("original conversation showed a different terminal message")
			}
		}
	}
	if visible != 1 {
		t.Fatalf("original conversation has %d visible Task replies, want 1", visible)
	}
	var finalStatus, finalWaitingReason string
	if err := pool.QueryRow(ctx, `SELECT status,waiting_reason FROM tasks WHERE id=$1`, claimed.ID).Scan(&finalStatus, &finalWaitingReason); err != nil ||
		finalStatus != string(task.StatusWaitingUser) || finalWaitingReason != "dsh_recovery_unresolved" {
		t.Fatalf("terminal explanation resumed or changed the Task: status=%q waiting_reason=%q err=%v", finalStatus, finalWaitingReason, err)
	}
}
