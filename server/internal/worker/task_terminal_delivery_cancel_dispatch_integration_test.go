package worker

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	storepostgres "morde/server/internal/store/postgres"
)

type terminalMCPCredentialBarrier struct {
	delegate app.MCPConnectorCredentialProvider

	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
}

func (barrier *terminalMCPCredentialBarrier) arm() (<-chan struct{}, chan struct{}) {
	barrier.mu.Lock()
	defer barrier.mu.Unlock()
	barrier.entered = make(chan struct{}, 1)
	barrier.release = make(chan struct{})
	return barrier.entered, barrier.release
}

func (barrier *terminalMCPCredentialBarrier) CredentialHeaders(ctx context.Context, connector app.MCPConnectorRecord) (http.Header, error) {
	barrier.mu.Lock()
	entered, release := barrier.entered, barrier.release
	barrier.mu.Unlock()
	if entered != nil && release != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		barrier.mu.Lock()
		if barrier.entered == entered && barrier.release == release {
			barrier.entered, barrier.release = nil, nil
		}
		barrier.mu.Unlock()
	}
	return barrier.delegate.CredentialHeaders(ctx, connector)
}

type terminalMCPHarness struct {
	store       *storepostgres.Store
	pool        *pgxpool.Pool
	principal   identity.Principal
	connectorID string
	tasks       *app.TaskService
	broker      *app.CloudDSHToolBroker
	provider    *f01LocalMCPProvider
	barrier     *terminalMCPCredentialBarrier
}

type terminalMCPTask struct {
	claimed task.Task
	agent   f01MCPTestAgent
	call    app.ModelToolCall
}

type terminalMCPCallResult struct {
	result app.AgentToolResult
	err    error
}

func newTerminalMCPHarness(t *testing.T, ctx context.Context) terminalMCPHarness {
	t.Helper()
	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x39}, 32))
	if err != nil {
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
	if err != nil || principal.Kind != identity.KindSession || principal.UserID != owner.ID {
		t.Fatalf("verify terminal MCP test session: principal=%#v err=%v", principal, err)
	}
	connectors, err := app.NewMCPConnectorService(store, sealer, "https://portal.example.test/api/mcp/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	connector, err := connectors.Create(ctx, principal, app.CreateMCPConnectorCommand{
		Name: "Local terminal MCP fence test", EndpointURL: "https://connector.example.test/mcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	connector, err = connectors.SetEnabled(ctx, principal, connector.ID, true,
		app.MCPConnectorRevisionCommand{ExpectedRevision: connector.Revision})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	provider := newF01LocalMCPProvider()
	barrier := &terminalMCPCredentialBarrier{delegate: connectors}
	broker, err := app.NewCloudDSHToolBroker(store, &app.RuntimeToolExecutor{}, barrier, provider)
	if err != nil {
		t.Fatal(err)
	}
	return terminalMCPHarness{
		store: store, pool: pool, principal: principal, connectorID: connector.ID,
		tasks: tasks, broker: broker, provider: provider, barrier: barrier,
	}
}

func (h terminalMCPHarness) newTask(t *testing.T, ctx context.Context, tag string) terminalMCPTask {
	t.Helper()
	submitted, err := h.tasks.Submit(ctx, h.principal, app.SubmitTaskCommand{
		ModelID: "p1234567", Objective: "Look up the synthetic record using the selected connector.",
		Budget:          task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000},
		MCPConnectorIDs: []string{h.connectorID}, IdempotencyKey: "terminal-mcp-" + tag,
	})
	if err != nil {
		t.Fatalf("submit terminal MCP Task %q: %v", tag, err)
	}
	claimed, found, err := h.store.ClaimNextTask(ctx, "terminal-mcp-worker-"+tag, time.Minute)
	if err != nil || !found || claimed.ID != submitted.Task.ID {
		t.Fatalf("claim terminal MCP Task %q: task=%+v found=%t err=%v", tag, claimed, found, err)
	}
	claimed, agent := startF01MCPTestAgent(t, ctx, h.store, claimed, "terminal-"+tag)
	discoverF01MCPTool(t, ctx, h.broker, claimed, h.connectorID)
	return terminalMCPTask{claimed: claimed, agent: agent,
		call: f01SelectedMCPCall(t, "terminal-mcp-call-"+tag, h.connectorID, "synthetic")}
}

