package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const resourceClaimTestWorkspaceID = "w1234567"

func resourceClaimTestPath(path string) app.AgentToolResourceClaim {
	digest := sha256.Sum256([]byte(path))
	return app.AgentToolResourceClaim{Kind: "workspace_path", ResourceID: resourceClaimTestWorkspaceID,
		SubresourceSHA256: hex.EncodeToString(digest[:])}
}

func resourceClaimTestCall(fixture s03AgentTaskFixture, callID, args string, claims []app.AgentToolResourceClaim) app.ModelToolCall {
	call := fixture.call(callID, "morde_test_workspace_write", args)
	call.ResourceClaims = &claims
	return call
}

func requireResourceClaimAdmission(t *testing.T, store *Store, call app.ModelToolCall, recovering bool,
	want app.AgentToolCallAdmissionStatus) {
	t.Helper()
	got, err := store.AdmitAgentToolCall(context.Background(), call, recovering)
	if err != nil || got.Status != want {
		t.Fatalf("admit %s = %+v err=%v; want status %s", call.CallID, got, err, want)
	}
}

func settleResourceClaimTestCall(t *testing.T, store *Store, call app.ModelToolCall) {
	t.Helper()
	if err := store.RecordAgentToolCallUsage(context.Background(), call, app.AgentToolCallUsageSettled,
		app.AgentToolUsageEvidenceWorkerResult); err != nil {
		t.Fatalf("settle %s: %v", call.CallID, err)
	}
}

func TestTaskAgentToolResourceClaimsConflictFIFOAndIdempotency(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "resource-claims-fifo", false)
	ctx := context.Background()
	store := fixture.route.store
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=32 WHERE id=$1`, fixture.task.ID); err != nil {
		t.Fatalf("raise test Task tool budget: %v", err)
	}
	pathA, pathB := resourceClaimTestPath("src/a.go"), resourceClaimTestPath("src/b.go")
	first := resourceClaimTestCall(fixture, "call_resource_fifo_first", `{"path":"src/a.go"}`, []app.AgentToolResourceClaim{pathA})
	waiter := resourceClaimTestCall(fixture, "call_resource_fifo_waiter", `{"path":"src/a.go"}`, []app.AgentToolResourceClaim{pathA})
	differentFile := resourceClaimTestCall(fixture, "call_resource_fifo_different", `{"path":"src/b.go"}`, []app.AgentToolResourceClaim{pathB})
	workspaceWide := resourceClaimTestCall(fixture, "call_resource_fifo_workspace", `{}`,
		[]app.AgentToolResourceClaim{{Kind: "workspace", ResourceID: resourceClaimTestWorkspaceID}})

	requireResourceClaimAdmission(t, store, first, false, app.AgentToolCallAdmitted)
	requireResourceClaimAdmission(t, store, waiter, false, app.AgentToolCallQueued)
	requireResourceClaimAdmission(t, store, differentFile, false, app.AgentToolCallAdmitted)
	requireResourceClaimAdmission(t, store, workspaceWide, false, app.AgentToolCallQueued)

	changedArguments := resourceClaimTestCall(fixture, waiter.CallID, `{"path":"src/other.go"}`, []app.AgentToolResourceClaim{pathA})
	if _, err := store.AdmitAgentToolCall(ctx, changedArguments, true); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("same operation with changed arguments error=%v; want idempotency conflict", err)
	}
	changedScope := resourceClaimTestCall(fixture, waiter.CallID, waiter.Arguments, []app.AgentToolResourceClaim{pathB})
	if _, err := store.AdmitAgentToolCall(ctx, changedScope, true); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("same operation with changed scope error=%v; want idempotency conflict", err)
	}

	settleResourceClaimTestCall(t, store, first)
	// The later Workspace-wide waiter overlaps the earlier file waiter, so it
	// cannot skip ahead after the first owner releases its claim.
	requireResourceClaimAdmission(t, store, workspaceWide, true, app.AgentToolCallQueued)
	requireResourceClaimAdmission(t, store, waiter, true, app.AgentToolCallAdmitted)
	requireResourceClaimAdmission(t, store, workspaceWide, true, app.AgentToolCallQueued)
	settleResourceClaimTestCall(t, store, waiter)
	settleResourceClaimTestCall(t, store, differentFile)
	requireResourceClaimAdmission(t, store, workspaceWide, true, app.AgentToolCallAdmitted)
	taskWide := fixture.call("call_resource_fifo_taskwide", "unknown_write", `{}`)
	taskWide.ResourceClaims = nil
	requireResourceClaimAdmission(t, store, taskWide, false, app.AgentToolCallQueued)
	settleResourceClaimTestCall(t, store, workspaceWide)
	requireResourceClaimAdmission(t, store, taskWide, true, app.AgentToolCallAdmitted)
	settleResourceClaimTestCall(t, store, taskWide)

	unknown := fixture.call("call_resource_fifo_unknown", "unknown_write", `{}`)
	unknown.ResourceClaims = nil
	requireResourceClaimAdmission(t, store, unknown, false, app.AgentToolCallAdmitted)
	var state string
	var claims []byte
	if err := store.pool.QueryRow(ctx, `SELECT state,claims FROM task_agent_tool_resource_claims
