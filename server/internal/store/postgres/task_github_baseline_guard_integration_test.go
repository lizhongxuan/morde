package postgres

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

// This exercises the same read guard used by B01 with a project member's
// independently granted Workspace. All data live in newTemporaryStore's
// disposable database; these are synthetic authorization fixtures.
func TestGitHubBaselineWorkspaceGuardBlocksRevocation(t *testing.T) {
	for _, revoked := range []string{"host member", "project member", "project resource"} {
		t.Run(revoked, func(t *testing.T) {
			f := newProjectWorkspaceModelFixture(t, true)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			instanceID, err := f.project.store.ServiceInstanceID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.project.store.pool.Exec(ctx, `UPDATE task_agent_instances SET service_instance_id=$2::uuid,
account_runtime_id='synthetic-runtime',account_runtime_generation=1,runtime_sequence=1
WHERE task_id=$1 AND agent_generation=1`, f.fence.TaskID, instanceID); err != nil {
				t.Fatal(err)
			}
			details, err := f.project.store.GetTask(ctx, f.fence.TaskID, f.project.member.UserID)
			if err != nil {
				t.Fatal(err)
			}
			projectState, err := f.project.store.GetProject(ctx, f.project.owner.UserID, f.project.projectID)
			if err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			guardDone := make(chan error, 1)
			go func() {
				guardDone <- f.project.store.WithProjectTaskWorkspaceAccess(ctx, details.Task, false, func(guardedCtx context.Context) error {
					close(entered)
					select {
					case <-release:
						return nil
					case <-guardedCtx.Done():
						return guardedCtx.Err()
					}
				})
			}()
			select {
			case <-entered:
			case err := <-guardDone:
				t.Fatalf("read guard did not enter: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			revokeDone := make(chan error, 1)
			go func() {
				switch revoked {
				case "host member":
					revokeDone <- f.project.store.RevokeHostMember(ctx, f.hostID, f.project.owner.UserID, f.project.member.UserID)
				case "project member":
					revokeDone <- f.project.store.RemoveProjectMember(ctx, f.project.owner.UserID, f.project.projectID,
						f.project.member.UserID, projectState.Version, "github-baseline-remove-member")
				case "project resource":
					revokeDone <- f.project.store.RemoveProjectResource(ctx, f.project.owner.UserID, f.project.projectID,
						project.ResourceWorkspace, f.workspaceID, projectState.Version, "github-baseline-remove-resource")
				default:
					revokeDone <- fmt.Errorf("unknown revocation %q", revoked)
				}
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				// The test database is unique to this fixture, so a blocked backend
				// here belongs to this in-flight revocation, not another test.
				var blocked bool
				if err := f.project.store.pool.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
AND cardinality(pg_blocking_pids(pid))>0)`).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-revokeDone:
					t.Fatalf("%s passed before the read guard exited: %v", revoked, err)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("%s did not reach a database lock: %v", revoked, ctx.Err())
				}
			}
			select {
			case err := <-revokeDone:
				t.Fatalf("%s passed a live read guard: %v", revoked, err)
			default:
			}
			releaseOnce.Do(func() { close(release) })
			select {
			case err := <-guardDone:
				if err != nil {
					t.Fatalf("read guard did not finish: %v", err)
				}
			case <-ctx.Done():
				t.Fatalf("read guard did not release: %v", ctx.Err())
			}
			select {
			case err := <-revokeDone:
				if err != nil {
					t.Fatalf("%s did not complete after guard exit: %v", revoked, err)
				}
			case <-ctx.Done():
				t.Fatalf("%s deadlocked after guard exit: %v", revoked, ctx.Err())
			}
			called := false
			if err := f.project.store.WithProjectTaskWorkspaceAccess(ctx, details.Task, false, func(context.Context) error {
				called = true
				return nil
			}); err == nil || called {
				t.Fatalf("old Task authorization still read the Workspace after %s: err=%v called=%t", revoked, err, called)
			}
		})
	}
}

// A B01 receipt needs successful approved MCP operations. This probes the
// actual MCP Workspace fence on a project member's shared Workspace; it does
// not insert or claim any successful MCP operation.
func TestGitHubBaselineSharedWorkspaceMCPFence(t *testing.T) {
	f := newProjectWorkspaceModelFixture(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	current, err := f.project.store.GetTask(ctx, f.fence.TaskID, f.project.member.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Task.InitiatorID != f.project.member.UserID || current.Task.WorkspaceOwnerID != f.project.owner.UserID ||
		current.Task.InitiatorID == current.Task.WorkspaceOwnerID {
		t.Fatal("the fixture does not represent an independent project member's shared Workspace")
	}
	var bindingVersion int64
	if err := f.project.store.pool.QueryRow(ctx, `SELECT binding_version FROM workspace_bindings
WHERE host_id=$1 AND workspace_id=$2 AND owner_id=$3 AND state='active'`,
		f.hostID, f.workspaceID, f.project.owner.UserID).Scan(&bindingVersion); err != nil {
		t.Fatal(err)
	}
	operation := app.MCPConnectorOperation{TaskID: current.Task.ID, OwnerID: current.Task.OwnerID,
		HostID: f.hostID, WorkspaceID: f.workspaceID, BindingVersion: bindingVersion,
		InputRevision: current.Task.InputRevision, WorkspaceCheckpointRevision: current.Task.WorkspaceCheckpointRevision}
	err = f.project.store.WithTx(ctx, func(tx pgx.Tx) error {
		return lockMCPConnectorWorkspaceFence(ctx, tx, operation)
	})
	if err != nil {
		t.Fatalf("shared project Workspace MCP fence returned an unexpected error: %v", err)
	}
}

type sharedProjectMCPFixture struct {
	project      projectAttachmentFixture
	workspace    workspace.Workspace
	host         host.Host
	binding      workspace.Binding
	current      task.Task
	grant        app.TaskMCPConnectorGrant
	projectGrant app.ProjectMCPConnector
	selected     selectedMCPAgentFixture
}

// The selected connector and Task use the normal project routing and grant
// APIs. Approved tool results used by tests are explicitly synthetic.
func newSharedProjectMCPFixture(t *testing.T) sharedProjectMCPFixture {
	return newSharedProjectMCPFixtureWithCatalog(t, true)
}

func newSharedProjectMCPFixtureWithCatalog(t *testing.T, pinCatalog bool) sharedProjectMCPFixture {
	t.Helper()
	ctx := context.Background()
	f := newProjectAttachmentFixture(t)
	workspaceValue := createTestWorkspace(t, ctx, f.store, f.owner.UserID, "shared-mcp-workspace")
	computer, binding := createRunningControlHostForWorkspace(t, ctx, f.store, f.owner.UserID, workspaceValue, host.ControlAI, 0)
	if _, err := f.store.pool.Exec(ctx, `UPDATE hosts SET runtime_instance_id='synthetic-mcp-host' WHERE id=$1`, computer.ID); err != nil {
		t.Fatal(err)
	}
	var err error
	binding, err = f.store.TransitionWorkspaceBinding(ctx, computer.ID, workspaceValue.ID, binding.BindingVersion,
		workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, workspaceValue.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.UpsertHostMember(ctx, host.Member{HostID: computer.ID, OwnerID: f.owner.UserID, UserID: f.member.UserID,
		Permissions: []host.Permission{host.PermissionWorkspaceFileRead, host.PermissionDesktopControl}}); err != nil {
		t.Fatal(err)
	}
	projectValue, err := f.store.GetProject(ctx, f.owner.UserID, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = f.store.AddProjectResource(ctx, f.owner.UserID, project.Resource{ProjectID: f.projectID,
		Kind: project.ResourceWorkspace, ResourceID: workspaceValue.ID, Version: 1}, projectValue.Version, "shared-mcp-resource")
	if err != nil {
		t.Fatal(err)
	}
	connectorID := mustID(t, domain.NewMCPConnectorID)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connectors (id,owner_id,name,endpoint_url,enabled,credential_version,revision)
VALUES ($1,$2,'synthetic github','https://api.githubcopilot.com/mcp/',true,0,1)`, connectorID, f.owner.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_github_repository_scopes(connector_id,repository) VALUES ($1,'acme/demo')`, connectorID); err != nil {
		t.Fatal(err)
	}
	projectGrant, err := f.store.GrantProjectMCPConnector(ctx, f.owner.UserID, f.projectID, connectorID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher,capability_text,checked_at)
VALUES ('p1234567',$1,'synthetic','http://127.0.0.1','test',decode(repeat('01',29),'hex'),true,clock_timestamp())`, f.member.UserID); err != nil {
		t.Fatal(err)
	}
	token, err := f.store.GetTokenByID(ctx, f.member.TokenID)
	if err != nil {
		t.Fatal(err)
	}
	requestHash := sha256.Sum256([]byte("synthetic shared project MCP selection"))
	message, _, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
		Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.owner.UserID, ActorID: f.member.UserID,
			ConversationID: f.conversationID, Role: conversation.RoleUser, Content: "Use the selected synthetic connector"},
		ServiceInstanceID: f.instanceID, ClientID: "shared-mcp-selected", RequestHash: requestHash[:],
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1, ExpiresAt: &token.ExpiresAt},
		Input: app.ConversationRoutingInput{ProjectID: f.projectID, ModelID: "p1234567", HostID: computer.ID,
			WorkspaceID: workspaceValue.ID, MCPConnectorIDs: []string{connectorID},
			Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 12, ModelTokens: 1000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := f.store.ClaimConversationRoute(ctx, "shared-mcp-router", time.Minute)
	if err != nil || !found || claim.Message.ID != message.ID {
		t.Fatalf("claim project MCP route: found=%t err=%v", found, err)
	}
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	selected := selectedMCPAgentFixture{route: routeActionsTestFixture{store: f.store}, key: bytes.Repeat([]byte{3}, 32)}
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, message.ID).Scan(&selected.task.ID); err != nil {
		t.Fatal(err)
	}
	authenticator, err := app.NewAgentStopAuthenticator("selected-supervisor", selected.key)
	if err != nil {
		t.Fatal(err)
	}
	selected.instances, err = app.NewAgentInstanceService(f.store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	startSelectedMCPAgent(t, &selected, 0)
	// Associate this synthetic Agent lease with the isolated test service so
	// the real project binding guard can validate its supervisor identity.
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_agent_instances SET service_instance_id=$2::uuid,
account_runtime_id='synthetic-runtime',account_runtime_generation=1,runtime_sequence=1
WHERE task_id=$1 AND agent_generation=$3`, selected.task.ID, f.instanceID, selected.task.AgentGeneration); err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, emptyDirectories, directories, readErr := loadWorkspaceRestoreSnapshot(ctx, tx, workspaceValue.ID, workspaceValue.Revision)
	_ = tx.Rollback(ctx)
	if readErr != nil {
		t.Fatal(readErr)
	}
	manifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := hex.DecodeString(manifestSHA)
	if err != nil {
		t.Fatal(err)
	}
	target := app.DeferredTaskTarget{HostID: computer.ID, WorkspaceID: workspaceValue.ID, WorkspaceBindingVersion: binding.BindingVersion}
	var bound task.Task
	if err := f.store.WithProjectTaskWorkspaceSelection(ctx, selected.task, target, false, func(bindingCtx context.Context, ownerID string) error {
		if ownerID != f.owner.UserID {
			return fmt.Errorf("unexpected project Workspace owner")
		}
		var bindErr error
		bound, bindErr = f.store.BindDeferredTaskTarget(bindingCtx, selected.task, target, &workspaceValue.Revision, digest)
		return bindErr
	}); err != nil {
		t.Fatal(err)
	}
	selected.task = bound
	details, err := f.store.GetTask(ctx, selected.task.ID, f.member.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if details.Task.HostID != computer.ID {
		t.Fatalf("project Task Host = %q, want selected shared Host %q", details.Task.HostID, computer.ID)
	}
	grant, err := f.store.GrantSelectedTaskMCPConnector(ctx, details.Task, connectorID)
	if err != nil {
		t.Fatal(err)
	}
	if pinCatalog {
		schema := []byte(`[{"name":"issue_read"},{"name":"get_commit"},{"name":"get_repository_tree"},{"name":"get_file_contents"}]`)
		schemaSHA := sha256.Sum256(schema)
		grant, err = f.store.PinSelectedTaskMCPSchema(ctx, details.Task, connectorID, grant.GrantVersion, schema, schemaSHA[:])
		if err != nil {
			t.Fatal(err)
		}
	}
	selected.task = details.Task
	return sharedProjectMCPFixture{project: f, workspace: workspaceValue, host: computer, binding: binding,
		current: details.Task, grant: grant, projectGrant: projectGrant, selected: selected}
}

func (f sharedProjectMCPFixture) operation(t *testing.T, key string) app.MCPConnectorOperation {
	return f.operationFor(t, key, "get_file_contents")
}

func (f sharedProjectMCPFixture) operationFor(t *testing.T, key, remote string) app.MCPConnectorOperation {
	t.Helper()
	value := app.MCPConnectorOperation{ID: mustID(t, domain.NewOperationID), TaskID: f.current.ID, OwnerID: f.current.OwnerID,
		ConnectorID: f.grant.ConnectorID, ConnectorRevision: f.grant.ConnectorRevision, CredentialVersion: f.grant.CredentialVersion,
		GrantVersion: f.grant.GrantVersion, LeaseVersion: f.current.Lease.Version, Key: key,
		ToolName: githubBaselineMCPToolName(f.grant.ConnectorID, remote), RequestHash: hashBytes("synthetic:" + key),
		HostID: f.host.ID, WorkspaceID: f.workspace.ID, BindingVersion: f.binding.BindingVersion,
		InputRevision: f.current.InputRevision, WorkspaceCheckpointRevision: f.current.WorkspaceCheckpointRevision}
	return bindApprovedMCPConnectorOperationForTest(t, context.Background(), f.project.store, value)
}

func TestSharedProjectWorkspaceMCPPrepareAndDispatch(t *testing.T) {
	for _, change := range []string{"none", "missing grant", "revoke after prepare", "regrant after prepare", "binding changed", "resource removed", "member removed"} {
		t.Run(change, func(t *testing.T) {
			f := newSharedProjectMCPFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			operation := f.operation(t, "shared-mcp-"+strings.ReplaceAll(change, " ", "-"))
			revoke := func() {
				if err := f.project.store.RevokeHostMember(ctx, f.host.ID, f.project.owner.UserID, f.project.member.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if change == "missing grant" {
				revoke()
				if _, _, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner); err == nil {
					t.Fatal("MCP prepare accepted a revoked independent Workspace grant")
				}
				return
			}
			prepared, replayed, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
			if err != nil || replayed {
				t.Fatalf("prepare shared project MCP operation: replay=%t err=%v", replayed, err)
			}
			switch change {
			case "revoke after prepare", "regrant after prepare":
				revoke()
				if change == "regrant after prepare" {
					if _, err := f.project.store.UpsertHostMember(ctx, host.Member{HostID: f.host.ID, OwnerID: f.project.owner.UserID,
						UserID: f.project.member.UserID, Permissions: []host.Permission{host.PermissionWorkspaceFileRead, host.PermissionDesktopControl}}); err != nil {
						t.Fatal(err)
					}
				}
			case "binding changed":
				if _, err := f.project.store.pool.Exec(ctx, `UPDATE workspace_bindings SET binding_version=binding_version+1
WHERE host_id=$1 AND workspace_id=$2`, f.host.ID, f.workspace.ID); err != nil {
					t.Fatal(err)
				}
			case "resource removed", "member removed":
				state, err := f.project.store.GetProject(ctx, f.project.owner.UserID, f.project.projectID)
				if err != nil {
					t.Fatal(err)
				}
				if change == "resource removed" {
					err = f.project.store.RemoveProjectResource(ctx, f.project.owner.UserID, f.project.projectID,
						project.ResourceWorkspace, f.workspace.ID, state.Version, "shared-mcp-remove-resource")
				} else {
					err = f.project.store.RemoveProjectMember(ctx, f.project.owner.UserID, f.project.projectID,
						f.project.member.UserID, state.Version, "shared-mcp-remove-member")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			dispatched, err := f.project.store.MarkMCPConnectorOperationDispatched(ctx, prepared, f.current.Lease.Owner)
			if change == "none" {
				if err != nil || dispatched.Status != task.OperationDispatched {
					t.Fatalf("authorized shared project MCP dispatch = %q, err=%v", dispatched.Status, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("MCP dispatch accepted %s", change)
			}
		})
	}
}

// Build a pending B01 receipt from real Store operation/approval records. The
// upstream responses are synthetic; no GitHub call or Workspace comparison
// occurred, so this fixture never marks source content as verified.
func (f sharedProjectMCPFixture) pendingBaseline(t *testing.T) app.TaskGitHubIssueBaselineEvidence {
	t.Helper()
	ctx := context.Background()
	const commitSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const rootTreeSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	emptyBlob := sha1.Sum([]byte("blob 0\x00"))
	items := []struct {
		kind, path, remote, key string
		structured              any
	}{
		{kind: app.TaskGitHubIssueBaselineReadIssue, remote: "issue_read", key: "guard-issue",
			structured: map[string]any{"number": 42, "html_url": "https://github.com/acme/demo/issues/42"}},
		{kind: app.TaskGitHubIssueBaselineReadCommit, remote: "get_commit", key: "guard-commit",
			structured: map[string]any{"sha": commitSHA, "tree": map[string]any{"sha": rootTreeSHA}}},
		{kind: app.TaskGitHubIssueBaselineReadTree, remote: "get_repository_tree", key: "guard-tree",
			structured: map[string]any{"sha": rootTreeSHA, "truncated": false, "tree": []any{
				map[string]any{"path": "README.md", "mode": "100644", "type": "blob", "sha": hex.EncodeToString(emptyBlob[:]), "size": 0}}}},
		{kind: app.TaskGitHubIssueBaselineReadSource, path: "README.md", remote: "get_file_contents", key: "guard-source",
			structured: map[string]any{"path": "README.md", "sha": hex.EncodeToString(emptyBlob[:]), "size": 0, "content": "", "encoding": "base64"}},
	}
	operations := make([]app.TaskGitHubIssueBaselineOperation, 0, len(items))
	for _, item := range items {
		operation := f.operationFor(t, item.key, item.remote)
		prepared, replayed, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
		if err != nil || replayed {
			t.Fatalf("prepare synthetic %s operation: replay=%t err=%v", item.kind, replayed, err)
		}
		dispatched, err := f.project.store.MarkMCPConnectorOperationDispatched(ctx, prepared, f.current.Lease.Owner)
		if err != nil {
			t.Fatalf("dispatch synthetic %s operation: %v", item.kind, err)
		}
		payload, err := json.Marshal(map[string]any{"is_error": false, "structured_content": item.structured, "text": []string{}})
		if err != nil {
			t.Fatal(err)
		}
		completed, err := f.project.store.CompleteMCPConnectorOperation(ctx, dispatched, f.current.Lease.Owner,
			task.OperationSucceeded, string(payload))
		if err != nil {
			t.Fatalf("complete synthetic %s operation: %v", item.kind, err)
		}
		resultSHA := sha256.Sum256([]byte(completed.Result))
		operations = append(operations, app.TaskGitHubIssueBaselineOperation{Kind: item.kind, Path: item.path,
			OperationID: completed.ID, CallID: completed.CallID, ToolName: completed.ToolName,
			RequestSHA256: completed.RequestHash, ApprovalID: completed.ApprovalID, ApprovalVersion: completed.ApprovalVersion,
			ApprovalRequestSHA256: completed.ApprovalRequestHash, ResultSHA256: resultSHA[:], Result: []byte(completed.Result)})
	}
	evidence := taskGitHubBaselineEvidence(t, f.current, f.workspace, f.binding.BindingVersion, f.grant,
		f.current.ContextDigest, commitSHA, rootTreeSHA, operations)
	var receipt map[string]any
	if err := json.Unmarshal(evidence.Receipt, &receipt); err != nil {
		t.Fatal(err)
	}
	verification := receipt["workspace_copy"].(map[string]any)
	verification["project_resource_version"] = *f.current.WorkspaceProjectResourceVersion
	verification["comparison_state"] = "pending"
	verification["comparison_reason"] = "synthetic_test_has_no_workspace_comparison"
	verification["copy_revision"] = -1
	delete(verification, "copy_manifest_sha256")
	authorization := receipt["authorization"].(map[string]any)
	authorization["project_id"] = f.project.projectID
	authorization["project_grant_version"] = f.projectGrant.Grant.Version
	receipt["receipt_sha256"] = ""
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
	evidence.ProjectID = f.project.projectID
	evidence.ProjectGrantVersion = f.projectGrant.Grant.Version
	evidence.WorkspaceProjectResourceVersion = *f.current.WorkspaceProjectResourceVersion
	evidence.WorkspaceCopyObserved = false
	evidence.WorkspaceCopyRevision = -1
	evidence.WorkspaceCopySHA256 = nil
	evidence.Receipt = raw
	evidence.ReceiptSHA256 = digest
	return evidence
}

func TestSharedProjectGitHubBaselineRecordAfterReadGuard(t *testing.T) {
	f := newSharedProjectMCPFixture(t)
	evidence := f.pendingBaseline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.project.store.WithProjectTaskWorkspaceAccess(ctx, f.current, false, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("authorized project Workspace read guard: %v", err)
	}
	stored, replayed, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence)
	if err != nil || replayed || !stored.Current || stored.Evidence.MatchesSourceContent || stored.Evidence.WorkspaceCopyObserved {
		t.Fatalf("record pending synthetic project baseline after guard: current=%t replay=%t err=%v", stored.Current, replayed, err)
	}
	state, err := f.project.store.GetProject(ctx, f.project.owner.UserID, f.project.projectID)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	guardDone := make(chan error, 1)
	go func() {
		guardDone <- f.project.store.WithProjectTaskWorkspaceAccess(ctx, f.current, false, func(guardedCtx context.Context) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-guardedCtx.Done():
				return guardedCtx.Err()
			}
		})
	}()
	select {
	case <-entered:
	case err := <-guardDone:
		t.Fatalf("second read guard did not enter: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	revokeDone := make(chan error, 1)
	go func() {
		revokeDone <- f.project.store.RemoveProjectResource(ctx, f.project.owner.UserID, f.project.projectID,
			project.ResourceWorkspace, f.workspace.ID, state.Version, "shared-baseline-record-resource")
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := f.project.store.pool.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
AND cardinality(pg_blocking_pids(pid))>0)`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-revokeDone:
			t.Fatalf("resource removal passed the read guard: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("resource removal did not queue")
		}
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-guardDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("read guard did not release")
	}
	recordDone := make(chan error, 1)
	go func() {
		_, _, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence)
		recordDone <- err
	}()
	select {
	case err := <-revokeDone:
		if err != nil {
			t.Fatalf("resource removal after read guard: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("resource removal deadlocked after read guard: %v", ctx.Err())
	}
	select {
	case err := <-recordDone:
		// A record that won the race before revocation may replay successfully;
		// one that lost must fail. The post-revocation assertion below is fixed.
		if err != nil && !baselineStalenessError(err) && domain.CodeOf(err) != domain.CodeInvalidState {
			t.Fatalf("unexpected baseline Record error after read guard: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("baseline Record deadlocked after read guard: %v", ctx.Err())
	}
	if _, _, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence); err == nil {
		t.Fatal("old baseline authorization remained current after project resource removal")
	}
	previous, err := f.project.store.GetTaskGitHubIssueBaseline(ctx, f.current.OwnerID, f.current.ID,
		*f.current.CurrentRevision, evidence.ReceiptSHA256)
	if err != nil || previous.Current {
		t.Fatalf("removed project Workspace still had a current stored baseline: current=%t err=%v", previous.Current, err)
	}
	selected, err := f.project.store.ReadCurrentTaskGitHubIssueBaseline(ctx, f.current.OwnerID, f.current.ID, *f.current.CurrentRevision)
	if err != nil || selected.Current {
		t.Fatalf("removed project Workspace still selected a current baseline: current=%t err=%v", selected.Current, err)
	}
}

func TestSharedProjectMCPRevocationLockOrder(t *testing.T) {
	for _, phase := range []string{"prepare", "dispatch"} {
		t.Run(phase, func(t *testing.T) {
			f := newSharedProjectMCPFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			operation := f.operation(t, "queued-revocation-"+phase)
			if phase == "dispatch" {
				prepared, replayed, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
				if err != nil || replayed {
					t.Fatalf("prepare MCP operation before race: replay=%t err=%v", replayed, err)
				}
				operation = prepared
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			guardDone := make(chan error, 1)
			go func() {
				guardDone <- f.project.store.WithProjectTaskWorkspaceAccess(ctx, f.current, false, func(guardedCtx context.Context) error {
					close(entered)
					select {
					case <-release:
						return nil
					case <-guardedCtx.Done():
						return guardedCtx.Err()
					}
				})
			}()
			select {
			case <-entered:
			case err := <-guardDone:
				t.Fatalf("read guard did not enter: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			revokeDone := make(chan error, 1)
			go func() {
				revokeDone <- f.project.store.RevokeHostMember(ctx, f.host.ID, f.project.owner.UserID, f.project.member.UserID)
			}()
			operationDone := make(chan error, 1)
			waitBlocked := func(want int) {
				t.Helper()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					var count int
					if err := f.project.store.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
WHERE datname=current_database() AND pid<>pg_backend_pid() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&count); err != nil {
						t.Fatal(err)
					}
					if count >= want {
						return
					}
					select {
					case err := <-revokeDone:
						t.Fatalf("revocation passed the read guard: %v", err)
					case err := <-operationDone:
						t.Fatalf("MCP %s finished before reaching the queued revocation: %v", phase, err)
					case <-ticker.C:
					case <-ctx.Done():
						t.Fatalf("only %d of %d expected operations reached a database lock: %v", count, want, ctx.Err())
					}
				}
			}
			waitBlocked(1)
			go func() {
				if phase == "prepare" {
					_, _, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
					operationDone <- err
				} else {
					_, err := f.project.store.MarkMCPConnectorOperationDispatched(ctx, operation, f.current.Lease.Owner)
					operationDone <- err
				}
			}()
			// A concurrent MCP operation may finish while the earlier revocation
			// is still waiting: the grant has not yet been revoked. It must not
			// deadlock, and after revocation no later dispatch may proceed.
			var operationErr error
			operationFinished := false
			select {
			case operationErr = <-operationDone:
				operationFinished = true
			case <-time.After(100 * time.Millisecond):
			}
			releaseOnce.Do(func() { close(release) })
			select {
			case err := <-guardDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("read guard did not release")
			}
			select {
			case err := <-revokeDone:
				if err != nil {
					t.Fatalf("Workspace revocation failed after guard: %v", err)
				}
			case <-ctx.Done():
				t.Fatalf("Workspace revocation deadlocked with MCP %s: %v", phase, ctx.Err())
			}
			if !operationFinished {
				select {
				case operationErr = <-operationDone:
				case <-ctx.Done():
					t.Fatalf("MCP %s deadlocked behind Workspace revocation: %v", phase, ctx.Err())
				}
			}
			if operationErr == nil && phase == "prepare" {
				if _, err := f.project.store.MarkMCPConnectorOperationDispatched(ctx, operation, f.current.Lease.Owner); err == nil {
					t.Fatal("prepared MCP operation dispatched after Workspace revocation")
				}
			} else if operationErr == nil {
				if _, _, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner); err == nil {
					t.Fatal("MCP operation remained usable after Workspace revocation")
				}
			}
		})
	}
}

func TestSharedProjectMCPUnknownReplayRejectsChangedStatus(t *testing.T) {
	f := newSharedProjectMCPFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	operation := f.operation(t, "unknown-status-race")
	prepared, _, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := f.project.store.MarkMCPConnectorOperationDispatched(ctx, prepared, f.current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.project.store.MarkMCPConnectorOperationUnknown(ctx, dispatched, f.current.Lease.Owner, "synthetic unknown outcome"); err != nil {
		t.Fatal(err)
	}
	transaction, err := f.project.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()
	var taskID string
	if err := transaction.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, f.current.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	replayed := make(chan error, 1)
	go func() {
		_, _, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
		replayed <- err
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := f.project.store.pool.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
AND cardinality(pg_blocking_pids(pid))>0)`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-replayed:
			t.Fatalf("unknown replay did not wait for the locked Task: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("unknown replay did not reach the Task lock")
		}
	}
	// Production APIs do not transition unknown back to prepared. This direct
	// fixture mutation represents an invalid concurrent database change and
	// checks that it cannot bypass the earlier project Workspace fence.
	if _, err := transaction.Exec(ctx, `UPDATE task_mcp_connector_operations SET status='prepared' WHERE id=$1`, operation.ID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-replayed:
		if domain.CodeOf(err) != domain.CodeConflict || !strings.Contains(err.Error(), "changed before unknown replay") {
			t.Fatalf("changed unknown replay = %v, want a conflict before dispatch", err)
		}
	case <-ctx.Done():
		t.Fatal("changed unknown replay did not finish")
	}
}

func TestSharedProjectMCPUnknownReplayAfterConnectorRevocation(t *testing.T) {
	f := newSharedProjectMCPFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	operation := f.operation(t, "unknown-connector-revocation")
	prepared, _, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := f.project.store.MarkMCPConnectorOperationDispatched(ctx, prepared, f.current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.project.store.MarkMCPConnectorOperationUnknown(ctx, dispatched, f.current.Lease.Owner, "synthetic unknown outcome"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.project.store.RevokeTaskMCPConnectorGrant(ctx, f.current.OwnerID, f.current.ID, f.grant.ConnectorID, f.grant.GrantVersion); err != nil {
		t.Fatal(err)
	}
	value, replayed, err := f.project.store.PrepareMCPConnectorOperation(ctx, operation, f.current.Lease.Owner)
	if err != nil || !replayed || value.Status != task.OperationUnknown {
		t.Fatalf("unknown audit replay after connector revocation = %q replay=%t err=%v", value.Status, replayed, err)
	}
}

func TestSharedProjectGitHubBaselineRecordAndHostRevocationLockOrder(t *testing.T) {
	f := newSharedProjectMCPFixture(t)
	evidence := f.pendingBaseline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.project.store.WithProjectTaskWorkspaceAccess(ctx, f.current, false, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("authorized Workspace read: %v", err)
	}
	// Queue the real Record first on its Task row, then queue Host-member
	// revocation. When the temporary holder commits, the two production paths
	// must finish without a PostgreSQL deadlock.
	holder, err := f.project.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var taskID string
	if err := holder.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, f.current.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	recordDone, revokeDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, _, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence)
		recordDone <- err
	}()
	waitBlocked := func(want int) {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var blocked int
			if err := f.project.store.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
WHERE datname=current_database() AND pid<>pg_backend_pid() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked >= want {
				return
			}
			select {
			case err := <-recordDone:
				t.Fatalf("Record did not wait on the Task lock: %v", err)
			case err := <-revokeDone:
				t.Fatalf("Host revocation did not wait on the Task lock: %v", err)
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatalf("expected %d blocked transactions, got %d", want, blocked)
			}
		}
	}
	waitBlocked(1)
	go func() {
		revokeDone <- f.project.store.RevokeHostMember(ctx, f.host.ID, f.project.owner.UserID, f.project.member.UserID)
	}()
	waitBlocked(2)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var recordErr, revokeErr error
	select {
	case recordErr = <-recordDone:
	case <-ctx.Done():
		t.Fatal("Record did not finish after the Task lock was released")
	}
	select {
	case revokeErr = <-revokeDone:
	case <-ctx.Done():
		t.Fatal("Host revocation did not finish after the Task lock was released")
	}
	if revokeErr != nil || strings.Contains(strings.ToLower(fmt.Sprint(recordErr)), "deadlock") {
		t.Fatalf("Record and Host revocation lock order: record=%v revoke=%v", recordErr, revokeErr)
	}
	if _, _, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence); err == nil {
		t.Fatal("old shared Workspace authorization remained usable after Host-member revocation")
	}
}

func TestSharedProjectGitHubBaselineReadInsideGuardWithQueuedRevocation(t *testing.T) {
	f := newSharedProjectMCPFixture(t)
	evidence := f.pendingBaseline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence); err != nil {
		t.Fatal(err)
	}
	entered, runRead, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	guardDone, readDone := make(chan error, 1), make(chan error, 1)
	go func() {
		guardDone <- f.project.store.WithProjectTaskWorkspaceAccess(ctx, f.current, false, func(guardedCtx context.Context) error {
			close(entered)
			select {
			case <-runRead:
			case <-guardedCtx.Done():
				return guardedCtx.Err()
			}
			stored, err := f.project.store.ReadCurrentTaskGitHubIssueBaseline(guardedCtx, f.current.OwnerID,
				f.current.ID, *f.current.CurrentRevision)
			if err == nil && !stored.Current {
				err = fmt.Errorf("current baseline was lost inside its authorized read guard")
			}
			readDone <- err
			if err != nil {
				return err
			}
			select {
			case <-release:
				return nil
			case <-guardedCtx.Done():
				return guardedCtx.Err()
			}
		})
	}()
	select {
	case <-entered:
	case err := <-guardDone:
		t.Fatalf("read guard did not enter: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	revokeDone := make(chan error, 1)
	go func() {
		revokeDone <- f.project.store.RevokeHostMember(ctx, f.host.ID, f.project.owner.UserID, f.project.member.UserID)
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := f.project.store.pool.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
AND cardinality(pg_blocking_pids(pid))>0)`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-revokeDone:
			t.Fatalf("Host revocation passed the active read guard: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("Host revocation did not wait for the read guard")
		}
	}
	close(runRead)
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("baseline read inside current guard: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("baseline read deadlocked behind a revocation waiting for its own guard")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-guardDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("read guard did not release")
	}
	select {
	case err := <-revokeDone:
		if err != nil {
			t.Fatalf("Host revocation after guard: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Host revocation deadlocked after guard")
	}
}

func TestSharedProjectGitHubBaselineNestedGuardQueuedRevocation(t *testing.T) {
	for _, test := range []struct{ action, revoke string }{
		{"record", "host"}, {"record", "resource"}, {"read", "resource"},
	} {
		t.Run(test.action+"_"+test.revoke, func(t *testing.T) {
			f := newSharedProjectMCPFixture(t)
			evidence := f.pendingBaseline(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if test.action == "read" {
				if _, _, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence); err != nil {
					t.Fatal(err)
				}
			}
			state, err := f.project.store.GetProject(ctx, f.project.owner.UserID, f.project.projectID)
			if err != nil {
				t.Fatal(err)
			}
			entered, runAction, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			guardDone, actionDone := make(chan error, 1), make(chan error, 1)
			go func() {
				guardDone <- f.project.store.WithProjectTaskWorkspaceAccess(ctx, f.current, false, func(guardedCtx context.Context) error {
					close(entered)
					select {
					case <-runAction:
					case <-guardedCtx.Done():
						return guardedCtx.Err()
					}
					var err error
					if test.action == "record" {
						_, _, err = f.project.store.RecordTaskGitHubIssueBaseline(guardedCtx, evidence)
					} else {
						var result app.StoredTaskGitHubIssueBaseline
						result, err = f.project.store.ReadCurrentTaskGitHubIssueBaseline(guardedCtx, f.current.OwnerID,
							f.current.ID, *f.current.CurrentRevision)
						if err == nil && !result.Current {
							err = fmt.Errorf("authorized baseline was not current")
						}
					}
					actionDone <- err
					if err != nil {
						return err
					}
					select {
					case <-release:
						return nil
					case <-guardedCtx.Done():
						return guardedCtx.Err()
					}
				})
			}()
			select {
			case <-entered:
			case err := <-guardDone:
				t.Fatalf("guard did not enter: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			revokeDone := make(chan error, 1)
			go func() {
				if test.revoke == "host" {
					revokeDone <- f.project.store.RevokeHostMember(ctx, f.host.ID, f.project.owner.UserID, f.project.member.UserID)
				} else {
					revokeDone <- f.project.store.RemoveProjectResource(ctx, f.project.owner.UserID, f.project.projectID,
						project.ResourceWorkspace, f.workspace.ID, state.Version, "nested-baseline-resource")
				}
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waitType, waitEvent, query string
				err := f.project.store.pool.QueryRow(ctx, `SELECT wait_event_type,wait_event,query FROM pg_stat_activity
WHERE datname=current_database() AND pid<>pg_backend_pid() AND cardinality(pg_blocking_pids(pid))>0 LIMIT 1`).
					Scan(&waitType, &waitEvent, &query)
				if err == nil {
					t.Logf("queued %s revocation wait=%s/%s query=%s", test.revoke, waitType, waitEvent, strings.Join(strings.Fields(query), " "))
					break
				}
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Fatal(err)
				}
				select {
				case err := <-revokeDone:
					t.Fatalf("revocation passed the guard: %v", err)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatal("revocation did not queue")
				}
			}
			close(runAction)
			select {
			case err := <-actionDone:
				if err != nil {
					t.Fatalf("nested %s: %v", test.action, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("nested %s blocked behind %s revocation waiting on its guard", test.action, test.revoke)
			}
			releaseOnce.Do(func() { close(release) })
			select {
			case err := <-guardDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("guard did not release")
			}
			select {
			case err := <-revokeDone:
				if err != nil {
					t.Fatalf("revocation after guard: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("revocation did not finish")
			}
		})
	}
}

func TestSharedProjectGitHubBaselineRecordRejectsExpiredLease(t *testing.T) {
	f := newSharedProjectMCPFixture(t)
	evidence := f.pendingBaseline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := f.project.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`,
		f.current.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.project.store.RecordTaskGitHubIssueBaseline(ctx, evidence); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("Record accepted an expired Task lease: %v", err)
	}
	var count int
	if err := f.project.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_github_issue_baselines WHERE task_id=$1`, f.current.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expired-lease baseline count=%d err=%v, want zero", count, err)
	}
}
