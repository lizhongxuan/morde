package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

// The DSH subprocess, broker, child sessions, encrypted checkpoints and DAG
// ledger are real. Only the model responses are deterministic local fixtures.
func TestCloudDSHPlanParallelChildrenAndDependencyUseDurableResults(t *testing.T) {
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
		Objective: "Coordinate two independent reviews, then combine the findings.",
		Budget:    task.Budget{ActiveSeconds: 120, ToolCalls: 64, ModelTokens: 50000}, IdempotencyKey: "dag-child-real-dsh"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_plan_dag_contracts(task_id,owner_id,version)
VALUES($1,$2,1) ON CONFLICT(task_id) DO NOTHING`, submitted.Task.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "dag-child-worker", 2*time.Minute)
	if err != nil || !found || claimed.ID != submitted.Task.ID {
		t.Fatalf("claim Task: found=%v err=%v", found, err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x68}, 32))
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewCloudDSHToolBroker(store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	observed := &planChildE2EObservedBroker{CloudDSHToolBroker: broker}
	children, err := app.NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	node, script := f01NodeRuntimePaths(t)
	const supervisor = "dag-child-e2e-supervisor"
	instances, runtimes, _ := newF01ConversationRuntime(t, store, node, script, supervisor, bytes.Repeat([]byte{0x69}, 32))
	model := &planChildE2EModel{pool: pool, turns: map[string]int{}, started: make(chan string, 2), release: make(chan struct{})}
	defer model.releaseWorkers()
	executor, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{SupervisorID: supervisor, AccountRuntimes: runtimes,
		Instances: instances, Checkpoints: checkpoints, Children: children, SummarySealer: sealer,
		Models: model, Tools: observed, Completion: broker, ToolCapabilities: cloudDSHTestToolCapability{allowed: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.ExecuteTask(ctx, claimed); err != nil {
		var startup cloudDSHFreshStartupError
		if errors.As(err, &startup) {
			t.Fatalf("real DSH DAG execution: %v; cause=%v diagnostic=%+v definitions=%v", err, startup.cause, startup.RecoveryDiagnostic(), observed.err)
		}
		t.Fatalf("real DSH DAG execution: %v; cause=%v; model=%v", err, errors.Unwrap(err), model.snapshot())
	}
	details, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || details.Task.Status != task.StatusCompleted {
		t.Fatalf("DAG Task status=%q err=%v", details.Task.Status, err)
	}
	var attempts, texts, successes int
	if err := pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE state='succeeded'),
(SELECT count(*) FROM task_plan_node_attempt_text_outputs output JOIN task_plan_node_attempts a ON a.attempt_id=output.attempt_id WHERE a.task_id=$1)
FROM task_plan_node_attempts WHERE task_id=$1`, claimed.ID).Scan(&attempts, &successes, &texts); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 || successes != 3 || texts != 3 {
		t.Fatalf("DAG attempts=%d succeeded=%d verified text outputs=%d", attempts, successes, texts)
	}
}

type planChildE2EObservedBroker struct {
	*app.CloudDSHToolBroker
	err error
}

func (b *planChildE2EObservedBroker) Definitions(ctx context.Context, claimed task.Task) ([]app.AgentToolDefinition, error) {
	definitions, err := b.CloudDSHToolBroker.Definitions(ctx, claimed)
	b.err = err
	if err == nil && !validCloudDSHToolDefinitions(definitions) {
		for _, definition := range definitions {
			if !validCloudDSHToolDefinitions([]app.AgentToolDefinition{definition}) {
				b.err = fmt.Errorf("broker returned invalid tool %s: description length %d, schema length %d", definition.Name, len(definition.Description), len(definition.Parameters))
				break
			}
		}
		if b.err == nil {
			b.err = fmt.Errorf("broker returned duplicate or too many tool definitions")
		}
	}
	return definitions, err
}

type planChildE2EModel struct {
	pool    *pgxpool.Pool
	mu      sync.Mutex
	turns   map[string]int
	events  []string
	started chan string
	release chan struct{}
	once    sync.Once
}

