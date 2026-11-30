package postgres

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestPostgresTaskGitHubIssueBaselineAppendReplayAndRevalidate(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	workspaceValue := createTestWorkspace(t, ctx, store, owner.ID, "github-issue-baseline")
	fixture := newMCPConnectorOperationFixtureWithWorkspace(t, ctx, store, owner.ID, "github-issue-baseline", &workspaceValue)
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
		{kind: app.TaskGitHubIssueBaselineReadIssue, remote: "issue_read", key: "baseline-issue",
			structured: map[string]any{"number": int64(42), "html_url": "https://github.com/acme/demo/issues/42"}},
		{kind: app.TaskGitHubIssueBaselineReadCommit, remote: "get_commit", key: "baseline-commit",
			structured: map[string]any{"sha": commitSHA, "tree": map[string]any{"sha": rootTreeSHA}}},
		{kind: app.TaskGitHubIssueBaselineReadTree, remote: "get_repository_tree", key: "baseline-tree",
			structured: map[string]any{"sha": rootTreeSHA, "tree_sha": rootTreeSHA, "truncated": false,
				"tree": []any{map[string]any{"path": "README.md", "mode": "100644", "type": "blob",
					"sha": hex.EncodeToString(emptyBlob[:]), "size": 0}}}},
		{kind: app.TaskGitHubIssueBaselineReadSource, path: "README.md", remote: "get_file_contents", key: "baseline-source",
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
	stored, replayed, err := store.RecordTaskGitHubIssueBaseline(ctx, evidence)
	if err != nil || replayed || !stored.Current || !sameTaskGitHubIssueBaseline(stored.Evidence, evidence) {
		t.Fatalf("record baseline: replay=%t current=%t err=%v", replayed, stored.Current, err)
	}
	currentBaseline, err := store.ReadCurrentTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0)
	if err != nil || !currentBaseline.Current || !sameTaskGitHubIssueBaseline(currentBaseline.Evidence, evidence) {
		t.Fatalf("read unique current baseline: current=%t err=%v", currentBaseline.Current, err)
	}
	stored, replayed, err = store.RecordTaskGitHubIssueBaseline(ctx, evidence)
	if err != nil || !replayed || !stored.Current || !sameTaskGitHubIssueBaseline(stored.Evidence, evidence) {
		t.Fatalf("replay baseline: replay=%t current=%t err=%v", replayed, stored.Current, err)
	}
	stored, err = store.GetTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0, evidence.ReceiptSHA256)
	if err != nil || !stored.Current || !sameTaskGitHubIssueBaseline(stored.Evidence, evidence) || len(stored.Evidence.Operations) != len(operations) {
		t.Fatalf("get current baseline: current=%t operations=%d err=%v", stored.Current, len(stored.Evidence.Operations), err)
	}
	appendGitHubBaselineWorkspaceRevision(t, ctx, pool, workspaceValue.ID, fixture.running.ID, evidence.CheckpointRevision)
	stored, err = store.GetTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0, evidence.ReceiptSHA256)
	if err != nil || !stored.Current {
		t.Fatalf("baseline after Task checkpoint and Workspace revision advance: current=%t err=%v, want true", stored.Current, err)
	}
	currentBaseline, err = store.ReadCurrentTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0)
	if err != nil || !currentBaseline.Current || !sameTaskGitHubIssueBaseline(currentBaseline.Evidence, evidence) {
		t.Fatalf("read current baseline after checkpoint advance: current=%t err=%v, want original source receipt", currentBaseline.Current, err)
	}
	stored, replayed, err = store.RecordTaskGitHubIssueBaseline(ctx, evidence)
	if err != nil || !replayed || !stored.Current {
		t.Fatalf("replay baseline after checkpoint advance: replay=%t current=%t err=%v", replayed, stored.Current, err)
	}
	if _, err := store.GetTaskGitHubIssueBaseline(ctx, mustID(t, domain.NewUserID), fixture.running.ID, 0, evidence.ReceiptSHA256); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-owner baseline read = %v, want not found", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET auth_version=auth_version+1 WHERE id=$1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	stored, err = store.GetTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0, evidence.ReceiptSHA256)
	if err != nil || stored.Current {
		t.Fatalf("changed Task auth_version baseline current=%t err=%v, want false", stored.Current, err)
	}
	currentBaseline, err = store.ReadCurrentTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0)
	if err != nil || currentBaseline.Current {
		t.Fatalf("read current baseline after authorization drift: current=%t err=%v, want no selectable receipt", currentBaseline.Current, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET auth_version=$2 WHERE id=$1`, fixture.running.ID, evidence.TaskAuthorizationVersion); err != nil {
		t.Fatal(err)
	}
	changedInputDigest := sha256.Sum256([]byte("changed Task Workspace input"))
	if _, err := pool.Exec(ctx, `UPDATE tasks SET context_digest=$2 WHERE id=$1`, fixture.running.ID, changedInputDigest[:]); err != nil {
		t.Fatal(err)
	}
	stored, err = store.GetTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0, evidence.ReceiptSHA256)
	if err != nil || stored.Current {
		t.Fatalf("changed Workspace input digest baseline current=%t err=%v, want false", stored.Current, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET context_digest=$2 WHERE id=$1`, fixture.running.ID, inputDigest); err != nil {
		t.Fatal(err)
	}
	changedSchema := sha256.Sum256([]byte("changed pinned tool schema"))
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_grants SET tool_schema_sha256=$3 WHERE task_id=$1 AND connector_id=$2`,
		fixture.running.ID, fixture.connectorID, changedSchema[:]); err != nil {
		t.Fatal(err)
	}
	stored, err = store.GetTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0, evidence.ReceiptSHA256)
	if err != nil || stored.Current {
		t.Fatalf("changed connector schema baseline current=%t err=%v, want false", stored.Current, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_mcp_connector_grants SET tool_schema_sha256=$3 WHERE task_id=$1 AND connector_id=$2`,
		fixture.running.ID, fixture.connectorID, schemaSHA[:]); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	stored, err = store.GetTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0, evidence.ReceiptSHA256)
	if err != nil || stored.Current {
		t.Fatalf("stale-revision baseline current=%t err=%v, want false", stored.Current, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET current_revision=0,desired_revision=0 WHERE id=$1`, fixture.running.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevokeTaskMCPConnectorGrant(ctx, owner.ID, fixture.running.ID, fixture.connectorID, 1); err != nil {
		t.Fatal(err)
	}
	stored, err = store.GetTaskGitHubIssueBaseline(ctx, owner.ID, fixture.running.ID, 0, evidence.ReceiptSHA256)
	if err != nil || stored.Current {
		t.Fatalf("revoked-grant baseline current=%t err=%v, want false", stored.Current, err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM task_github_issue_baselines WHERE task_id=$1 AND task_revision=0`, fixture.running.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("persisted baseline count=%d err=%v, want 1", count, err)
	}
}

