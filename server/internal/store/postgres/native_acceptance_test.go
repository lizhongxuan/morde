package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/template"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage"
	"morde/server/internal/storage/workspacefs"
	"morde/server/internal/worker"
)

type nativeAcceptanceWorkspaceCurrentDeleter struct{}

func (nativeAcceptanceWorkspaceCurrentDeleter) Delete(context.Context, string, string) error {
	return nil
}

const (
	nativeDesktopAcceptanceEnv         = "MORDE_NATIVE_ACCEPTANCE"
	nativeDesktopA02CandidateAcceptEnv = "MORDE_NATIVE_A02_CANDIDATE_ACCEPTANCE"
)

// Opt-in native smoke test: a loopback Portal backed by a disposable PostgreSQL database.
func TestNativeDesktopAcceptance(t *testing.T) {
	a02CandidateAcceptance := os.Getenv(nativeDesktopA02CandidateAcceptEnv) == "1"
	if os.Getenv(nativeDesktopAcceptanceEnv) != "1" && !a02CandidateAcceptance {
		t.Skip("set MORDE_NATIVE_ACCEPTANCE=1 or MORDE_NATIVE_A02_CANDIDATE_ACCEPTANCE=1 to run the interactive desktop acceptance")
	}
	store, credentials, clients, owner := clientLoginFixture(t)
	ctx := context.Background()
	if !a02CandidateAcceptance {
		admin, err := store.GetUserByID(ctx, owner.ID)
		if err != nil {
			t.Fatal(err)
		}
		admin.Role = identity.RoleAdmin
		owner, err = store.UpdateUser(ctx, "system", admin.Status, admin)
		if err != nil {
			t.Fatal(err)
		}
	}
	audit, err := app.NewAuditService(store)
	if err != nil {
		t.Fatal(err)
	}
	users, err := app.NewUserService(store, store)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := workspacefs.Open(filepath.Join(t.TempDir(), "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocks.Close() })
	capacity, err := storage.NewWorkspaceCapacity(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	workspaces, err := app.NewWorkspaceService(store, blocks, nativeAcceptanceWorkspaceCurrentDeleter{}, capacity, audit, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	syncService, err := app.NewWorkspaceSyncService(store, blocks, 0, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := app.NewTokenService(store, audit, 24*time.Hour, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	notifications, err := app.NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	model := nativeAcceptanceModel{}
	models, err := app.NewModelConnectionService(store, sealer, model, []string{"example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	login, err := credentials.Login(ctx, owner.Name, "client-password-123", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, login.Credential)
	if err != nil {
		t.Fatal(err)
	}
	enableTaskExecutionForTest(t, store, principal)
	checked, err := models.Create(ctx, principal, app.ModelConnectionCommand{
		Name: "本地验收模型", BaseURL: "https://example.invalid/v1", ModelName: "morde-local-qa", APIKey: "synthetic-test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO model_account_budgets(owner_id,token_limit,max_concurrent) VALUES ($1,50000,2)`, owner.ID); err != nil {
		t.Fatal(err)
	}
	modelGateway, err := app.NewModelGatewayService(store, models, model)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := modelGateway.CheckModelCapability(ctx, principal, checked.ID, "native-model-probe-0001", "all"); err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(store, credentials, models)
	if err != nil {
		t.Fatal(err)
	}
	conversations, err := app.NewConversationService(store, credentials)
	if err != nil {
		t.Fatal(err)
	}
	var candidateObservations api.TaskCandidateObservationService
	var a02Candidate nativeA02CandidateFixture
	if a02CandidateAcceptance {
		if err := tasks.SetTaskAgentActivitySealer(sealer); err != nil {
			t.Fatal(err)
		}
		candidateObservations, err = app.NewTaskCandidateObservationService(store)
		if err != nil {
			t.Fatal(err)
		}
		a02Candidate = seedNativeA02Candidate(t, ctx, store, conversations, principal, sealer)
	}
	serviceInstanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatalf("read service instance for native acceptance API: %v", err)
	}
	taskWorker, err := worker.NewTaskWorker(worker.TaskWorkerOptions{
		Store: store, Executor: taskChatCompatTestExecutor{store: store}, WorkerID: "native-acceptance-task",
		LeaseDuration: time.Minute, PollInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	workerDone := make(chan error, 1)
	go func() { workerDone <- taskWorker.Run(workerCtx) }()
	t.Cleanup(func() {
		cancelWorker()
		if err := <-workerDone; !errors.Is(err, context.Canceled) {
			t.Errorf("stop native acceptance task worker: %v", err)
		}
	})
	hosts := nativeAcceptanceHosts{}
	onboarding, err := app.NewOnboardingService(store, hosts, models, "small")
	if err != nil {
		t.Fatal(err)
	}
	portalRoot := t.TempDir()
	if err := os.CopyFS(portalRoot, os.DirFS("../../../../web/portal/dist")); err != nil {
		t.Fatalf("build the current Portal first: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	downloadName := "morde-desktop-0.0.0-localtest-linux-x64.AppImage"
	downloadBytes := []byte("Morde local download acceptance fixture\n")
	downloadDir := filepath.Join(portalRoot, "downloads", "files")
	if err := os.MkdirAll(downloadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(downloadDir, downloadName), downloadBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(downloadBytes)
	manifest, err := json.Marshal(map[string]any{
		"schema_version": 3, "version": "0.0.0-localtest", "portal_url": "http://" + listener.Addr().String() + "/",
		"artifacts": []any{map[string]any{
			"platform": "linux", "architecture": "x64", "filename": downloadName,
			"download_url": "/downloads/files/" + downloadName, "bytes": len(downloadBytes), "sha256": hex.EncodeToString(digest[:]),
			"acceptance": map[string]any{
				"status": "verified", "verified_at": "2026-10-27T00:00:00.000Z", "evidence_ref": "local-native-download-fixture",
				"signature_status": "not_applicable", "capabilities": []string{"install", "launch_idle_network", "user_web_workbench", "workspace_sync_recovery", "update", "uninstall"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(portalRoot, "downloads", "manifest.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	portalFiles := os.DirFS(portalRoot)
	router, err := api.New(api.Deps{
		Hosts: hosts, HostSharing: nativeAcceptanceSharing{}, TLSAuthorizer: nativeAcceptanceTLS{}, Verifier: credentials,
		Auth: nativeAcceptanceAuth{credentials: credentials, users: users}, ClientLogin: clients,
		WorkspaceOps: workspaces, WorkspaceSync: syncService, Tokens: nativeAcceptanceTokens{tokens},
		Notifications: notifications, ModelConnections: models, ModelGateway: modelGateway,
		Tasks: tasks, Conversations: conversations, Onboarding: onboarding,
		TaskCandidateObservations: candidateObservations,
		Templates:                 nativeAcceptanceTemplates{}, MCPDisabled: true,
	}, api.Options{
		Logger: zap.NewNop(), Metrics: prometheus.NewRegistry(), APIMaxBodyBytes: 16 << 20,
		MCPMaxBodyBytes: 16 << 20, SessionTTL: 12 * time.Hour, HostScheme: "http",
		PortalDomain: listener.Addr().String(), HostSuffix: "hosts.invalid", PreviewPortMin: 1024, PortalFiles: portalFiles,
		ServiceInstanceID: serviceInstanceID,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: router, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Shutdown(context.Background())
		if err := <-serverDone; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve test Portal: %v", err)
		}
	})
	stop := filepath.Join(t.TempDir(), "finish")
	downloadTarget := filepath.Join(t.TempDir(), downloadName)
	if a02CandidateAcceptance {
		t.Logf("A02_PC_LOCAL_PORTAL=%s TEST_USER=%s TEST_PASSWORD=client-password-123 CONVERSATION_ID=%s TASK_ID=%s TASK_REVISION=%d PLAN_REVISION=%d REQUIREMENT_ID=%s STEP_ID=%s STOP_FILE=%s",
			"http://"+listener.Addr().String(), owner.Name, a02Candidate.ConversationID, a02Candidate.TaskID,
			a02Candidate.TaskRevision, a02Candidate.PlanRevision, a02Candidate.RequirementID, a02Candidate.StepID, stop)
		t.Log("请在实际 morde-pc 登录本机服务，打开合成候选 Task，检查工作项中的对话入口与长对话滚动，确认没有技术验收表单、结果整理或验证依据模块。完成手工检查后创建 STOP_FILE。合成记录不是可信 Runner 或 C07 验收证据。")
		waitForNativeA02CandidateInspection(t, stop, 15*time.Minute)
		assertNativeA02CandidateUnchanged(t, ctx, store, a02Candidate)
		return
	}
	t.Logf("LOCAL_PORTAL=%s TEST_USER=%s DOWNLOAD_FILE=%s STOP_FILE=%s", "http://"+listener.Addr().String(), owner.Name, downloadTarget, stop)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	timeout := time.NewTimer(15 * time.Minute)
	defer timeout.Stop()
	for {
		select {
		case <-ticker.C:
			if _, err := os.Stat(stop); err == nil {
				goto verify
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
		case <-timeout.C:
			t.Fatal("interactive native acceptance timed out")
		}
	}

verify:
	file, err := os.ReadFile(downloadTarget)
	if err != nil || string(file) != string(downloadBytes) {
		t.Errorf("native download = %q, %v; want synthetic fixture", file, err)
	}
	for _, check := range []struct {
		name  string
		query string
		min   int
		max   int
	}{
		{"Task-backed chat replies", `SELECT count(*) FROM conversation_messages WHERE owner_id=$1 AND role='assistant' AND task_id IS NOT NULL`, 1, 1 << 30},
		{"user workspaces", `SELECT count(*) FROM workspaces WHERE owner_id=$1`, 1, 1 << 30},
		{"persistent chat tasks", `SELECT count(*) FROM tasks WHERE owner_id=$1 AND status='completed'`, 1, 1 << 30},
	} {
		var count int
		if err := store.pool.QueryRow(ctx, check.query, owner.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count < check.min || count > check.max {
			t.Errorf("%s = %d, want %d..%d", check.name, count, check.min, check.max)
		}
	}
}

type nativeA02CandidateFixture struct {
	ConversationID    string
	TaskID            string
	TaskRevision      int64
	PlanRevision      int64
	RequirementID     string
	StepID            string
	WorkspaceID       string
	WorkspaceRevision int64
}

func seedNativeA02Candidate(t *testing.T, ctx context.Context, store *Store,
	conversations *app.ConversationService, principal identity.Principal, sealer *app.Sealer) nativeA02CandidateFixture {
	t.Helper()
	if principal.Role != identity.RoleUser {
		t.Fatalf("A02 candidate observation acceptance requires a regular user principal, got role=%q", principal.Role)
	}
	serviceInstanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatalf("read service instance for A02 candidate fixture: %v", err)
	}
	sourceConversation, _, err := conversations.Create(ctx, principal, app.CreateConversationCommand{
		Title: "A02 原生候选观察", IdempotencyKey: "native-a02-candidate-conversation-01",
	})
	if err != nil {
		t.Fatalf("create A02 candidate acceptance conversation: %v", err)
	}
	token, err := store.GetTokenByID(ctx, principal.TokenID)
	if err != nil || token.OwnerID != principal.UserID || token.Kind != identity.KindSession || token.RevokedAt != nil {
		t.Fatalf("read A02 candidate route authorization token: token=%+v err=%v", token, err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher,capability_text,checked_at)
VALUES ('p1234567',$1,'A02 native acceptance fixture','http://127.0.0.1','fixture',decode(repeat('01',29),'hex'),true,clock_timestamp())`,
		principal.UserID); err != nil {
		t.Fatalf("create fixture model connection for A02 candidate Task: %v", err)
	}
	authorization := task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1,
		ExpiresAt: &token.ExpiresAt, Scopes: []string{string(identity.ScopeTaskRead), string(identity.ScopeTaskSubmit)}}
	route := routeActionsTestFixture{store: store, ownerID: principal.UserID, conversation: sourceConversation,
		instanceID: serviceInstanceID, authorization: authorization}
	fixture := createS03RunningAgentTask(t, route, "native-a02-candidate-observation", true)

	var workspaceID string
	var bindingVersion int64
	if err := store.pool.QueryRow(ctx, `SELECT workspace_id,binding_version FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).
		Scan(&workspaceID, &bindingVersion); err != nil {
		t.Fatalf("read A02 Task Host Workspace binding: %v", err)
	}
	workspaceValue, err := store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatalf("read A02 candidate Workspace: %v", err)
	}
	binding, err := store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatalf("read A02 candidate Workspace binding: %v", err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatalf("activate A02 candidate Workspace binding: %v", err)
		}
	}
	bindingVersion = binding.BindingVersion
	if binding.State != workspace.BindingActive {
		t.Fatalf("A02 candidate Workspace binding state=%q; want active", binding.State)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET applied_revision=desired_revision,
sync_state='healthy',sync_conflicts=ARRAY[]::text[] WHERE host_id=$1 AND workspace_id=$2`, fixture.host.ID, workspaceID); err != nil {
		t.Fatalf("mark A02 Host Workspace checkpoint healthy: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO host_runtime_heartbeats(host_id,runtime_generation,last_seen_at)
SELECT id,runtime_generation,clock_timestamp() FROM hosts WHERE id=$1
ON CONFLICT (host_id) DO UPDATE SET runtime_generation=EXCLUDED.runtime_generation,last_seen_at=EXCLUDED.last_seen_at`,
		fixture.host.ID); err != nil {
		t.Fatalf("refresh A02 Host runtime heartbeat: %v", err)
	}
	workspaceDigest := sha256.Sum256([]byte("native A02 candidate input"))
	if _, err := store.pool.Exec(ctx, `UPDATE tasks
SET workspace_id=$2,workspace_owner_id=$3,input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5
WHERE id=$1`, fixture.task.ID, workspaceID, principal.UserID, workspaceValue.Revision, workspaceDigest[:]); err != nil {
		t.Fatalf("bind A02 Task to its current Workspace candidate: %v", err)
	}
	current, err := store.GetTask(ctx, fixture.task.ID, principal.UserID)
	if err != nil || current.Task.CurrentRevision == nil {
		t.Fatalf("reload A02 Task candidate identity: task=%+v err=%v", current.Task, err)
	}
	var messageID, messageContent string
	if err := store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, fixture.task.ID).Scan(&messageID, &messageContent); err != nil {
		t.Fatalf("read A02 Task source message for candidate requirement: %v", err)
	}
	plan, requirementID := taskCandidateObservationPlan(t, current.Task, messageID, messageContent)
	current.Task = commitTaskPlanForStepBinding(t, fixture, plan, "call_native_a02_candidate_plan")
	checkpoints, err := app.NewAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	fence := app.AgentCheckpointFence{TaskID: fixture.task.ID, OwnerID: fixture.task.OwnerID, InitiatorID: fixture.task.InitiatorID,
		AgentInstanceID: fixture.fence.AgentInstanceID, AgentGeneration: fixture.fence.AgentGeneration,
		AgentSessionID: fixture.fence.AgentSessionID, AgentRootSessionID: fixture.fence.AgentSessionID,
		AuthorizationVersion: fixture.fence.AuthorizationVersion, LeaseOwner: fixture.fence.LeaseOwner,
		LeaseVersion: fixture.fence.LeaseVersion, EngineVersion: fixture.fence.EngineVersion, ProfileVersion: fixture.fence.ProfileVersion}
	if _, err := checkpoints.PendingMessages(ctx, fence); err != nil {
		t.Fatalf("bind native activity checkpoint messages: %v", err)
	}
	saveConversation := func(sequence int64, content string) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"header": map[string]string{"id": fence.AgentSessionID}, "from_seq": sequence,
			"events": []any{map[string]any{"seq": sequence, "type": "assistant/message", "data": map[string]any{
				"turn": sequence + 1, "message": map[string]any{"role": "assistant", "content": []map[string]string{{"type": "text", "text": content}}}}}}})
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(payload)
		if _, err := checkpoints.Save(ctx, app.AgentCheckpointCommand{Fence: fence, From: sequence, Through: sequence,
			Digest: digest[:], Payload: payload}); err != nil {
			t.Fatalf("save native synthetic activity checkpoint %d: %v", sequence, err)
		}
	}
	saveConversation(0, "本地合成对话：先核对任务。")
	callID := "call_native_a02_candidate_check"
	requestDigest := taskPlanStepTestDigest(`shell_exec:{"command":"go test native candidate outcome"}`)
	toolCall, operation := taskPlanStepOperationFixture(t, fixture, current.Task, callID, "shell_exec", requestDigest)
	operation.WorkspaceID, operation.BindingVersion = workspaceID, bindingVersion
	operation.InputRevision, operation.WorkspaceCheckpointRevision = current.Task.InputRevision, current.Task.WorkspaceCheckpointRevision
	createdOperation, replayed, err := store.CreateOperation(ctx, operation, current.Task.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create A02 candidate verification operation: operation=%+v replayed=%t err=%v", createdOperation, replayed, err)
	}
	stepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current.Task, toolCall,
		"native-a02-candidate-observation", task.StepSucceeded, "")
	if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, createdOperation,
		plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("dispatch A02 candidate verification operation: %v", err)
	}
	if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, createdOperation,
		0, "", task.OperationSucceeded)); err != nil {
		t.Fatalf("settle A02 candidate verification operation: %v", err)
	}
	saveConversation(1, "本地长对话开始。\n\n"+strings.Repeat("这是用于验证滚动的本地合成内容。\n\n", 45)+"本地长对话结束标记。")
	current, err = store.GetTask(ctx, fixture.task.ID, principal.UserID)
	if err != nil {
		t.Fatalf("reload A02 Task before completing its candidate outcome: %v", err)
	}
	var resultSequence int64
	if err := store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, fixture.task.ID).
		Scan(&resultSequence); err != nil {
		t.Fatalf("allocate A02 result step sequence: %v", err)
	}
	resultText := "The saved candidate result is visible."
	resultStepID := mustID(t, domain.NewStepID)
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.Task.ID, LeaseOwner: current.Task.Lease.Owner, LeaseVersion: current.Task.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: resultStepID, Result: resultText, Usage: current.Task.Usage,
		Steps: []task.Step{{ID: resultStepID, TaskID: current.Task.ID, Sequence: resultSequence,
			Kind: "result", Status: task.StepSucceeded, Title: "Complete A02 candidate outcome", Summary: resultText}},
		PublishResultMessage: true,
		Event:                task.Event{TaskID: current.Task.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	}); err != nil {
		t.Fatalf("complete A02 candidate Task and enqueue Review: %v", err)
	}
	var reviewState, validationState string
	var attempts, generation int64
	if err := store.pool.QueryRow(ctx, `SELECT state,validation_state,attempts,claim_generation
FROM task_validation_reviews WHERE task_id=$1 AND task_revision=$2`, fixture.task.ID, *current.Task.CurrentRevision).
		Scan(&reviewState, &validationState, &attempts, &generation); err != nil || reviewState != "pending" ||
		validationState != "pending" || attempts != 0 || generation != 0 {
		t.Fatalf("initial A02 Review state=%q validation=%q attempts=%d generation=%d err=%v; want pending without H07 result",
			reviewState, validationState, attempts, generation, err)
	}
	return nativeA02CandidateFixture{ConversationID: sourceConversation.ID, TaskID: fixture.task.ID,
		TaskRevision: *current.Task.CurrentRevision, PlanRevision: plan.Revision, RequirementID: string(requirementID),
		StepID: stepID, WorkspaceID: workspaceID, WorkspaceRevision: workspaceValue.Revision}
}

func waitForNativeA02CandidateInspection(t *testing.T, stop string, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(stop); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatalf("check native PC acceptance stop file: %v", err)
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("timed out waiting for native PC candidate inspection")
		}
	}
}

func assertNativeA02CandidateUnchanged(t *testing.T, ctx context.Context, store *Store, candidate nativeA02CandidateFixture) {
	t.Helper()
	var count int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_candidate_observations WHERE task_id=$1`, candidate.TaskID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("A02 candidate observation count=%d err=%v; inspection must not submit an observation", count, err)
	}
	var reviewState, validationState string
	var attempts, generation int64
	if err := store.pool.QueryRow(ctx, `SELECT state,validation_state,attempts,claim_generation
FROM task_validation_reviews WHERE task_id=$1 AND task_revision=$2`, candidate.TaskID, candidate.TaskRevision).
		Scan(&reviewState, &validationState, &attempts, &generation); err != nil || reviewState != "pending" ||
		validationState != "pending" || attempts != 0 || generation != 0 {
		t.Fatalf("Review after PC inspection = state:%q validation:%q attempts:%d generation:%d err=%v; inspection must not create Runner/H07 PASS",
			reviewState, validationState, attempts, generation, err)
	}
	var taskStatus, taskResult string
	if err := store.pool.QueryRow(ctx, `SELECT status,result FROM tasks WHERE id=$1`, candidate.TaskID).Scan(&taskStatus, &taskResult); err != nil ||
		taskStatus != string(task.StatusCompleted) || taskResult != "The saved candidate result is visible." {
		t.Fatalf("native PC A02 Task result status=%q result=%q err=%v", taskStatus, taskResult, err)
	}
}

type taskChatCompatTestExecutor struct{ store *Store }

func (e taskChatCompatTestExecutor) ExecuteTask(ctx context.Context, current task.Task) error {
	stepID, err := domain.NewStepID()
	if err != nil {
		return err
	}
	messageID, err := domain.NewMessageID()
	if err != nil {
		return err
	}
	step := task.Step{ID: stepID, TaskID: current.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded,
		Title: "本地验收执行器", Summary: "返回固定的验收回复。"}
	message := conversation.Message{ID: messageID, ConversationID: current.ConversationID, OwnerID: current.OwnerID,
		ActorID: current.InitiatorID, Role: conversation.RoleAssistant, Content: "本地验收回复", TaskID: current.ID, ModelID: current.ModelID}
	stepPayload, err := json.Marshal(map[string]string{"step_id": stepID, "status": string(task.StepSucceeded)})
	if err != nil {
		return err
	}
	if _, err := e.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusRunning, CurrentStep: stepID, Steps: []task.Step{step},
		Event: task.Event{Type: "task.step", Payload: stepPayload}, AssistantMessage: &message,
	}); err != nil {
		return err
	}
	result := "本地验收回复"
	resultPayload, err := json.Marshal(map[string]string{"status": string(task.StatusCompleted), "result": result})
	if err != nil {
		return err
	}
	_, err = e.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: stepID, Result: result, Steps: []task.Step{step},
		Event: task.Event{Type: "task.result", Payload: resultPayload},
	})
	return err
}

type nativeAcceptanceModel struct{}

func (nativeAcceptanceModel) Complete(_ context.Context, request app.ModelRequest) (app.ModelResponse, error) {
	if request.RequiredTool != "" {
		return app.ModelResponse{Text: "RED", ToolCalls: []app.ModelToolCall{{CallID: "probe-call-1", Name: request.RequiredTool,
			Arguments: `{"color":"red"}`}}, Usage: app.ModelUsage{Known: true, InputTokens: 24, OutputTokens: 4}}, nil
	}
	return app.ModelResponse{Text: "本地验收回复", Usage: app.ModelUsage{Known: true, InputTokens: 12, OutputTokens: 5}}, nil
}

func (nativeAcceptanceModel) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{Text: true}, nil
}

type nativeAcceptanceHosts struct{ app.HostService }

func (nativeAcceptanceHosts) List(context.Context, identity.Principal) ([]host.Host, error) {
	return []host.Host{}, nil
}

type nativeAcceptanceSharing struct{ app.HostSharingService }

func (nativeAcceptanceSharing) ListSharedHosts(context.Context, identity.Principal) ([]host.SharedHost, error) {
	return []host.SharedHost{}, nil
}

type nativeAcceptanceTLS struct{}

func (nativeAcceptanceTLS) AuthorizeTLS(context.Context, string) bool { return false }

type nativeAcceptanceTemplates struct{}

func (nativeAcceptanceTemplates) ListTemplates(context.Context) ([]api.TemplateRecord, error) {
	return []api.TemplateRecord{{ID: "small", Name: "本地验收规格", Isolation: "container",
		Resources:        api.ResourceRecord{CPUMilli: 1000, MemMiB: 2048, CPULimitMilli: 1000, MemLimitMiB: 2048},
		WorkspaceSizeMiB: 1024, TTLSeconds: 3600, IdleTimeoutSeconds: 1800, OnIdle: template.OnIdleDisabled}}, nil
}

type nativeAcceptanceAuth struct {
	credentials *app.CredentialService
	users       *app.UserService
}

func (a nativeAcceptanceAuth) Register(ctx context.Context, name, password, ip string, inviteCode ...string) (api.UserView, error) {
	user, err := a.users.Register(ctx, name, password, ip, inviteCode...)
	return nativeAcceptanceUserView(user), err
}

func (a nativeAcceptanceAuth) Login(ctx context.Context, name, password, ip string) (api.LoginResult, error) {
	login, err := a.credentials.Login(ctx, name, password, ip)
	return api.LoginResult{Credential: login.Credential, ExpiresAt: login.ExpiresAt, User: nativeAcceptanceUserView(login.User)}, err
}

func (a nativeAcceptanceAuth) Logout(ctx context.Context, principal identity.Principal) error {
	return a.credentials.Logout(ctx, principal)
}

func (a nativeAcceptanceAuth) ChangePassword(ctx context.Context, principal identity.Principal, current, next string) error {
	return a.credentials.ChangePassword(ctx, principal, current, next)
}

func (a nativeAcceptanceAuth) CurrentUser(ctx context.Context, principal identity.Principal) (api.UserView, error) {
	user, err := a.credentials.CurrentUser(ctx, principal)
	return nativeAcceptanceUserView(user), err
}

func nativeAcceptanceUserView(user app.UserSummary) api.UserView {
	return api.UserView{ID: user.ID, Name: user.Name, Role: user.Role, Status: user.Status,
		MustChangePassword: user.MustChangePassword,
		Quota:              api.TotalsView{Hosts: user.Quota.Hosts, CPUMilli: user.Quota.CPUMilli, MemMiB: user.Quota.MemMiB},
		Usage:              api.TotalsView{Hosts: user.Usage.Hosts, CPUMilli: user.Usage.CPUMilli, MemMiB: user.Usage.MemMiB}}
}

type nativeAcceptanceTokens struct{ service *app.TokenService }

func (a nativeAcceptanceTokens) ListAPIKeys(ctx context.Context, principal identity.Principal) ([]identity.Token, error) {
	return a.service.ListAPIKeys(ctx, principal)
}

func (a nativeAcceptanceTokens) CreateAPIKey(ctx context.Context, principal identity.Principal, name string, ttl time.Duration) (api.CreatedAPIKey, error) {
	key, err := a.service.CreateAPIKey(ctx, principal, name, ttl)
	return api.CreatedAPIKey{ID: key.ID, Key: key.Key, ExpiresAt: key.ExpiresAt}, err
}

func (a nativeAcceptanceTokens) DeleteAPIKey(ctx context.Context, principal identity.Principal, id string) error {
	return a.service.DeleteAPIKey(ctx, principal, id)
}
