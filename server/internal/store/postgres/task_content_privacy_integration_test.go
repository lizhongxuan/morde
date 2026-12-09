package postgres

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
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
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/workspace"
)

type privacyTaskContentVerifier struct{ k4FixtureVerifier }

func (v privacyTaskContentVerifier) VerifyClient(context.Context, string) (identity.Principal, error) {
	return identity.Principal{UserID: v.ownerID, Role: identity.RoleUser, Kind: identity.KindClient,
		TokenID: testSessionTokenID(v.ownerID), ClientInstallationID: "i1234567"}, nil
}

func TestTaskContentPrivacyBlocksOwnerAndProjectMember(t *testing.T) {
	ctx := context.Background()
	route := newRouteActionsTestFixture(t)
	p := createProjectStoreFixture(t, ctx, route.store, route.ownerID, "Privacy content", "Task content access", "privacy-content-project")
	member := createPreRetirementTestUser(t, route.store, 1, 2000, 4096)
	if _, err := inviteAndAcceptProjectStoreMember(t, ctx, route.store, route.ownerID, member.ID, p,
		project.RoleMember, p.Version, "privacy-content-invite", "privacy-content-accept"); err != nil {
		t.Fatal(err)
	}
	var err error
	p, err = route.store.GetProject(ctx, route.ownerID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	projectConversation, _, err := route.store.CreateProjectConversation(ctx, route.ownerID, conversation.Conversation{
		ID: mustID(t, domain.NewConversationID), OwnerID: route.ownerID, ProjectID: p.ID, Title: "Privacy content",
	}, testIdempotency(route.ownerID, "project_conversation.create", "privacy-content-conversation"))
	if err != nil {
		t.Fatal(err)
	}
	route.projectID, route.conversation = p.ID, projectConversation
	f := createS03RunningAgentTask(t, route, "privacy-content-task", true)

	var workspaceID string
	if err := route.store.pool.QueryRow(ctx, `SELECT workspace_id FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, f.host.ID, f.task.OwnerID).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	w, err := route.store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := route.store.GetWorkspaceBinding(ctx, f.host.ID, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = route.store.TransitionWorkspaceBinding(ctx, f.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, w.Revision, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := route.store.UpsertHostMember(ctx, host.Member{HostID: f.host.ID, OwnerID: f.task.OwnerID,
		UserID: member.ID, Permissions: []host.Permission{host.PermissionWorkspaceFileRead}}); err != nil {
		t.Fatal(err)
	}
	p, err = route.store.GetProject(ctx, f.task.OwnerID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	resource, _, err := route.store.AddProjectResource(ctx, f.task.OwnerID, project.Resource{
		ProjectID: p.ID, Kind: project.ResourceWorkspace, ResourceID: workspaceID, Version: 1,
	}, p.Version, "privacy-content-workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,
workspace_project_resource_version=$4,input_revision=$5,workspace_checkpoint_revision=$5,context_digest=$6 WHERE id=$1`,
		f.task.ID, workspaceID, f.task.OwnerID, resource.Version, w.Revision, hashBytes("privacy content input")); err != nil {
		t.Fatal(err)
	}
	loaded, err := route.store.GetTask(ctx, f.task.ID, f.task.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	current := loaded.Task
	sealer, err := app.NewSealer(bytesOf(32, 0x32))
	if err != nil {
		t.Fatal(err)
	}
	stepID, operation := createTerminalShellOutputCaptureExecution(t, f, current, "privacy-output-call", workspaceID,
		binding.BindingVersion, w.Revision)
	initiator, err := route.store.GetProjectMember(ctx, p.ID, current.InitiatorID)
	if err != nil {
		t.Fatal(err)
	}
	identityValue := app.TaskStepOutputCaptureIdentity{OwnerID: current.OwnerID, TaskID: current.ID,
		AuthorizationVersion: current.Authorization.Version, TaskRevision: *current.CurrentRevision, WorkspaceID: workspaceID,
		WorkspaceAuthorizationVersion: initiator.Version, WorkspaceBindingVersion: binding.BindingVersion,
		WorkspaceViewID: "v" + strings.Repeat("b", 64), WorkspaceCheckpointRevision: w.Revision,
		StepID: stepID, CallID: "privacy-output-call", OperationID: operation.ID}
	output, err := app.SealTaskStepOutputCapture(sealer, identityValue, []byte("private result output"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := route.store.SaveTaskStepOutputCapture(ctx, output); err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "privacy-detail-call", Name: "morde_web_read", Arguments: `{"url":"https://example.test/"}`}
	detailStep, _ := commitToolEvidenceReadFixture(t, route.store, sealer, f.modelFence, call,
		app.TaskStepDetailDocument{Object: "private source", Input: "private input", Result: "private result"})
	users := []string{f.task.OwnerID, member.ID}
	var detailDigest []byte
	for _, actor := range users {
		record, err := route.store.GetTaskStepDetail(ctx, actor, current.ID, detailStep)
		if err != nil || len(record.Ciphertext) == 0 {
			t.Fatalf("authorized actor cannot read initial encrypted detail: actor=%q err=%v", actor, err)
		}
		detailDigest = record.SHA256
		page, err := route.store.GetTaskStepOutputCapturePage(ctx, actor, current.ID, stepID, "stdout", 0)
		if err != nil || len(page.Ciphertext) == 0 {
			t.Fatalf("authorized actor cannot read initial encrypted output: actor=%q err=%v", actor, err)
		}
	}
	if _, err := route.store.pool.Exec(ctx, `UPDATE tasks SET conversation_delivery_blocked_reason='privacy_context_blocked' WHERE id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}
	for _, actor := range users {
		if record, err := route.store.GetTaskStepDetail(ctx, actor, current.ID, detailStep); domain.CodeOf(err) != domain.CodeForbidden || len(record.Ciphertext) != 0 {
			t.Fatalf("blocked detail was readable: actor=%q err=%v", actor, err)
		}
		principal := identity.Principal{UserID: actor, Kind: identity.KindSession}
		if confirmed, err := route.store.ConfirmTaskStepDetailRead(ctx, principal, current.ID, detailStep, detailDigest, ""); domain.CodeOf(err) != domain.CodeForbidden || confirmed {
			t.Fatalf("blocked detail was confirmed: actor=%q confirmed=%t err=%v", actor, confirmed, err)
		}
		if page, err := route.store.GetTaskStepOutputCapturePage(ctx, actor, current.ID, stepID, "stdout", 0); domain.CodeOf(err) != domain.CodeForbidden || len(page.Ciphertext) != 0 {
			t.Fatalf("blocked output was readable: actor=%q err=%v", actor, err)
		}
	}
	var detailCiphertext, outputCiphertext []byte
	if err := route.store.pool.QueryRow(ctx, `SELECT payload_ciphertext FROM task_step_details WHERE task_id=$1 AND step_id=$2`, current.ID, detailStep).Scan(&detailCiphertext); err != nil {
		t.Fatal(err)
	}
	if err := route.store.pool.QueryRow(ctx, `SELECT payload_ciphertext FROM task_step_output_capture_pages WHERE task_id=$1 AND step_id=$2 AND stream='stdout' AND page_offset=0`, current.ID, stepID).Scan(&outputCiphertext); err != nil {
		t.Fatal(err)
	}
	if len(detailCiphertext) < sha256.Size || len(outputCiphertext) < sha256.Size || strings.Contains(string(detailCiphertext), "private result") || strings.Contains(string(outputCiphertext), "private result") {
		t.Fatal("blocked Task evidence was not retained as ciphertext")
	}

	projects, err := app.NewProjectService(route.store)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(route.store, k4FixtureAuthorization{}, k4FixtureModelCatalog{}, projects)
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	for _, actor := range users {
		for _, kind := range []identity.Kind{identity.KindSession, identity.KindClient} {
			router, err := api.New(api.Deps{Hosts: k4FixtureHostService{}, TLSAuthorizer: k4FixtureHostService{},
				Verifier: privacyTaskContentVerifier{k4FixtureVerifier{ownerID: actor}}, Auth: k4FixtureAuth{}, Tasks: tasks, TaskArtifactContent: tasks,
			}, api.Options{Logger: zap.NewNop(), Metrics: prometheus.NewRegistry(), APIMaxBodyBytes: 1 << 20,
				MCPMaxBodyBytes: 1 << 20, SessionTTL: time.Hour, HostScheme: "http", PortalDomain: "morde.test",
				HostSuffix: "hosts.invalid", PreviewPortMin: 1024})
			if err != nil {
				t.Fatal(err)
			}
			credential, _, err := identity.NewCredential(kind, testSessionTokenID(actor))
			if err != nil {
				t.Fatal(err)
			}
			paths := []string{"/api/tasks/" + current.ID + "/steps/" + detailStep,
				"/api/tasks/" + current.ID + "/steps/" + stepID + "/output?stream=stdout&offset=0",
				"/api/tasks/" + current.ID + "/artifacts/a1234567/content",
				"/api/tasks/" + current.ID + "/activity/record",
				"/api/tasks/" + current.ID + "/activity?scope=unassigned"}
			for _, path := range paths {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				if kind == identity.KindSession {
					request.AddCookie(&http.Cookie{Name: "ch_portal", Value: credential})
				} else {
					request.Header.Set("Authorization", "Bearer "+credential)
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				if response.Code == http.StatusOK || strings.Contains(response.Body.String(), "private result") ||
					strings.Contains(response.Body.String(), "private input") {
					t.Fatalf("blocked Task HTTP content leaked: actor=%q kind=%q path=%q status=%d", actor, kind, path, response.Code)
				}
				clientSupported := !strings.Contains(path, "/output?") && !strings.Contains(path, "/artifacts/")
				if (kind == identity.KindSession || clientSupported) &&
					(response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"reason":"privacy_context_blocked"`) ||
						!strings.Contains(response.Body.String(), "continue in a new conversation")) {
					t.Fatalf("blocked Task HTTP content lacks an actionable reason: actor=%q kind=%q path=%q status=%d body=%s",
						actor, kind, path, response.Code, response.Body.String())
				}
			}
			request := httptest.NewRequest(http.MethodGet, "/api/tasks/"+current.ID, nil)
			if kind == identity.KindSession {
				request.AddCookie(&http.Cookie{Name: "ch_portal", Value: credential})
			} else {
				request.Header.Set("Authorization", "Bearer "+credential)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"conversation_delivery_blocked_reason":"privacy_context_blocked"`) ||
				strings.Contains(response.Body.String(), "private result") || strings.Contains(response.Body.String(), "private input") {
				t.Fatalf("blocked Task status omitted reason or exposed content: actor=%q kind=%q status=%d body=%s",
					actor, kind, response.Code, response.Body.String())
			}
		}
	}
}
