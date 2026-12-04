package worker

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage/workspacecurrent"
	"morde/server/internal/storage/workspacefs"
	storepostgres "morde/server/internal/store/postgres"
)

type f02MCPCommitObserver struct {
	*storepostgres.Store
	entered chan struct{}
	once    sync.Once
}

type f01MCPCheckpointCapture struct {
	CloudDSHCheckpoints
	mu       sync.Mutex
	payloads [][]byte
}

func (capture *f01MCPCheckpointCapture) Save(ctx context.Context, command app.AgentCheckpointCommand) (bool, error) {
	capture.mu.Lock()
	capture.payloads = append(capture.payloads, append([]byte(nil), command.Payload...))
	capture.mu.Unlock()
	return capture.CloudDSHCheckpoints.Save(ctx, command)
}

func (capture *f01MCPCheckpointCapture) inspectMordeMemoryContext() (bool, []string) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	var descriptions []string
	for _, payload := range capture.payloads {
		payloadHasProof := bytes.Contains(payload, []byte(app.CloudDSHMemoryProofPrefix))
		var checkpoint struct {
			Events []struct {
				Type string `json:"type"`
				Data struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
					Source struct {
						Kind   string `json:"kind"`
						Plugin string `json:"plugin"`
					} `json:"source"`
				} `json:"data"`
			} `json:"events"`
		}
		if json.Unmarshal(payload, &checkpoint) != nil {
			descriptions = append(descriptions, "invalid-checkpoint:payload-proof="+map[bool]string{true: "yes", false: "no"}[payloadHasProof])
			continue
		}
		for _, event := range checkpoint.Events {
			description := event.Type + ":" + event.Data.Source.Kind + ":" + event.Data.Source.Plugin
			proof := false
			for _, block := range event.Data.Content {
				if strings.Contains(block.Text, app.CloudDSHMemoryProofPrefix) {
					proof = true
				}
			}
			descriptions = append(descriptions, description+":proof="+map[bool]string{true: "yes", false: "no"}[proof])
			if event.Type == "user/message" && event.Data.Source.Kind == "plugin" && event.Data.Source.Plugin == "morde-context" && proof {
				return true, descriptions
			}
		}
		if payloadHasProof {
			descriptions = append(descriptions, "checkpoint-payload-proof=yes")
		}
	}
	return false, descriptions
}

func (s *f02MCPCommitObserver) CommitWorkspaceSyncSession(ctx context.Context, workspaceID, sessionID string, key app.IdempotencyRecord) (workspace.SyncSession, bool, error) {
	s.once.Do(func() { close(s.entered) })
	return s.Store.CommitWorkspaceSyncSession(ctx, workspaceID, sessionID, key)
}

func (s *f02MCPCommitObserver) CommitWorkspaceSyncSessionDirect(ctx context.Context, workspaceID, sessionID string,
	key app.IdempotencyRecord, apply app.WorkspaceSyncDirectCommitCallback) (workspace.SyncSession, bool, error) {
	s.once.Do(func() { close(s.entered) })
	return s.Store.CommitWorkspaceSyncSessionDirect(ctx, workspaceID, sessionID, key, apply)
}

type f02MCPWorkspaceFixture struct {
	store         *storepostgres.Store
	principal     identity.Principal
	syncPrincipal identity.Principal
	workspaceID   string
	sessionID     string
	connectorID   string
	claimed       task.Task
	tasks         *app.TaskService
	sync          *app.WorkspaceSyncService
	broker        *app.CloudDSHToolBroker
	provider      *f01LocalMCPProvider
	commit        *f02MCPCommitObserver
	call          app.ModelToolCall
	agent         f01MCPTestAgent
}

type f01MCPTestAgent struct {
	service *app.AgentInstanceService
	fence   app.AgentInstanceFence
	nonce   []byte
	key     []byte
}

func startF01MCPTestAgent(t *testing.T, ctx context.Context, store *storepostgres.Store, claimed task.Task, tag string) (task.Task, f01MCPTestAgent) {
	t.Helper()
	key := bytes.Repeat([]byte{0x63}, 32)
	authenticator, err := app.NewAgentStopAuthenticator("mcp-test-supervisor", key)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewAgentInstanceService(store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	nonce := sha256.Sum256([]byte("mcp-test-agent-" + tag))
	sessionID := claimed.AgentSessionID
	if sessionID == "" {
		sessionID = "mcp-session-" + tag
	}
	fence := app.AgentInstanceFence{TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		AgentInstanceID: "mcp-agent-" + tag, AgentSessionID: sessionID, SupervisorID: "mcp-test-supervisor",
		LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version, AuthorizationVersion: claimed.Authorization.Version,
		EngineVersion: cloudDSHEngineVersion, ProfileVersion: cloudDSHProfileVersion}
	lease, replayed, err := service.Start(ctx, app.AgentInstanceStart{Fence: fence, SupervisorNonce: nonce[:], LeaseDuration: 20 * time.Second})
	if err != nil || replayed {
		t.Fatalf("start MCP test Agent: replay=%t err=%v", replayed, err)
	}
	fence = lease.Fence
	claimed.AgentInstanceID, claimed.AgentGeneration, claimed.AgentSessionID = fence.AgentInstanceID, fence.AgentGeneration, fence.AgentSessionID
	claimed.AgentEngineVersion, claimed.AgentProfileVersion = fence.EngineVersion, fence.ProfileVersion
	return claimed, f01MCPTestAgent{service: service, fence: fence, nonce: nonce[:], key: key}
}

func (a f01MCPTestAgent) stop(t *testing.T, ctx context.Context) {
	t.Helper()
	receipt := app.AgentStopReceipt{Fence: a.fence, SupervisorNonce: a.nonce, TreeStopped: true}
	payload, err := app.AgentStopReceiptSigningPayload(receipt)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, a.key)
	_, _ = mac.Write(payload)
	receipt.Signature = mac.Sum(nil)
	if _, err := a.service.ConfirmStopped(ctx, receipt); err != nil {
		t.Fatalf("confirm MCP test Agent stop: %v", err)
	}
}