func (h terminalMCPHarness) requestApproval(t *testing.T, ctx context.Context, call terminalMCPTask) task.PendingRequest {
	t.Helper()
	result, err := h.broker.Execute(ctx, call.claimed, call.call)
	if err != nil || result.Status != app.AgentToolNeedsUser {
		t.Fatalf("MCP call before approval: result=%+v err=%v", result, err)
	}
	call.agent.stop(t, ctx)
	details, err := h.store.GetTask(ctx, call.claimed.ID, call.claimed.OwnerID)
	if err != nil || details.PendingRequest == nil || details.PendingRequest.Kind != "approval" ||
		details.PendingRequest.Status != task.PendingRequestPending {
		t.Fatalf("read pending MCP approval: pending=%+v err=%v", details.PendingRequest, err)
	}
	return *details.PendingRequest
}

func (h terminalMCPHarness) approveAndReclaim(t *testing.T, ctx context.Context, call *terminalMCPTask, pending task.PendingRequest, tag string) {
	t.Helper()
	if err := h.tasks.RespondToPendingRequest(ctx, h.principal, call.claimed.ID, pending.ID, pending.Version,
		task.PendingDecisionApprove, "terminal-mcp-approve-"+tag); err != nil {
		t.Fatalf("approve exact terminal MCP call: %v", err)
	}
	claimed, found, err := h.store.ClaimNextTask(ctx, "terminal-mcp-approved-worker-"+tag, time.Minute)
	if err != nil || !found || claimed.ID != call.claimed.ID {
		t.Fatalf("reclaim approved terminal MCP Task: task=%+v found=%t err=%v", claimed, found, err)
	}
	call.claimed, call.agent = startF01MCPTestAgent(t, ctx, h.store, claimed, "terminal-approved-"+tag)
}

