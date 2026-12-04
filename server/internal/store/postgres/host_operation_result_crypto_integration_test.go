package postgres

import (
	"bytes"
	"context"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresHostOperationResultIsEncryptedAndReplayable(t *testing.T) {
	fixture := newApprovedTaskOperationBindingFixture(t)
	ctx := context.Background()
	if _, replayed, err := fixture.store.CreateOperation(ctx, fixture.operation, fixture.task.Lease.Owner); err != nil || replayed {
		t.Fatalf("prepare Host operation: replayed=%t err=%v", replayed, err)
	}
	update := app.OperationUpdate{
		TaskID: fixture.task.ID, OperationKey: fixture.operation.Key, LeaseOwner: fixture.task.Lease.Owner,
		LeaseVersion: fixture.task.Lease.Version, RuntimeGeneration: fixture.host.RuntimeGeneration,
		RuntimeInstanceID: fixture.host.RuntimeInstanceID, ControlVersion: fixture.host.ControlVersion,
		RuntimeLeaseVersion: fixture.task.Lease.Version, Status: task.OperationDispatched,
	}
	if _, err := fixture.store.UpdateOperation(ctx, update); err != nil {
		t.Fatalf("dispatch Host operation: %v", err)
	}
	const result = "synthetic token=example-host-credential-do-not-use"
	update.Status, update.Result = task.OperationSucceeded, result
	completed, err := fixture.store.UpdateOperation(ctx, update)
	if err != nil || completed.Result != result {
		t.Fatalf("settle Host operation: err=%v", err)
	}
	var plaintext, format string
	var ciphertext []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext FROM task_operations WHERE id=$1`,
		completed.ID).Scan(&plaintext, &format, &ciphertext); err != nil {
		t.Fatal(err)
	}
	if plaintext != "" || format != operationResultFormatSealedV1 || bytes.Contains(ciphertext, []byte(result)) {
		t.Fatal("Host operation body was not protected in PostgreSQL")
	}
	replayed, err := fixture.store.UpdateOperation(ctx, update)
	if err != nil || replayed.Result != result || !replayed.UpdatedAt.Equal(completed.UpdatedAt) {
		t.Fatalf("replay Host operation: err=%v", err)
	}
	loaded, err := fixture.store.GetOperation(ctx, fixture.ownerID, fixture.task.ID, fixture.operation.Key)
	if err != nil || loaded.Result != result {
		t.Fatalf("read protected Host operation: err=%v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_operations SET result_ciphertext=set_byte(result_ciphertext,0,
get_byte(result_ciphertext,0) # 1) WHERE id=$1`, completed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.GetOperation(ctx, fixture.ownerID, fixture.task.ID, fixture.operation.Key); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("tampered Host operation did not fail closed: %v", err)
	}
}
