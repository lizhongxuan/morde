package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type retentionFixture struct {
	store     *Store
	service   *app.TaskService
	sealer    *app.Sealer
	principal identity.Principal
	fence     app.ModelTaskFence
	stepID    string
	call      app.ModelToolCall
	request   [sha256.Size]byte
}

func newRetentionFixture(t *testing.T) retentionFixture {
	t.Helper()
	f, _, _, fence, _ := revisionGatewayFixture(t)
	ctx := context.Background()
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	duration := int64(235)
	call := app.ModelToolCall{CallID: "retention-real-call", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	ref := &app.TaskToolModelReference{LedgerCallID: "retention-model-call", ResponseSHA256: strings.Repeat("a", 64), TaskRevision: fence.TaskRevision}
	stepID, request := commitToolEvidenceReadFixture(t, f.store, sealer, fence, call,
		app.TaskStepDetailDocument{Object: "private source", Input: "private request", Result: "private result", ModelReference: ref,
			Execution: &app.TaskStepExecution{DurationMS: &duration}})
	auditor, err := app.NewAuditService(f.store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(f.store, f.store, f.store, auditor, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 2, LoginWindow: time.Minute,
	}, credentialDefaultHostNoop{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewTaskService(f.store, credentials, k4FixtureModelCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, hostMemberRevocationCreateSession(t, f.store, fence.OwnerID))
	if err != nil {
		t.Fatal(err)
	}
	queries := []string{
		`UPDATE tasks SET status='cancelled',finished_at=clock_timestamp()-interval '100 days',updated_at=clock_timestamp()-interval '100 days',lease_owner='',lease_expires_at=NULL WHERE id=$1`,
		`UPDATE task_steps SET created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE task_step_details SET created_at=clock_timestamp()-interval '100 days',updated_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE task_events SET created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE task_agent_checkpoints SET created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
		`UPDATE task_agent_instances SET state='stopped',stop_receipt=decode('01','hex'),stop_receipt_digest=decode(repeat('00',32),'hex'),stopped_at=clock_timestamp()-interval '100 days',updated_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`,
	}
	for _, query := range queries {
		if _, err := f.store.pool.Exec(ctx, query, fence.TaskID); err != nil {
			t.Fatal(err)
		}
	}
	return retentionFixture{store: f.store, service: service, sealer: sealer, principal: principal,
		fence: fence, stepID: stepID, call: call, request: request}
}

func TestTaskStepExpiredDetailPreservesAuthorizedEvidence(t *testing.T) {
	fixture, _, _, fence, _ := revisionGatewayFixture(t)
	ctx := context.Background()
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	duration := int64(235)
	call := app.ModelToolCall{CallID: "retention-evidence-call", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	stepID, _ := commitToolEvidenceReadFixture(t, fixture.store, sealer, fence, call,
		app.TaskStepDetailDocument{Object: "private source", Input: "private request", Result: "private result",
			Execution: &app.TaskStepExecution{DurationMS: &duration}})
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_steps SET detail_state='expired' WHERE task_id=$1 AND id=$2`, fence.TaskID, stepID); err != nil {
		t.Fatal(err)
	}
	audit, err := app.NewAuditService(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(fixture.store, fixture.store, fixture.store, audit, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 2, LoginWindow: time.Minute,
	}, credentialDefaultHostNoop{})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(fixture.store, credentials, k4FixtureModelCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, hostMemberRevocationCreateSession(t, fixture.store, fence.OwnerID))
	if err != nil {
		t.Fatal(err)
	}
	detail, err := tasks.GetStepDetail(ctx, principal, fence.TaskID, stepID)
	if err != nil || detail.DetailState != "expired" || detail.Input != nil || detail.Result != nil ||
		detail.ToolEvidence == nil || detail.ToolEvidence.CallID != call.CallID || detail.Execution == nil ||
		detail.Execution.DurationMS == nil || *detail.Execution.DurationMS != duration {
		t.Fatalf("expired detail must omit body but preserve authorized duration and call evidence: state=%s err=%v", detail.DetailState, err)
	}
}

func TestTaskStepDetailRetentionReplacesOnlyBody(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	const receipt = `{"text":["synthetic receipt"]}`
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_mcp_connector_operations
(id,task_id,owner_id,connector_id,builtin_service,connector_revision,credential_version,grant_version,lease_version,
 operation_key,tool_name,request_hash,status,result,task_revision,call_id,created_at,updated_at)
VALUES ('o1234567',$1,$2,NULL,'searxng-v2.10.0',1,0,1,1,$3,$4,$5,'succeeded',$6,$7,$8,
clock_timestamp()-interval '100 days',clock_timestamp()-interval '100 days')`, f.fence.TaskID, f.fence.OwnerID,
		app.AgentOperationKey(f.call.CallID), f.call.Name, f.request[:], receipt, f.fence.TaskRevision, f.call.CallID); err != nil {
		t.Fatal(err)
	}
	envelope, err := f.store.encodeOperationResult(operationResultIdentity{Kind: operationResultKindMCP,
		OwnerID: f.fence.OwnerID, TaskID: f.fence.TaskID, OperationID: "o1234567",
		OperationKey: app.AgentOperationKey(f.call.CallID), RequestHash: f.request[:]}, receipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_mcp_connector_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1`,
		"o1234567", envelope.Format, envelope.Ciphertext, envelope.SHA256); err != nil {
		t.Fatal(err)
	}
	var before []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT payload_sha256 FROM task_step_details WHERE task_id=$1 AND step_id=$2`,
		f.fence.TaskID, f.stepID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	cleaned, err := f.service.CleanupExpiredTaskStepDetails(ctx, 10)
	if err != nil || cleaned.Expired != 1 || cleaned.Skipped != 0 {
		t.Fatalf("expire old unreferenced detail: result=%+v err=%v", cleaned, err)
	}
	var state string
	var ciphertext, after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT st.detail_state,d.payload_ciphertext,d.payload_sha256 FROM task_steps st
JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id WHERE st.task_id=$1 AND st.id=$2`,
		f.fence.TaskID, f.stepID).Scan(&state, &ciphertext, &after); err != nil {
		t.Fatal(err)
	}
	plain, err := f.sealer.OpenWithAAD(ciphertext, aadForTaskStepDetail(f.fence.OwnerID, f.fence.TaskID, f.stepID, f.fence.TaskRevision))
	if err != nil {
		t.Fatal(err)
	}
	var retained app.TaskStepDetailDocument
	if err := json.Unmarshal(plain, &retained); err != nil {
		t.Fatal(err)
	}
	if state != "expired" || retained.Input != "" || retained.Result != "" || retained.Object != "" || retained.ContentEvidence != nil ||
		retained.OriginalDetailSHA256 != hex.EncodeToString(before) || bytes.Equal(before, after) ||
		retained.ModelReference == nil || retained.ModelReference.LedgerCallID != "retention-model-call" {
		t.Fatal("cleanup did not retain exact identity and model metadata while removing the old body")
	}
	detail, err := f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
	if err != nil || detail.DetailState != "expired" || detail.Result != nil || detail.Input != nil || detail.Execution == nil ||
		detail.Execution.DurationMS == nil || *detail.Execution.DurationMS != 235 || detail.ToolEvidence == nil ||
		detail.ToolEvidence.CallID != f.call.CallID || detail.ToolEvidence.RequestSHA256 != hex.EncodeToString(f.request[:]) ||
		detail.ToolEvidence.OriginalDetailSHA256 != hex.EncodeToString(before) || detail.ToolEvidence.ModelUsage != nil ||
		detail.ToolEvidence.Receipt == nil || detail.ToolEvidence.Receipt.OperationID != "o1234567" ||
		detail.ToolEvidence.Receipt.ResultSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(receipt))) {
		t.Fatalf("expired detail lost authorized receipt metadata: state=%s err=%v", detail.DetailState, err)
	}
}