func TestCloudTaskMCPTerminalDeliveryCancelDispatchFence(t *testing.T) {
	requireT07LocalPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	t.Run("cancel_before_late_worker_and_approval", func(t *testing.T) {
		h := newTerminalMCPHarness(t, ctx)
		call := h.newTask(t, ctx, "cancel-before-dispatch")
		pending := h.requestApproval(t, ctx, call)

		cancelled, err := h.tasks.RequestAction(ctx, h.principal, call.claimed.ID, task.ActionCancel,
			task.StatusWaitingUser, "terminal-mcp-cancel-pending")
		if err != nil || cancelled.Task.Status != task.StatusCancelling {
			t.Fatalf("cancel Task with pending MCP approval: task=%+v err=%v", cancelled.Task, err)
		}
		staleApprovalErr := h.tasks.RespondToPendingRequest(ctx, h.principal, call.claimed.ID, pending.ID, pending.Version,
			task.PendingDecisionApprove, "terminal-mcp-late-approval")
		if domain.CodeOf(staleApprovalErr) != domain.CodeConflict {
			t.Fatalf("late approval after cancellation error=%v; want conflict", staleApprovalErr)
		}
		lateResult, lateErr := h.broker.Execute(ctx, call.claimed, call.call)
		if lateErr == nil || lateResult.Status == app.AgentToolSucceeded {
			t.Fatalf("late Broker call after cancellation reached a success result=%+v err=%v", lateResult, lateErr)
		}
		if got := h.provider.remoteCalls.Load(); got != 0 {
			t.Fatalf("cancelled Task reached the local MCP provider: calls=%d", got)
		}
		if _, err := h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID,
			h.connectorID, f01OperationKey(call.call.CallID)); domain.CodeOf(err) != domain.CodeNotFound {
			t.Fatalf("cancelled pending approval created an MCP operation: err=%v", err)
		}
		details, err := h.store.GetTask(ctx, call.claimed.ID, call.claimed.OwnerID)
		if err != nil || details.Task.Status != task.StatusCancelling || details.PendingRequest == nil ||
			details.PendingRequest.Status != task.PendingRequestCancelled {
			t.Fatalf("Task or approval changed after late Broker call: task=%+v pending=%+v err=%v", details.Task, details.PendingRequest, err)
		}
	})

	t.Run("expired_approval_rejects_reclaimed_worker", func(t *testing.T) {
		h := newTerminalMCPHarness(t, ctx)
		call := h.newTask(t, ctx, "expired-approval")
		pending := h.requestApproval(t, ctx, call)
		command, err := h.pool.Exec(ctx, `UPDATE task_pending_requests
SET created_at=clock_timestamp()-interval '2 seconds',expires_at=clock_timestamp()-interval '1 second'
WHERE id=$1 AND task_id=$2 AND status='pending'`, pending.ID, call.claimed.ID)
		if err != nil || command.RowsAffected() != 1 {
			t.Fatalf("make the local pending MCP approval due: rows=%d err=%v", command.RowsAffected(), err)
		}
		expired, err := h.store.ExpirePendingRequest(ctx, call.claimed.OwnerID, call.claimed.ID, pending.ID, pending.Version)
		if err != nil || !expired {
			t.Fatalf("expire due MCP approval: expired=%t err=%v", expired, err)
		}
		staleApprovalErr := h.tasks.RespondToPendingRequest(ctx, h.principal, call.claimed.ID, pending.ID, pending.Version,
			task.PendingDecisionApprove, "terminal-mcp-approve-expired")
		if domain.CodeOf(staleApprovalErr) != domain.CodeConflict {
			t.Fatalf("approval response after expiry error=%v; want conflict", staleApprovalErr)
		}
		claimed, found, err := h.store.ClaimNextTask(ctx, "terminal-mcp-expired-retry-worker", time.Minute)
		if err != nil || !found || claimed.ID != call.claimed.ID {
			t.Fatalf("claim Task after approval expiry: task=%+v found=%t err=%v", claimed, found, err)
		}
		call.claimed, call.agent = startF01MCPTestAgent(t, ctx, h.store, claimed, "terminal-expired-retry")
		result, err := h.broker.Execute(ctx, call.claimed, call.call)
		if err != nil || result.Status != app.AgentToolFailed {
			t.Fatalf("reclaimed Worker handling expired approval: result=%+v err=%v", result, err)
		}
		if got := h.provider.remoteCalls.Load(); got != 0 {
			t.Fatalf("expired MCP approval reached the local provider: calls=%d", got)
		}
		if _, err := h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID,
			h.connectorID, f01OperationKey(call.call.CallID)); domain.CodeOf(err) != domain.CodeNotFound {
			t.Fatalf("expired approval created an MCP operation: err=%v", err)
		}
		details, err := h.store.GetTask(ctx, call.claimed.ID, call.claimed.OwnerID)
		if err != nil || details.PendingRequest == nil || details.PendingRequest.Status != task.PendingRequestExpired {
			t.Fatalf("read expired approval after Worker retry: pending=%+v err=%v", details.PendingRequest, err)
		}
	})

	t.Run("cancel_wins_between_prepare_and_dispatch", func(t *testing.T) {
		h := newTerminalMCPHarness(t, ctx)
		call := h.newTask(t, ctx, "cancel-after-prepare")
		pending := h.requestApproval(t, ctx, call)
		h.approveAndReclaim(t, ctx, &call, pending, "cancel-after-prepare")

		entered, release := h.barrier.arm()
		var releaseOnce sync.Once
		releaseBarrier := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseBarrier()
		done := make(chan terminalMCPCallResult, 1)
		go func() {
			result, err := h.broker.Execute(ctx, call.claimed, call.call)
			done <- terminalMCPCallResult{result: result, err: err}
		}()
		select {
		case <-entered:
		case outcome := <-done:
			t.Fatalf("Broker exited before credential barrier: result=%+v err=%v", outcome.result, outcome.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}

		operationKey := f01OperationKey(call.call.CallID)
		operation, err := h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID, h.connectorID, operationKey)
		if err != nil || operation.Status != task.OperationPrepared {
			t.Fatalf("operation at pre-dispatch barrier: operation=%+v err=%v", operation, err)
		}
		cancelled, err := h.tasks.RequestAction(ctx, h.principal, call.claimed.ID, task.ActionCancel,
			task.StatusRunning, "terminal-mcp-cancel-prepared")
		if err != nil || cancelled.Task.Status != task.StatusCancelling {
			t.Fatalf("cancel prepared MCP Task: task=%+v err=%v", cancelled.Task, err)
		}
		if len(cancelled.UnsettledOperationIDs) != 1 || cancelled.UnsettledOperationIDs[0] != operation.ID {
			t.Fatalf("cancel action unsettled operations=%v; want the prepared MCP operation", cancelled.UnsettledOperationIDs)
		}
		operation, err = h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID, h.connectorID, operationKey)
		if err != nil || operation.Status != task.OperationPrepared || operation.CancelRequested {
			t.Fatalf("prepared operation crossed the dispatch boundary during cancellation: operation=%+v err=%v", operation, err)
		}

		releaseBarrier()
		var outcome terminalMCPCallResult
		select {
		case outcome = <-done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if outcome.err == nil || outcome.result.Status == app.AgentToolSucceeded {
			t.Fatalf("Broker dispatch after cancel reached a success result=%+v err=%v", outcome.result, outcome.err)
		}
		if got := h.provider.remoteCalls.Load(); got != 0 {
			t.Fatalf("cancelled prepared operation reached the local MCP provider: calls=%d", got)
		}

		stopClaim, found, err := h.store.ClaimNextTaskStop(ctx, "terminal-mcp-prepared-stop-worker", time.Minute)
		if err != nil || !found || stopClaim.Task.ID != call.claimed.ID {
			t.Fatalf("claim stop after fenced MCP dispatch: task=%+v found=%t err=%v", stopClaim.Task, found, err)
		}
		operation, err = h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID, h.connectorID, operationKey)
		if err != nil || operation.Status != task.OperationCancelled {
			t.Fatalf("stop claim did not settle the never-dispatched MCP operation: operation=%+v err=%v", operation, err)
		}
	})

	t.Run("dispatched_before_cancel_is_unknown", func(t *testing.T) {
		h := newTerminalMCPHarness(t, ctx)
		call := h.newTask(t, ctx, "cancel-after-dispatch")
		pending := h.requestApproval(t, ctx, call)
		h.approveAndReclaim(t, ctx, &call, pending, "cancel-after-dispatch")

		h.provider.started = make(chan struct{}, 1)
		release := make(chan struct{})
		h.provider.release = release
		var releaseOnce sync.Once
		releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseProvider()
		done := make(chan terminalMCPCallResult, 1)
		go func() {
			result, err := h.broker.Execute(ctx, call.claimed, call.call)
			done <- terminalMCPCallResult{result: result, err: err}
		}()
		select {
		case <-h.provider.started:
		case outcome := <-done:
			t.Fatalf("MCP call exited before reaching the local provider: result=%+v err=%v", outcome.result, outcome.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}

		operationKey := f01OperationKey(call.call.CallID)
		operation, err := h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID, h.connectorID, operationKey)
		if err != nil || operation.Status != task.OperationDispatched || operation.CancelRequested {
			t.Fatalf("in-flight MCP operation before cancel: operation=%+v err=%v", operation, err)
		}
		cancelled, err := h.tasks.RequestAction(ctx, h.principal, call.claimed.ID, task.ActionCancel,
			task.StatusRunning, "terminal-mcp-cancel-dispatched")
		if err != nil || cancelled.Task.Status != task.StatusCancelling {
			t.Fatalf("cancel dispatched MCP Task: task=%+v err=%v", cancelled.Task, err)
		}
		operation, err = h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID, h.connectorID, operationKey)
		if err != nil || operation.Status != task.OperationDispatched || !operation.CancelRequested {
			t.Fatalf("in-flight cancellation did not fence the MCP result: operation=%+v err=%v", operation, err)
		}

		releaseProvider()
		var outcome terminalMCPCallResult
		select {
		case outcome = <-done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if outcome.err == nil && outcome.result.Status == app.AgentToolSucceeded {
			t.Fatalf("Broker claimed success after cancellation despite a dispatched external call: %+v", outcome.result)
		}
		operation, err = h.store.GetMCPConnectorOperation(ctx, call.claimed.OwnerID, call.claimed.ID, h.connectorID, operationKey)
		if err != nil || operation.Status != task.OperationUnknown || !operation.CancelRequested {
			t.Fatalf("late MCP result was not preserved as unknown after cancellation: operation=%+v err=%v", operation, err)
		}
		if got := h.provider.remoteCalls.Load(); got != 1 {
			t.Fatalf("expected one already-dispatched synthetic provider call, got %d", got)
		}
		details, err := h.store.GetTask(ctx, call.claimed.ID, call.claimed.OwnerID)
		if err != nil || details.Task.Status != task.StatusCancelling {
			t.Fatalf("late MCP result changed the cancelled Task state: task=%+v err=%v", details.Task, err)
		}
	})
}
