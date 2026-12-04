package postgres

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func storeTaskValidationReplayTestMCPResult(ctx context.Context, store *Store, operationID, plaintext string) error {
	identity := operationResultIdentity{Kind: operationResultKindMCP, OperationID: operationID}
	if err := store.pool.QueryRow(ctx, `SELECT task_id,owner_id,operation_key,request_hash
FROM task_mcp_connector_operations WHERE id=$1`, operationID).
		Scan(&identity.TaskID, &identity.OwnerID, &identity.OperationKey, &identity.RequestHash); err != nil {
		return err
	}
	envelope, err := store.encodeOperationResult(identity, plaintext)
	if err != nil {
		return err
	}
	_, err = store.pool.Exec(ctx, `UPDATE task_mcp_connector_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1`,
		operationID, envelope.Format, envelope.Ciphertext, envelope.SHA256)
	return err
}

func TestPostgresTaskValidationReplayProjectsCurrentIssueBaseline(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	workspaceValue := createTestWorkspace(t, ctx, store, owner.ID, "issue-baseline-replay")
	fixture := newMCPConnectorOperationFixtureWithWorkspace(t, ctx, store, owner.ID, "issue-baseline-replay", &workspaceValue)
	inputDigest := setTaskGitHubBaselineInputDigest(t, ctx, pool, fixture.running.ID, workspaceValue.ID)
	loaded, err := store.GetTask(ctx, fixture.running.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.running = loaded.Task

	if _, err := pool.Exec(ctx, `UPDATE mcp_connectors SET endpoint_url='https://api.githubcopilot.com/mcp/' WHERE id=$1`, fixture.connectorID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO mcp_github_repository_scopes(connector_id,repository) VALUES ($1,'acme/demo')`, fixture.connectorID); err != nil {
		t.Fatal(err)
	}
	schema := []byte(`[{"name":"issue_read"},{"name":"get_commit"},{"name":"get_repository_tree"},{"name":"get_file_contents"}]`)
	schemaSHA := sha256.Sum256(schema)
	grant, err := store.SetTaskMCPConnectorToolSchema(ctx, owner.ID, fixture.running.ID, fixture.connectorID, 1, schema, schemaSHA[:])
	if err != nil {
		t.Fatal(err)
	}
	commitSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rootTreeSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	emptyBlob := sha1.Sum([]byte("blob 0\x00"))
	outputs := []struct {
		kind, path, remote, key string
		structured              any
	}{
		{kind: app.TaskGitHubIssueBaselineReadIssue, remote: "issue_read", key: "review-baseline-issue",
			structured: map[string]any{"number": int64(42), "html_url": "https://github.com/acme/demo/issues/42"}},
		{kind: app.TaskGitHubIssueBaselineReadCommit, remote: "get_commit", key: "review-baseline-commit",
			structured: map[string]any{"sha": commitSHA, "tree": map[string]any{"sha": rootTreeSHA}}},
		{kind: app.TaskGitHubIssueBaselineReadTree, remote: "get_repository_tree", key: "review-baseline-tree",
			structured: map[string]any{"sha": rootTreeSHA, "tree_sha": rootTreeSHA, "truncated": false,
				"tree": []any{map[string]any{"path": "README.md", "mode": "100644", "type": "blob",
					"sha": hex.EncodeToString(emptyBlob[:]), "size": 0}}}},
		{kind: app.TaskGitHubIssueBaselineReadSource, path: "README.md", remote: "get_file_contents", key: "review-baseline-source",
			structured: map[string]any{"path": "README.md", "sha": hex.EncodeToString(emptyBlob[:]), "size": 0, "content": "", "encoding": "base64"}},
	}
	operations := make([]app.TaskGitHubIssueBaselineOperation, 0, len(outputs))
	for _, item := range outputs {
		toolName := githubBaselineMCPToolName(fixture.connectorID, item.remote)
		operation := fixture.operation(item.key, toolName)
		prepared, replayed, err := store.PrepareMCPConnectorOperation(ctx, operation, fixture.leaseOwner)
		if err != nil || replayed {
			t.Fatalf("prepare %s MCP read: replay=%t err=%v", item.kind, replayed, err)
		}
		dispatched, err := store.MarkMCPConnectorOperationDispatched(ctx, prepared, fixture.leaseOwner)
		if err != nil {
			t.Fatalf("dispatch %s MCP read: %v", item.kind, err)
		}
		structured, err := json.Marshal(item.structured)
		if err != nil {
			t.Fatal(err)
		}
		result, err := json.Marshal(map[string]any{"is_error": false, "structured_content": structured, "text": []string{}})
		if err != nil {
			t.Fatal(err)
		}
		completed, err := store.CompleteMCPConnectorOperation(ctx, dispatched, fixture.leaseOwner, task.OperationSucceeded, string(result))
		if err != nil {
			t.Fatalf("complete %s MCP read: %v", item.kind, err)
		}
		resultSHA := sha256.Sum256([]byte(completed.Result))
		operations = append(operations, app.TaskGitHubIssueBaselineOperation{
			Kind: item.kind, Path: item.path, OperationID: completed.ID, CallID: completed.CallID,
			ToolName: completed.ToolName, RequestSHA256: completed.RequestHash,
			ApprovalID: completed.ApprovalID, ApprovalVersion: completed.ApprovalVersion,
			ApprovalRequestSHA256: completed.ApprovalRequestHash, ResultSHA256: resultSHA[:], Result: []byte(completed.Result),
		})
	}
	evidence := taskGitHubBaselineEvidence(t, fixture.running, workspaceValue, fixture.bindingVersion, grant, inputDigest,
		commitSHA, rootTreeSHA, operations)
	if stored, replayed, err := store.RecordTaskGitHubIssueBaseline(ctx, evidence); err != nil || replayed || !stored.Current {
		t.Fatalf("record B01 baseline: replay=%t current=%t err=%v", replayed, stored.Current, err)
	}

	// Advance the candidate checkpoint after B01 pinned the immutable input.
	// The B01 receipt remains current as long as its original input is unchanged.
	appendGitHubBaselineWorkspaceRevision(t, ctx, pool, workspaceValue.ID, fixture.running.ID, evidence.CheckpointRevision)
	if err := store.RecordHostReplicaHeartbeat(ctx, fixture.hostID, fixture.hostGeneration); err != nil {
		t.Fatalf("record fresh Host Runtime heartbeat for Task completion: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE workspace_bindings SET desired_revision=$3,applied_revision=$3
WHERE host_id=$1 AND workspace_id=$2`, fixture.hostID, workspaceValue.ID, evidence.CheckpointRevision+1); err != nil {
		t.Fatalf("apply candidate revision to test Host binding: %v", err)
	}

	plan := task.Plan{TaskRevision: *fixture.running.CurrentRevision, Revision: 1, Goal: "Fix the reported issue",
		Scope: "the selected repository", VerificationMethod: "run the declared check", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{ChangedFiles: []string{"README.md"}, Risks: []string{"regression"}, Alternatives: []string{"revert"}},
		Steps: []task.PlanStep{{ID: "implement", Title: "Implement the fix", Status: task.PlanStepPending,
			CompletionCriteria: []string{"the issue is fixed"}, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable}}}
	if err := plan.Validate(); err != nil {
		t.Fatalf("validate test plan: %v", err)
	}
	planPayload, err := json.Marshal(appTaskPlanEvent{TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision, Plan: plan})
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.GetTask(ctx, fixture.running.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	planSequence := current.Task.EventSequence + 1
	if _, err := pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload) VALUES($1,$2,'task.plan',$3::jsonb)`,
		fixture.running.ID, planSequence, planPayload); err != nil {
		t.Fatalf("persist review plan fixture: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET event_seq=$2 WHERE id=$1`, fixture.running.ID, planSequence); err != nil {
		t.Fatalf("advance Task event cursor for plan fixture: %v", err)
	}
	current, err = store.GetTask(ctx, fixture.running.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	stepID := mustID(t, domain.NewStepID)
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.Task.ID, LeaseOwner: current.Task.Lease.Owner, LeaseVersion: current.Task.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: stepID, Result: "The requested issue was reviewed.", Usage: current.Task.Usage,
		Steps: []task.Step{{ID: stepID, TaskID: current.Task.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded}},
		Event: task.Event{TaskID: current.Task.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	}); err != nil {
		t.Fatalf("complete Task for Review Replay: %v", err)
	}
	claims, err := store.ClaimTaskValidationReviews(ctx, "issue-baseline-replay-reviewer", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		var taskState, result string
		var currentRevision, desiredRevision, eventSeq int64
		var reviewCount int
		_ = pool.QueryRow(ctx, `SELECT status,result,current_revision,desired_revision,event_seq FROM tasks WHERE id=$1`, fixture.running.ID).
			Scan(&taskState, &result, &currentRevision, &desiredRevision, &eventSeq)
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM task_validation_reviews WHERE task_id=$1`, fixture.running.ID).Scan(&reviewCount)
		t.Fatalf("claim completed Task review: claims=%d err=%v status=%q revision=%d/%d event_seq=%d result=%q review_count=%d",
			len(claims), err, taskState, currentRevision, desiredRevision, eventSeq, result, reviewCount)
	}
	claim := claims[0]

	read := func() *app.TaskValidationReplayEvidence {
		t.Helper()
		replay, err := store.ReadTaskValidationReplayEvidence(ctx, claim)
		if err != nil {
			t.Fatalf("read Task validation replay: %v", err)
		}
		if replay == nil {
			t.Fatal("read Task validation replay returned nil for a fix plan")
		}
		return replay
	}
	assertPending := func(replay *app.TaskValidationReplayEvidence, wantStoreCurrent bool) {
		t.Helper()
		baseline := replay.IssueBaseline
		if baseline == nil || baseline.State != app.TaskValidationIssueBaselineReplayIncomplete ||
			baseline.StoreCurrent != wantStoreCurrent || baseline.SourceContentVerified || replay.State != app.TaskValidationReplayPending {
			t.Fatalf("Issue baseline projection=%+v H07 state=%q; want incomplete, store_current=%t, source unverified, H07 pending",
				baseline, replay.State, wantStoreCurrent)
		}
	}
	initial := read()
	assertPending(initial, true)
	baseline := initial.IssueBaseline
	if baseline.ReceiptCount != 1 || baseline.IssueURL != evidence.IssueURL || baseline.IssueNumber != evidence.IssueNumber ||
		baseline.Repository != evidence.Repository || baseline.CommitSHA != evidence.CommitSHA || baseline.RootTreeSHA != evidence.RootTreeSHA ||
		baseline.ReceiptSHA256 != hex.EncodeToString(evidence.ReceiptSHA256) || baseline.WorkspaceID != evidence.WorkspaceID ||
		baseline.InputRevision != evidence.InputRevision || baseline.CheckpointRevision != evidence.CheckpointRevision ||
		baseline.InputManifestSHA256 != hex.EncodeToString(evidence.WorkspaceInputSHA256) {
		t.Fatalf("Review Replay omitted exact B01 source/input identity: %+v", baseline)
	}

	for name, mutate := range map[string]func(){
		"Task auth version": func() {
			if _, err := pool.Exec(ctx, `UPDATE tasks SET auth_version=auth_version+1 WHERE id=$1`, fixture.running.ID); err != nil {
				t.Fatal(err)
			}
		},
		"Task input manifest": func() {
			if _, err := pool.Exec(ctx, `UPDATE tasks SET context_digest=$2 WHERE id=$1`, fixture.running.ID, hashBytes("changed input")); err != nil {
				t.Fatal(err)
			}
		},
		"connector schema": func() {
			if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_grants SET tool_schema_sha256=$3 WHERE task_id=$1 AND connector_id=$2`,
				fixture.running.ID, fixture.connectorID, hashBytes("changed schema")); err != nil {
				t.Fatal(err)
			}
		},
		"revoked grant": func() {
			if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_grants SET revoked_at=clock_timestamp() WHERE task_id=$1 AND connector_id=$2`,
				fixture.running.ID, fixture.connectorID); err != nil {
				t.Fatal(err)
			}
		},
		"approved source result": func() {
			if err := storeTaskValidationReplayTestMCPResult(ctx, store, operations[2].OperationID, string(operations[2].Result)+" changed"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			mutate()
			assertPending(read(), false)
			if _, err := pool.Exec(ctx, `UPDATE tasks SET auth_version=$2,context_digest=$3 WHERE id=$1`,
				fixture.running.ID, evidence.TaskAuthorizationVersion, inputDigest); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_grants SET tool_schema_sha256=$3,revoked_at=NULL WHERE task_id=$1 AND connector_id=$2`,
				fixture.running.ID, fixture.connectorID, schemaSHA[:]); err != nil {
				t.Fatal(err)
			}
			if err := storeTaskValidationReplayTestMCPResult(ctx, store, operations[2].OperationID, string(operations[2].Result)); err != nil {
				t.Fatal(err)
			}
		})
	}

	duplicateReceipt := duplicateGitHubBaselineReceiptForTest(t, evidence.Receipt)
	duplicateDigest, err := app.GitHubIssueBaselineReceiptDigest(duplicateReceipt)
	if err != nil {
		t.Fatal(err)
	}
	var baselineID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM task_github_issue_baselines WHERE task_id=$1 AND task_revision=$2 AND receipt_sha256=$3`,
		fixture.running.ID, evidence.TaskRevision, evidence.ReceiptSHA256).Scan(&baselineID); err != nil {
		t.Fatal(err)
	}
	var duplicateID int64
	if err := pool.QueryRow(ctx, `INSERT INTO task_github_issue_baselines
