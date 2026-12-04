package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestTaskStepDetailLegacyReceiptPreservesIdentityWithoutUnverifiedDigest(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	const operationID = "o1234567"
	const result = `{"text":["legacy source result"]}`
	key := app.AgentOperationKey(f.call.CallID)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_mcp_connector_operations
(id,task_id,owner_id,connector_id,builtin_service,connector_revision,credential_version,grant_version,lease_version,
 operation_key,tool_name,request_hash,status,result,task_revision,call_id)
VALUES ($1,$2,$3,NULL,'searxng-v2.10.0',1,0,1,1,$4,$5,$6,'succeeded',$7,$8,$9)`,
		operationID, f.fence.TaskID, f.fence.OwnerID, key, f.call.Name, f.request[:], result, f.fence.TaskRevision, f.call.CallID); err != nil {
		t.Fatal(err)
	}
	detail, err := f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
	if err != nil || detail.DetailState != "available" || detail.Input == nil || *detail.Input != "private request" ||
		detail.Result == nil || *detail.Result != "private result" || detail.ToolEvidence == nil ||
		detail.ToolEvidence.Receipt == nil || detail.ToolEvidence.Receipt.Source != "mcp" ||
		detail.ToolEvidence.Receipt.OperationID != operationID || detail.ToolEvidence.Receipt.ResultSHA256 != "" {
		t.Fatalf("legacy receipt should retain authorized body and operation identity without a checksum: state=%s err=%v", detail.DetailState, err)
	}

	identity := operationResultIdentity{Kind: operationResultKindMCP, OwnerID: f.fence.OwnerID, TaskID: f.fence.TaskID,
		OperationID: operationID, OperationKey: key, RequestHash: f.request[:]}
	sealed, err := f.store.encodeOperationResult(identity, result)
	if err != nil {
		t.Fatal(err)
	}
	setEnvelope := func(envelope operationResultEnvelope) {
		t.Helper()
		if _, err := f.store.pool.Exec(ctx, `UPDATE task_mcp_connector_operations SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4
WHERE id=$1`, operationID, envelope.Format, envelope.Ciphertext, envelope.SHA256); err != nil {
			t.Fatal(err)
		}
	}
	checkAuthenticated := func() {
		t.Helper()
		value, err := f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
		digest := sha256.Sum256([]byte(result))
		if err != nil || value.Result == nil || *value.Result != "private result" || value.ToolEvidence == nil ||
			value.ToolEvidence.Receipt == nil || value.ToolEvidence.Receipt.ResultSHA256 != hex.EncodeToString(digest[:]) {
			t.Fatalf("authenticated receipt checksum is unavailable: state=%s err=%v", value.DetailState, err)
		}
	}
	checkCorrupt := func() {
		t.Helper()
		if _, err := f.store.pool.Exec(ctx, `UPDATE task_mcp_connector_operations
SET result_ciphertext=set_byte(result_ciphertext,0,get_byte(result_ciphertext,0) # 1) WHERE id=$1`, operationID); err != nil {
			t.Fatal(err)
		}
		value, err := f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
		if domain.CodeOf(err) != domain.CodeInvalidState || value.Input != nil || value.Result != nil || value.ToolEvidence != nil {
			t.Fatalf("corrupt authenticated receipt did not fail closed: state=%s err=%v", value.DetailState, err)
		}
	}

	setEnvelope(sealed)
	checkAuthenticated()
	checkCorrupt()
	expired, err := f.store.expireOperationResult(identity, sealed)
	if err != nil {
		t.Fatal(err)
	}
	setEnvelope(expired)
	checkAuthenticated()
	checkCorrupt()

	setEnvelope(sealed)
	sealer := f.store.operationResultSealer.Swap(nil)
	defer f.store.operationResultSealer.Store(sealer)
	value, err := f.service.GetStepDetail(ctx, f.principal, f.fence.TaskID, f.stepID)
	if domain.CodeOf(err) != domain.CodeInvalidState || value.Result != nil || value.ToolEvidence != nil {
		t.Fatalf("missing operation sealer did not fail closed: state=%s err=%v", value.DetailState, err)
	}
}
