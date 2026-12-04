package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresBrowserMCPRetryFixtureAuthenticatedResult(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	fixture := newMCPConnectorOperationFixture(t, ctx, store, owner.ID, "browser-mcp-retry-fixture")
	source := fixture.operation("browser-source", "mcp_call")
	prepared, _, err := store.PrepareMCPConnectorOperation(ctx, source, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := store.MarkMCPConnectorOperationDispatched(ctx, prepared, fixture.leaseOwner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationFailed,
		`{"is_error":true,"structured_content":{"code":"connector_rate_limited"}}`); err != nil {
		t.Fatal(err)
	}
	intent := task.StepRetryIntent{SourceCallID: source.CallID, RetryCallID: "browser-mcp-retry-call",
		TaskRevision: *source.TaskRevision, RequestDigest: append([]byte(nil), source.RequestHash...)}
	activity := browserAcceptanceActivity{store: store}
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *task.Task, *task.StepRetryIntent)
	}{
		{name: "source call", mutate: func(_ *testing.T, _ *task.Task, value *task.StepRetryIntent) { value.SourceCallID += "-other" }},
		{name: "request digest", mutate: func(_ *testing.T, _ *task.Task, value *task.StepRetryIntent) {
			value.RequestDigest = hashBytes("other request")
		}},
		{name: "owner", mutate: func(t *testing.T, value *task.Task, _ *task.StepRetryIntent) {
			value.OwnerID = mustID(t, domain.NewUserID)
		}},
		{name: "task", mutate: func(t *testing.T, value *task.Task, _ *task.StepRetryIntent) { value.ID = mustID(t, domain.NewTaskID) }},
		{name: "source status", mutate: func(t *testing.T, _ *task.Task, _ *task.StepRetryIntent) {
			if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET status='succeeded' WHERE id=$1`, source.ID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET status='failed' WHERE id=$1`, source.ID); err != nil {
					t.Error(err)
				}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, input := fixture.running, intent
			tc.mutate(t, &current, &input)
			if err := activity.persistSyntheticMCPRetrySuccess(ctx, current, &input); err == nil {
				t.Fatal("mismatched source receipt was accepted")
			}
			var retries int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM task_mcp_connector_operations WHERE call_id=$1`, intent.RetryCallID).Scan(&retries); err != nil || retries != 0 {
				t.Fatalf("mismatched source inserted %d retry operations: %v", retries, err)
			}
		})
	}
	if err := activity.persistSyntheticMCPRetrySuccess(ctx, fixture.running, &intent); err != nil {
		t.Fatalf("persist matching retry: %v", err)
	}
	const expected = `{"is_error":false,"text":["synthetic connector result after explicit retry"]}`
	var id, ownerID, taskID, connectorID, key, callID, status, legacy, format string
	var requestHash, ciphertext, resultHash []byte
	var leaseVersion, taskRevision int64
	if err := pool.QueryRow(ctx, `SELECT id,owner_id,task_id,connector_id,operation_key,call_id,status,
result,result_format,request_hash,result_ciphertext,result_sha256,lease_version,task_revision
FROM task_mcp_connector_operations WHERE task_id=$1 AND call_id=$2`, fixture.running.ID, intent.RetryCallID).
		Scan(&id, &ownerID, &taskID, &connectorID, &key, &callID, &status, &legacy, &format,
			&requestHash, &ciphertext, &resultHash, &leaseVersion, &taskRevision); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(expected))
	if legacy != "" || format != operationResultFormatSealedV1 || len(ciphertext) == 0 ||
		bytes.Contains(ciphertext, []byte(expected)) || !bytes.Equal(resultHash, digest[:]) {
		t.Fatal("retry result was not stored as the expected encrypted envelope")
	}
	if ownerID != owner.ID || taskID != fixture.running.ID || connectorID != fixture.connectorID ||
		key != app.AgentOperationKey(intent.RetryCallID) || callID != intent.RetryCallID || status != string(task.OperationSucceeded) ||
		leaseVersion != fixture.running.Lease.Version || taskRevision != intent.TaskRevision || !bytes.Equal(requestHash, intent.RequestDigest) {
		t.Fatal("retry operation identity did not match its source and intent")
	}
	stored, err := store.GetMCPConnectorOperation(ctx, ownerID, taskID, connectorID, key)
	if err != nil || stored.ID != id || stored.Status != task.OperationSucceeded || stored.Result != expected {
		t.Fatalf("authenticated retry operation did not round-trip: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET request_hash=$2 WHERE id=$1`, id, hashBytes("tampered request")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMCPConnectorOperation(ctx, ownerID, taskID, connectorID, key); err == nil {
		t.Fatal("authenticated read accepted a changed request identity")
	}
}
