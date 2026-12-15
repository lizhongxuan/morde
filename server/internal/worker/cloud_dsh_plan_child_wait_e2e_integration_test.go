package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	storepostgres "morde/server/internal/store/postgres"
)

// This wrapper is defined only in the test binary; the production Broker
// cannot enable child wait while source recovery is still incomplete.
type planChildWaitE2EBroker struct {
	*app.CloudDSHToolBroker
	mu        sync.Mutex
	lastError error
}

func (*planChildWaitE2EBroker) cloudDSHChildWaitTestEnabled() bool { return true }

func (b *planChildWaitE2EBroker) Definitions(ctx context.Context, claimed task.Task) ([]app.AgentToolDefinition, error) {
	definitions, err := b.CloudDSHToolBroker.Definitions(ctx, claimed)
	if err == nil && !validCloudDSHToolDefinitions(definitions) {
		for _, definition := range definitions {
			if !validCloudDSHToolDefinitions([]app.AgentToolDefinition{definition}) {
				err = fmt.Errorf("invalid definition %s: description=%d parameters=%d", definition.Name, len(definition.Description), len(definition.Parameters))
				break
			}
		}
		if err == nil {
			err = errors.New("duplicate or excessive definitions")
		}
	}
	b.mu.Lock()
	b.lastError = err
	b.mu.Unlock()
	return definitions, err
}

func (b *planChildWaitE2EBroker) AdmitToolCall(ctx context.Context, claimed task.Task, call app.ModelToolCall, recovering bool) (app.AgentToolCallAdmission, error) {
	result, err := b.CloudDSHToolBroker.AdmitToolCall(ctx, claimed, call, recovering)
	if err != nil {
		b.mu.Lock()
		b.lastError = fmt.Errorf("admit %s recovering=%t: %w", call.Name, recovering, err)
		b.mu.Unlock()
	}
	return result, err
}

func (b *planChildWaitE2EBroker) diagnostic() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastError
}

