package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/workspace"
)

type hostReplicaServiceStub struct {
	principal        identity.Principal
	binding          workspace.Binding
	reportedState    workspace.BindingSyncState
	reportedConflict []string
	reportCalls      int
	projectReceipt   workspace.SyncHostApplication
	projectReport    workspace.HostProjectUploadApplicationReport
	projectCalls     int
	authErr          error
	scopeErr         error
	mutation         hostReplicaMutation
}

type hostReplicaMutation struct {
	action      string
	principal   identity.Principal
	workspaceID string
	version     int64
	sessionID   string
	revision    int64
}

func (s *hostReplicaServiceStub) Authenticate(context.Context, string, int64, string) (identity.Principal, error) {
	return s.principal, s.authErr
}

func (s *hostReplicaServiceStub) AuthenticateWorkspace(context.Context, string) (identity.Principal, error) {
	return s.principal, nil
}

func (s *hostReplicaServiceStub) ScopeWorkspace(_ context.Context, principal identity.Principal, workspaceID string, version int64) (identity.Principal, error) {
	principal.ReplicaWorkspaceID, principal.BindingVersion = workspaceID, version
	return principal, s.scopeErr
}

func (s *hostReplicaServiceStub) ListBindings(context.Context, identity.Principal) ([]workspace.Binding, error) {
	return []workspace.Binding{s.binding}, nil
}

func (s *hostReplicaServiceStub) CredentialForBinding(context.Context, identity.Principal, string, int64) (string, error) {
	return "credential", nil
}

func (s *hostReplicaServiceStub) RecordAppliedRevision(_ context.Context, principal identity.Principal, workspaceID string, version int64, sessionID string, revision int64) (workspace.Binding, error) {
	s.mutation = hostReplicaMutation{action: "apply", principal: principal, workspaceID: workspaceID, version: version, sessionID: sessionID, revision: revision}
	return s.binding, nil
}

func (s *hostReplicaServiceStub) ActivateBinding(_ context.Context, principal identity.Principal, workspaceID string, version int64) (workspace.Binding, error) {
	s.mutation = hostReplicaMutation{action: "activate", principal: principal, workspaceID: workspaceID, version: version}
	return s.binding, nil
}

func (s *hostReplicaServiceStub) CompleteUnbinding(_ context.Context, principal identity.Principal, workspaceID string, version, revision int64) (workspace.Binding, error) {
	s.mutation = hostReplicaMutation{action: "detach", principal: principal, workspaceID: workspaceID, version: version, revision: revision}
	return s.binding, nil
}

func (s *hostReplicaServiceStub) ReportWorkspaceSyncStatus(_ context.Context, _ identity.Principal, state workspace.BindingSyncState, conflicts []string) (workspace.Binding, error) {
	s.reportedState, s.reportedConflict, s.reportCalls = state, append([]string(nil), conflicts...), s.reportCalls+1
	s.binding.SyncState, s.binding.SyncConflicts = state, append([]string(nil), conflicts...)
	return s.binding, nil
}

func (s *hostReplicaServiceStub) RecordProjectUploadApplication(_ context.Context, _ identity.Principal, _ string, _ int64,
	_ string, report workspace.HostProjectUploadApplicationReport) (workspace.SyncHostApplication, error) {
	s.projectReport, s.projectCalls = report, s.projectCalls+1
	return s.projectReceipt, nil
}

var _ app.HostReplicaService = (*hostReplicaServiceStub)(nil)

func TestHostReplicaSyncStatusRouteValidatesAndProjectsConflictStatus(t *testing.T) {
	services := newServices()
	services.hostReplica = &hostReplicaServiceStub{
		principal: identity.Principal{UserID: testUserID, Kind: identity.KindHostReplica, HostScope: testHostID, HostGeneration: 1},
		binding:   services.hosts.item.Workspaces[0],
	}
	router := newRouter(t, services, Options{})
	path := "/api/host-replicas/" + testHostID + "/generations/1/workspaces/" + testWorkspaceID + "/bindings/1/sync-status"
	response := request(router, http.MethodPost, path, `{"state":"conflict","conflicts":["src/main.go"]}`, "Bearer runtime-credential", "")
	if response.Code != http.StatusOK || services.hostReplica.reportCalls != 1 ||
		services.hostReplica.reportedState != workspace.BindingSyncConflict || len(services.hostReplica.reportedConflict) != 1 || services.hostReplica.reportedConflict[0] != "src/main.go" {
		t.Fatalf("sync status response/call = %d %s / %#v", response.Code, response.Body, services.hostReplica)
	}
	var result hostReplicaBindingResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.SyncState != workspace.BindingSyncConflict || len(result.SyncConflicts) != 1 {
		t.Fatalf("sync status response body = %#v, %v", result, err)
	}
	unsafe := request(router, http.MethodPost, path, `{"state":"conflict","conflicts":["../secret"]}`, "Bearer runtime-credential", "")
	if unsafe.Code != http.StatusBadRequest || services.hostReplica.reportCalls != 1 {
		t.Fatalf("unsafe sync status = %d %s, report calls=%d", unsafe.Code, unsafe.Body, services.hostReplica.reportCalls)
	}
}