WHERE task_id=$1 AND operation_key=$2`, fixture.task.ID, app.AgentOperationKey(unknown.CallID)).Scan(&state, &claims); err != nil {
		t.Fatalf("read unknown-tool claim: %v", err)
	}
	if state != "active" || string(claims) == "[]" {
		t.Fatalf("unknown tool claim state/claims=%s/%s; want active Task-wide claim", state, claims)
	}
	legacyNarrowScope := []app.AgentToolResourceClaim{resourceClaimTestPath("src/legacy.go")}
	unknown.ResourceClaims = &legacyNarrowScope
	requireResourceClaimAdmission(t, store, unknown, true, app.AgentToolCallAdmitted)
	if err := store.pool.QueryRow(ctx, `SELECT claims FROM task_agent_tool_resource_claims
WHERE task_id=$1 AND operation_key=$2`, fixture.task.ID, app.AgentOperationKey(unknown.CallID)).Scan(&claims); err != nil {
		t.Fatalf("read replayed legacy claim: %v", err)
	}
	var persistedClaims []app.AgentToolResourceClaim
	if err := json.Unmarshal(claims, &persistedClaims); err != nil {
		t.Fatalf("decode replayed legacy claim: %v", err)
	}
	if !taskAgentLegacyTaskWideClaim(persistedClaims, fixture.task.ID) {
		t.Fatalf("legacy broad claim was narrowed during replay: %+v", persistedClaims)
	}
	settleResourceClaimTestCall(t, store, unknown)

	var nilClaims []app.AgentToolResourceClaim
	nilSlice := fixture.call("call_resource_fifo_nil_slice", "unknown_write", `{}`)
	nilSlice.ResourceClaims = &nilClaims
	requireResourceClaimAdmission(t, store, nilSlice, false, app.AgentToolCallAdmitted)
	if err := store.pool.QueryRow(ctx, `SELECT claims FROM task_agent_tool_resource_claims