func (m *planChildE2EModel) releaseWorkers() { m.once.Do(func() { close(m.release) }) }

func (m *planChildE2EModel) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.events...)
}

func (m *planChildE2EModel) waitForResults(ctx context.Context, taskID string, want int) error {
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		var count int
		if err := m.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_node_child_results WHERE task_id=$1`, taskID).Scan(&count); err != nil {
			return err
		}
		if count >= want {
			return nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *planChildE2EModel) Complete(ctx context.Context, call app.ModelCall) (response app.ModelResponse, resultErr error) {
	m.mu.Lock()
	m.turns[call.Task.AgentSessionID]++
	turn := m.turns[call.Task.AgentSessionID]
	m.mu.Unlock()
	defer func() {
		var names []string
		for _, item := range response.ToolCalls {
			names = append(names, item.Name)
		}
		m.mu.Lock()
		m.events = append(m.events, fmt.Sprintf("root=%t turn=%d tools=%v err=%v", call.Task.AgentSessionID == call.Task.AgentRootSessionID, turn, names, resultErr))
		m.mu.Unlock()
	}()
	usage := app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}
	respond := func(calls ...app.ModelToolCall) app.ModelResponse {
		return app.ModelResponse{ToolCalls: calls, StopReason: "tool_calls", Usage: usage}
	}
	if call.Task.AgentSessionID != call.Task.AgentRootSessionID {
		var title string
		if err := m.pool.QueryRow(ctx, `SELECT st.title FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.session_id=$2`, call.Task.TaskID, call.Task.AgentSessionID).Scan(&title); err != nil {
			return app.ModelResponse{}, err
		}
		if turn != 1 {
			return app.ModelResponse{}, fmt.Errorf("unexpected child turn %d", turn)
		}
		if title == "alpha" || title == "beta" {
			select {
			case m.started <- title:
			case <-ctx.Done():
				return app.ModelResponse{}, ctx.Err()
			}
			select {
			case <-m.release:
			case <-ctx.Done():
				return app.ModelResponse{}, ctx.Err()
			}
		}
		return app.ModelResponse{Text: nestedE2EStructuredResult(title + " verified result"), StopReason: "stop", Usage: usage}, nil
	}
	callTool := func(id, name, args string) app.ModelToolCall {
		return app.ModelToolCall{CallID: id, Name: name, Arguments: args}
	}
	checkResult := func(id string) error {
		output, ok := f01ToolResult(call.RawRequest, id)
		if !ok || !strings.Contains(output, `"state":"succeeded"`) {
			return fmt.Errorf("step completion %s not accepted: %q", id, output)
		}
		return nil
	}
	switch turn {
	case 1:
		return respond(callTool("dag-plan", "morde_task_plan_update", `{"goal":"Coordinate reviews","scope":"Authorized task","verification_method":"Review child outputs","steps":[{"id":"alpha","title":"Review alpha","status":"pending","outputs":["alpha result"],"completion_criteria":["Alpha review is available"],"verification_applicability":"not_applicable"},{"id":"beta","title":"Review beta","status":"pending","outputs":["beta result"],"completion_criteria":["Beta review is available"],"verification_applicability":"not_applicable"},{"id":"join","title":"Combine reviews","status":"pending","depends_on":["alpha","beta"],"outputs":["combined result"],"completion_criteria":["Both reviews are combined"],"verification_applicability":"not_applicable"}],"requirement_manifest":{"version":1,"obligations":[]}}`)), nil
	case 2:
		output, ok := f01ToolResult(call.RawRequest, "dag-plan")
		if !ok || !strings.Contains(output, `"revision":1`) {
			return app.ModelResponse{}, fmt.Errorf("plan was not accepted: %q", output)
		}
		return respond(callTool("dag-alpha", cloudDSHDelegateToolName, `{"title":"alpha","objective":"Review alpha","tool_names":[],"run_in_background":true,"morde_plan_step_id":"alpha","morde_plan_revision":1}`),
			callTool("dag-beta", cloudDSHDelegateToolName, `{"title":"beta","objective":"Review beta","tool_names":[],"run_in_background":true,"morde_plan_step_id":"beta","morde_plan_revision":1}`)), nil
	case 3:
		for range 2 {
			select {
			case <-m.started:
			case <-ctx.Done():
				return app.ModelResponse{}, ctx.Err()
			}
		}
		m.releaseWorkers()
		if err := m.waitForResults(ctx, call.Task.TaskID, 2); err != nil {
			return app.ModelResponse{}, err
		}
		a, err := nestedBackgroundHandle(call.RawRequest, "dag-alpha")
		if err != nil {
			return app.ModelResponse{}, err
		}
		b, err := nestedBackgroundHandle(call.RawRequest, "dag-beta")
		if err != nil {
			return app.ModelResponse{}, err
		}
		return respond(callTool("dag-get-alpha", cloudDSHJobGetToolName, fmt.Sprintf(`{"job_id":%q}`, a)),
			callTool("dag-get-beta", cloudDSHJobGetToolName, fmt.Sprintf(`{"job_id":%q}`, b))), nil
	case 4:
		a, err := nestedBackgroundHandle(call.RawRequest, "dag-alpha")
		if err != nil {
			return app.ModelResponse{}, err
		}
		b, err := nestedBackgroundHandle(call.RawRequest, "dag-beta")
		if err != nil {
			return app.ModelResponse{}, err
		}
		for _, id := range []string{"dag-get-alpha", "dag-get-beta"} {
			output, ok := f01ToolResult(call.RawRequest, id)
			if !ok || !strings.Contains(output, `"result_available":true`) {
				return app.ModelResponse{}, fmt.Errorf("missing real child result: %q", output)
			}
		}
		return respond(callTool("dag-complete-alpha", "morde_task_plan_step_complete", fmt.Sprintf(`{"plan_revision":1,"step_id":"alpha","output_references":[{"kind":"child_result","id":%q}]}`, a)),
			callTool("dag-complete-beta", "morde_task_plan_step_complete", fmt.Sprintf(`{"plan_revision":1,"step_id":"beta","output_references":[{"kind":"child_result","id":%q}]}`, b))), nil
	case 5:
		if err := checkResult("dag-complete-alpha"); err != nil {
			return app.ModelResponse{}, err
		}
		if err := checkResult("dag-complete-beta"); err != nil {
			return app.ModelResponse{}, err
		}
		return respond(callTool("dag-join", cloudDSHDelegateToolName, `{"title":"join","objective":"Combine both reviewed results","tool_names":[],"run_in_background":true,"morde_plan_step_id":"join","morde_plan_revision":1}`)), nil
	case 6:
		if err := m.waitForResults(ctx, call.Task.TaskID, 3); err != nil {
			return app.ModelResponse{}, err
		}
		join, err := nestedBackgroundHandle(call.RawRequest, "dag-join")
		if err != nil {
			return app.ModelResponse{}, err
		}
		return respond(callTool("dag-get-join", cloudDSHJobGetToolName, fmt.Sprintf(`{"job_id":%q}`, join))), nil
	case 7:
		output, ok := f01ToolResult(call.RawRequest, "dag-get-join")
		if !ok || !strings.Contains(output, `"result_available":true`) {
			return app.ModelResponse{}, fmt.Errorf("missing join result: %q", output)
		}
		join, err := nestedBackgroundHandle(call.RawRequest, "dag-join")
		if err != nil {
			return app.ModelResponse{}, err
		}
		return respond(callTool("dag-complete-join", "morde_task_plan_step_complete", fmt.Sprintf(`{"plan_revision":1,"step_id":"join","output_references":[{"kind":"child_result","id":%q}]}`, join))), nil
	case 8:
		if err := checkResult("dag-complete-join"); err != nil {
			return app.ModelResponse{}, err
		}
		return app.ModelResponse{Text: "The two reviews were combined and their results were checked.", StopReason: "stop", Usage: usage}, nil
	default:
		return app.ModelResponse{}, fmt.Errorf("unexpected DAG root turn %d", turn)
	}
}