func TestTaskStepDetailRetentionSkipsUnreadableLegacy(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	var before []byte
	if err := f.store.pool.QueryRow(ctx, `UPDATE task_step_details SET payload_ciphertext=decode(repeat('ff',29),'hex')
WHERE task_id=$1 AND step_id=$2 RETURNING payload_ciphertext`, f.fence.TaskID, f.stepID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	cleaned, err := f.service.CleanupExpiredTaskStepDetails(ctx, 10)
	if err != nil || cleaned.Expired != 0 || cleaned.Skipped != 1 {
		t.Fatalf("invalid legacy ciphertext was not skipped: result=%+v err=%v", cleaned, err)
	}
	var state string
	var after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT st.detail_state,d.payload_ciphertext FROM task_steps st
JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id WHERE st.task_id=$1 AND st.id=$2`,
		f.fence.TaskID, f.stepID).Scan(&state, &after); err != nil || state != "available" || !bytes.Equal(before, after) {
		t.Fatalf("unreadable legacy body changed: state=%s err=%v", state, err)
	}
}

func TestTaskStepDetailRetentionPinsRecentUnknownAndReferenced(t *testing.T) {
	for _, condition := range []string{"recent_read", "unknown", "pending_review", "pending_stop", "validation_reference", "plan_binding", "recent_activity"} {
		t.Run(condition, func(t *testing.T) {
			f := newRetentionFixture(t)
			ctx := context.Background()
			var err error
			switch condition {
			case "recent_read":
				_, err = f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
			case "unknown":
				_, err = f.store.pool.Exec(ctx, `UPDATE task_steps SET status='unknown' WHERE task_id=$1 AND id=$2`, f.fence.TaskID, f.stepID)
			case "pending_review":
				var sequence int64
				err = f.store.pool.QueryRow(ctx, `SELECT sequence FROM task_events WHERE task_id=$1 ORDER BY sequence DESC LIMIT 1`, f.fence.TaskID).Scan(&sequence)
				if err == nil {
					_, err = f.store.pool.Exec(ctx, `UPDATE task_events SET task_revision=$3 WHERE task_id=$1 AND sequence=$2`,
						f.fence.TaskID, sequence, f.fence.TaskRevision)
				}
				if err == nil {
					_, err = f.store.pool.Exec(ctx, `INSERT INTO task_validation_reviews
(task_id,owner_id,task_revision,result_event_sequence,result_sha256,state,created_at,updated_at)
VALUES ($1,$2,$3,$4,decode(repeat('ab',32),'hex'),'pending',clock_timestamp()-interval '100 days',clock_timestamp()-interval '100 days')`,
						f.fence.TaskID, f.fence.OwnerID, f.fence.TaskRevision, sequence)
				}
			case "pending_stop":
				_, err = f.store.pool.Exec(ctx, `INSERT INTO task_stop_requests
(id,task_id,action,status,safe_after,created_at,updated_at)
VALUES ('x1234567',$1,'cancel','pending',clock_timestamp()-interval '100 days',clock_timestamp()-interval '100 days',clock_timestamp()-interval '100 days')`, f.fence.TaskID)
			case "validation_reference":
				_, err = f.store.pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload,created_at)
SELECT $1,COALESCE(MAX(sequence),0)+1,'task.result','{"validation_evidence":{}}'::jsonb,clock_timestamp()-interval '100 days'
FROM task_events WHERE task_id=$1`, f.fence.TaskID)
			case "plan_binding":
				_, err = f.store.pool.Exec(ctx, `INSERT INTO task_plan_step_execution_bindings
(owner_id,task_id,task_revision,plan_revision,plan_step_id,execution_kind,execution_id,agent_session_id,call_id,tool_name,
 request_digest,authorization_version,task_step_id,result_digest,created_at)
VALUES ($1,$2,$3,1,'verify','read_tool','unrelated-operation','session-1','different-call','morde_web_read',
 $4,1,$5,$4,clock_timestamp()-interval '100 days')`, f.fence.OwnerID, f.fence.TaskID, f.fence.TaskRevision, f.request[:], f.stepID)
			case "recent_activity":
				_, err = f.store.pool.Exec(ctx, `UPDATE tasks SET updated_at=clock_timestamp()-interval '89 days' WHERE id=$1`, f.fence.TaskID)
			}
			if err != nil {
				t.Fatal(err)
			}
			cleaned, err := f.service.CleanupExpiredTaskStepDetails(ctx, 10)
			if err != nil || cleaned.Expired != 0 {
				t.Fatalf("protected detail expired: condition=%s result=%+v err=%v", condition, cleaned, err)
			}
		})
	}
}

