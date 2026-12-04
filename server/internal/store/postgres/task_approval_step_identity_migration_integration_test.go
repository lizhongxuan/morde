package postgres

import (
	"bytes"
	"context"
	"testing"
)

func TestApprovalStepIdentityMigrationBackfillsAndGuardsRollback(t *testing.T) {
	fixture := newRunningStepApprovalFixture(t)
	ctx := context.Background()
	_, request, originalDigest := commitRunningStepApprovalGate(t, fixture)
	provider, closeProvider, err := newMigrationProvider(fixture.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 302); err != nil {
		t.Fatalf("roll back before distinct call identities: %v", err)
	}
	if _, err := provider.UpTo(ctx, 303); err != nil {
		t.Fatalf("upgrade existing approval: %v", err)
	}
	var name string
	var digest []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT blocked_step_tool_name,blocked_step_request_digest FROM task_pending_requests WHERE id=$1`, request.ID).Scan(&name, &digest); err != nil || name != request.ToolName || !bytes.Equal(digest, originalDigest) {
		t.Fatalf("existing blocked call identity = %q %x, %v", name, digest, err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_pending_requests SET blocked_step_tool_name='mcp_call',blocked_step_request_digest=$2 WHERE id=$1`, request.ID, bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 302); err == nil {
		t.Fatal("rollback discarded a distinct blocked model call identity")
	}
}
