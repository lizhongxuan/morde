package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const terminalBudgetOutboxTaskModelID = "p1234567"

type terminalBudgetOutboxModelResolver struct {
	ownerID  string
	modelID  string
	endpoint app.ModelGatewayEndpoint
}

func (r terminalBudgetOutboxModelResolver) ResolveGatewayEndpoint(_ context.Context, ownerID, modelID string,
	needsTools, needsVision bool) (app.ModelGatewayEndpoint, error) {
	if ownerID != r.ownerID || modelID != r.modelID || needsTools || needsVision {
		return app.ModelGatewayEndpoint{}, errors.New("unexpected terminal budget model resolution")
	}
	return r.endpoint, nil
}

func (r terminalBudgetOutboxModelResolver) ResolveProbeEndpoint(context.Context, identity.Principal, string) (app.ModelGatewayEndpoint, error) {
	return r.endpoint, nil
}

func (terminalBudgetOutboxModelResolver) SaveProbeCapabilities(_ context.Context, _ identity.Principal, _ string,
	_ time.Time, capabilities app.ModelCapabilities) (app.ModelCapabilities, error) {
	return capabilities, nil
}

type terminalBudgetOutboxPromptFacts struct {
	TaskStatus            string `json:"task_status"`
	SafeNextStep          string `json:"safe_next_step"`
	RecoveryDiagnosis     string `json:"recovery_diagnosis"`
	WaitingExplanation    string `json:"waiting_explanation"`
	ReadOnlyToolExecution struct {
		SuccessfulWebSearchCalls int64 `json:"successful_web_search_calls"`
		SuccessfulWebReadCalls   int64 `json:"successful_web_read_calls"`
	} `json:"read_only_tool_execution"`
}

type terminalBudgetOutboxModelClient struct {
	mu         sync.Mutex
	calls      int
	requestErr error
	lastFacts  terminalBudgetOutboxPromptFacts
}

type terminalBudgetOutboxGateway struct {
	TaskTerminalDeliveryModelGateway
	mu          sync.Mutex
	disposition app.TaskTerminalDeliveryModelCallDisposition
	callErr     error
}

func (g *terminalBudgetOutboxGateway) CompleteTaskTerminalDeliveryDSHModel(ctx context.Context,
	fence app.TaskTerminalDeliveryModelFence, modelID string, raw json.RawMessage) (app.ModelResponse,
	app.TaskTerminalDeliveryModelCallDisposition, error) {
	response, disposition, err := g.TaskTerminalDeliveryModelGateway.CompleteTaskTerminalDeliveryDSHModel(ctx, fence, modelID, raw)
	g.mu.Lock()
	g.disposition, g.callErr = disposition, err
	g.mu.Unlock()
	return response, disposition, err
}

func (g *terminalBudgetOutboxGateway) outcome() (app.TaskTerminalDeliveryModelCallDisposition, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.disposition, g.callErr
}