func TestTaskStepDetailRetentionRacesAuthorizedRead(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	var detail app.TaskStepDetail
	var readErr error
	var cleaned app.TaskStepDetailRetentionResult
	var cleanErr error
	var started sync.WaitGroup
	started.Add(1)
	var done sync.WaitGroup
	done.Add(2)
	go func() {
		defer done.Done()
		started.Wait()
		detail, readErr = f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
	}()
	go func() {
		defer done.Done()
		started.Wait()
		cleaned, cleanErr = f.service.CleanupExpiredTaskStepDetails(ctx, 10)
	}()
	started.Done()
	done.Wait()
	if readErr != nil || cleanErr != nil {
		t.Fatalf("concurrent detail read/cleanup: read=%v cleanup=%v", readErr, cleanErr)
	}
	switch detail.DetailState {
	case "available":
		if cleaned.Expired != 0 || detail.Input == nil || *detail.Input != "private request" {
			t.Fatal("a successful body read did not prevent concurrent cleanup")
		}
	case "expired":
		if cleaned.Expired != 1 || detail.Input != nil || detail.ToolEvidence == nil {
			t.Fatal("cleanup won but the read returned the old body or lost evidence")
		}
	default:
		t.Fatalf("unexpected concurrent detail state %s", detail.DetailState)
	}
}