func TestHostProjectUploadApplicationRouteReturnsSessionReceipt(t *testing.T) {
	services := newServices()
	healthy := workspace.BindingSyncHealthy
	services.hostReplica = &hostReplicaServiceStub{
		principal: identity.Principal{UserID: testUserID, Kind: identity.KindHostReplica, HostScope: testHostID, HostGeneration: 3},
		projectReceipt: workspace.SyncHostApplication{Status: "applied", HostID: testHostID, WorkspaceBindingVersion: 2,
			TargetRevision: 9, ManifestSHA256: strings.Repeat("a", 64), RuntimeGeneration: int64Pointer(3),
			AppliedRevision: int64Pointer(9), SyncState: &healthy, Impacts: []workspace.SyncHostApplicationImpact{}},
	}
	router := newRouter(t, services, Options{})
	path := "/api/host-replicas/" + testHostID + "/generations/3/workspaces/" + testWorkspaceID +
		"/bindings/2/project-uploads/p1234567/applied"
	body := `{"source_binding_id":"12345678-1234-4234-8234-123456789abc","target_revision":9,"manifest_sha256":"` +
		strings.Repeat("a", 64) + `","status":"applied","applied_revision":9,"sync_state":"healthy","impacts":[]}`
	response := request(router, http.MethodPost, path, body, "Bearer runtime-credential", "")
	if response.Code != http.StatusOK || services.hostReplica.projectCalls != 1 ||
		services.hostReplica.projectReport.SourceBindingID != "12345678-1234-4234-8234-123456789abc" ||
		services.hostReplica.projectReport.TargetRevision != 9 {
		t.Fatalf("project receipt response/call = %d %s / %#v", response.Code, response.Body, services.hostReplica)
	}
	var result workspace.SyncHostApplication
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Status != "applied" ||
		result.TargetRevision != 9 || result.RuntimeGeneration == nil || *result.RuntimeGeneration != 3 {
		t.Fatalf("project receipt response body = %#v, %v", result, err)
	}
}

func TestHostReplicaBindingsIncludePendingProjectUploadApplications(t *testing.T) {
	services := newServices()
	binding := services.hosts.item.Workspaces[0]
	binding.ProjectUploadApplications = []workspace.PendingProjectUploadApplication{{
		SessionID: "p1234567", SourceBindingID: "12345678-1234-4234-8234-123456789abc",
		ProjectPath: "project/demo", TargetRevision: 7, ManifestSHA256: strings.Repeat("b", 64),
	}}
	services.hostReplica = &hostReplicaServiceStub{
		principal: identity.Principal{UserID: testUserID, Kind: identity.KindHostReplica, HostScope: testHostID, HostGeneration: 4},
		binding:   binding,
	}
	router := newRouter(t, services, Options{})
	response := request(router, http.MethodGet, "/api/host-replicas/"+testHostID+"/generations/4/workspace-bindings", "", "Bearer runtime-credential", "")
	if response.Code != http.StatusOK {
		t.Fatalf("list Host bindings status = %d, body=%s", response.Code, response.Body)
	}
	var result hostReplicaBindingsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Items) != 1 ||
		len(result.Items[0].ProjectUploadApplications) != 1 || result.Items[0].ProjectUploadApplications[0].SessionID != "p1234567" {
		t.Fatalf("list Host bindings project applications = %#v, err=%v", result, err)
	}
}