func setTaskGitHubBaselineInputDigest(t *testing.T, ctx context.Context, pool *pgxpool.Pool, taskID, workspaceID string) []byte {
	t.Helper()
	var inputRevision int64
	if err := pool.QueryRow(ctx, `SELECT input_revision FROM tasks WHERE id=$1`, taskID).Scan(&inputRevision); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, workspaceID, inputRevision)
	_ = tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := hex.DecodeString(digest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET context_digest=$2,workspace_checkpoint_revision=input_revision WHERE id=$1`, taskID, decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func appendGitHubBaselineWorkspaceRevision(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workspaceID, taskID string, currentRevision int64) {
	t.Helper()
	nextRevision := currentRevision + 1
	if _, err := pool.Exec(ctx, `INSERT INTO workspace_revisions (workspace_id,revision,file_count,directory_count,total_bytes)
SELECT workspace_id,$2,file_count,directory_count,total_bytes FROM workspace_revisions WHERE workspace_id=$1 AND revision=$3`, workspaceID, nextRevision, currentRevision); err != nil {
		t.Fatalf("append immutable Workspace revision: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE workspaces SET revision=$2 WHERE id=$1 AND revision=$3`, workspaceID, nextRevision, currentRevision); err != nil {
		t.Fatalf("advance Workspace revision: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1 AND workspace_checkpoint_revision=$3`, taskID, nextRevision, currentRevision); err != nil {
		t.Fatalf("advance Task Workspace checkpoint: %v", err)
	}
}