func TestTaskStepDetailRetentionCleanupWinsReadRace(t *testing.T) {
	f := newRetentionFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	cleanDone := make(chan error, 1)
	go func() {
		result, err := f.store.ExpireTaskStepDetails(ctx, 10, func(record app.TaskStepDetailRecord) (app.TaskStepDetailRetentionPayload, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return app.TaskStepDetailRetentionPayload{}, ctx.Err()
			}
			duration := int64(235)
			plain, err := json.Marshal(app.TaskStepDetailDocument{OriginalDetailSHA256: hex.EncodeToString(record.SHA256),
				Execution: &app.TaskStepExecution{DurationMS: &duration}})
			if err != nil {
				return app.TaskStepDetailRetentionPayload{}, err
			}
			ciphertext, err := f.sealer.SealWithAAD(plain, aadForTaskStepDetail(record.OwnerID, record.TaskID, record.StepID, record.TaskRevision))
			digest := sha256.Sum256(plain)
			return app.TaskStepDetailRetentionPayload{Ciphertext: ciphertext, SHA256: digest[:], SizeBytes: int32(len(plain))}, err
		})
		if err == nil && result.Expired != 1 {
			err = fmt.Errorf("cleanup did not expire one record: %+v", result)
		}
		cleanDone <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("cleanup did not take its task lock")
	}
	readDone := make(chan struct {
		detail app.TaskStepDetail
		err    error
	}, 1)
	go func() {
		detail, err := f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
		readDone <- struct {
			detail app.TaskStepDetail
			err    error
		}{detail, err}
	}()
	select {
	case result := <-readDone:
		close(release)
		t.Fatalf("read returned before the cleanup lock was released: state=%s err=%v", result.detail.DetailState, result.err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-cleanDone; err != nil {
		t.Fatal(err)
	}
	result := <-readDone
	if result.err != nil || result.detail.DetailState != "expired" || result.detail.Input != nil ||
		result.detail.ToolEvidence == nil || result.detail.Execution == nil || result.detail.Execution.DurationMS == nil ||
		*result.detail.Execution.DurationMS != 235 {
		t.Fatalf("read disclosed stale body after cleanup: state=%s err=%v", result.detail.DetailState, result.err)
	}
}

func TestTaskStepDetailRetentionRollsBackBothWrites(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	var before []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT payload_ciphertext FROM task_step_details WHERE task_id=$1 AND step_id=$2`,
		f.fence.TaskID, f.stepID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `CREATE FUNCTION test_reject_detail_expiry() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.detail_state='expired' THEN RAISE EXCEPTION 'test rollback'; END IF; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `CREATE TRIGGER test_reject_detail_expiry BEFORE UPDATE OF detail_state ON task_steps
FOR EACH ROW EXECUTE FUNCTION test_reject_detail_expiry()`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.CleanupExpiredTaskStepDetails(ctx, 10); err == nil {
		t.Fatal("cleanup unexpectedly committed despite injected state-write failure")
	}
	var state string
	var after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT st.detail_state,d.payload_ciphertext FROM task_steps st
JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id WHERE st.task_id=$1 AND st.id=$2`,
		f.fence.TaskID, f.stepID).Scan(&state, &after); err != nil || state != "available" || !bytes.Equal(before, after) {
		t.Fatalf("failed cleanup did not roll back both writes: state=%s err=%v", state, err)
	}
}

func TestTaskStepDetailRetentionReconciledCallDoesNotRestoreBody(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	if cleaned, err := f.service.CleanupExpiredTaskStepDetails(ctx, 10); err != nil || cleaned.Expired != 1 {
		t.Fatalf("prepare expired detail: result=%+v err=%v", cleaned, err)
	}
	var retainedDigest []byte
	var sequence int64
	if err := f.store.pool.QueryRow(ctx, `SELECT st.sequence,d.payload_sha256 FROM task_steps st
JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id WHERE st.task_id=$1 AND st.id=$2`,
		f.fence.TaskID, f.stepID).Scan(&sequence, &retainedDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_agent_instances SET state='active',stop_receipt=NULL,stop_receipt_digest=NULL,stopped_at=NULL,
lease_expires_at=clock_timestamp()+interval '30 seconds' WHERE task_id=$1 AND agent_generation=$2`, f.fence.TaskID, f.fence.AgentGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='running',finished_at=NULL,lease_owner=$2,lease_version=$3,
lease_expires_at=clock_timestamp()+interval '30 seconds' WHERE id=$1`, f.fence.TaskID, f.fence.LeaseOwner, f.fence.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	current, err := f.store.GetTask(ctx, f.fence.TaskID, f.fence.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(app.TaskStepDetailDocument{Input: "must not return", Result: "must not return"})
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := f.sealer.SealWithAAD(plain, aadForTaskStepDetail(f.fence.OwnerID, f.fence.TaskID, f.stepID, f.fence.TaskRevision))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(plain)
	event, err := json.Marshal(map[string]any{"step_id": f.stepID, "sequence": sequence, "status": "succeeded"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: f.fence.TaskID, LeaseOwner: f.fence.LeaseOwner,
		LeaseVersion: f.fence.LeaseVersion, Status: task.StatusRunning, CurrentStep: f.stepID, Usage: current.Task.Usage,
		Steps: []task.Step{{ID: f.stepID, TaskID: f.fence.TaskID, Sequence: sequence, Kind: "tool", Status: task.StepSucceeded}},
		Event: task.Event{TaskID: f.fence.TaskID, Type: "task.step", Payload: event},
		ToolCall: &app.TaskToolCallProgress{AgentSessionID: f.fence.AgentSessionID, AgentInstanceID: f.fence.AgentInstanceID,
			AgentGeneration: f.fence.AgentGeneration, AuthorizationVersion: f.fence.AuthorizationVersion, TaskRevision: f.fence.TaskRevision,
			CallKey: f.call.CallID, ToolName: f.call.Name, RequestDigest: f.request[:], Phase: "succeeded", DetailState: "available",
			DetailCiphertext: ciphertext, DetailSHA256: digest[:], DetailSizeBytes: int32(len(plain)), Reconciled: true}})
	if err != nil {
		t.Fatal(err)
	}
	var state string
	var after []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT st.detail_state,d.payload_sha256 FROM task_steps st
JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id WHERE st.task_id=$1 AND st.id=$2`,
		f.fence.TaskID, f.stepID).Scan(&state, &after); err != nil || state != "expired" || !bytes.Equal(after, retainedDigest) {
		t.Fatalf("reconciled receipt resurrected expired body: state=%s err=%v", state, err)
	}
}

func TestTaskStepDetailRetentionMigrationPreservesReadState(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	if _, err := f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err := newMigrationProvider(f.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 307); err == nil || !strings.Contains(err.Error(), "cannot remove task step detail retention") {
		t.Fatalf("migration discarded retained detail read state: %v", err)
	}
	var retained bool
	if err := f.store.pool.QueryRow(ctx, `SELECT last_read_at IS NOT NULL FROM task_step_details WHERE task_id=$1 AND step_id=$2`,
		f.fence.TaskID, f.stepID).Scan(&retained); err != nil || !retained {
		t.Fatalf("failed rollback removed detail read state: retained=%t err=%v", retained, err)
	}
}