// DSH, the Broker, authorization, child Sessions, PostgreSQL checkpoints and
// the wait ledger are real. The model and local authorized event are fixtures.
func TestCloudDSHPlanChildWaitKeepsIndependentWorkAndCheckpointsWake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatal(err)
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
	if err != nil || principal.Kind != identity.KindSession {
		t.Fatalf("test session: %v", err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	submitted, err := tasks.Submit(ctx, principal, app.SubmitTaskCommand{ModelID: "p1234567",
		Objective: "Monitor an external event while completing an independent review.",
		Budget:    task.Budget{ActiveSeconds: 120, ToolCalls: 64, ModelTokens: 50000}, IdempotencyKey: "dag-child-wait-real-dsh"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_plan_dag_contracts(task_id,owner_id,version)
VALUES($1,$2,1) ON CONFLICT(task_id) DO NOTHING`, submitted.Task.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "dag-wait-worker", 2*time.Minute)
	if err != nil || !found || claimed.ID != submitted.Task.ID {
		t.Fatalf("claim Task: found=%v err=%v", found, err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x76}, 32))
	if err != nil {
		t.Fatal(err)
	}
	webhook := createPlanWaitWebhookFixture(t, ctx, store, sealer, principal, claimed.ConversationID)
	broker, err := app.NewCloudDSHToolBroker(store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	children, err := app.NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	node, script := f01NodeRuntimePaths(t)
	const supervisor = "dag-child-wait-e2e-supervisor"
	instances, runtimes, _ := newF01ConversationRuntime(t, store, node, script, supervisor, bytes.Repeat([]byte{0x77}, 32))
	model := &planChildWaitE2EModel{pool: pool, turns: map[string]int{}, sourceID: webhook.id}
	fixtureBroker := &planChildWaitE2EBroker{CloudDSHToolBroker: broker}
	executor, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{SupervisorID: supervisor, AccountRuntimes: runtimes,
		Instances: instances, Checkpoints: checkpoints, Children: children, SummarySealer: sealer,
		Models: model, Tools: fixtureBroker, Completion: broker, ToolCapabilities: cloudDSHTestToolCapability{allowed: true}})
	if err != nil {
		t.Fatal(err)
	}
	eventResult := make(chan error, 1)
	go func() { eventResult <- bindAndWakePlanChildWaitFixture(ctx, webhook, pool, claimed.ID, owner.ID) }()
	if err := executor.ExecuteTask(ctx, claimed); err != nil {
		t.Fatalf("real DSH step wait: %v; cause=%v; broker=%v; model=%v", err, errors.Unwrap(err), fixtureBroker.diagnostic(), model.snapshot())
	}
	if err := <-eventResult; err != nil {
		t.Fatalf("authorized fixture event: %v", err)
	}
	details, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || details.Task.Status != task.StatusCompleted {
		t.Fatalf("Task status=%q err=%v", details.Task.Status, err)
	}
	var state, usage string
	var hasCheckpoint bool
	if err := pool.QueryRow(ctx, `SELECT w.state,u.state,w.consumed_checkpoint_digest IS NOT NULL
FROM task_plan_step_waits w JOIN task_agent_tool_call_usage u
ON u.task_id=w.task_id AND u.operation_key=('agent:'||encode(sha256(convert_to(w.call_id,'UTF8')),'hex'))
WHERE w.task_id=$1`, claimed.ID).Scan(&state, &usage, &hasCheckpoint); err != nil {
		t.Fatal(err)
	}
	if state != "consumed" || usage != "settled" || !hasCheckpoint {
		t.Fatalf("wake was not atomically checkpointed: wait=%s usage=%s checkpoint=%t", state, usage, hasCheckpoint)
	}
}

type planWaitWebhookFixture struct {
	id         string
	secret     []byte
	deliveries *app.EventTriggerDeliveryService
	dispatcher *app.EventTriggerDeliveryDispatcher
}

func createPlanWaitWebhookFixture(t *testing.T, ctx context.Context, store *storepostgres.Store, sealer *app.Sealer,
	principal identity.Principal, conversationID string) planWaitWebhookFixture {
	t.Helper()
	triggers, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	key, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	created, err := triggers.Create(ctx, principal, app.CreateEventTriggerCommand{IdempotencyKey: key, Name: "Test webhook",
		TargetConversationID: conversationID, Protocol: eventtrigger.EventTriggerProtocolGeneric, EventTypes: []string{"build.completed"},
		Action: eventtrigger.ActionWakeWait, ActionEventType: "resource_changed", Instruction: "Recheck the condition"})
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	if _, err := triggers.SetEnabled(ctx, principal, created.Trigger.ID, true, app.EventTriggerRevisionCommand{ExpectedRevision: 1}); err != nil {
		t.Fatalf("enable webhook: %v", err)
	}
	secret, err := base64.RawURLEncoding.DecodeString(created.Secret)
	if err != nil {
		t.Fatal(err)
	}
	deliveries, err := app.NewEventTriggerDeliveryService(store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	ingress, err := app.NewTaskWaitEventIngress(store, store)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := app.NewEventTriggerDeliveryDispatcher(store, ingress)
	if err != nil {
		t.Fatal(err)
	}
	return planWaitWebhookFixture{id: created.Trigger.ID, secret: secret, deliveries: deliveries, dispatcher: dispatcher}
}

func (f planWaitWebhookFixture) deliver(ctx context.Context) error {
	now := time.Now().UTC()
	timestamp := strconv.FormatInt(now.Unix(), 10)
	body := []byte(`{"event_type":"build.completed"}`)
	signature, err := app.SignEventTriggerWebhook(app.EventTriggerWebhookSigningInput{Secret: f.secret,
		Timestamp: timestamp, DeliveryID: "test-build-1", Body: body})
	if err != nil {
		return err
	}
	if _, err := f.deliveries.Accept(ctx, f.id, app.ReceiveEventTriggerDeliveryCommand{Protocol: eventtrigger.WebhookProtocolGeneric,
		EventType: "build.completed", Timestamp: timestamp, DeliveryID: "test-build-1", Signature: signature, Body: body, Now: now}); err != nil {
		return err
	}
	claims, err := f.deliveries.Claim(ctx, "wait-test-webhook", 1)
	if err != nil || len(claims) != 1 {
		return fmt.Errorf("claim webhook: count=%d err=%w", len(claims), err)
	}
	payload, err := f.deliveries.OpenPayload(claims[0])
	if err != nil {
		return err
	}
	return f.dispatcher.Dispatch(ctx, claims[0], payload)
}

func bindAndWakePlanChildWaitFixture(ctx context.Context, webhook planWaitWebhookFixture, pool *pgxpool.Pool, taskID, ownerID string) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var state string
		var independentDone, sourceBound bool
		err := pool.QueryRow(ctx, `SELECT w.state,
EXISTS(SELECT 1 FROM task_plan_node_child_results r JOIN task_agent_sessions s ON s.task_id=r.task_id AND s.session_id=r.child_session_id
 JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id WHERE r.task_id=w.task_id AND st.title='independent'),
EXISTS(SELECT 1 FROM task_plan_step_wait_sources b WHERE b.task_id=w.task_id AND b.wait_seq=w.wait_seq AND b.source_kind='webhook' AND b.source_id=$3)
FROM task_plan_step_waits w WHERE w.task_id=$1 AND w.owner_id=$2`, taskID, ownerID, webhook.id).
			Scan(&state, &independentDone, &sourceBound)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && state == "active" && independentDone && sourceBound {
			return webhook.deliver(ctx)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type planChildWaitE2EModel struct {
	pool     *pgxpool.Pool
	sourceID string
	mu       sync.Mutex
	turns    map[string]int
	events   []string
}

func (m *planChildWaitE2EModel) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.events...)
}

func (m *planChildWaitE2EModel) Complete(ctx context.Context, call app.ModelCall) (response app.ModelResponse, resultErr error) {
	m.mu.Lock()
	m.turns[call.Task.AgentSessionID]++
	turn := m.turns[call.Task.AgentSessionID]
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.events = append(m.events, fmt.Sprintf("root=%t turn=%d err=%v", call.Task.AgentSessionID == call.Task.AgentRootSessionID, turn, resultErr))
		m.mu.Unlock()
	}()
	usage := app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}
	tool := func(id, name, args string) app.ModelToolCall {
		return app.ModelToolCall{CallID: id, Name: name, Arguments: args}
	}
	respond := func(calls ...app.ModelToolCall) app.ModelResponse {
		return app.ModelResponse{ToolCalls: calls, StopReason: "tool_calls", Usage: usage}
	}
	if call.Task.AgentSessionID != call.Task.AgentRootSessionID {
		var title string
		if err := m.pool.QueryRow(ctx, `SELECT st.title FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.session_id=$2`, call.Task.TaskID, call.Task.AgentSessionID).Scan(&title); err != nil {
			return app.ModelResponse{}, err
		}
		if title == "waiting" && turn == 1 {
			return respond(tool("wait-call", app.CloudDSHTaskWaitToolName, fmt.Sprintf(`{"blocked_requirement_ids":["review"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"webhook","id":%q,"event_type":"resource_changed"}],"expires_after_seconds":600,"expiry_action":"pause"}`, m.sourceID))), nil
		}
		if title == "waiting" && turn == 2 {
			output, ok := f01ToolResult(call.RawRequest, "wait-call")
			if !ok || !strings.Contains(output, cloudDSHChildWaitWakeOutput) {
				return app.ModelResponse{}, fmt.Errorf("child did not receive the authorized wake: %q", output)
			}
		} else if title != "independent" || turn != 1 {
			return app.ModelResponse{}, fmt.Errorf("unexpected child %s turn %d", title, turn)
		}
		return app.ModelResponse{Text: nestedE2EStructuredResult(title + " result"), StopReason: "stop", Usage: usage}, nil
	}
	switch turn {
	case 1:
		return respond(tool("wait-plan", "morde_task_plan_update", `{"goal":"Coordinate work","scope":"Authorized task","verification_method":"Review child outputs","steps":[{"id":"waiting","title":"Wait and review","status":"pending","outputs":["wait result"],"completion_criteria":["Review received"],"verification_applicability":"not_applicable"},{"id":"independent","title":"Independent review","status":"pending","outputs":["independent result"],"completion_criteria":["Review received"],"verification_applicability":"not_applicable"}],"requirement_manifest":{"version":1,"obligations":[]}}`)), nil
	case 2:
		return respond(tool("spawn-wait", cloudDSHDelegateToolName, `{"title":"waiting","objective":"Wait for an authorized event","tool_names":["morde_task_wait"],"run_in_background":true,"morde_plan_step_id":"waiting","morde_plan_revision":1}`),
			tool("spawn-independent", cloudDSHDelegateToolName, `{"title":"independent","objective":"Complete the independent review","tool_names":[],"run_in_background":true,"morde_plan_step_id":"independent","morde_plan_revision":1}`)), nil
	case 3:
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			var count int
			if err := m.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_node_child_results WHERE task_id=$1`, call.Task.TaskID).Scan(&count); err != nil {
				return app.ModelResponse{}, err
			}
			if count == 2 {
				break
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return app.ModelResponse{}, ctx.Err()
			}
		}
		a, err := nestedBackgroundHandle(call.RawRequest, "spawn-wait")
		if err != nil {
			return app.ModelResponse{}, err
		}
		b, err := nestedBackgroundHandle(call.RawRequest, "spawn-independent")
		if err != nil {
			return app.ModelResponse{}, err
		}
		return respond(tool("get-wait", cloudDSHJobGetToolName, fmt.Sprintf(`{"job_id":%q}`, a)),
			tool("get-independent", cloudDSHJobGetToolName, fmt.Sprintf(`{"job_id":%q}`, b))), nil
	case 4:
		a, err := nestedBackgroundHandle(call.RawRequest, "spawn-wait")
		if err != nil {
			return app.ModelResponse{}, err
		}
		b, err := nestedBackgroundHandle(call.RawRequest, "spawn-independent")
		if err != nil {
			return app.ModelResponse{}, err
		}
		return respond(tool("complete-wait", "morde_task_plan_step_complete", fmt.Sprintf(`{"plan_revision":1,"step_id":"waiting","output_references":[{"kind":"child_result","id":%q}]}`, a)),
			tool("complete-independent", "morde_task_plan_step_complete", fmt.Sprintf(`{"plan_revision":1,"step_id":"independent","output_references":[{"kind":"child_result","id":%q}]}`, b))), nil
	case 5:
		for _, id := range []string{"complete-wait", "complete-independent"} {
			if output, ok := f01ToolResult(call.RawRequest, id); !ok || !strings.Contains(output, `"state":"succeeded"`) {
				return app.ModelResponse{}, fmt.Errorf("step completion %s not accepted: %q", id, output)
			}
		}
		return app.ModelResponse{Text: "The authorized event was rechecked and the independent review completed.", StopReason: "stop", Usage: usage}, nil
	default:
		return app.ModelResponse{}, fmt.Errorf("unexpected root turn %d", turn)
	}
}
