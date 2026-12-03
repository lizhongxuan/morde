package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresHostLegacyResultBackfillPreservesIdentity(t *testing.T) {
	fixture := newApprovedTaskOperationBindingFixture(t)
	store, ctx := fixture.store, context.Background()
	prepared, _, err := store.CreateOperation(ctx, fixture.operation, fixture.task.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	const legacy = "synthetic-host-legacy-result"
	var before time.Time
	if err := store.pool.QueryRow(ctx, `UPDATE task_operations SET result=$2,result_format='legacy',
result_ciphertext=NULL,result_sha256=NULL WHERE id=$1 RETURNING updated_at`, prepared.ID, legacy).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if n, err := New(store.pool).BackfillLegacyHostOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("missing key allowed backfill: %d %v", n, err)
	}
	lock, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT id FROM task_operations WHERE id=$1 FOR UPDATE`, prepared.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.BackfillLegacyHostOperationResults(ctx, 1); n != 0 || err != nil {
		t.Fatalf("backfill did not skip locked row: %d %v", n, err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := store.BackfillLegacyHostOperationResults(ctx, 1); n != 1 || err != nil {
		t.Fatalf("backfill: %d %v", n, err)
	}
	var envelope operationResultEnvelope
	var after time.Time
	if err := store.pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256,updated_at
FROM task_operations WHERE id=$1`, prepared.ID).Scan(&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256, &after); err != nil {
		t.Fatal(err)
	}
	identity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: fixture.ownerID, TaskID: fixture.task.ID,
		OperationID: prepared.ID, OperationKey: prepared.Key, RequestHash: prepared.RequestHash}
	if got, err := store.decodeOperationResult(identity, envelope); err != nil || got != legacy || !before.Equal(after) || envelope.Legacy != "" || bytes.Contains(envelope.Ciphertext, []byte(legacy)) {
		t.Fatalf("backfilled Host result did not authenticate without plaintext and timestamp change: %v", err)
	}
	if n, err := store.BackfillLegacyHostOperationResults(ctx, 1); n != 0 || err != nil {
		t.Fatalf("repeated backfill changed result: %d %v", n, err)
	}
}