(task_id,owner_id,initiator_id,conversation_id,task_revision,task_authorization_version,connector_id,connector_owner_id,
 project_id,project_grant_version,connector_revision,credential_version,grant_version,tool_schema_sha256,repository,issue_number,
 issue_url,commit_sha,root_tree_sha,workspace_id,workspace_owner_id,workspace_project_resource_version,binding_version,
 input_revision,checkpoint_revision,workspace_input_sha256,workspace_copy_revision,workspace_copy_sha256,
 workspace_copy_observed,matches_source_content,receipt,receipt_sha256)
SELECT task_id,owner_id,initiator_id,conversation_id,task_revision,task_authorization_version,connector_id,connector_owner_id,
 project_id,project_grant_version,connector_revision,credential_version,grant_version,tool_schema_sha256,repository,issue_number,
 issue_url,commit_sha,root_tree_sha,workspace_id,workspace_owner_id,workspace_project_resource_version,binding_version,
 input_revision,checkpoint_revision,workspace_input_sha256,workspace_copy_revision,workspace_copy_sha256,
 workspace_copy_observed,matches_source_content,$2::jsonb,$3
FROM task_github_issue_baselines WHERE id=$1 RETURNING id`, baselineID, string(duplicateReceipt), duplicateDigest).Scan(&duplicateID); err != nil {
		t.Fatalf("insert second complete Issue baseline receipt: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_github_issue_baseline_operations
(baseline_id,ordinal,operation_kind,source_path,operation_id,call_id,tool_name,request_sha256,approval_id,approval_version,
 approval_request_sha256,result_sha256)
SELECT $2,ordinal,operation_kind,source_path,operation_id,call_id,tool_name,request_sha256,approval_id,approval_version,
 approval_request_sha256,result_sha256 FROM task_github_issue_baseline_operations WHERE baseline_id=$1`, baselineID, duplicateID); err != nil {
		t.Fatalf("copy second receipt's approved operation evidence: %v", err)
	}
	if got := read(); got.IssueBaseline == nil || got.IssueBaseline.State != app.TaskValidationIssueBaselineReplayIncomplete ||
		got.IssueBaseline.StoreCurrent || got.IssueBaseline.ReceiptCount != 2 || got.State != app.TaskValidationReplayPending {
		t.Fatalf("multiple Issue receipts = %+v H07=%q; want incomplete, no current selection, and pending H07", got.IssueBaseline, got.State)
	}
	currentBaseline, err := store.ReadCurrentTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, evidence.TaskRevision)
	if err != nil || currentBaseline.Current {
		t.Fatalf("unique current baseline reader selected among duplicates: current=%t err=%v; want no selection", currentBaseline.Current, err)
	}
}

func duplicateGitHubBaselineReceiptForTest(t *testing.T, raw []byte) []byte {
	t.Helper()
	var receipt map[string]any
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	workspaceCopy, ok := receipt["workspace_copy"].(map[string]any)
	if !ok {
		t.Fatal("baseline receipt is missing workspace_copy")
	}
	workspaceCopy["comparison_reason"] = "ambiguous_second_receipt"
	receipt["receipt_sha256"] = ""
	withoutDigest, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := app.GitHubIssueBaselineReceiptDigest(withoutDigest)
	if err != nil {
		t.Fatal(err)
	}
	receipt["receipt_sha256"] = hex.EncodeToString(digest)
	updated, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}
