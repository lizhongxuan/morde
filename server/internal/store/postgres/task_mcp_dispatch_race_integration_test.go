package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func waitForMCPBlockedTransaction(t *testing.T, ctx context.Context, store *Store, blockerPID int32) int32 {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blockedPID int32
		if err := store.pool.QueryRow(ctx, `SELECT COALESCE((SELECT pid FROM pg_stat_activity
WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)) LIMIT 1),0)`, blockerPID).Scan(&blockedPID); err != nil {
			t.Fatal(err)
		}
		if blockedPID != 0 {
			return blockedPID
		}
		select {
		case <-ctx.Done():
			t.Fatalf("transaction did not block behind PID %d: %v", blockerPID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForMCPTransactionBlockedBehind(t *testing.T, ctx context.Context, store *Store, earlierWaiterPID int32) int32 {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blockedPID int32
		err := store.pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
WHERE datname=current_database() AND pid<>$1 AND $1=ANY(pg_blocking_pids(pid)) LIMIT 1`, earlierWaiterPID).Scan(&blockedPID)
		if err == nil {
			return blockedPID
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no transaction queued behind PID %d: %v", earlierWaiterPID, ctx.Err())
		case <-ticker.C:
		}
	}
}

// The token authorizing a later connector selection can differ from the Task's
// original token. Dispatch must serialize with revocation of that exact token.
func TestSelectedMCPDispatchSerializesWithRevisionCredentialRevocation(t *testing.T) {
	for _, revocationFirst := range []bool{true, false} {
		name := "dispatch_before_revocation"
		if revocationFirst {
			name = "revocation_before_dispatch"
		}
		t.Run(name, func(t *testing.T) {
			var connectorID string
			f := newSelectedMCPAgentFixture(t, nil, func(route routeActionsTestFixture) []string {
				connectorID = createEnabledMCPGrantConnectors(t, route.store, route.ownerID)[0].ID
				return []string{connectorID}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			tokenID := mustID(t, domain.NewTokenID)
			_, secretHash, err := identity.NewCredential(identity.KindSession, tokenID)
			if err != nil {
				t.Fatal(err)
			}
			token, err := f.route.store.CreateToken(ctx, identity.Token{ID: tokenID, OwnerID: f.route.ownerID,
				Kind: identity.KindSession, SecretHash: secretHash, ExpiresAt: time.Now().Add(time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			f.route.authorization = task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1, ExpiresAt: &token.ExpiresAt}
			f.revise(t, 1, []string{connectorID})
			grant, err := f.route.store.GrantSelectedTaskMCPConnector(ctx, f.task, connectorID)
			if err != nil {
				t.Fatal(err)
			}
			operation := app.MCPConnectorOperation{ID: mustID(t, domain.NewOperationID), TaskID: f.task.ID, OwnerID: f.task.OwnerID,
				ConnectorID: connectorID, ConnectorRevision: grant.ConnectorRevision, CredentialVersion: grant.CredentialVersion,
				GrantVersion: grant.GrantVersion, LeaseVersion: f.task.Lease.Version, Key: "revision-revoke-race", ToolName: "lookup",
				RequestHash: hashBytes("synthetic-revoke-race"), Status: task.OperationPrepared}
			operation = bindApprovedMCPConnectorOperationForTest(t, ctx, f.route.store, operation)
			prepared, replayed, err := f.route.store.PrepareMCPConnectorOperation(ctx, operation, f.task.Lease.Owner)
			if err != nil || replayed {
				t.Fatalf("prepare race operation: replayed=%t err=%v", replayed, err)
			}

			tx, err := f.route.store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			var blockerPID int32
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
				t.Fatal(err)
			}
			if revocationFirst {
				if _, err := tx.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, token.ID); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					_, err := f.route.store.MarkMCPConnectorOperationDispatched(ctx, prepared, f.task.Lease.Owner)
					done <- err
				}()
				waitForMCPBlockedTransaction(t, ctx, f.route.store, blockerPID)
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; domain.CodeOf(err) != domain.CodeForbidden {
					t.Fatalf("dispatch accepted revoked revision credential: %v", err)
				}
				current, err := f.route.store.GetMCPConnectorOperation(ctx, prepared.OwnerID, prepared.TaskID, prepared.ConnectorID, prepared.Key)
				if err != nil || current.Status != task.OperationPrepared {
					t.Fatalf("revoked operation changed state: status=%s err=%v", current.Status, err)
				}
				return
			}

			var lockedID string
			if err := tx.QueryRow(ctx, `SELECT id FROM task_mcp_connector_operations WHERE id=$1 FOR UPDATE`, prepared.ID).Scan(&lockedID); err != nil {
				t.Fatal(err)
			}
			type dispatchResult struct {
				operation app.MCPConnectorOperation
				err       error
			}
			dispatchDone := make(chan dispatchResult, 1)
			go func() {
				value, err := f.route.store.MarkMCPConnectorOperationDispatched(ctx, prepared, f.task.Lease.Owner)
				dispatchDone <- dispatchResult{operation: value, err: err}
			}()
			dispatchPID := waitForMCPBlockedTransaction(t, ctx, f.route.store, blockerPID)
			revoked := make(chan error, 1)
			go func() {
				_, err := f.route.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, token.ID)
				revoked <- err
			}()
			waitForMCPBlockedTransaction(t, ctx, f.route.store, dispatchPID)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			dispatch := <-dispatchDone
			if dispatch.err != nil || dispatch.operation.Status != task.OperationDispatched {
				t.Fatalf("authorized dispatch did not commit before revocation: status=%s err=%v", dispatch.operation.Status, dispatch.err)
			}
			if err := <-revoked; err != nil {
				t.Fatal(err)
			}
			// The committed call may already be in flight. It must remain unknown
			// until reconciled rather than being automatically sent again.
			if err := f.route.store.MarkMCPConnectorOperationUnknown(ctx, dispatch.operation, f.task.Lease.Owner, "synthetic unknown outcome"); err != nil {
				t.Fatal(err)
			}
			prior, replayed, err := f.route.store.PrepareMCPConnectorOperation(ctx, prepared, f.task.Lease.Owner)
			if err != nil || !replayed || prior.Status != task.OperationUnknown {
				t.Fatalf("unknown operation was not replayed safely: status=%s replayed=%t err=%v", prior.Status, replayed, err)
			}
			next := prepared
			next.ID = mustID(t, domain.NewOperationID)
			next.Key = "revision-revoke-next"
			if _, _, err := f.route.store.PrepareMCPConnectorOperation(ctx, next, f.task.Lease.Owner); err == nil {
				t.Fatal("new call was allowed while prior operation was unknown")
			}
		})
	}
}

func TestTaskCancellationSerializesWithMCPConnectorDispatch(t *testing.T) {
	for _, cancellationFirst := range []bool{true, false} {
		name := "dispatch_before_cancel"
		if cancellationFirst {
			name = "cancel_before_dispatch"
		}
		t.Run(name, func(t *testing.T) {
			store, _ := newTemporaryStore(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
			fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "cancel-dispatch-race")
			prepared, replayed, err := store.PrepareMCPConnectorOperation(ctx,
				fixture.operation("cancel-dispatch-race", "search"), fixture.leaseOwner)
			if err != nil || replayed || prepared.Status != task.OperationPrepared {
				t.Fatalf("prepare MCP operation: status=%s replayed=%t err=%v", prepared.Status, replayed, err)
			}

			blocker, err := store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(context.Background()) }()
			var blockerPID int32
			if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
				t.Fatal(err)
			}
			if err := blocker.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, fixture.running.ID).Scan(new(string)); err != nil {
				t.Fatal(err)
			}

			type cancellationResult struct {
				value app.TaskActionResult
				err   error
			}
			type dispatchResult struct {
				value app.MCPConnectorOperation
				err   error
			}
			cancellationDone := make(chan cancellationResult, 1)
			dispatchDone := make(chan dispatchResult, 1)
			startCancellation := func() string {
				stopID := mustID(t, domain.NewTaskActionID)
				record := taskActionIdempotency(owner.ID, task.ActionCancel, "cancel-dispatch-race-"+name,
					fixture.running.ID, task.StatusRunning, stopID)
				go func() {
					value, err := store.RequestTaskAction(ctx, record, fixture.running.ID, task.ActionCancel,
						task.StatusRunning, nil, stopID)
					cancellationDone <- cancellationResult{value: value, err: err}
				}()
				return stopID
			}
			startDispatch := func() {
				go func() {
					value, err := store.MarkMCPConnectorOperationDispatched(ctx, prepared, fixture.leaseOwner)
					dispatchDone <- dispatchResult{value: value, err: err}
				}()
			}

			var stopID string
			if cancellationFirst {
				stopID = startCancellation()
				cancelPID := waitForMCPBlockedTransaction(t, ctx, store, blockerPID)
				startDispatch()
				waitForMCPTransactionBlockedBehind(t, ctx, store, cancelPID)
			} else {
				startDispatch()
				dispatchPID := waitForMCPBlockedTransaction(t, ctx, store, blockerPID)
				stopID = startCancellation()
				waitForMCPTransactionBlockedBehind(t, ctx, store, dispatchPID)
			}
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			var cancellation cancellationResult
			var dispatch dispatchResult
			select {
			case cancellation = <-cancellationDone:
			case <-ctx.Done():
				t.Fatalf("task cancellation did not finish: %v", ctx.Err())
			}
			select {
			case dispatch = <-dispatchDone:
			case <-ctx.Done():
				t.Fatalf("MCP dispatch did not finish: %v", ctx.Err())
			}
			if cancellation.err != nil || cancellation.value.Task.Status != task.StatusCancelling {
				t.Fatalf("cancellation result = %#v err=%v", cancellation.value, cancellation.err)
			}
			var persistedStopID, persistedStopStatus string
			if err := store.pool.QueryRow(ctx, `SELECT id,status FROM task_stop_requests
WHERE task_id=$1 AND action='cancel' AND status='pending'`, fixture.running.ID).Scan(&persistedStopID, &persistedStopStatus); err != nil {
				t.Fatalf("read persisted cancellation fence: %v", err)
			}
			if persistedStopID != stopID || persistedStopStatus != "pending" {
				t.Fatalf("persisted cancellation fence = %s/%s, want %s/pending", persistedStopID, persistedStopStatus, stopID)
			}

			stored, err := store.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, prepared.Key)
			if err != nil {
				t.Fatal(err)
			}
			if cancellationFirst {
				if dispatch.err == nil || stored.Status == task.OperationDispatched {
					t.Fatalf("dispatch crossed a committed cancellation fence: operation=%#v err=%v", stored, dispatch.err)
				}
				if stored.Status != task.OperationPrepared || stored.CancelRequested {
					t.Fatalf("unissued operation was changed by cancellation: operation=%#v", stored)
				}
				externalCalls := 0
				if dispatch.err == nil {
					externalCalls++
				}
				if externalCalls != 0 {
					t.Fatalf("cancel-first external call count = %d, want zero", externalCalls)
				}
			} else {
				if dispatch.err != nil || dispatch.value.Status != task.OperationDispatched || stored.Status != task.OperationDispatched || !stored.CancelRequested {
					t.Fatalf("dispatch that won the task lock was not retained for reconciliation: dispatch=%#v operation=%#v err=%v",
						dispatch.value, stored, dispatch.err)
				}
				// Broker admission is the point after which an operation is treated
				// as in flight; later cancellation fences its result but does not
				// claim that the external side effect was revoked.
				externalCalls := 0
				if dispatch.err == nil {
					externalCalls++
				}
				if externalCalls != 1 {
					t.Fatalf("dispatch winner external call count = %d, want one", externalCalls)
				}
			}
		})
	}
}