func discoverF01MCPTool(t *testing.T, ctx context.Context, broker *app.CloudDSHToolBroker, claimed task.Task, connectorID string) {
	t.Helper()
	arguments, err := json.Marshal(map[string]string{"connector_id": connectorID})
	if err != nil {
		t.Fatal(err)
	}
	result, err := broker.Execute(ctx, claimed, app.ModelToolCall{CallID: "mcp-discovery-" + connectorID,
		Name: "mcp_discover", Arguments: string(arguments)})
	if err != nil || result.Status != app.AgentToolSucceeded {
		t.Fatalf("discover selected MCP tool: result=%+v err=%v", result, err)
	}
}

func f01SelectedMCPCall(t *testing.T, callID, connectorID, query string) app.ModelToolCall {
	t.Helper()
	arguments, err := json.Marshal(map[string]any{"connector_id": connectorID, "tool_name": "lookup", "arguments": map[string]string{"query": query}})
	if err != nil {
		t.Fatal(err)
	}
	return app.ModelToolCall{CallID: callID, Name: "mcp_call", Arguments: string(arguments)}
}

func parkF01MCPApproval(t *testing.T, ctx context.Context, store *storepostgres.Store, broker *app.CloudDSHToolBroker, claimed task.Task, agent f01MCPTestAgent, call app.ModelToolCall) {
	t.Helper()
	call.TaskFence = cloudDSHModelFencePointer(agent.fence, claimed.AgentSessionID, claimed.CheckpointThroughSequence, cloudDSHTaskRevision(claimed))
	result, err := broker.Execute(ctx, claimed, call)
	if err != nil || result.Status != app.AgentToolNeedsUser || result.DeferredGate == nil {
		t.Fatalf("request approval for exact MCP operation: result=%+v err=%v", result, err)
	}
	gate := result.DeferredGate
	if err := store.ParkTaskForPendingGate(ctx, claimed, gate.RequestID, gate.RequestVersion); err != nil {
		t.Fatalf("park MCP Task for its pending approval: %v", err)
	}
	agent.stop(t, ctx)
}