WHERE task_id=$1 AND operation_key=$2`, fixture.task.ID, app.AgentOperationKey(nilSlice.CallID)).Scan(&claims); err != nil {
		t.Fatalf("read nil-slice claim: %v", err)
	}
	if err := json.Unmarshal(claims, &persistedClaims); err != nil || !taskAgentLegacyTaskWideClaim(persistedClaims, fixture.task.ID) {
		t.Fatalf("non-nil pointer to nil scope was not treated as Task-wide: claims=%s err=%v", claims, err)
	}
	settleResourceClaimTestCall(t, store, nilSlice)
}

func TestTaskAgentToolResourceClaimsReleaseOnlyOnKnownOutcome(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "resource-claims-outcome", false)
	ctx := context.Background()
	store := fixture.route.store
	scope := []app.AgentToolResourceClaim{resourceClaimTestPath("src/shared.go")}
	unknown := resourceClaimTestCall(fixture, "call_resource_unknown_owner", `{"path":"src/shared.go"}`, scope)
	waiter := resourceClaimTestCall(fixture, "call_resource_unknown_waiter", `{"path":"src/shared.go"}`, scope)
	requireResourceClaimAdmission(t, store, unknown, false, app.AgentToolCallAdmitted)
	requireResourceClaimAdmission(t, store, waiter, false, app.AgentToolCallQueued)
	if err := store.RecordAgentToolCallUsage(ctx, unknown, app.AgentToolCallUsageDispatched,
		app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatalf("mark owner dispatched: %v", err)
	}
	if err := store.RecordAgentToolCallUsage(ctx, unknown, app.AgentToolCallUsageUnknown,
		app.AgentToolUsageEvidenceOutcomeUnknown); err != nil {
		t.Fatalf("mark owner outcome unknown: %v", err)
	}
	if _, err := store.AdmitAgentToolCall(ctx, waiter, true); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("replay behind unknown owner error=%v; want conflict rather than endless queue", err)
	}
	if err := store.RecordAgentToolCallUsage(ctx, unknown, app.AgentToolCallUsageNotDispatched,
		app.AgentToolUsageEvidenceWorkerGuard); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("Worker guard released unknown claim error=%v; want forbidden", err)
	}
	if _, err := store.AdmitAgentToolCall(ctx, waiter, true); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unknown claim was released by Worker guard, error=%v; want conflict", err)
	}
	settleResourceClaimTestCall(t, store, unknown)
	requireResourceClaimAdmission(t, store, waiter, true, app.AgentToolCallAdmitted)
	if err := store.RecordAgentToolCallUsage(ctx, waiter, app.AgentToolCallUsageNotDispatched,
		app.AgentToolUsageEvidenceBrokerNotDispatched); err != nil {
		t.Fatalf("release reserved waiter after known no-dispatch: %v", err)
	}
	next := resourceClaimTestCall(fixture, "call_resource_after_release", `{"path":"src/shared.go"}`, scope)
	requireResourceClaimAdmission(t, store, next, false, app.AgentToolCallAdmitted)
	settleResourceClaimTestCall(t, store, next)

	var remaining int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_agent_tool_resource_claims
WHERE task_id=$1`, fixture.task.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("resource claims remaining=%d err=%v; want none after terminal receipts", remaining, err)
	}
}

func TestTaskAgentToolResourceClaimsCompeteAcrossStoreInstances(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "resource-claims-multi-store", false)
	storeA, storeB := New(fixture.route.store.pool), New(fixture.route.store.pool)
	scope := []app.AgentToolResourceClaim{resourceClaimTestPath("src/race.go")}
	calls := []app.ModelToolCall{
		resourceClaimTestCall(fixture, "call_resource_race_a", `{"path":"src/race.go"}`, scope),
		resourceClaimTestCall(fixture, "call_resource_race_b", `{"path":"src/race.go"}`, scope),
	}
	stores := []*Store{storeA, storeB}
	statuses := make([]app.AgentToolCallAdmissionStatus, len(calls))
	errorsByCall := make([]error, len(calls))
	var wg sync.WaitGroup
	for index := range calls {
		index := index
		wg.Add(1)
		go func() {
			defer wg.Done()
			admission, err := stores[index].AdmitAgentToolCall(context.Background(), calls[index], false)
			statuses[index], errorsByCall[index] = admission.Status, err
		}()
	}
	wg.Wait()
	admitted, queued := 0, 0
	for index := range statuses {
		if errorsByCall[index] != nil {
			t.Fatalf("store %d admission error: %v", index, errorsByCall[index])
		}
		switch statuses[index] {
		case app.AgentToolCallAdmitted:
			admitted++
		case app.AgentToolCallQueued:
			queued++
		default:
			t.Fatalf("store %d status=%s", index, statuses[index])
		}
	}
	if admitted != 1 || queued != 1 {
		t.Fatalf("cross-store same-resource results admitted=%d queued=%d; want 1/1", admitted, queued)
	}
	for index, status := range statuses {
		if status == app.AgentToolCallAdmitted {
			settleResourceClaimTestCall(t, stores[index], calls[index])
			requireResourceClaimAdmission(t, stores[1-index], calls[1-index], true, app.AgentToolCallAdmitted)
			settleResourceClaimTestCall(t, stores[1-index], calls[1-index])
			break
		}
	}
}