func taskGitHubBaselineEvidence(t *testing.T, current task.Task, workspaceValue workspace.Workspace, bindingVersion int64, grant app.TaskMCPConnectorGrant,
	inputDigest []byte, commitSHA, rootTreeSHA string, operations []app.TaskGitHubIssueBaselineOperation) app.TaskGitHubIssueBaselineEvidence {
	t.Helper()
	byKind := make(map[string]app.TaskGitHubIssueBaselineOperation, len(operations))
	var source app.TaskGitHubIssueBaselineOperation
	for _, operation := range operations {
		byKind[operation.Kind] = operation
		if operation.Kind == app.TaskGitHubIssueBaselineReadSource {
			source = operation
		}
	}
	readEvidence := func(operation app.TaskGitHubIssueBaselineOperation, remote string) map[string]any {
		return map[string]any{"operation_id": operation.OperationID, "call_id": operation.CallID, "tool": remote,
			"approval_id": operation.ApprovalID, "approval_version": operation.ApprovalVersion,
			"request_sha256":          hex.EncodeToString(operation.RequestSHA256),
			"approval_request_sha256": hex.EncodeToString(operation.ApprovalRequestSHA256),
			"result_sha256":           hex.EncodeToString(operation.ResultSHA256)}
	}
	issueURL := "https://github.com/acme/demo/issues/42"
	copyRevision := *current.WorkspaceCheckpointRevision
	receipt := map[string]any{
		"version": "morde.github.issue-baseline.v1", "receipt_sha256": "", "task_id": current.ID,
		"task_owner_id": current.OwnerID, "initiator_id": current.InitiatorID, "conversation_id": current.ConversationID,
		"task_revision": *current.CurrentRevision, "task_authorization_version": current.Authorization.Version,
		"connector_id": grant.ConnectorID, "repository": "acme/demo",
		"authorization": map[string]any{"connector_owner_id": grant.ConnectorOwnerID, "connector_revision": grant.ConnectorRevision,
			"credential_version": grant.CredentialVersion, "grant_version": grant.GrantVersion,
			"tool_schema_sha256": hex.EncodeToString(grant.ToolSchemaSHA256)},
		"issue": map[string]any{"number": int64(42), "url": issueURL,
			"evidence": readEvidence(byKind[app.TaskGitHubIssueBaselineReadIssue], "issue_read")},
		"source": map[string]any{"commit_sha": commitSHA, "root_tree_sha": rootTreeSHA,
			"commit_evidence": readEvidence(byKind[app.TaskGitHubIssueBaselineReadCommit], "get_commit"),
			"tree_evidence":   readEvidence(byKind[app.TaskGitHubIssueBaselineReadTree], "get_repository_tree"),
			"reads": []any{map[string]any{"path": "README.md", "commit_sha": commitSHA,
				"evidence": readEvidence(source, "get_file_contents")}}},
		"workspace_copy": map[string]any{"kind": "task_workspace_input_snapshot", "workspace_id": workspaceValue.ID,
			"workspace_owner_id": current.WorkspaceOwnerID, "project_resource_version": int64(0),
			"binding_version": bindingVersion, "input_revision": *current.InputRevision,
			"checkpoint_revision": *current.WorkspaceCheckpointRevision, "input_context_sha256": hex.EncodeToString(inputDigest),
			"copy_revision": copyRevision, "copy_manifest_sha256": hex.EncodeToString(inputDigest),
			"comparison_state": "observed", "comparison_reason": "source_file_manifest_does_not_match_workspace",
			"matches_source_content": false},
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := app.GitHubIssueBaselineReceiptDigest(raw)
	if err != nil {
		t.Fatal(err)
	}
	receipt["receipt_sha256"] = hex.EncodeToString(digest)
	raw, err = json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return app.TaskGitHubIssueBaselineEvidence{
		TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID, ConversationID: current.ConversationID,
		TaskRevision: *current.CurrentRevision, TaskAuthorizationVersion: current.Authorization.Version,
		ConnectorOwnerID: grant.ConnectorOwnerID, ConnectorID: grant.ConnectorID,
		ConnectorRevision: grant.ConnectorRevision, CredentialVersion: grant.CredentialVersion, GrantVersion: grant.GrantVersion,
		ToolSchemaSHA256: grant.ToolSchemaSHA256, Repository: "acme/demo", IssueNumber: 42, IssueURL: issueURL,
		CommitSHA: commitSHA, RootTreeSHA: rootTreeSHA, WorkspaceID: workspaceValue.ID, WorkspaceOwnerID: current.WorkspaceOwnerID,
		BindingVersion: bindingVersion, InputRevision: *current.InputRevision,
		CheckpointRevision: *current.WorkspaceCheckpointRevision, WorkspaceInputSHA256: inputDigest,
		WorkspaceCopySHA256: inputDigest, WorkspaceCopyRevision: copyRevision, WorkspaceCopyObserved: true,
		Receipt: raw, ReceiptSHA256: digest, Operations: operations,
	}
}

func githubBaselineMCPToolName(connectorID, remote string) string {
	digest := sha256.Sum256([]byte(remote))
	return "mcp_" + connectorID + "_" + hex.EncodeToString(digest[:6])
}