func newF02MCPWorkspaceFixture(t *testing.T, ctx context.Context) f02MCPWorkspaceFixture {
	t.Helper()
	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	value := createF01Workspace(t, ctx, store, owner.ID)
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x39}, 32))
	if err != nil {
		t.Fatal(err)
	}
	host, _, _ := createF01Host(t, ctx, store, sealer, owner.ID, value.ID)
	if err := store.SetRuntimeInstanceID(ctx, host.ID, host.RuntimeGeneration, host.ControlVersion, "",
		"mcp-test-runtime-"+host.ID); err != nil {
		t.Fatalf("record authenticated Host runtime identity: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE hosts SET control_state='ai' WHERE id=$1`, host.ID); err != nil {
		t.Fatalf("enable AI control for the local Host runtime fixture: %v", err)
	}
	if _, err := store.TransitionWorkspaceBinding(ctx, host.ID, value.ID, 1, workspace.BindingPreparing, workspace.BindingActive, 0, 0); err != nil {
		t.Fatal(err)
	}
	auditService, err := app.NewAuditService(store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(store, store, store, auditService, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 5, LoginWindow: time.Minute,
	}, f01DefaultHosts{})
	if err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, createF01Session(t, ctx, store, owner.ID))
	if err != nil {
		t.Fatal(err)
	}
	connectors, err := app.NewMCPConnectorService(store, sealer, "https://portal.example.test/api/mcp/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	connector, err := connectors.Create(ctx, principal, app.CreateMCPConnectorCommand{
		Name: "Local MCP fence test", EndpointURL: "https://connector.example.test/mcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	connector, err = connectors.SetEnabled(ctx, principal, connector.ID, true, app.MCPConnectorRevisionCommand{ExpectedRevision: connector.Revision})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(0)
	submitted, err := tasks.Submit(ctx, principal, app.SubmitTaskCommand{
		HostID: host.ID, WorkspaceID: value.ID, InputRevision: &revision,
		ModelID: "p1234567", Objective: "Look up the record; text only.",
		Budget:          task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000},
		MCPConnectorIDs: []string{connector.ID}, IdempotencyKey: "f02-mcp-workspace-task",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "f02-mcp-workspace-worker", time.Minute)
	if err != nil || !found || claimed.ID != submitted.Task.ID {
		t.Fatalf("claim Task = %#v, found=%t err=%v", claimed, found, err)
	}
	claimed, agent := startF01MCPTestAgent(t, ctx, store, claimed, "f02-before")
	blocks, err := workspacefs.Open(filepath.Join(t.TempDir(), "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := blocks.Close(); err != nil {
			t.Errorf("close Workspace block store: %v", err)
		}
	})
	currentRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	current, err := workspacecurrent.Open(filepath.Join(currentRoot, "workspace-current"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := current.Close(); err != nil {
			t.Errorf("close current Workspace fixture: %v", err)
		}
	})
	if err := current.Materialize(ctx, owner.ID, value.ID, 0, nil, nil,
		[]workspace.Directory{{Path: ".", MetadataKnown: true}}, blocks); err != nil {
		t.Fatalf("materialize empty Agent Workspace fixture: %v", err)
	}
	commit := &f02MCPCommitObserver{Store: store, entered: make(chan struct{})}
	syncService, err := app.NewWorkspaceSyncServiceWithOptions(commit, blocks, 0, 1<<40,
		app.WorkspaceSyncOptions{ProjectUploadEnabled: true, LiveDirectorySourceEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := syncService.SetWorkspaceCurrentDirectory(current); err != nil {
		t.Fatal(err)
	}
	folders, err := app.NewWorkspaceSyncDeviceService(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	folder, err := folders.CreateFolder(ctx, principal, host.ID, "mcp", "f02-mcp-workspace-folder")
	if err != nil {
		t.Fatalf("register MCP project upload folder: %v", err)
	}
	installationID, err := domain.NewClientInstallationID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO client_installations
  (id,owner_id,display_name,platform,expires_at)
  VALUES ($1,$2,'test desktop','desktop',now()+interval '30 days')`, installationID, owner.ID); err != nil {
		t.Fatalf("create MCP project upload installation: %v", err)
	}
	tokenID, err := domain.NewTokenID()
	if err != nil {
		t.Fatal(err)
	}
	_, secretHash, err := identity.NewCredential(identity.KindDevice, tokenID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateToken(ctx, identity.Token{ID: tokenID, OwnerID: owner.ID, ClientInstallationID: installationID,
		Kind: identity.KindDevice, Name: "MCP project upload fixture", Scopes: []identity.Scope{identity.ScopeWorkspaceSync},
		SecretHash: secretHash, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("create MCP project upload device token: %v", err)
	}
	syncPrincipal := identity.Principal{UserID: owner.ID, Role: identity.RoleUser, Kind: identity.KindDevice, TokenID: tokenID,
		ClientInstallationID: installationID, Scopes: []identity.Scope{identity.ScopeWorkspaceSync}}
	runtimeControl, err := app.NewRuntimeControl(store, f01SandboxRouter{}, sealer)
	if err != nil {
		t.Fatal(err)
	}
	runtimeTools, err := app.NewRuntimeToolExecutor(store, credentials, runtimeControl, runtimeControl, syncService)
	if err != nil {
		t.Fatal(err)
	}
	provider := newF01LocalMCPProvider()
	broker, err := app.NewCloudDSHToolBroker(store, runtimeTools, connectors, provider)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("synthetic external Workspace change")
	digest := sha256.Sum256(content)
	fileHash := hex.EncodeToString(digest[:])
	file := workspace.File{
		Path: "external.txt", Kind: workspace.FileKindRegular, SizeBytes: int64(len(content)), SHA256: fileHash, Mode: 0o644,
		Chunks: []workspace.Chunk{{SHA256: fileHash, SizeBytes: int64(len(content))}},
	}
	session, err := syncService.CreateSyncSession(ctx, syncPrincipal, value.ID, workspace.CreateSyncSession{
		FolderID: folder.FolderID, SourceBindingID: "12345678-1234-4234-8234-123456789abc",
		Direction: workspace.SyncUpload, Policy: workspace.SyncCompareMerge, Files: []workspace.File{file},
	}, "f02-mcp-workspace-upload")
	if err != nil {
		t.Fatal(err)
	}
	if written, err := syncService.PutSyncBlock(ctx, syncPrincipal, value.ID, session.ID, fileHash, bytes.NewReader(content)); err != nil || written != int64(len(content)) {
		t.Fatalf("upload synthetic block: written=%d err=%v", written, err)
	}
	discoverF01MCPTool(t, ctx, broker, claimed, connector.ID)
	return f02MCPWorkspaceFixture{
		store: store, principal: principal, syncPrincipal: syncPrincipal, workspaceID: value.ID, sessionID: session.ID, connectorID: connector.ID,
		claimed: claimed, tasks: tasks, sync: syncService, broker: broker, provider: provider, commit: commit, agent: agent,
		call: f01SelectedMCPCall(t, "f02-mcp-workspace-call", connector.ID, "synthetic"),
	}
}

func approveF02MCPCall(t *testing.T, ctx context.Context, fixture *f02MCPWorkspaceFixture) {
	t.Helper()
	parkF01MCPApproval(t, ctx, fixture.store, fixture.broker, fixture.claimed, fixture.agent, fixture.call)
	details, err := fixture.store.GetTask(ctx, fixture.claimed.ID, fixture.claimed.OwnerID)
	if err != nil || details.PendingRequest == nil {
		t.Fatalf("read pending MCP approval = %#v, %v", details.PendingRequest, err)
	}
	if err := fixture.tasks.RespondToPendingRequest(ctx, fixture.principal, fixture.claimed.ID,
		details.PendingRequest.ID, details.PendingRequest.Version, task.PendingDecisionApprove,
		"mcp-approval-"+fixture.claimed.ID); err != nil {
		t.Fatalf("approve exact MCP call: %v", err)
	}
	claimed, found, err := fixture.store.ClaimNextTask(ctx, "f02-mcp-approved-worker", time.Minute)
	if err != nil || !found || claimed.ID != fixture.claimed.ID {
		t.Fatalf("reclaim approved MCP task = %#v, found=%t, err=%v", claimed, found, err)
	}
	fixture.claimed, fixture.agent = startF01MCPTestAgent(t, ctx, fixture.store, claimed, "f02-after")
	fixture.call.TaskFence = cloudDSHModelFencePointer(fixture.agent.fence, fixture.claimed.AgentSessionID,
		fixture.claimed.CheckpointThroughSequence, cloudDSHTaskRevision(fixture.claimed))
}

func TestCloudTaskMCPWorkspaceFence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("live Workspace file access requires Linux openat2")
	}
	t.Run("unchanged_workspace_allows_call", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		f := newF02MCPWorkspaceFixture(t, ctx)
		approveF02MCPCall(t, ctx, &f)
		result, err := f.broker.Execute(ctx, f.claimed, f.call)
		if err != nil || result.Status != app.AgentToolSucceeded || f.provider.remoteCalls.Load() != 1 {
			t.Fatalf("unchanged Workspace MCP = %#v err=%v calls=%d", result, err, f.provider.remoteCalls.Load())
		}
	})

	t.Run("workspace_change_before_dispatch_blocks_call", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		f := newF02MCPWorkspaceFixture(t, ctx)
		approveF02MCPCall(t, ctx, &f)
		committed, err := f.sync.CommitSyncSession(ctx, f.syncPrincipal, f.workspaceID, f.sessionID, "f02-mcp-workspace-commit")
		if err != nil || committed.State != workspace.SyncCompleted || committed.TargetRevision != 1 {
			t.Fatalf("commit external Workspace change = %#v err=%v", committed, err)
		}
		before, err := f.store.GetTask(ctx, f.claimed.ID, f.claimed.OwnerID)
		if err != nil || before.Task.Status != task.StatusRunning || before.Task.InputRevision == nil || *before.Task.InputRevision != 0 {
			t.Fatalf("Task before MCP dispatch = %#v err=%v", before.Task, err)
		}
		result, callErr := f.broker.Execute(ctx, f.claimed, f.call)
		if got := f.provider.remoteCalls.Load(); got != 0 {
			t.Errorf("MCP reached its in-process provider after Workspace revision changed: calls=%d result=%#v err=%v", got, result, callErr)
		}
		after, err := f.store.GetTask(ctx, f.claimed.ID, f.claimed.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		if domain.CodeOf(callErr) != domain.CodeWorkspaceConflict &&
			(after.Task.Status != task.StatusWaitingUser || after.Task.WaitingReason != "workspace_input_changed") {
			t.Errorf("expected a Workspace conflict or stale-input pause, got result=%#v err=%v task=%s reason=%s", result, callErr, after.Task.Status, after.Task.WaitingReason)
		}
	})

	t.Run("inflight_mcp_blocks_workspace_change", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		f := newF02MCPWorkspaceFixture(t, ctx)
		approveF02MCPCall(t, ctx, &f)
		f.provider.started = make(chan struct{}, 1)
		release := make(chan struct{})
		f.provider.release = release
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		var goroutines sync.WaitGroup
		defer func() {
			unblock()
			cancel()
			goroutines.Wait()
		}()
		type callResult struct {
			result app.AgentToolResult
			err    error
		}
		callDone := make(chan callResult, 1)
		goroutines.Add(1)
		go func() {
			defer goroutines.Done()
			result, err := f.broker.Execute(ctx, f.claimed, f.call)
			callDone <- callResult{result, err}
		}()
		select {
		case <-f.provider.started:
		case result := <-callDone:
			t.Fatalf("MCP did not reach the in-process provider: result=%#v err=%v", result.result, result.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		operation, err := f.store.GetMCPConnectorOperation(ctx, f.claimed.OwnerID, f.claimed.ID, f.connectorID, f01OperationKey(f.call.CallID))
		if err != nil || operation.Status != task.OperationDispatched || f.provider.remoteCalls.Load() != 1 {
			t.Fatalf("in-flight MCP operation = %#v err=%v calls=%d", operation, err, f.provider.remoteCalls.Load())
		}
		type commitResult struct {
			session workspace.SyncSession
			err     error
		}
		commitDone := make(chan commitResult, 1)
		goroutines.Add(1)
		go func() {
			defer goroutines.Done()
			session, err := f.sync.CommitSyncSession(ctx, f.syncPrincipal, f.workspaceID, f.sessionID, "f02-mcp-workspace-commit")
			commitDone <- commitResult{session, err}
		}()
		var earlyResult commitResult
		var completedEarly bool
		select {
		case <-f.commit.entered:
		case earlyResult = <-commitDone:
			select {
			case <-f.commit.entered:
				completedEarly = true
			default:
				t.Fatalf("Workspace commit did not reach Store: session=%#v err=%v", earlyResult.session, earlyResult.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if !completedEarly {
			select {
			case earlyResult = <-commitDone:
				completedEarly = true
			case <-time.After(500 * time.Millisecond):
			}
		}
		if completedEarly && domain.CodeOf(earlyResult.err) != domain.CodeWorkspaceBusy {
			t.Errorf("Workspace commit completed while MCP call was in flight: state=%s revision=%d err=%v", earlyResult.session.State, earlyResult.session.TargetRevision, earlyResult.err)
		}
		current, err := f.store.GetWorkspace(ctx, f.workspaceID)
		if err != nil || current.Revision != 0 {
			t.Errorf("Workspace changed before MCP call settled: revision=%d err=%v", current.Revision, err)
		}
		unblock()
		select {
		case result := <-callDone:
			if result.err != nil || result.result.Status != app.AgentToolSucceeded {
				t.Errorf("settle MCP call = %#v err=%v", result.result, result.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if !completedEarly {
			select {
			case earlyResult = <-commitDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		if domain.CodeOf(earlyResult.err) != domain.CodeWorkspaceBusy {
			t.Fatalf("Workspace commit during MCP call = %#v err=%v; want workspace_busy", earlyResult.session, earlyResult.err)
		}
		committed, err := f.sync.CommitSyncSession(ctx, f.syncPrincipal, f.workspaceID, f.sessionID, "f02-mcp-workspace-commit")
		if err != nil || committed.State != workspace.SyncCompleted || committed.TargetRevision != 1 {
			t.Fatalf("Workspace retry after MCP settled = %#v err=%v", committed, err)
		}
	})
}

func TestCloudTaskMCPGrantRevocationBeforeAndAfterDispatch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("live Workspace file access requires Linux openat2")
	}
	for _, inFlight := range []bool{false, true} {
		name := "before_dispatch"
		if inFlight {
			name = "after_dispatch"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			f := newF02MCPWorkspaceFixture(t, ctx)
			approveF02MCPCall(t, ctx, &f)
			grants, err := f.store.ListTaskMCPConnectorGrants(ctx, f.claimed.OwnerID, f.claimed.ID)
			if err != nil || len(grants) != 1 || grants[0].ConnectorID != f.connectorID {
				t.Fatalf("read MCP grant: %+v err=%v", grants, err)
			}
			revoke := func() {
				t.Helper()
				if _, err := f.store.RevokeTaskMCPConnectorGrant(ctx, f.claimed.OwnerID, f.claimed.ID, f.connectorID, grants[0].GrantVersion); err != nil {
					t.Fatalf("revoke MCP grant: %v", err)
				}
			}
			if !inFlight {
				revoke()
				result, err := f.broker.Execute(ctx, f.claimed, f.call)
				if err != nil || result.Status != app.AgentToolFailed || f.provider.remoteCalls.Load() != 0 {
					t.Fatalf("revoked MCP connector reached provider: result=%+v err=%v calls=%d", result, err, f.provider.remoteCalls.Load())
				}
				return
			}
			f.provider.started = make(chan struct{}, 1)
			release := make(chan struct{})
			f.provider.release = release
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(release) })
			type callResult struct {
				result app.AgentToolResult
				err    error
			}
			done := make(chan callResult, 1)
			go func() {
				result, err := f.broker.Execute(ctx, f.claimed, f.call)
				done <- callResult{result: result, err: err}
			}()
			select {
			case <-f.provider.started:
			case result := <-done:
				t.Fatalf("MCP call did not reach synthetic provider: result=%+v err=%v", result.result, result.err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			operationKey := f01OperationKey(f.call.CallID)
			operation, err := f.store.GetMCPConnectorOperation(ctx, f.claimed.OwnerID, f.claimed.ID, f.connectorID, operationKey)
			if err != nil || operation.Status != task.OperationDispatched {
				t.Fatalf("in-flight MCP ledger: %+v err=%v", operation, err)
			}
			revoke()
			operation, err = f.store.GetMCPConnectorOperation(ctx, f.claimed.OwnerID, f.claimed.ID, f.connectorID, operationKey)
			if err != nil || !operation.CancelRequested || operation.Status != task.OperationDispatched {
				t.Fatalf("in-flight revocation did not request cancellation: %+v err=%v", operation, err)
			}
			releaseOnce.Do(func() { close(release) })
			result := <-done
			if result.err != nil || result.result.Status != app.AgentToolNeedsUser {
				t.Fatalf("revoked in-flight result was delivered: result=%+v err=%v", result.result, result.err)
			}
			operation, err = f.store.GetMCPConnectorOperation(ctx, f.claimed.OwnerID, f.claimed.ID, f.connectorID, operationKey)
			if err != nil || operation.Status != task.OperationUnknown || f.provider.remoteCalls.Load() != 1 {
				t.Fatalf("revoked in-flight result was not preserved as unknown: %+v err=%v calls=%d", operation, err, f.provider.remoteCalls.Load())
			}
		})
	}
}

func TestCloudTaskMCPConnectorSurvivesNodeRestartWithoutRedispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x39}, 32))
	if err != nil {
		t.Fatal(err)
	}
	auditService, err := app.NewAuditService(store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(store, store, store, auditService, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 5, LoginWindow: time.Minute,
	}, f01DefaultHosts{})
	if err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, createF01Session(t, ctx, store, owner.ID))
	if err != nil || principal.Kind != identity.KindSession {
		t.Fatalf("verify task session = %#v, %v", principal, err)
	}
	connectorService, err := app.NewMCPConnectorService(store, sealer, "https://portal.example.test/api/mcp/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	connector, err := connectorService.Create(ctx, principal, app.CreateMCPConnectorCommand{
		Name: "Local MCP test", EndpointURL: "https://connector.example.test/mcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	connector, err = connectorService.SetEnabled(ctx, principal, connector.ID, true, app.MCPConnectorRevisionCommand{ExpectedRevision: connector.Revision})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	submitted, err := tasks.Submit(ctx, principal, app.SubmitTaskCommand{
		ModelID: "p1234567", Objective: "Look up the record and summarize it.",
		Budget:          task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000},
		MCPConnectorIDs: []string{connector.ID}, IdempotencyKey: "f01-mcp-node-restart-001",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "f01-mcp-node-worker", 30*time.Second)
	if err != nil || !found || claimed.ID != submitted.Task.ID {
		t.Fatalf("claim MCP task = id %s found=%t err=%v", claimed.ID, found, err)
	}
	claimed, approvalAgent := startF01MCPTestAgent(t, ctx, store, claimed, "f01-before")

	blocks, err := workspacefs.Open(filepath.Join(t.TempDir(), "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := blocks.Close(); err != nil {
			t.Errorf("close unused Workspace block store: %v", err)
		}
	}()
	workspaceSync, err := app.NewWorkspaceSyncService(store, blocks, 0, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	runtimeControl, err := app.NewRuntimeControl(store, f01SandboxRouter{}, sealer)
	if err != nil {
		t.Fatal(err)
	}
	runtimeTools, err := app.NewRuntimeToolExecutor(store, credentials, runtimeControl, runtimeControl, workspaceSync)
	if err != nil {
		t.Fatal(err)
	}
	provider := newF01LocalMCPProvider()
	personalData, err := app.NewPersonalMutationService(store)
	if err != nil {
		t.Fatal(err)
	}
	personalSync, err := app.NewPersonalSyncService(store, bytes.Repeat([]byte{0x29}, 32))
	if err != nil {
		t.Fatal(err)
	}
	goals, err := app.NewGoalService(personalData, store)
	if err != nil {
		t.Fatal(err)
	}
	personalQuota, err := app.NewPersonalDataQuotaService(store)
	if err != nil {
		t.Fatal(err)
	}
	personalFiles, err := app.NewPersonalAttachmentService(store, personalQuota)
	if err != nil {
		t.Fatal(err)
	}
	recordCapture, err := app.NewRecordCaptureService(store)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewCloudDSHToolBrokerWithPersonalData(store, runtimeTools, connectorService, provider,
		recordCapture, personalData, personalSync, goals, personalFiles, nil)
	if err != nil {
		t.Fatal(err)
	}
	definitions, err := broker.Definitions(ctx, claimed)
	if err != nil {
		t.Fatal(err)
	}
	var mcpToolName string
	for _, definition := range definitions {
		if definition.Name == "mcp_call" {
			mcpToolName = definition.Name
			break
		}
	}
	if mcpToolName == "" {
		t.Fatal("the test MCP connector did not expose a tool")
	}
	discoverF01MCPTool(t, ctx, broker, claimed, connector.ID)
	approvalCall := f01SelectedMCPCall(t, "f01-mcp-call-001", connector.ID, "test record")
	parkF01MCPApproval(t, ctx, store, broker, claimed, approvalAgent, approvalCall)
	approvalDetails, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || approvalDetails.PendingRequest == nil {
		t.Fatalf("read MCP restart test approval = %#v, %v", approvalDetails.PendingRequest, err)
	}
	if err := tasks.RespondToPendingRequest(ctx, principal, claimed.ID, approvalDetails.PendingRequest.ID,
		approvalDetails.PendingRequest.Version, task.PendingDecisionApprove, "f01-mcp-approved-call-001"); err != nil {
		t.Fatalf("approve exact MCP restart test call: %v", err)
	}
	claimed, found, err = store.ClaimNextTask(ctx, "f01-mcp-node-approved-worker", 30*time.Second)
	if err != nil || !found || claimed.ID != submitted.Task.ID {
		t.Fatalf("reclaim approved MCP task = %#v, found=%t, err=%v", claimed, found, err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("local Node is unavailable; the real dsh subprocess cannot run")
	}
	node, err = filepath.Abs(node)
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "runtime", "morde-cloud-runtime", "bin.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath(node); err != nil {
		t.Fatalf("locate Node executable: %v", err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("locate real morde-cloud-runtime entrypoint: %v", err)
	}
	stopKey := bytes.Repeat([]byte{0x41}, 32)
	instances, conversationRuntimeManager, supervisor := newF01ConversationRuntime(t, store, node, script, "f01-mcp-restart-supervisor", stopKey)
	checkpoints, err := app.NewAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	checkpointCapture := &f01MCPCheckpointCapture{CloudDSHCheckpoints: checkpoints}
	model := &f01MCPRestartModel{connectorID: connector.ID}
	interruptingTools := &f01InterruptAfterMCPDispatch{inner: broker, supervisor: supervisor}
	firstRun, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{
		ToolCapabilities: cloudDSHTestToolCapability{allowed: true}, SupervisorID: "f01-mcp-restart-supervisor", AccountRuntimes: conversationRuntimeManager,
		Instances: instances, Checkpoints: checkpointCapture, Models: model, Tools: interruptingTools,
	})
	if err != nil {
		t.Fatal(err)
	}
	firstRunErr := firstRun.ExecuteTask(ctx, claimed)
	if firstRunErr == nil {
		t.Fatal("first dsh worker unexpectedly survived the injected process interruption")
	}
	if !interruptingTools.interrupted.Load() {
		t.Fatalf("the interruption did not occur after the MCP ledger committed: err=%v model_calls=%d provider_calls=%d dsh_frames=%s",
			firstRunErr, model.callCount(), provider.remoteCalls.Load(), supervisor.output())
	}
	if hasProof, events := checkpointCapture.inspectMordeMemoryContext(); !hasProof {
		t.Fatalf("first DSH checkpoint did not retain the authenticated Morde personal context; events=%v", events)
	}
	operationKey := f01OperationKey("f01-mcp-call-001")
	operation, err := store.GetMCPConnectorOperation(ctx, owner.ID, submitted.Task.ID, connector.ID, operationKey)
	if err != nil || operation.Status != task.OperationSucceeded || operation.Result == "" {
		t.Fatalf("persisted MCP operation after interruption = %#v, %v", operation, err)
	}
	if provider.remoteCalls.Load() != 1 {
		t.Fatalf("local MCP provider calls after first run = %d, want 1", provider.remoteCalls.Load())
	}
	afterInterruption, err := store.GetTask(ctx, submitted.Task.ID, owner.ID)
	if err != nil || afterInterruption.Task.AgentSessionID == "" || afterInterruption.Task.AgentGeneration < 1 ||
		afterInterruption.Task.CheckpointThroughSequence < 0 || len(afterInterruption.Task.CheckpointDigest) != 32 {
		t.Fatalf("persisted dsh recovery point after interruption = %#v, %v", afterInterruption.Task, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE account_agent_runtimes SET lease_expires_at=clock_timestamp()-interval '1 second'
		WHERE conversation_id=$1`, submitted.Conversation.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, submitted.Task.ID); err != nil {
		t.Fatalf("expire Task lease after restart (status=%s reason=%s owner=%q version=%d expiry=%s): %v", afterInterruption.Task.Status,
			afterInterruption.Task.WaitingReason, afterInterruption.Task.Lease.Owner, afterInterruption.Task.Lease.Version,
			afterInterruption.Task.Lease.ExpiresAt, err)
	}
	secondRun, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{
		ToolCapabilities: cloudDSHTestToolCapability{allowed: true}, SupervisorID: "f01-mcp-restart-supervisor", AccountRuntimes: conversationRuntimeManager,
		Instances: instances, Checkpoints: checkpointCapture, Models: model, Tools: broker,
	})
	if err != nil {
		t.Fatal(err)
	}
	recoveryWorker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store, Executor: secondRun, WorkerID: "f01-mcp-node-recovery", LeaseDuration: 30 * time.Second,
		PollInterval: 10 * time.Millisecond, MaxConcurrentTasks: 1, MaxConcurrentTasksPerOwner: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	recoveryCtx, stopRecovery := context.WithCancel(ctx)
	recoveryDone := make(chan error, 1)
	go func() { recoveryDone <- recoveryWorker.Run(recoveryCtx) }()
	recoveryDeadline := time.NewTimer(20 * time.Second)
	defer recoveryDeadline.Stop()
	recoveryPoll := time.NewTicker(10 * time.Millisecond)
	defer recoveryPoll.Stop()
	for {
		details, err := store.GetTask(ctx, submitted.Task.ID, owner.ID)
		if err != nil {
			stopRecovery()
			t.Fatalf("read Task recovered by new TaskWorker: %v", err)
		}
		if details.Task.Lease.Owner == "f01-mcp-node-recovery" && model.callCount() >= 2 &&
			details.Task.CheckpointThroughSequence > afterInterruption.Task.CheckpointThroughSequence &&
			details.Task.AgentGeneration > afterInterruption.Task.AgentGeneration {
			break
		}
		select {
		case workerErr := <-recoveryDone:
			stopRecovery()
			t.Fatalf("new TaskWorker stopped before recovering the MCP Task: %v", workerErr)
		case <-recoveryDeadline.C:
			stopRecovery()
			if workerErr := <-recoveryDone; workerErr != nil && !errors.Is(workerErr, context.Canceled) {
				t.Errorf("stop recovered TaskWorker after timeout: %v", workerErr)
			}
			t.Fatalf("new TaskWorker did not recover the MCP Task: model_calls=%d", model.callCount())
		case <-recoveryPoll.C:
		case <-ctx.Done():
			stopRecovery()
			if workerErr := <-recoveryDone; workerErr != nil && !errors.Is(workerErr, context.Canceled) {
				t.Errorf("stop recovered TaskWorker after context cancellation: %v", workerErr)
			}
			t.Fatalf("wait for new TaskWorker recovery: %v", ctx.Err())
		}
	}
	stopRecovery()
	if workerErr := <-recoveryDone; !errors.Is(workerErr, context.Canceled) {
		t.Fatalf("stop recovered TaskWorker = %v, want context cancellation", workerErr)
	}
	operation, err = store.GetMCPConnectorOperation(ctx, owner.ID, submitted.Task.ID, connector.ID, operationKey)
	if err != nil || operation.Status != task.OperationSucceeded || provider.remoteCalls.Load() != 1 || model.callCount() != 2 {
		t.Fatalf("MCP recovery duplicated side effects or lost the result: operation=%#v err=%v provider_calls=%d model_calls=%d",
			operation, err, provider.remoteCalls.Load(), model.callCount())
	}
	details, err := store.GetTask(ctx, submitted.Task.ID, owner.ID)
	if err != nil || details.Task.Lease.Owner != "f01-mcp-node-recovery" ||
		details.Task.CheckpointThroughSequence <= afterInterruption.Task.CheckpointThroughSequence ||
		details.Task.AgentGeneration <= afterInterruption.Task.AgentGeneration {
		t.Fatalf("TaskWorker recovery did not retain its claim and commit a new checkpoint/Agent generation: task=%#v err=%v", details.Task, err)
	}
}