func (c *terminalBudgetOutboxModelClient) Complete(ctx context.Context, request app.ModelRequest) (app.ModelResponse, error) {
	if err := ctx.Err(); err != nil {
		return app.ModelResponse{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if len(request.Tools) != 0 {
		c.requestErr = errors.New("terminal explanation request unexpectedly included tools")
		return app.ModelResponse{}, c.requestErr
	}
	var userFactsJSON string
	for _, input := range request.Input {
		if input.Type != "message" || input.Role != "user" {
			continue
		}
		for _, part := range input.Parts {
			if part.Type == "text" {
				userFactsJSON += part.Text
			}
		}
	}
	if userFactsJSON == "" {
		c.requestErr = errors.New("terminal explanation request omitted user facts")
		return app.ModelResponse{}, c.requestErr
	}
	if err := json.Unmarshal([]byte(userFactsJSON), &c.lastFacts); err != nil {
		c.requestErr = fmt.Errorf("decode terminal explanation facts: %w", err)
		return app.ModelResponse{}, c.requestErr
	}
	if c.lastFacts.TaskStatus != string(task.StatusWaitingUser) || c.lastFacts.SafeNextStep != "" ||
		c.lastFacts.ReadOnlyToolExecution.SuccessfulWebSearchCalls != 1 ||
		c.lastFacts.ReadOnlyToolExecution.SuccessfulWebReadCalls != 0 ||
		!strings.Contains(c.lastFacts.RecoveryDiagnosis, "此前有1 次网页搜索调用记录为成功") ||
		!strings.Contains(c.lastFacts.RecoveryDiagnosis, "不能证明网页信息已核实或答复已完成") ||
		!strings.Contains(c.lastFacts.RecoveryDiagnosis, "模型请求在派发前被任务预算检查拦截") {
		c.requestErr = fmt.Errorf("terminal explanation did not receive the expected whitelist facts: %+v", c.lastFacts)
		return app.ModelResponse{}, c.requestErr
	}
	// No query, URL, or search output is part of the terminal model's facts. The
	// deterministic local provider can only explain the budget refusal; it has
	// no source material from which it could fabricate a news result.
	for _, forbidden := range []string{"https://", "synthetic-search-result-must-not-leak", "private.example"} {
		if strings.Contains(userFactsJSON, forbidden) {
			c.requestErr = fmt.Errorf("terminal explanation facts leaked search material %q", forbidden)
			return app.ModelResponse{}, c.requestErr
		}
	}
	return app.ModelResponse{
		Text:       "这次没有形成可核实的新闻摘要。记录显示一次网页搜索已完成，但没有核实可引用的来源或结论；后续整理模型请求在派发前因任务预算不足被拦截。当前没有待批准或待补充的问题，无需你操作；系统不会自动重跑搜索或重试这次整理请求。",
		StopReason: "stop", ProviderReportedModel: request.Endpoint.ModelID,
		Usage: app.ModelUsage{Known: true, InputTokens: 80, OutputTokens: 54},
	}, nil
}

func (*terminalBudgetOutboxModelClient) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{}, errors.New("terminal budget integration must not probe the model")
}

func (c *terminalBudgetOutboxModelClient) snapshot() (int, terminalBudgetOutboxPromptFacts, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.lastFacts, c.requestErr
}

func TestTaskTerminalDeliveryBudgetOutboxPublishesOneWhitelistReply(t *testing.T) {
	requireT07LocalPostgres(t)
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
	budgetRefusal := []byte(`{"reason":"dsh_recovery_unresolved","detail":{"phase":"recovery","failure_stage":"model_call_reservation","failure_category":"task_budget_exhausted","failure_reason":"task_budget_reservation_exceeded"}}`)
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
	const providerModel = "terminal-budget-fixture-v1"
	modelKey, err := sealer.Seal([]byte("synthetic-local-only"))
	if err != nil {
		t.Fatal(err)
	}
	modelConnection, err := store.CreateModelConnection(ctx, app.ModelConnectionRecord{
		ID: terminalBudgetOutboxTaskModelID, OwnerID: owner.ID, Name: "Synthetic terminal explanation",
		BaseURL: "https://models.example.invalid/v1", ModelName: providerModel, APIKeyCipher: modelKey,
	})
	if err != nil {
		t.Fatalf("create local synthetic explanation model: %v", err)
	}
	checkedAt := time.Now().UTC()
	modelConnection.Capabilities = app.ModelCapabilities{Text: true, ModelID: providerModel}
	modelConnection.CheckedAt = &checkedAt
	modelConnection, err = store.UpdateModelConnection(ctx, modelConnection)
	if err != nil {
		t.Fatalf("enable local synthetic explanation model: %v", err)
	}
	client := &terminalBudgetOutboxModelClient{}
	resolver := terminalBudgetOutboxModelResolver{ownerID: owner.ID, modelID: terminalBudgetOutboxTaskModelID,
		endpoint: app.ModelGatewayEndpoint{Endpoint: app.ModelEndpoint{
			BaseURL: "https://models.example.invalid/v1", APIKey: "synthetic-local-only", ModelID: providerModel,
		}, Version: modelConnection.UpdatedAt, Personal: true}}
	gateway, err := app.NewModelGatewayService(store, resolver, client)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.SetModelResponseSealer(sealer); err != nil {
		t.Fatal(err)
	}
	observedGateway := &terminalBudgetOutboxGateway{TaskTerminalDeliveryModelGateway: gateway}
	worker, err := NewTaskTerminalDeliveryWorker(TaskTerminalDeliveryWorkerOptions{
		Store: store, Models: observedGateway, ReplySealer: sealer, WorkerID: "terminal-budget-outbox-delivery-worker",
		LeaseDuration: 30 * time.Second, PollInterval: time.Second, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}

	worked, err := worker.RunOnce(ctx)
	if !worked || err != nil {
		t.Fatalf("run terminal delivery Worker: worked=%t err=%v", worked, err)
	}
	calls, promptFacts, requestErr := client.snapshot()
	disposition, callErr := observedGateway.outcome()
	if calls != 1 || requestErr != nil || disposition != app.TaskTerminalDeliveryModelReplyReady || callErr != nil || promptFacts.SafeNextStep != "" ||
		promptFacts.ReadOnlyToolExecution.SuccessfulWebSearchCalls != 1 || promptFacts.ReadOnlyToolExecution.SuccessfulWebReadCalls != 0 {
		t.Fatalf("terminal explanation model calls=%d facts=%+v request_err=%v disposition=%q call_error_code=%q",
			calls, promptFacts, requestErr, disposition, domain.CodeOf(callErr))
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
	for _, required := range []string{"没有形成可核实的新闻摘要", "一次网页搜索已完成", "派发前", "没有待批准或待补充", "无需你操作", "不会自动重跑搜索或重试"} {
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
  (SELECT count(*) FROM task_terminal_delivery_outbox WHERE task_id=$1 AND state='published' AND published_message_id=$2),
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
	callsAfterReplay, _, requestErrAfterReplay := client.snapshot()
	if callsAfterReplay != 1 || requestErrAfterReplay != nil {
		t.Fatalf("second Worker pass repeated the explanation model call: calls=%d err=%v", callsAfterReplay, requestErrAfterReplay)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND conversation_id=$2 AND role='assistant' AND delivery_status='applied'`, claimed.ID, submitted.Conversation.ID).
		Scan(&matchingMessages); err != nil || matchingMessages != 1 {
		t.Fatalf("second Worker pass duplicated the original-conversation reply: messages=%d err=%v", matchingMessages, err)
	}
	var finalStatus, finalWaitingReason string
	if err := pool.QueryRow(ctx, `SELECT status,waiting_reason FROM tasks WHERE id=$1`, claimed.ID).Scan(&finalStatus, &finalWaitingReason); err != nil ||
		finalStatus != string(task.StatusWaitingUser) || finalWaitingReason != "dsh_recovery_unresolved" {
		t.Fatalf("terminal explanation resumed or changed the Task: status=%q waiting_reason=%q err=%v", finalStatus, finalWaitingReason, err)
	}
}
