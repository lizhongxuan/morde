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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestCloudDSHPlanChildWaitParksAndRecoversOriginalAttempt(t *testing.T) {
	runCloudDSHPlanChildWaitRestartFixture(t, false)
}

func TestCloudDSHPlanTimerWaitParksAndRechecksOriginalAttempt(t *testing.T) {
	runCloudDSHPlanChildWaitRestartFixture(t, true)
}

func runCloudDSHPlanChildWaitRestartFixture(t *testing.T, timerOnly bool) {
	t.Helper()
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
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	submitted, err := tasks.Submit(ctx, principal, app.SubmitTaskCommand{ModelID: "p1234567",
		Objective: "Wait for an authorized event, then review the result.",
		Budget:    task.Budget{ActiveSeconds: 120, ToolCalls: 64, ModelTokens: 50000}, IdempotencyKey: "dag-child-wait-restart"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_plan_dag_contracts(task_id,owner_id,version)
VALUES($1,$2,1) ON CONFLICT(task_id) DO NOTHING`, submitted.Task.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "wait-restart-worker-one", 2*time.Minute)
	if err != nil || !found {
		t.Fatalf("initial claim: found=%t err=%v", found, err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x7a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var webhook planWaitWebhookFixture
	if !timerOnly {
		webhook = createPlanWaitWebhookFixture(t, ctx, store, sealer, principal, claimed.ConversationID)
	}
	personalData, err := app.NewPersonalMutationService(store)
	if err != nil {
		t.Fatal(err)
	}
	personalSync, err := app.NewPersonalSyncService(store, bytes.Repeat([]byte{0x7c}, 32))
	if err != nil {
		t.Fatal(err)
	}
	goals, err := app.NewGoalService(personalData, store)
	if err != nil {
		t.Fatal(err)
	}
	quota, err := app.NewPersonalDataQuotaService(store)
	if err != nil {
		t.Fatal(err)
	}
	personalFiles, err := app.NewPersonalAttachmentService(store, quota)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := app.NewRecordCaptureService(store)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewCloudDSHToolBrokerWithPersonalData(store, &app.RuntimeToolExecutor{}, nil, nil,
		capture, personalData, personalSync, goals, personalFiles, nil)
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
	const supervisor = "dag-child-wait-restart-supervisor"
	instances, runtimes, _ := newF01ConversationRuntime(t, store, node, script, supervisor, bytes.Repeat([]byte{0x7b}, 32))
	model := &planChildWaitRestartModel{pool: pool, turns: map[string]int{}, sourceReady: make(chan struct{}), sourceID: webhook.id, timerOnly: timerOnly}
	fixtureBroker := &planChildWaitE2EBroker{CloudDSHToolBroker: broker}
	executor, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{SupervisorID: supervisor, AccountRuntimes: runtimes,
		Instances: instances, Checkpoints: checkpoints, Children: children, SummarySealer: sealer,
		Models: model, Tools: fixtureBroker, Completion: broker, ToolCapabilities: cloudDSHTestToolCapability{allowed: true}})
	if err != nil {
		t.Fatal(err)
	}
	bound := make(chan error, 1)
	go func() {
		err := waitForPlanChildWaitRestartSource(ctx, pool, claimed.ID, owner.ID, webhook.id, timerOnly)
		bound <- err
		if err == nil {
			close(model.sourceReady)
		}
	}()
	if err := executor.ExecuteTask(ctx, claimed); err != nil {
		t.Fatalf("initial DSH park: %v; cause=%v; model=%v", err, errors.Unwrap(err), model.snapshot())
	}
	if err := <-bound; err != nil {
		t.Fatalf("bind local event source: %v", err)
	}
	var state, reason, attemptID, childID, waitCall string
	var revision, seq, authVersion, oldGeneration int64
	err = pool.QueryRow(ctx, `SELECT t.status,t.waiting_reason,w.attempt_id,w.child_session_id,w.call_id,
w.task_revision,w.wait_seq,w.authorization_version,w.agent_generation
FROM tasks t JOIN task_plan_step_waits w ON w.task_id=t.id WHERE t.id=$1`, claimed.ID).
		Scan(&state, &reason, &attemptID, &childID, &waitCall, &revision, &seq, &authVersion, &oldGeneration)
	if err != nil || state != "queued" || reason != task.WaitingReasonPlanStepWaits {
		t.Fatalf("Task was not durably parked: state=%s reason=%s err=%v", state, reason, err)
	}
	if _, found, err := store.ClaimNextTask(ctx, "wait-restart-too-early", time.Minute); err != nil || found {
		t.Fatalf("unwoken wait was claimable: found=%t err=%v", found, err)
	}
	if timerOnly {
		worker := &TaskWorker{pollInterval: 25 * time.Millisecond, logger: zap.NewNop()}
		scannerCtx, stopScanner := context.WithTimeout(ctx, 20*time.Second)
		scannerDone := make(chan struct{})
		go func() { defer close(scannerDone); worker.runTaskWaitLoop(scannerCtx, nil, store) }()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			var ready bool
			if err := pool.QueryRow(scannerCtx, `SELECT state='ready' FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2`, claimed.ID, seq).Scan(&ready); err != nil {
				stopScanner()
				t.Fatal(err)
			}
			if ready {
				break
			}
			select {
			case <-ticker.C:
			case <-scannerCtx.Done():
				stopScanner()
				t.Fatal(scannerCtx.Err())
			}
		}
		stopScanner()
		<-scannerDone
		var eventType string
		if err := pool.QueryRow(ctx, `SELECT event_type FROM task_plan_step_wait_events WHERE task_id=$1 AND wait_seq=$2`, claimed.ID, seq).Scan(&eventType); err != nil || eventType != "recheck_due" {
			t.Fatalf("timer did not produce a recheck wake: type=%q err=%v", eventType, err)
		}
	} else if err := webhook.deliver(ctx); err != nil {
		t.Fatalf("authorized wake: %v", err)
	}
	reclaimed, found, err := store.ClaimNextTask(ctx, "wait-restart-worker-two", 2*time.Minute)
	if err != nil || !found || reclaimed.ID != claimed.ID {
		t.Fatalf("reclaim after wake: found=%t err=%v", found, err)
	}
	if err := executor.ExecuteTask(ctx, reclaimed); err != nil {
		if !errors.Is(err, errCloudDSHBackgroundResultPending) {
			t.Fatalf("resumed DSH wait: %v; cause=%v; broker=%v; model=%v", err, errors.Unwrap(err), fixtureBroker.diagnostic(), model.snapshot())
		}
		// The root finished its earlier checkpoint before the background child
		// returned. Reclaim once more so the original root can consume the
		// durable child result and complete the plan rather than dropping it.
		if _, err := pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, claimed.ID); err != nil {
			t.Fatal(err)
		}
		reclaimed, found, err = store.ClaimNextTask(ctx, "wait-restart-worker-three", 2*time.Minute)
		if err != nil || !found || reclaimed.ID != claimed.ID {
			t.Fatalf("claim durable child result: found=%t err=%v", found, err)
		}
		if err := executor.ExecuteTask(ctx, reclaimed); err != nil {
			t.Fatalf("root continuation: %v; broker=%v; model=%v", err, fixtureBroker.diagnostic(), model.snapshot())
		}
	}
	var newAttempt, newChild, newCall, waitState string
	var newGeneration int64
	if err := pool.QueryRow(ctx, `SELECT attempt_id,child_session_id,call_id,state,agent_generation
FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2`, claimed.ID, seq).
		Scan(&newAttempt, &newChild, &newCall, &waitState, &newGeneration); err != nil {
		t.Fatal(err)
	}
	if newAttempt != attemptID || newChild != childID || newCall != waitCall || waitState != "consumed" || newGeneration <= oldGeneration {
		t.Fatalf("wait did not resume the same execution: sameAttempt=%t sameChild=%t sameCall=%t state=%s generationAdvanced=%t",
			newAttempt == attemptID, newChild == childID, newCall == waitCall, waitState, newGeneration > oldGeneration)
	}
	details, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || details.Task.Status != task.StatusCompleted {
		t.Fatalf("resumed Task: status=%s err=%v", details.Task.Status, err)
	}
}

func waitForPlanChildWaitRestartSource(ctx context.Context, pool *pgxpool.Pool, taskID, ownerID, sourceID string, timerOnly bool) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var state string
		var bound bool
		err := pool.QueryRow(ctx, `SELECT w.state,EXISTS(SELECT 1 FROM task_plan_step_wait_sources b
WHERE b.task_id=w.task_id AND b.wait_seq=w.wait_seq AND
 (($4 AND b.source_kind='timer' AND b.event_type='recheck_due') OR (NOT $4 AND b.source_kind='webhook' AND b.source_id=$3)))
FROM task_plan_step_waits w WHERE w.task_id=$1 AND w.owner_id=$2`, taskID, ownerID, sourceID, timerOnly).Scan(&state, &bound)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && state == "active" && bound {
			return nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type planChildWaitRestartModel struct {
	pool        *pgxpool.Pool
	sourceID    string
	timerOnly   bool
	mu          sync.Mutex
	turns       map[string]int
	events      []string
	sourceReady chan struct{}
}

func (m *planChildWaitRestartModel) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.events...)
}

func (m *planChildWaitRestartModel) Complete(ctx context.Context, call app.ModelCall) (response app.ModelResponse, resultErr error) {
	m.mu.Lock()
	m.turns[call.Task.AgentSessionID]++
	turn := m.turns[call.Task.AgentSessionID]
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.events = append(m.events,
			fmt.Sprintf("root=%t turn=%d err=%v", call.Task.AgentSessionID == call.Task.AgentRootSessionID, turn, resultErr))
	}()
	usage := app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}
	tool := func(id, name, args string) app.ModelToolCall {
		return app.ModelToolCall{CallID: id, Name: name, Arguments: args}
	}
	respond := func(calls ...app.ModelToolCall) app.ModelResponse {
		return app.ModelResponse{ToolCalls: calls, StopReason: "tool_calls", Usage: usage}
	}
	if call.Task.AgentSessionID != call.Task.AgentRootSessionID {
		if turn == 1 {
			if m.timerOnly {
				return respond(tool("restart-wait-call", app.CloudDSHTaskWaitToolName, `{"blocked_requirement_ids":["review"],"wake_event_types":["resource_changed"],"recheck_after_seconds":1,"expires_after_seconds":600,"expiry_action":"pause"}`)), nil
			}
			return respond(tool("restart-wait-call", app.CloudDSHTaskWaitToolName, fmt.Sprintf(`{"blocked_requirement_ids":["review"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"webhook","id":%q,"event_type":"resource_changed"}],"expires_after_seconds":600,"expiry_action":"pause"}`, m.sourceID))), nil
		}
		if turn == 2 {
			output, ok := f01ToolResult(call.RawRequest, "restart-wait-call")
			expected := cloudDSHChildWaitWakeOutput
			if m.timerOnly {
				expected = "scheduled recheck time"
			}
			if !ok || !strings.Contains(output, expected) {
				return app.ModelResponse{}, fmt.Errorf("restored child missing wake: %q", output)
			}
			return app.ModelResponse{Text: nestedE2EStructuredResult("restored wait result"), StopReason: "stop", Usage: usage}, nil
		}
		return app.ModelResponse{}, fmt.Errorf("unexpected child turn %d", turn)
	}
	switch turn {
	case 1:
		return respond(tool("restart-plan", "morde_task_plan_update", `{"goal":"Review the event","scope":"Authorized task","verification_method":"Review the child output","steps":[{"id":"waiting","title":"Wait and review","status":"pending","outputs":["result"],"completion_criteria":["Review received"],"verification_applicability":"not_applicable"}],"requirement_manifest":{"version":1,"obligations":[]}}`)), nil
	case 2:
		return respond(tool("restart-spawn", cloudDSHDelegateToolName, `{"title":"waiting","objective":"Wait for the authorized event","tool_names":["morde_task_wait"],"run_in_background":true,"morde_plan_step_id":"waiting","morde_plan_revision":1}`)), nil
	case 3:
		select {
		case <-m.sourceReady:
		case <-ctx.Done():
			return app.ModelResponse{}, ctx.Err()
		}
		return app.ModelResponse{Text: "Waiting for the external event.", StopReason: "stop", Usage: usage}, nil
	case 4:
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			var count int
			if err := m.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_node_child_results WHERE task_id=$1`, call.Task.TaskID).Scan(&count); err != nil {
				return app.ModelResponse{}, err
			}
			if count == 1 {
				break
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return app.ModelResponse{}, ctx.Err()
			}
		}
		job, err := nestedBackgroundHandle(call.RawRequest, "restart-spawn")
		if err != nil {
			return app.ModelResponse{}, err
		}
		return respond(tool("restart-get", cloudDSHJobGetToolName, fmt.Sprintf(`{"job_id":%q}`, job))), nil
	case 5:
		job, err := nestedBackgroundHandle(call.RawRequest, "restart-spawn")
		if err != nil {
			return app.ModelResponse{}, err
		}
		return respond(tool("restart-complete", "morde_task_plan_step_complete", fmt.Sprintf(`{"plan_revision":1,"step_id":"waiting","output_references":[{"kind":"child_result","id":%q}]}`, job))), nil
	case 6:
		if output, ok := f01ToolResult(call.RawRequest, "restart-complete"); !ok || !strings.Contains(output, `"state":"succeeded"`) {
			return app.ModelResponse{}, fmt.Errorf("restored step did not complete: %q", output)
		}
		return app.ModelResponse{Text: "The authorized event was reviewed.", StopReason: "stop", Usage: usage}, nil
	default:
		return app.ModelResponse{}, fmt.Errorf("unexpected root turn %d", turn)
	}
}