type f01InterruptAfterMCPDispatch struct {
	inner       *app.CloudDSHToolBroker
	supervisor  *f01CapturingSupervisor
	interrupted atomic.Bool
}

func (tools *f01InterruptAfterMCPDispatch) Definitions(ctx context.Context, value task.Task) ([]app.AgentToolDefinition, error) {
	return tools.inner.Definitions(ctx, value)
}

func (tools *f01InterruptAfterMCPDispatch) Execute(ctx context.Context, value task.Task, call app.ModelToolCall) (app.AgentToolResult, error) {
	result, err := tools.inner.Execute(ctx, value, call)
	if err == nil && call.Name == "mcp_call" && tools.interrupted.CompareAndSwap(false, true) {
		tools.supervisor.child.mu.Lock()
		cmd := tools.supervisor.child.cmd
		tools.supervisor.child.mu.Unlock()
		if cmd == nil || cmd.Process == nil {
			return app.AgentToolResult{}, errors.New("dsh child is unavailable for restart test")
		}
		if err := cmd.Process.Kill(); err != nil {
			return app.AgentToolResult{}, err
		}
	}
	return result, err
}

func (tools *f01InterruptAfterMCPDispatch) Reconcile(ctx context.Context, value task.Task, call app.ModelToolCall, expected *string) (app.AgentToolResult, error) {
	return tools.inner.Reconcile(ctx, value, call, expected)
}

