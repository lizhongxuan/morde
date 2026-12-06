package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/model"
)

const (
	t14LiveDeepSeekModel = "deepseek-flash"
	t14LiveOutputCap     = 4096
)

// TestCloudDSHDeepSeekParentReadsBoundedChildResultAfterCheckpoint records a
// real provider request made by a local DSH parent after its child result has
// been persisted and read through dsh_job_get. Child startup and result
// retrieval are scripted to keep the tested parent continuation deterministic.
// This is a single-side measurement; it is not an implementation-before/after
// comparison because the pre-optimization process-injection candidate is not
// present in the current test harness.
func TestCloudDSHDeepSeekParentReadsBoundedChildResultAfterCheckpoint(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("MORDE_TEST_DEEPSEEK_KEY"))
	if apiKey == "" {
		t.Skip("MORDE_TEST_DEEPSEEK_KEY is unset; live DSH parent measurement was not run")
	}
	dsn := strings.TrimSpace(os.Getenv("CH_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("CH_TEST_DATABASE_URL is unset; isolated local PostgreSQL measurement was not run")
	}
	parsedDSN, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("CH_TEST_DATABASE_URL is invalid")
	}
	if !m09MCPUnknownLocalPostgresHost(parsedDSN.ConnConfig.Host) {
		t.Skip("live DSH parent measurement requires a local PostgreSQL host")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatal("enable local test account Agent execution")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO model_account_budgets(owner_id,token_limit,max_concurrent)
VALUES ($1,100000,4) ON CONFLICT (owner_id) DO UPDATE SET token_limit=EXCLUDED.token_limit,max_concurrent=EXCLUDED.max_concurrent`, owner.ID); err != nil {
		t.Fatal("configure local test model budget")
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
		t.Fatal("verify isolated test session")
	}

	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x74}, 32))
	if err != nil {
		t.Fatal(err)
	}
	responsesClient, err := model.NewResponsesClient([]string{"api.deepseek.com"}, os.Getenv("MORDE_TEST_MODEL_PROXY"))
	if err != nil {
		t.Fatal("configure DeepSeek model client")
	}
	provider := &f07DeepSeekUsageCapture{ModelClient: responsesClient}
	connections, err := app.NewModelConnectionService(store, sealer, provider, []string{"api.deepseek.com"})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := connections.Create(ctx, principal, app.ModelConnectionCommand{
		Name: "T14 DSH parent measurement", BaseURL: "https://api.deepseek.com", ModelName: t14LiveDeepSeekModel, APIKey: apiKey,
	})
	if err != nil {
		t.Fatalf("create isolated DeepSeek model connection: %v", err)
	}
	if connection.MaxOutputTokens == nil || *connection.MaxOutputTokens < 2048 || connection.ContextWindowTokens == nil {
		t.Fatal("DeepSeek model connection lacks verified output or context capacity")
	}
	if _, err := pool.Exec(ctx, `UPDATE model_connections SET checked_at=clock_timestamp(),capability_text=true,
capability_tools=true,capability_vision=false WHERE id=$1`, connection.ID); err != nil {
		t.Fatal("enable the verified text and tool capabilities for this isolated test model")
	}
	gateway, err := app.NewModelGatewayService(store, connections, provider)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.SetModelResponseSealer(sealer); err != nil {
		t.Fatal(err)
	}
	stages := []app.ModelOutputBudgetStageDefinition{
		{Stage: "root_text_only", GoalTokens: t14LiveOutputCap, MinimumTokens: 512},
		{Stage: "tool_step", GoalTokens: t14LiveOutputCap, MinimumTokens: 512},
		{Stage: "subtask", GoalTokens: t14LiveOutputCap, MinimumTokens: 512},
		{Stage: "summary", GoalTokens: t14LiveOutputCap, MinimumTokens: 512},
		{Stage: "long_form", GoalTokens: t14LiveOutputCap, MinimumTokens: 512},
		{Stage: "text_continuation", GoalTokens: t14LiveOutputCap, MinimumTokens: 512},
	}
	if err := gateway.SetModelOutputBudgetStrategy(app.ModelOutputBudgetStrategyDefinition{Version: "t14-live-parent-output-cap-v1",
		Models: []app.ModelOutputBudgetModelDefinition{{BaseURL: connection.BaseURL, Model: t14LiveDeepSeekModel, Stages: stages}}}); err != nil {
		t.Fatal(err)
	}
	var usageMu sync.Mutex
	var usageObservations []app.ModelUsageObservation
	gateway.SetModelUsageObserver(func(value app.ModelUsageObservation) {
		usageMu.Lock()
		usageObservations = append(usageObservations, value)
		usageMu.Unlock()
	})

	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	submission, err := tasks.Submit(ctx, principal, app.SubmitTaskCommand{
		ModelID: connection.ID,
		Objective: "请启动一个后台子任务。子任务完成后，只用 dsh_job_get 读取已持久化的有界结果并简短回答；" +
			"不要使用 dsh_job_output，也不要读取子任务过程。",
		Budget:         task.Budget{ActiveSeconds: 150, ToolCalls: 12, ModelTokens: 30000},
		IdempotencyKey: "t14-live-parent-context-measurement-0001",
	})
	if err != nil {
		t.Fatal("submit isolated DSH parent Task")
	}
	claimed, found, err := store.ClaimNextTask(ctx, "t14-live-parent-context-worker", 3*time.Minute)
	if err != nil || !found || claimed.ID != submission.Task.ID {
		t.Fatal("claim isolated DSH parent Task")
	}

	const supervisorID = "f07-t14-live-parent-supervisor"
	runtimeFixture := newF07BackgroundResultRuntimeFixture(t, store, sealer, supervisorID)
	parentModels := &f07LiveParentContinuationModels{gateway: gateway, pool: pool, supervisorID: supervisorID}
	tools := &f07SyntheticTool{}
	supervisor := runtimeFixture.newSupervisor()
	manager := runtimeFixture.newRuntimeManager(t, supervisor, "f07-t14-live-parent-runtime")
	defer func() {
		if command := supervisor.cmd; command != nil && command.Process != nil && command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	executor := runtimeFixture.newExecutor(t, manager, parentModels, tools, gateway,
		&parentSiblingCancelCompletion{store: store})
	if err := executor.ExecuteTask(ctx, claimed); !errors.Is(err, ErrCloudDSHCompletionPending) {
		t.Fatalf("live DSH parent did not checkpoint a completed response (category=%s provider_calls=%+v)",
			cloudDSHModelErrorCategory(err), provider.snapshot())
	}

	parentCalls := parentModels.snapshot()
	providerCalls := provider.snapshot()
	if len(parentCalls) == 0 || len(providerCalls) == 0 || len(parentCalls) != len(providerCalls) {
		t.Fatalf("no real parent Gateway/provider call was recorded: parent_calls=%d provider_calls=%d", len(parentCalls), len(providerCalls))
	}
	for index, call := range parentCalls {
		if call.TaskID != claimed.ID || call.OwnerID != owner.ID || call.ModelID != connection.ID ||
			call.TaskRevision <= 0 || call.AgentSessionID == "" || call.AgentSessionID != call.AgentRootSessionID ||
			!call.ChildResultPersisted || !call.HasBoundedResult {
			t.Fatalf("parent Gateway call %d lost Task/result identity or preceded durable result: %+v", index, call)
		}
	}
	var providerInputTokens, providerOutputTokens int64
	var providerInputBytes, boundedResultBytes int
	for index, call := range providerCalls {
		if call.ProviderModel != t14LiveDeepSeekModel || !call.UsageKnown || call.InputTokens < 1 || !call.HasBoundedResult {
			t.Fatalf("provider call %d did not measure the real bounded-result parent context: %+v", index, call)
		}
		providerInputTokens += call.InputTokens
		providerOutputTokens += call.OutputTokens
		providerInputBytes += call.InputBytes
		boundedResultBytes += call.BoundedResultBytes
	}
	if providerInputTokens < 1 || boundedResultBytes < len(f07BackgroundStructuredResult) {
		t.Fatalf("provider input did not contain the persisted bounded result: input_tokens=%d result_bytes=%d",
			providerInputTokens, boundedResultBytes)
	}

	parentResultReads, parentResultBytes, parentProcessReads, parentProcessBytes := parentModels.readCounts()
	if parentResultReads != 1 || parentResultBytes < len(f07BackgroundStructuredResult) || parentProcessReads != 0 || parentProcessBytes != 0 {
		t.Fatalf("parent read unexpected result/process detail: result_reads=%d result_bytes=%d process_reads=%d process_bytes=%d",
			parentResultReads, parentResultBytes, parentProcessReads, parentProcessBytes)
	}
	usageMu.Lock()
	observedUsage := append([]app.ModelUsageObservation(nil), usageObservations...)
	usageMu.Unlock()
	var observedInputTokens, observedOutputTokens int64
	for index, observation := range observedUsage {
		if observation.Source != app.ModelCallTask || observation.AgentRole != app.ModelUsageAgentRoleMain || !observation.Known {
			t.Fatalf("Gateway usage observation %d is not a settled main Task request: %+v", index, observation)
		}
		observedInputTokens += observation.InputTokens
		observedOutputTokens += observation.OutputTokens
	}
	if len(observedUsage) != len(providerCalls) || observedInputTokens != providerInputTokens || observedOutputTokens != providerOutputTokens {
		t.Fatalf("Gateway/provider usage mismatch: gateway=%d %d/%d provider=%d %d/%d",
			len(observedUsage), observedInputTokens, observedOutputTokens, len(providerCalls), providerInputTokens, providerOutputTokens)
	}
	var ledgerCalls int
	var ledgerInputTokens, ledgerOutputTokens int64
	if err := pool.QueryRow(ctx, `SELECT count(*),COALESCE(sum(input_tokens),0),COALESCE(sum(output_tokens),0)
FROM model_call_ledger WHERE owner_id=$1 AND task_id=$2 AND source='task' AND state='settled'`, owner.ID, claimed.ID).
		Scan(&ledgerCalls, &ledgerInputTokens, &ledgerOutputTokens); err != nil {
		t.Fatal("read Task-bound provider usage ledger")
	}
	if ledgerCalls != len(providerCalls) || ledgerInputTokens != providerInputTokens || ledgerOutputTokens != providerOutputTokens {
		t.Fatalf("Task usage ledger mismatch: ledger=%d %d/%d provider=%d %d/%d",
			ledgerCalls, ledgerInputTokens, ledgerOutputTokens, len(providerCalls), providerInputTokens, providerOutputTokens)
	}

	details, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || details.Task.AgentSessionID == "" {
		t.Fatal("read persisted parent DSH session")
	}
	childRows, err := runtimeFixture.children.List(ctx, f07AgentFence(details.Task, supervisorID), details.Task.AgentSessionID)
	if err != nil || len(childRows) != 1 || childRows[0].Step.Status != task.StepSucceeded || childRows[0].ResultBytes < 1 {
		t.Fatalf("child result was not persisted before parent continuation: count=%d err=%v", len(childRows), err)
	}
	var childCheckpointBytes int
	runtimeFixture.checkpointCapture.mu.Lock()
	for _, checkpoint := range runtimeFixture.checkpointCapture.bySession[childRows[0].SessionID] {
		childCheckpointBytes += len(checkpoint.payload)
	}
	runtimeFixture.checkpointCapture.mu.Unlock()
	if childCheckpointBytes == 0 {
		t.Fatal("child process checkpoint was not captured")
	}
	t.Logf("live DSH parent measurement: model=%s task_bound_provider_calls=%d parent_input_tokens=%d parent_input_bytes=%d bounded_result_reads=%d bounded_result_bytes=%d process_reads=%d process_bytes=%d available_child_checkpoint_bytes=%d; paired pre-optimization candidate not measured",
		t14LiveDeepSeekModel, ledgerCalls, providerInputTokens, providerInputBytes, parentResultReads, parentResultBytes,
		parentProcessReads, parentProcessBytes, childCheckpointBytes)
}

type f07ProviderCallSummary struct {
	ProviderModel      string
	MaxOutputTokens    int
	InputKinds         []string
	ToolNames          []string
	FailureKind        string
	FailureStage       string
	ProviderCode       string
	ProviderParameter  string
	UsageKnown         bool
	InputTokens        int64
	OutputTokens       int64
	InputBytes         int
	BoundedResultBytes int
	HasBoundedResult   bool
	TextBytes          int
	ToolCalls          []string
}

type f07DeepSeekUsageCapture struct {
	app.ModelClient
	mu    sync.Mutex
	calls []f07ProviderCallSummary
}

func (client *f07DeepSeekUsageCapture) Complete(ctx context.Context, request app.ModelRequest) (app.ModelResponse, error) {
	response, err := client.ModelClient.Complete(ctx, request)
	inputJSON, _ := json.Marshal(request.Input)
	summary := f07ProviderCallSummary{ProviderModel: response.ProviderReportedModel, UsageKnown: response.Usage.Known,
		MaxOutputTokens: request.MaxOutputTokens, InputTokens: response.Usage.InputTokens, OutputTokens: response.Usage.OutputTokens,
		InputBytes: len(inputJSON), TextBytes: len(response.Text)}
	for _, input := range request.Input {
		summary.InputKinds = append(summary.InputKinds, input.Type)
		if strings.Contains(input.Output, f07BackgroundConclusion) {
			summary.HasBoundedResult = true
			summary.BoundedResultBytes += len(input.Output)
		}
	}
	for _, tool := range request.Tools {
		summary.ToolNames = append(summary.ToolNames, tool.Name)
	}
	if err != nil {
		var modelErr *app.ModelClientError
		if errors.As(err, &modelErr) {
			summary.FailureKind, summary.FailureStage, summary.ProviderCode, summary.ProviderParameter =
				string(modelErr.Kind), modelErr.Stage, modelErr.ProviderCode, modelErr.ProviderParameter
		}
		client.mu.Lock()
		client.calls = append(client.calls, summary)
		client.mu.Unlock()
		return response, err
	}
	for _, call := range response.ToolCalls {
		summary.ToolCalls = append(summary.ToolCalls, call.Name)
	}
	client.mu.Lock()
	client.calls = append(client.calls, summary)
	client.mu.Unlock()
	return response, nil
}

func (client *f07DeepSeekUsageCapture) snapshot() []f07ProviderCallSummary {
	client.mu.Lock()
	defer client.mu.Unlock()
	return append([]f07ProviderCallSummary(nil), client.calls...)
}

type f07ParentTaskCallSummary struct {
	TaskID               string
	OwnerID              string
	ModelID              string
	TaskRevision         int64
	AgentSessionID       string
	AgentRootSessionID   string
	CallID               string
	RawRequestBytes      int
	ChildResultPersisted bool
	HasBoundedResult     bool
}

type f07LiveParentContinuationModels struct {
	gateway      *app.ModelGatewayService
	pool         *pgxpool.Pool
	supervisorID string

	mu                sync.Mutex
	rootCalls         int
	childCalls        int
	jobID             string
	toolNames         map[string]string
	seenToolOutputs   map[string]bool
	resultReads       int
	resultBytes       int
	processReads      int
	processBytes      int
	parentCalls       []f07ParentTaskCallSummary
	childResultBefore bool
}

func (models *f07LiveParentContinuationModels) Complete(ctx context.Context, call app.ModelCall) (app.ModelResponse, error) {
	if call.Task == nil {
		return app.ModelResponse{}, errors.New("live T14 model call has no Task fence")
	}
	if call.Task.AgentSessionID != call.Task.AgentRootSessionID {
		models.mu.Lock()
		models.childCalls++
		models.mu.Unlock()
		return app.ModelResponse{Text: f07BackgroundStructuredResult, StopReason: "stop",
			Usage: app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 1}}, nil
	}

	models.observeParentToolOutputs(call.RawRequest)
	models.mu.Lock()
	models.rootCalls++
	callNumber := models.rootCalls
	models.mu.Unlock()
	switch callNumber {
	case 1:
		callID := "t14_live_delegate"
		models.recordToolCall(callID, cloudDSHDelegateToolName)
		return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: callID, Name: cloudDSHDelegateToolName,
			Arguments: `{"title":"T14 persisted result","objective":"Return the bounded result required by the parent.","tool_names":[],"run_in_background":true}`}},
			StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 2}}, nil
	case 2:
		child, err := models.waitForPersistedChild(ctx, *call.Task)
		if err != nil {
			return app.ModelResponse{}, err
		}
		models.mu.Lock()
		models.jobID = child.SessionID
		models.childResultBefore = true
		models.mu.Unlock()
		callID := f07BackgroundGetCallID
		models.recordToolCall(callID, cloudDSHJobGetToolName)
		arguments, _ := json.Marshal(struct {
			JobID string `json:"job_id"`
		}{JobID: child.SessionID})
		return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: callID, Name: cloudDSHJobGetToolName, Arguments: string(arguments)}},
			StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 2}}, nil
	default:
		outputs := f07ParseParentToolOutputs(call.RawRequest)
		models.mu.Lock()
		jobID, resultPersisted := models.jobID, models.childResultBefore
		models.mu.Unlock()
		hasResult := false
		for _, output := range outputs {
			if output.Name != cloudDSHJobGetToolName {
				continue
			}
			var envelope cloudDSHJobResultEnvelope
			if json.Unmarshal([]byte(output.Text), &envelope) == nil && envelope.JobID == jobID &&
				envelope.TaskID == call.Task.TaskID && envelope.TaskRevision == call.Task.TaskRevision &&
				envelope.ParentSessionID == call.Task.AgentSessionID && envelope.Status == "succeeded" &&
				envelope.ResultAvailable && envelope.ResultSchemaValid && envelope.Result != nil &&
				envelope.Result.Conclusion == f07BackgroundConclusion {
				hasResult = true
			}
		}
		if !hasResult {
			return app.ModelResponse{}, errors.New("real DSH parent continuation omitted the persisted dsh_job_get result")
		}
		models.recordParentCall(call, resultPersisted, hasResult)
		response, err := models.gateway.Complete(ctx, call)
		for _, toolCall := range response.ToolCalls {
			models.recordToolCall(toolCall.CallID, toolCall.Name)
		}
		return response, err
	}
}

type f07ParentToolOutput struct {
	CallID string
	Name   string
	Text   string
}

func (models *f07LiveParentContinuationModels) observeParentToolOutputs(raw []byte) {
	for _, output := range f07ParseParentToolOutputs(raw) {
		models.mu.Lock()
		name := output.Name
		if name == "" {
			name = models.toolNames[output.CallID]
		}
		if output.CallID == "" || models.seenToolOutputs[output.CallID] {
			models.mu.Unlock()
			continue
		}
		models.seenToolOutputs[output.CallID] = true
		switch name {
		case cloudDSHJobGetToolName:
			models.resultReads++
			models.resultBytes += len(output.Text)
		case cloudDSHJobOutputToolName:
			models.processReads++
			models.processBytes += len(output.Text)
		}
		models.mu.Unlock()
	}
}

func (models *f07LiveParentContinuationModels) recordToolCall(callID, name string) {
	models.mu.Lock()
	if models.toolNames == nil {
		models.toolNames = make(map[string]string)
	}
	if models.seenToolOutputs == nil {
		models.seenToolOutputs = make(map[string]bool)
	}
	models.toolNames[callID] = name
	models.mu.Unlock()
}

func (models *f07LiveParentContinuationModels) recordParentCall(call app.ModelCall, resultPersisted, hasResult bool) {
	summary := f07ParentTaskCallSummary{TaskID: call.Task.TaskID, OwnerID: call.Task.OwnerID, ModelID: call.ModelID,
		TaskRevision: call.Task.TaskRevision, AgentSessionID: call.Task.AgentSessionID,
		AgentRootSessionID: call.Task.AgentRootSessionID, CallID: call.CallID, RawRequestBytes: len(call.RawRequest),
		ChildResultPersisted: resultPersisted, HasBoundedResult: hasResult}
	models.mu.Lock()
	models.parentCalls = append(models.parentCalls, summary)
	models.mu.Unlock()
}

func (models *f07LiveParentContinuationModels) waitForPersistedChild(ctx context.Context, fence app.ModelTaskFence) (app.AgentChildSession, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var child app.AgentChildSession
		var status string
		var summaryTruncated bool
		err := models.pool.QueryRow(ctx, `SELECT s.session_id,s.task_id,t.current_revision,s.parent_session_id,
s.root_checkpoint_through_seq,s.spawn_key,s.checkpoint_through_seq,s.checkpoint_digest,s.is_background,
COALESCE(s.result_bytes,0),COALESCE(s.result_sha256,''::bytea),st.id,st.sequence,st.kind,st.status,st.title,
st.summary,st.summary_truncated,st.created_at
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
JOIN tasks t ON t.id=s.task_id AND t.owner_id=s.owner_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.parent_session_id=$3
ORDER BY st.sequence LIMIT 1`, fence.TaskID, fence.OwnerID, fence.AgentSessionID).Scan(
			&child.SessionID, &child.TaskID, &child.TaskRevision, &child.ParentSessionID,
			&child.RootCheckpointThroughSequence, &child.SpawnKey, &child.CheckpointThrough, &child.CheckpointDigest,
			&child.Background, &child.ResultBytes, &child.ResultSHA256, &child.Step.ID, &child.Step.Sequence,
			&child.Step.Kind, &status, &child.Step.Title, &child.Step.Summary, &summaryTruncated, &child.Step.CreatedAt)
		if err == nil {
			child.Step.TaskID, child.Step.Status, child.Step.SummaryTruncated = child.TaskID, task.StepStatus(status), summaryTruncated
			if child.Step.Status == task.StepSucceeded && child.ResultBytes > 0 && child.CheckpointThrough >= 0 &&
				cloudDSHChildSummaryMatchesResult(f07BackgroundStructuredResult, child.Step.Summary, child.Step.SummaryTruncated) {
				return child, nil
			}
			if child.Step.Status == task.StepFailed || child.Step.Status == task.StepCancelled || child.Step.Status == task.StepUnknown {
				return app.AgentChildSession{}, errors.New("scripted DSH child did not settle successfully")
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return app.AgentChildSession{}, errors.New("read persisted DSH child result")
		}
		select {
		case <-ctx.Done():
			return app.AgentChildSession{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (models *f07LiveParentContinuationModels) snapshot() []f07ParentTaskCallSummary {
	models.mu.Lock()
	defer models.mu.Unlock()
	return append([]f07ParentTaskCallSummary(nil), models.parentCalls...)
}

func (models *f07LiveParentContinuationModels) readCounts() (resultReads, resultBytes, processReads, processBytes int) {
	models.mu.Lock()
	defer models.mu.Unlock()
	return models.resultReads, models.resultBytes, models.processReads, models.processBytes
}

func f07ParseParentToolOutputs(raw []byte) []f07ParentToolOutput {
	var request struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"toolCallId"`
			Content    []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				Name      string `json:"name"`
				Text      string `json:"text"`
				Arguments string `json:"arguments"`
			} `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &request) != nil {
		return nil
	}
	names := make(map[string]string)
	for _, message := range request.Messages {
		for _, block := range message.Content {
			if block.Type == "tool-call" && block.ID != "" {
				names[block.ID] = block.Name
			}
		}
	}
	var outputs []f07ParentToolOutput
	for _, message := range request.Messages {
		if message.Role != "tool" || message.ToolCallID == "" {
			continue
		}
		var text strings.Builder
		for _, block := range message.Content {
			if block.Type == "text" {
				text.WriteString(block.Text)
			}
		}
		outputs = append(outputs, f07ParentToolOutput{CallID: message.ToolCallID, Name: names[message.ToolCallID], Text: text.String()})
	}
	return outputs
}