func TestHostReplicaBindingLifecycleRequiresCurrentScope(t *testing.T) {
	const authorization = "Bearer runtime-credential"
	const bindingPath = "/api/host-replicas/" + testHostID + "/generations/3/workspaces/" + testWorkspaceID + "/bindings/2"
	services := newServices()
	replica := &hostReplicaServiceStub{
		principal: identity.Principal{UserID: testUserID, Kind: identity.KindHostReplica, HostScope: testHostID, HostGeneration: 3},
		binding:   services.hosts.item.Workspaces[0],
	}
	replica.binding.BindingVersion = 2
	services.hostReplica = replica
	router := newRouter(t, services, Options{})
	for _, tc := range []struct {
		name          string
		path          string
		body          string
		authorization string
		authErr       error
		scopeErr      error
		status        int
	}{
		{name: "missing authorization", path: bindingPath + "/activate", status: http.StatusUnauthorized},
		{name: "invalid generation", path: strings.Replace(bindingPath, "/generations/3/", "/generations/0/", 1) + "/activate", authorization: authorization, status: http.StatusBadRequest},
		{name: "invalid version", path: strings.Replace(bindingPath, "/bindings/2", "/bindings/0", 1) + "/activate", authorization: authorization, status: http.StatusBadRequest},
		{name: "revoked credential", path: bindingPath + "/activate", authorization: authorization, authErr: domain.NewError(domain.CodeUnauthenticated, "stale credential"), status: http.StatusUnauthorized},
		{name: "stale binding", path: bindingPath + "/activate", authorization: authorization, scopeErr: domain.NewError(domain.CodeConflict, "binding changed"), status: http.StatusConflict},
		{name: "invalid detach checkpoint", path: bindingPath + "/detached", body: `{"checkpoint_revision":-1}`, authorization: authorization, status: http.StatusBadRequest},
		{name: "multiple detach bodies", path: bindingPath + "/detached", body: `{"checkpoint_revision":2} {}`, authorization: authorization, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replica.authErr, replica.scopeErr = tc.authErr, tc.scopeErr
			response := request(router, http.MethodPost, tc.path, tc.body, tc.authorization, "")
			if response.Code != tc.status || replica.mutation.action != "" {
				t.Fatalf("binding mutation=%+v, response=%d %s, want %d", replica.mutation, response.Code, response.Body, tc.status)
			}
		})
	}
	for _, tc := range []struct {
		endpoint string
		action   string
		body     string
		revision int64
	}{
		{endpoint: "activate", action: "activate"},
		{endpoint: "detached", action: "detach", body: `{"checkpoint_revision":7}`, revision: 7},
	} {
		response := request(router, http.MethodPost, bindingPath+"/"+tc.endpoint, tc.body, authorization, "")
		var result hostReplicaBindingResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK ||
			result.BindingVersion != 2 || result.WorkspaceID != testWorkspaceID || result.SyncConflicts == nil || result.SyncCredential != "" {
			t.Fatalf("%s response=%d %s, decoded=%+v, err=%v", tc.endpoint, response.Code, response.Body, result, err)
		}
		call := replica.mutation
		if call.action != tc.action || call.principal.HostScope != testHostID || call.principal.HostGeneration != 3 ||
			call.principal.ReplicaWorkspaceID != testWorkspaceID || call.principal.BindingVersion != 2 || call.workspaceID != testWorkspaceID ||
			call.version != 2 || call.revision != tc.revision {
			t.Fatalf("%s reached mutation without binding scope: %+v", tc.endpoint, call)
		}
	}
}

func TestHostReplicaAppliedRevisionRequiresCompletedDownloadReceipt(t *testing.T) {
	const sessionID = "p1234567"
	const receiptPath = "/api/host-replicas/" + testHostID + "/generations/3/workspaces/" + testWorkspaceID + "/bindings/2/applied"
	const body = `{"session_id":"p1234567","applied_revision":7}`
	services := newServices()
	replica := &hostReplicaServiceStub{
		principal: identity.Principal{UserID: testUserID, Kind: identity.KindHostReplica, HostScope: testHostID, HostGeneration: 3},
		binding:   services.hosts.item.Workspaces[0],
	}
	replica.binding.BindingVersion, replica.binding.AppliedRevision = 2, 7
	services.hostReplica = replica
	completed := workspace.SyncSession{ID: sessionID, TargetRevision: 7, Direction: workspace.SyncDownload, Policy: workspace.SyncFillMissing, State: workspace.SyncCompleted}
	sync := &workspaceSyncServiceStub{}
	deps := services.deps()
	deps.WorkspaceSync = sync
	router, err := New(deps, validOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*workspace.SyncSession)
	}{
		{name: "unfinished", change: func(s *workspace.SyncSession) { s.State = workspace.SyncPlanned }},
		{name: "wrong direction", change: func(s *workspace.SyncSession) { s.Direction = workspace.SyncUpload }},
		{name: "incompatible policy", change: func(s *workspace.SyncSession) { s.Policy = workspace.SyncCompareMerge }},
		{name: "wrong revision", change: func(s *workspace.SyncSession) { s.TargetRevision = 6 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sync.session = completed
			tc.change(&sync.session)
			response := request(router, http.MethodPost, receiptPath, body, "Bearer runtime-credential", "")
			if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"workspace_conflict"`) || replica.mutation.action != "" {
				t.Fatalf("ineligible receipt mutated binding: call=%+v, response=%d %s", replica.mutation, response.Code, response.Body)
			}
		})
	}
	sync.session = completed
	response := request(router, http.MethodPost, receiptPath, body, "Bearer runtime-credential", "")
	var result hostReplicaBindingResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK || result.AppliedRevision != 7 || result.BindingVersion != 2 {
		t.Fatalf("valid receipt response=%d %s, decoded=%+v, err=%v", response.Code, response.Body, result, err)
	}
	call := replica.mutation
	if call.action != "apply" || call.sessionID != sessionID || call.revision != 7 || call.workspaceID != testWorkspaceID || call.version != 2 ||
		sync.sessionID != sessionID || sync.workspaceID != testWorkspaceID || sync.principal.BindingVersion != 2 ||
		call.principal.Kind != identity.KindHostReplica || call.principal.HostGeneration != 3 {
		t.Fatalf("applied revision did not stay scoped to its binding and receipt: call=%+v, session=%q, workspace=%q", call, sync.sessionID, sync.workspaceID)
	}
}

func int64Pointer(value int64) *int64 { return &value }