func (tools *f01InterruptAfterMCPDispatch) PauseRecovery(ctx context.Context, value task.Task) error {
	return tools.inner.PauseRecovery(ctx, value)
}

func (tools *f01InterruptAfterMCPDispatch) InitialContext(ctx context.Context, value task.Task) (string, error) {
	return tools.inner.InitialContext(ctx, value)
}

func (tools *f01InterruptAfterMCPDispatch) ValidatePersonalMemoryProof(ctx context.Context, value task.Task, proof string,
	versions []app.CloudDSHMemoryVersion) error {
	return tools.inner.ValidatePersonalMemoryProof(ctx, value, proof, versions)
}

func (tools *f01InterruptAfterMCPDispatch) CloudDSHPersonalMemoryProofEnabled() bool {
	return tools.inner.CloudDSHPersonalMemoryProofEnabled()
}

func (tools *f01InterruptAfterMCPDispatch) PausePersonalMemoryRecovery(ctx context.Context, value task.Task) error {
	return tools.inner.PausePersonalMemoryRecovery(ctx, value)
}

type f01LocalMCPProvider struct {
	server      *sdk.Server
	remoteCalls atomic.Int32
	started     chan struct{}
	release     <-chan struct{}
}

func newF01LocalMCPProvider() *f01LocalMCPProvider {
	provider := &f01LocalMCPProvider{server: sdk.NewServer(&sdk.Implementation{Name: "f01-local-mcp", Version: "1"}, nil)}
	provider.server.AddTool(&sdk.Tool{
		Name: "lookup", Description: "Look up a record.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
	}, func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		provider.remoteCalls.Add(1)
		if provider.started != nil {
			select {
			case provider.started <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if provider.release != nil {
			select {
			case <-provider.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &sdk.CallToolResult{
			Content:           []sdk.Content{&sdk.TextContent{Text: "one record"}},
			StructuredContent: map[string]any{"record_id": "R-17"},
		}, nil
	})
	return provider
}

func (provider *f01LocalMCPProvider) session(ctx context.Context) (*sdk.ClientSession, func(), error) {
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	serverSession, err := provider.server.Connect(ctx, serverTransport, nil)
	if err != nil {
		return nil, nil, err
	}
	clientSession, err := sdk.NewClient(&sdk.Implementation{Name: "f01-local-client", Version: "1"}, nil).
		Connect(ctx, clientTransport, nil)
	if err != nil {
		_ = serverSession.Close()
		return nil, nil, err
	}
	return clientSession, func() {
		_ = clientSession.Close()
		_ = serverSession.Close()
	}, nil
}

func (provider *f01LocalMCPProvider) ListTools(ctx context.Context, _ string, _ http.Header) ([]app.MCPConnectorToolDefinition, error) {
	session, closeSession, err := provider.session(ctx)
	if err != nil {
		return nil, err
	}
	defer closeSession()
	result, err := session.ListTools(ctx, &sdk.ListToolsParams{})
	if err != nil {
		return nil, err
	}
	tools := make([]app.MCPConnectorToolDefinition, 0, len(result.Tools))
	for _, tool := range result.Tools {
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			return nil, err
		}
		tools = append(tools, app.MCPConnectorToolDefinition{
			Name: tool.Name, Description: tool.Description, InputSchema: schema,
		})
	}
	return tools, nil
}

func (provider *f01LocalMCPProvider) CallTool(ctx context.Context, _ string, _ http.Header, name string, arguments json.RawMessage) (app.MCPConnectorToolResult, error) {
	var values map[string]any
	if err := json.Unmarshal(arguments, &values); err != nil {
		return app.MCPConnectorToolResult{}, err
	}
	session, closeSession, err := provider.session(ctx)
	if err != nil {
		return app.MCPConnectorToolResult{}, err
	}
	defer closeSession()
	result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: values})
	if err != nil {
		return app.MCPConnectorToolResult{}, err
	}
	output := app.MCPConnectorToolResult{IsError: result.IsError}
	if result.StructuredContent != nil {
		output.StructuredContent, err = json.Marshal(result.StructuredContent)
		if err != nil {
			return app.MCPConnectorToolResult{}, err
		}
	}
	for _, content := range result.Content {
		if text, ok := content.(*sdk.TextContent); ok {
			output.Text = append(output.Text, text.Text)
		}
	}
	return output, nil
}

