package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresMCPResultDoesNotRemainPlaintext(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "mcp-result-encryption")
	input := fixture.operation("private-result", "search")
	prepared, _, err := store.PrepareMCPConnectorOperation(ctx, input, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := store.MarkMCPConnectorOperationDispatched(ctx, prepared, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	const output = `{"text":["MORDE_SYNTHETIC_PRIVATE_TOOL_RESULT"]}`
	completed, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, output)
	if err != nil || completed.Result != output {
		t.Fatalf("complete MCP result failed: %v", err)
	}
	var stored, format string
	var ciphertext, digest []byte
	var updatedAt time.Time
	if err := store.pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256,updated_at
FROM task_mcp_connector_operations WHERE id=$1`, dispatched.ID).Scan(&stored, &format, &ciphertext, &digest, &updatedAt); err != nil {
		t.Fatal(err)
	}
	expectedDigest := sha256.Sum256([]byte(output))
	if stored != "" || format != operationResultFormatSealedV1 || len(ciphertext) < 28 ||
		bytes.Contains(ciphertext, []byte("MORDE_SYNTHETIC_PRIVATE_TOOL_RESULT")) || !bytes.Equal(digest, expectedDigest[:]) {
		t.Fatal("MCP result was not stored as an authenticated encrypted result")
	}
	read, err := store.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key)
	if err != nil || read.Result != output {
		t.Fatalf("MCP result did not replay exactly: %v", err)
	}
	if again, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, output); err != nil || again.Result != output {
		t.Fatalf("duplicate completion did not replay: %v", err)
	}
	var replayCiphertext []byte
	var replayUpdatedAt time.Time
	if err := store.pool.QueryRow(ctx, `SELECT result_ciphertext,updated_at FROM task_mcp_connector_operations WHERE id=$1`, dispatched.ID).
		Scan(&replayCiphertext, &replayUpdatedAt); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ciphertext, replayCiphertext) || !updatedAt.Equal(replayUpdatedAt) {
		t.Fatal("idempotent replay rewrote the result or completion timestamp")
	}
	if _, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, output+"different"); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("changed terminal result was accepted: %v", err)
	}
}

func TestPostgresMCPResultAuthenticationFailsClosed(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "mcp-result-authentication")
	input := fixture.operation("authenticated-result", "search")
	prepared, _, err := store.PrepareMCPConnectorOperation(ctx, input, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := store.MarkMCPConnectorOperationDispatched(ctx, prepared, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	const output = `{"text":["synthetic-protected-result"]}`
	if _, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, output); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET result_sha256=NULL WHERE id=$1`, input.ID); err == nil {
		t.Fatal("schema accepted an encrypted result without a digest")
	}
	noKey := New(pool)
	if _, err := noKey.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("encrypted result without a key did not fail closed: %v", err)
	}
	wrongKey, err := app.NewSealer(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	other := New(pool)
	if err := other.SetOperationResultSealer(wrongKey); err != nil {
		t.Fatal(err)
	}
	if _, err := other.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("encrypted result with a wrong key did not fail closed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations
SET result_ciphertext=set_byte(result_ciphertext,0,get_byte(result_ciphertext,0) # 1) WHERE id=$1`, input.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key); err == nil || strings.Contains(err.Error(), "synthetic-protected-result") {
		t.Fatalf("tampered result was accepted or disclosed in an error: %v", err)
	}
	if _, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, output); err == nil {
		t.Fatal("completion replay accepted a corrupt stored result")
	}
}

func TestPostgresMCPLegacyResultBackfillIsAtomicAndReplayable(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "mcp-result-backfill")
	input := fixture.operation("legacy-result", "search")
	prepared, _, err := store.PrepareMCPConnectorOperation(ctx, input, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := store.MarkMCPConnectorOperationDispatched(ctx, prepared, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	const legacy = `{"text":["synthetic-legacy-result"]}`
	if _, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, legacy); err != nil {
		t.Fatal(err)
	}
	var before time.Time
	if err := pool.QueryRow(ctx, `UPDATE task_mcp_connector_operations
SET result=$2,result_format='legacy',result_ciphertext=NULL,result_sha256=NULL WHERE id=$1 RETURNING updated_at`, input.ID, legacy).Scan(&before); err != nil {
		t.Fatal(err)
	}
	noKey := New(pool)
	if n, err := noKey.BackfillLegacyMCPOperationResults(ctx, 1); err == nil || n != 0 {
		t.Fatalf("backfill without a key did not fail closed: count=%d err=%v", n, err)
	}
	if _, err := noKey.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("legacy replay without a key did not fail closed: %v", err)
	}
	beforeReplay, err := store.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key)
	if err != nil || beforeReplay.Result != legacy {
		t.Fatalf("legacy result is not readable before backfill: %v", err)
	}
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT id FROM task_mcp_connector_operations WHERE id=$1 FOR UPDATE`, input.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.BackfillLegacyMCPOperationResults(ctx, 1); err != nil || n != 0 {
		t.Fatalf("backfill did not skip another transaction's locked row: count=%d err=%v", n, err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := store.BackfillLegacyMCPOperationResults(ctx, 1); err != nil || n != 1 {
		t.Fatalf("backfill did not seal legacy result: count=%d err=%v", n, err)
	}
	var plaintext, format string
	var after time.Time
	if err := pool.QueryRow(ctx, `SELECT result,result_format,updated_at FROM task_mcp_connector_operations WHERE id=$1`, input.ID).
		Scan(&plaintext, &format, &after); err != nil {
		t.Fatal(err)
	}
	if plaintext != "" || format != operationResultFormatSealedV1 || !before.Equal(after) {
		t.Fatal("backfill changed completion time or left a plaintext result")
	}
	if n, err := store.BackfillLegacyMCPOperationResults(ctx, 1); err != nil || n != 0 {
		t.Fatalf("repeated backfill was not idempotent: count=%d err=%v", n, err)
	}
	afterReplay, err := store.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key)
	if err != nil || afterReplay.Result != legacy || afterReplay.Status != task.OperationSucceeded {
		t.Fatalf("backfilled result did not replay exactly: %v", err)
	}
}

func TestPostgresMCPEncryptedCooldownRejectsCorruptEvidence(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "mcp-result-cooldown")
	first, _, err := store.PrepareMCPConnectorOperation(ctx, fixture.operation("failed-call", "search"), fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	first, err = store.MarkMCPConnectorOperationDispatched(ctx, first, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	const failure = `{"is_error":true,"structured_content":{"code":"connector_rate_limited","terminal_for_attempt":true,"retry_after_seconds":300}}`
	if _, err := store.CompleteMCPConnectorOperation(ctx, first, fixture.leaseOwner, task.OperationFailed, failure); err != nil {
		t.Fatal(err)
	}
	second, _, err := store.PrepareMCPConnectorOperation(ctx, fixture.operation("next-call", "search"), fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkMCPConnectorOperationDispatched(ctx, second, fixture.leaseOwner); domain.CodeOf(err) != domain.CodeRateLimited {
		t.Fatalf("authenticated cooldown did not block dispatch: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations
SET result_sha256=set_byte(result_sha256,0,get_byte(result_sha256,0) # 1) WHERE id=$1`, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkMCPConnectorOperationDispatched(ctx, second, fixture.leaseOwner); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("corrupt cooldown evidence did not block dispatch: %v", err)
	}
	stored, err := store.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, second.Key)
	if err != nil || stored.Status != task.OperationPrepared {
		t.Fatalf("failed cooldown authentication crossed the dispatch boundary: %v", err)
	}
}