func TestPostgresMCPResultExpiryPinsAndProof(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "mcp-result-expiry")
	input := fixture.operation("retention-test", "search")
	prepared, _, err := store.PrepareMCPConnectorOperation(ctx, input, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := store.MarkMCPConnectorOperationDispatched(ctx, prepared, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	const body = "synthetic-retention-sensitive-result"
	if _, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, body); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("active/recent task expired: %d %v", n, err)
	}
	for _, sql := range []string{
		`UPDATE tasks SET status='completed',lease_owner='',lease_expires_at=NULL,finished_at=clock_timestamp()-interval '100 days',updated_at=clock_timestamp()-interval '100 days' WHERE id=$1`,
		`UPDATE task_events SET created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE task_mcp_connector_operations SET updated_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE audit_logs SET at=clock_timestamp()-interval '100 days' WHERE target=$1`,
	} {
		if _, err := pool.Exec(ctx, sql, fixture.running.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Opaque checkpoints may contain recovery references, even when old.
	if _, err := pool.Exec(ctx, `INSERT INTO task_agent_sessions(task_id,owner_id,session_id) VALUES ($1,$2,'session')`, fixture.running.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_agent_checkpoints
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,from_seq,through_seq,digest,ciphertext,
engine_version,profile_version,auth_version,lease_version,created_at)
VALUES ($1,$2,'agent',1,'session','session',0,0,$3,$4,'engine','profile',1,1,clock_timestamp()-interval '100 days')`,
		fixture.running.ID, owner.ID, bytes.Repeat([]byte{2}, 32), []byte{1}); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("checkpoint-pinned task expired: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM task_agent_checkpoints WHERE task_id=$1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	// Any still-available step detail pins all operation bodies on the Task,
	// independent of why that detail has not yet expired.
	stepID := mustID(t, domain.NewStepID)
	if _, err := pool.Exec(ctx, `INSERT INTO task_steps(id,task_id,sequence,kind,status,title,summary,detail_state,created_at)
VALUES ($1,$2,(SELECT COALESCE(max(sequence),0)+1 FROM task_steps WHERE task_id=$2),'tool','succeeded','synthetic','',
'available',clock_timestamp()-interval '100 days')`, stepID, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_step_details(task_id,owner_id,step_id,task_revision,payload_ciphertext,payload_sha256,payload_size_bytes,created_at,updated_at)
VALUES ($1,$2,$3,0,$4,$5,1,clock_timestamp()-interval '100 days',clock_timestamp()-interval '100 days')`,
		fixture.running.ID, owner.ID, stepID, bytes.Repeat([]byte{1}, 29), bytes.Repeat([]byte{2}, 32)); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("available step detail did not pin operation result: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_steps SET detail_state='expired' WHERE id=$1`, stepID); err != nil {
		t.Fatal(err)
	}
	// Old H07 bindings and failed batch items are durable references, even
	// without a currently active worker or a recently updated Task.
	if _, err := pool.Exec(ctx, `INSERT INTO task_plan_step_execution_bindings
(owner_id,task_id,task_revision,plan_revision,plan_step_id,execution_kind,execution_id,agent_session_id,call_id,
 tool_name,connector_id,request_digest,authorization_version,created_at)
VALUES ($1,$2,0,1,'step','mcp_connector',$3,'session','call','search',$4,$5,1,clock_timestamp()-interval '100 days')`,
		owner.ID, fixture.running.ID, input.ID, fixture.connectorID, input.RequestHash); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("H07-bound task expired: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM task_plan_step_execution_bindings WHERE task_id=$1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_batch_items(id,task_id,item_key,input,status,created_at,updated_at)
VALUES ('retry-pin',$1,'retry-key','input','failed',clock_timestamp()-interval '100 days',clock_timestamp()-interval '100 days')`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("retryable batch task expired: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM task_batch_items WHERE task_id=$1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_events SET task_revision=0 WHERE task_id=$1 AND sequence=1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_validation_reviews(task_id,owner_id,task_revision,result_event_sequence,result_sha256,state,created_at,updated_at)
VALUES ($1,$2,0,1,$3,'pending',clock_timestamp()-interval '100 days',clock_timestamp()-interval '100 days')`,
		fixture.running.ID, owner.ID, bytes.Repeat([]byte{3}, 32)); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("pending validation task expired: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM task_validation_reviews WHERE task_id=$1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET status='unknown' WHERE id=$1`, input.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("unknown operation expired: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET status='succeeded' WHERE id=$1`, input.ID); err != nil {
		t.Fatal(err)
	}
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("cleanup failed to skip a locked task: %d %v", n, err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	lockOperation, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockOperation.Rollback(ctx) }()
	if _, err := lockOperation.Exec(ctx, `SELECT id FROM task_mcp_connector_operations WHERE id=$1 FOR UPDATE`, input.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("cleanup failed to skip a locked operation: %d %v", n, err)
	}
	if err := lockOperation.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var envelope operationResultEnvelope
	if err := pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256 FROM task_mcp_connector_operations WHERE id=$1`, input.ID).
		Scan(&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256); err != nil {
		t.Fatal(err)
	}
	original := append([]byte(nil), envelope.Ciphertext...)
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET result_ciphertext=set_byte(result_ciphertext,0,get_byte(result_ciphertext,0) # 1) WHERE id=$1`, input.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("cleanup accepted damaged body: %d %v", n, err)
	}
	var deferred bool
	if err := pool.QueryRow(ctx, `SELECT result_cleanup_deferred FROM task_mcp_connector_operations WHERE id=$1`, input.ID).Scan(&deferred); err != nil || !deferred {
		t.Fatalf("corrupt MCP result was not deferred: deferred=%t err=%v", deferred, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET result_ciphertext=$2,result_cleanup_deferred=false WHERE id=$1`, input.ID, original); err != nil {
		t.Fatal(err)
	}
	other := New(pool)
	if err := other.SetOperationResultSealer(store.operationResultSealer.Load()); err != nil {
		t.Fatal(err)
	}
	type cleanupResult struct {
		n   int32
		err error
	}
	start := make(chan struct{})
	results := make(chan cleanupResult, 2)
	for _, instance := range []*Store{store, other} {
		go func(instance *Store) {
			<-start
			n, err := instance.ExpireOperationResults(ctx, 10)
			results <- cleanupResult{n, err}
		}(instance)
	}
	close(start)
	var expiredCount int32
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("concurrent cleanup failed: %v", result.err)
		}
		expiredCount += result.n
	}
	if expiredCount != 1 {
		t.Fatalf("concurrent cleaners expired operation %d times", expiredCount)
	}
	if err := pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256 FROM task_mcp_connector_operations WHERE id=$1`, input.ID).
		Scan(&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256); err != nil {
		t.Fatal(err)
	}
	identity := mcpOperationResultIdentity(input)
	if digest, err := store.operationResultReceiptSHA256(identity, envelope); err != nil || !bytes.Equal(digest, envelope.SHA256) || len(envelope.Ciphertext) != 28 || envelope.Legacy != "" {
		t.Fatalf("expired result did not retain authenticated digest only: %v", err)
	}
	_, err = store.GetMCPConnectorOperation(ctx, owner.ID, fixture.running.ID, fixture.connectorID, input.Key)
	var expired *domain.Error
	if !errors.As(err, &expired) || expired.Code != domain.CodeInvalidState || expired.Details["reason"] != "operation_result_expired" {
		t.Fatalf("expired result read did not fail explicitly: %v", err)
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 0 || err != nil {
		t.Fatalf("expiry was not idempotent: %d %v", n, err)
	}
	retry := input
	retry.ID = mustID(t, domain.NewOperationID)
	if _, _, err := store.PrepareMCPConnectorOperation(ctx, retry, fixture.leaseOwner); err == nil {
		t.Fatal("expired operation could be prepared for dispatch again")
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM task_mcp_connector_operations WHERE task_id=$1 AND operation_key=$2`,
		fixture.running.ID, input.Key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expired idempotency identity was not preserved: count=%d err=%v", count, err)
	}
}

func TestPostgresHostResultExpiryPreservesAuthenticatedIdentity(t *testing.T) {
	fixture := newApprovedTaskOperationBindingFixture(t)
	store, ctx := fixture.store, context.Background()
	prepared, _, err := store.CreateOperation(ctx, fixture.operation, fixture.task.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	identity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: fixture.ownerID, TaskID: fixture.task.ID,
		OperationID: prepared.ID, OperationKey: prepared.Key, RequestHash: prepared.RequestHash}
	sealed, err := store.encodeOperationResult(identity, "synthetic-host-expiring-result")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_operations SET status='succeeded',result='',result_format=$2,
result_ciphertext=$3,result_sha256=$4,updated_at=clock_timestamp()-interval '100 days' WHERE id=$1`,
		prepared.ID, sealed.Format, sealed.Ciphertext, sealed.SHA256); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`UPDATE tasks SET status='completed',lease_owner='',lease_expires_at=NULL,finished_at=clock_timestamp()-interval '100 days',updated_at=clock_timestamp()-interval '100 days' WHERE id=$1`,
		`UPDATE task_events SET created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE task_steps SET status='succeeded',created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE audit_logs SET at=clock_timestamp()-interval '100 days' WHERE target=$1`,
	} {
		if _, err := store.pool.Exec(ctx, sql, fixture.task.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := store.ExpireOperationResults(ctx, 10); n != 1 || err != nil {
		t.Fatalf("unreferenced old Host operation did not expire: %d %v", n, err)
	}
	var proof operationResultEnvelope
	if err := store.pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256 FROM task_operations WHERE id=$1`, prepared.ID).
		Scan(&proof.Legacy, &proof.Format, &proof.Ciphertext, &proof.SHA256); err != nil {
		t.Fatal(err)
	}
	if digest, err := store.operationResultReceiptSHA256(identity, proof); err != nil || !bytes.Equal(digest, sealed.SHA256) {
		t.Fatalf("expired Host operation lost authenticated identity/digest: %v", err)
	}
	if _, err := store.decodeOperationResult(identity, proof); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("expired Host result remained readable: %v", err)
	}
}

func TestPostgresOperationResultKeyGuardFencesDifferentInstances(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	if err := wrong.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("different key passed guard: %v", err)
	}
	if n, err := wrong.BackfillLegacyHostOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("different key was allowed to backfill Host: %d %v", n, err)
	}
	if n, err := wrong.BackfillLegacyMCPOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("different key was allowed to backfill MCP: %d %v", n, err)
	}
	if n, err := wrong.ExpireOperationResults(ctx, 1); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("different key was allowed to clean up: %d %v", n, err)
	}
	var original []byte
	if err := pool.QueryRow(ctx, `SELECT ciphertext FROM task_operation_result_key_guard WHERE singleton=true`).Scan(&original); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_operation_result_key_guard SET ciphertext=set_byte(ciphertext,0,get_byte(ciphertext,0) # 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("damaged guard was accepted: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_operation_result_key_guard SET ciphertext=$1`, original); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("restored guard did not authenticate: %v", err)
	}
	// A fresh empty database can be initialized by only one key even if two
	// new instances race to start for the first time.
	if _, err := pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_operation_result_key_bootstrap SET state='fresh',verification_ciphertext=NULL WHERE singleton=true`); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, instance := range []*Store{store, wrong} {
		go func(instance *Store) { <-start; results <- instance.EnsureOperationResultSealerIdentity(ctx) }(instance)
	}
	close(start)
	var accepted int
	for range 2 {
		err := <-results
		if err == nil {
			accepted++
		} else if domain.CodeOf(err) != domain.CodeInvalidState {
			t.Fatal(err)
		}
	}
	if accepted != 1 {
		t.Fatalf("concurrent different keys accepted %d instances", accepted)
	}
}

func TestPostgresOperationResultMissingGuardDoesNotGuessExistingKey(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "key-guard-existing")
	if _, _, err := store.PrepareMCPConnectorOperation(ctx, fixture.operation("protected", "search"), fixture.leaseOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("missing guard with existing ciphertext guessed a key: %v", err)
	}
	if n, err := store.BackfillLegacyMCPOperationResults(ctx, 10); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("backfill proceeded with existing data and missing guard: %d %v", n, err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("missing guard was silently recreated: %d %v", count, err)
	}
}

func TestPostgresOperationResultCorruptionDoesNotStarveCleanup(t *testing.T) {
	fixture := newApprovedTaskOperationBindingFixture(t)
	store, ctx := fixture.store, context.Background()
	prepared, _, err := store.CreateOperation(ctx, fixture.operation, fixture.task.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	goodID := prepared.ID
	goodIdentity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: fixture.ownerID, TaskID: fixture.task.ID,
		OperationID: goodID, OperationKey: prepared.Key, RequestHash: prepared.RequestHash}
	const sensitive = "SYNTHETIC_RESULT_DO_NOT_LOG"
	good, err := store.encodeOperationResult(goodIdentity, sensitive)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_operations SET status='succeeded',result='',result_format=$2,
result_ciphertext=$3,result_sha256=$4,updated_at=clock_timestamp()-interval '100 days' WHERE id=$1`,
		goodID, good.Format, good.Ciphertext, good.SHA256); err != nil {
		t.Fatal(err)
	}
	// More than one whole batch of older corrupt rows must not prevent a newer
	// valid operation from eventually expiring. Each bad row has a genuine
	// identity-bound envelope with a deliberately changed authentication tag.
	var firstBadID, firstBadKey string
	var firstBadCiphertext, firstBadDigest, firstBadCorrectCiphertext []byte
	for index := 0; index < operationResultBackfillLimit+1; index++ {
		id := mustID(t, domain.NewOperationID)
		key := fmt.Sprintf("damaged-%03d", index)
		identity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: fixture.ownerID, TaskID: fixture.task.ID,
			OperationID: id, OperationKey: key, RequestHash: prepared.RequestHash}
		envelope, err := store.encodeOperationResult(identity, sensitive)
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			firstBadID, firstBadKey = id, key
			firstBadCorrectCiphertext = append([]byte(nil), envelope.Ciphertext...)
		}
		if index%2 == 0 {
			envelope.Ciphertext[len(envelope.Ciphertext)-1] ^= 1
		} else {
			envelope.SHA256[0] ^= 1
		}
		if index == 0 {
			firstBadCiphertext = append([]byte(nil), envelope.Ciphertext...)
			firstBadDigest = append([]byte(nil), envelope.SHA256...)
		}
		if _, err := store.pool.Exec(ctx, `INSERT INTO task_operations
(id,task_id,operation_key,request_hash,host_id,runtime_generation,runtime_instance_id,control_version,lease_version,runtime_lease_version,
status,result_format,result_ciphertext,result_sha256,updated_at)
SELECT $2,task_id,$3,request_hash,host_id,runtime_generation,runtime_instance_id,control_version,lease_version,runtime_lease_version,
'succeeded',$4,$5,$6,clock_timestamp()-interval '101 days' FROM task_operations WHERE id=$1`,
			goodID, id, key, envelope.Format, envelope.Ciphertext, envelope.SHA256); err != nil {
			t.Fatal(err)
		}
	}
	for _, sql := range []string{
		`UPDATE tasks SET status='completed',lease_owner='',lease_expires_at=NULL,finished_at=clock_timestamp()-interval '100 days',updated_at=clock_timestamp()-interval '100 days' WHERE id=$1`,
		`UPDATE task_events SET created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE task_steps SET status='succeeded',created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE audit_logs SET at=clock_timestamp()-interval '100 days' WHERE target=$1`,
	} {
		if _, err := store.pool.Exec(ctx, sql, fixture.task.ID); err != nil {
			t.Fatal(err)
		}
	}
	var beforeUpdated time.Time
	if err := store.pool.QueryRow(ctx, `SELECT updated_at FROM task_operations WHERE id=$1`, firstBadID).Scan(&beforeUpdated); err != nil {
		t.Fatal(err)
	}
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	if n, err := wrong.ExpireOperationResults(ctx, operationResultBackfillLimit); n != 0 || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong global key did not fail closed: expired=%d err=%v", n, err)
	}
	var wrongDeferred int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operations WHERE task_id=$1 AND result_cleanup_deferred`, fixture.task.ID).Scan(&wrongDeferred); err != nil || wrongDeferred != 0 {
		t.Fatalf("wrong global key marked results as damaged: count=%d err=%v", wrongDeferred, err)
	}
	var expired int32
	for attempt := 0; attempt < 3; attempt++ {
		n, err := store.ExpireOperationResults(ctx, operationResultBackfillLimit)
		if err != nil && (domain.CodeOf(err) != domain.CodeInvalidState || strings.Contains(err.Error(), sensitive)) {
			t.Fatalf("cleanup disclosed plaintext or returned unexpected failure: %v", err)
		}
		expired += n
	}
	if expired != 1 {
		t.Fatalf("older damaged operations starved the later valid result: expired=%d", expired)
	}
	var badCount, deferredCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE result_cleanup_deferred)
FROM task_operations WHERE task_id=$1 AND id<>$2 AND result_format='sealed_v1' AND result=''`, fixture.task.ID, goodID).
		Scan(&badCount, &deferredCount); err != nil || badCount != operationResultBackfillLimit+1 || deferredCount != badCount {
		t.Fatalf("damaged operations were not retained and deferred: count=%d deferred=%d err=%v", badCount, deferredCount, err)
	}
	var badCiphertext, badDigest []byte
	var badPlain, badFormat string
	var afterUpdated time.Time
	if err := store.pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256,updated_at FROM task_operations WHERE id=$1`, firstBadID).
		Scan(&badPlain, &badFormat, &badCiphertext, &badDigest, &afterUpdated); err != nil || badPlain != "" || badFormat != "sealed_v1" ||
		!bytes.Equal(badCiphertext, firstBadCiphertext) || !bytes.Equal(badDigest, firstBadDigest) || !beforeUpdated.Equal(afterUpdated) {
		t.Fatalf("cleanup changed the damaged encrypted evidence: %v", err)
	}
	var goodFormat string
	if err := store.pool.QueryRow(ctx, `SELECT result_format FROM task_operations WHERE id=$1`, goodID).Scan(&goodFormat); err != nil || goodFormat != operationResultFormatExpiredV1 {
		t.Fatalf("valid operation did not retain an expired proof: %s %v", goodFormat, err)
	}
	// An operator can repair the exact ciphertext and clear only that row's
	// marker atomically; the next cleanup must authenticate and expire it.
	if _, err := store.pool.Exec(ctx, `UPDATE task_operations SET result_ciphertext=$2,result_cleanup_deferred=false WHERE id=$1`,
		firstBadID, firstBadCorrectCiphertext); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ExpireOperationResults(ctx, operationResultBackfillLimit); n != 1 || err != nil {
		t.Fatalf("repaired operation did not re-enter cleanup: expired=%d err=%v", n, err)
	}
	var proof operationResultEnvelope
	if err := store.pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256 FROM task_operations WHERE id=$1`, firstBadID).
		Scan(&proof.Legacy, &proof.Format, &proof.Ciphertext, &proof.SHA256); err != nil {
		t.Fatal(err)
	}
	repairedIdentity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: fixture.ownerID, TaskID: fixture.task.ID,
		OperationID: firstBadID, OperationKey: firstBadKey, RequestHash: prepared.RequestHash}
	if digest, err := store.operationResultReceiptSHA256(repairedIdentity, proof); err != nil || !bytes.Equal(digest, firstBadDigest) {
		t.Fatalf("repaired operation did not preserve its authenticated digest: %v", err)
	}
}

func TestPostgresOperationResultCleanupDatabaseErrorsAreNotDeferred(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE task_agent_checkpoints CASCADE`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExpireOperationResults(ctx, 1); err == nil || domain.CodeOf(err) == domain.CodeInvalidState {
		t.Fatalf("database failure was hidden as a deferred corrupt row: %v", err)
	}
}