type f01MCPRestartModel struct {
	mu          sync.Mutex
	calls       int
	connectorID string
}

func (model *f01MCPRestartModel) callCount() int {
	model.mu.Lock()
	defer model.mu.Unlock()
	return model.calls
}

func (model *f01MCPRestartModel) Complete(_ context.Context, call app.ModelCall) (app.ModelResponse, error) {
	model.mu.Lock()
	defer model.mu.Unlock()
	model.calls++
	usage := app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 2}
	if model.calls == 1 {
		var request struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(call.RawRequest, &request); err != nil {
			return app.ModelResponse{}, err
		}
		for _, tool := range request.Tools {
			if tool.Name == "mcp_call" {
				arguments, err := json.Marshal(map[string]any{"connector_id": model.connectorID, "tool_name": "lookup", "arguments": map[string]string{"query": "test record"}})
				if err != nil {
					return app.ModelResponse{}, err
				}
				return app.ModelResponse{StopReason: "tool_calls", Usage: usage, ToolCalls: []app.ModelToolCall{{
					CallID: "f01-mcp-call-001", Name: tool.Name, Arguments: string(arguments),
				}}}, nil
			}
		}
		return app.ModelResponse{}, errors.New("MCP tool was not offered to the model")
	}
	if model.calls == 2 {
		var request struct {
			Messages []struct {
				Role       string `json:"role"`
				ToolCallID string `json:"toolCallId"`
				Content    []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(call.RawRequest, &request); err != nil {
			return app.ModelResponse{}, err
		}
		for _, message := range request.Messages {
			if message.Role == "tool" && message.ToolCallID == "f01-mcp-call-001" && len(message.Content) > 0 &&
				strings.Contains(message.Content[0].Text, "R-17") {
				return app.ModelResponse{Text: "Found record R-17.", StopReason: "stop", Usage: usage}, nil
			}
		}
		return app.ModelResponse{}, errors.New("recovered MCP result was not included in the next model request")
	}
	return app.ModelResponse{}, errors.New("unexpected dsh model call")
}

var _ app.MCPConnectorToolClient = (*f01LocalMCPProvider)(nil)