func TestTaskAgentToolResourceWaiterIsReboundOnlyAfterReservedFenceChanges(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "resource-claims-stale-waiter", false)
	ctx := context.Background()
	store := fixture.route.store
	scope := []app.AgentToolResourceClaim{resourceClaimTestPath("src/rebound.go")}
	owner := resourceClaimTestCall(fixture, "call_resource_rebind_owner", `{"path":"src/rebound.go"}`, scope)
	waiter := resourceClaimTestCall(fixture, "call_resource_rebind_waiter", `{"path":"src/rebound.go"}`, scope)
	requireResourceClaimAdmission(t, store, owner, false, app.AgentToolCallAdmitted)
	requireResourceClaimAdmission(t, store, waiter, false, app.AgentToolCallQueued)
	if _, err := store.pool.Exec(ctx, `UPDATE task_agent_tool_resource_claims
SET agent_generation=agent_generation+1 WHERE task_id=$1 AND operation_key=$2`,
		fixture.task.ID, app.AgentOperationKey(waiter.CallID)); err != nil {
		t.Fatalf("mark queued call as an old generation: %v", err)
	}
	requireResourceClaimAdmission(t, store, waiter, true, app.AgentToolCallQueued)
	var generation int64
	var usageState string
	if err := store.pool.QueryRow(ctx, `SELECT c.agent_generation,u.state FROM task_agent_tool_resource_claims c
JOIN task_agent_tool_call_usage u USING(task_id,owner_id,operation_key)
WHERE c.task_id=$1 AND c.operation_key=$2`, fixture.task.ID, app.AgentOperationKey(waiter.CallID)).Scan(&generation, &usageState); err != nil {
		t.Fatalf("read rebound waiter: %v", err)
	}
	if generation != fixture.modelFence.AgentGeneration || usageState != string(app.AgentToolCallUsageReserved) {
		t.Fatalf("rebound waiter generation/state=%d/%s; want %d/reserved", generation, usageState, fixture.modelFence.AgentGeneration)
	}
	settleResourceClaimTestCall(t, store, owner)
	requireResourceClaimAdmission(t, store, waiter, true, app.AgentToolCallAdmitted)
	settleResourceClaimTestCall(t, store, waiter)
}

func TestTaskAgentToolResourceClaimsMigrationBackfillsLegacyUsageTaskWide(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "resource-claims-legacy-backfill", false)
	ctx := context.Background()
	store := fixture.route.store
	call := resourceClaimTestCall(fixture, "call_resource_legacy_backfill", `{"path":"src/legacy.go"}`,
		[]app.AgentToolResourceClaim{resourceClaimTestPath("src/legacy.go")})
	requireResourceClaimAdmission(t, store, call, false, app.AgentToolCallAdmitted)

	// Recreate the pre-resource-claim schema while retaining its live reserved
	// usage row, then verify the migration conservatively restores a Task-wide
	// claim before any recovery can dispatch the old call.
	if _, err := store.pool.Exec(ctx, `DELETE FROM task_agent_tool_resource_claims WHERE task_id=$1`, fixture.task.ID); err != nil {
		t.Fatalf("clear post-migration claim before downgrade: %v", err)
	}
	provider, closeProvider, err := newMigrationProvider(store.pool)
	if err != nil {
		t.Fatalf("open migration provider: %v", err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 338); err != nil {
		t.Fatalf("restore pre-resource-claim schema: %v", err)
	}
	if _, err := provider.UpTo(ctx, 339); err != nil {
		t.Fatalf("apply resource-claim migration over a legacy reserved call: %v", err)
	}

	var state string
	var rawClaims []byte
	if err := store.pool.QueryRow(ctx, `SELECT state,claims FROM task_agent_tool_resource_claims
WHERE task_id=$1 AND operation_key=$2`, fixture.task.ID, app.AgentOperationKey(call.CallID)).Scan(&state, &rawClaims); err != nil {
		t.Fatalf("read migrated legacy claim: %v", err)
	}
	var claims []app.AgentToolResourceClaim
	if err := json.Unmarshal(rawClaims, &claims); err != nil || state != "active" || !taskAgentLegacyTaskWideClaim(claims, fixture.task.ID) {
		t.Fatalf("migrated legacy claim = state %q claims %+v err=%v; want active Task-wide claim", state, claims, err)
	}
}
