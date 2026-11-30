package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type taskCandidateObservationVerifier struct {
	verifierStub
	principal identity.Principal
}

func (v taskCandidateObservationVerifier) VerifySession(context.Context, string) (identity.Principal, error) {
	return v.principal, nil
}

type taskCandidateObservationHTTPStub struct {
	principal identity.Principal
	request   app.TaskCandidateObservationRequest
	readTask  string
	readRev   int64
	readPlan  int64
	created   bool
	items     []app.TaskCandidateObservation
	records   int
	reads     int
}

func (s *taskCandidateObservationHTTPStub) RecordCandidateObservation(_ context.Context, principal identity.Principal,
	request app.TaskCandidateObservationRequest) (app.TaskCandidateObservation, bool, error) {
	s.principal, s.request = principal, request
	s.records++
	return taskCandidateObservationHTTPValue(request), s.created, nil
}

func (s *taskCandidateObservationHTTPStub) ReadCurrentCandidateObservations(_ context.Context, principal identity.Principal,
	taskID string, taskRevision, planRevision int64) ([]app.TaskCandidateObservation, error) {
	s.principal, s.readTask, s.readRev, s.readPlan = principal, taskID, taskRevision, planRevision
	s.reads++
	return s.items, nil
}

func taskCandidateObservationRouter(t *testing.T, principal identity.Principal,
	service *taskCandidateObservationHTTPStub) http.Handler {
	t.Helper()
	services := newServices()
	deps := services.deps()
	deps.Verifier = taskCandidateObservationVerifier{principal: principal}
	deps.TaskCandidateObservations = service
	router, err := New(deps, validOptions())
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func TestTaskCandidateObservationAPIRecordsAuthenticatedClientAssertion(t *testing.T) {
	principal := identity.Principal{UserID: testUserID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: testTokenID, ClientInstallationID: "i1234567"}
	service := &taskCandidateObservationHTTPStub{created: true}
	router := taskCandidateObservationRouter(t, principal, service)
	cookie := &http.Cookie{Name: portalCookieName, Value: sessionCredential()}
	path := "/api/tasks/q1234567/candidate-observations"
	body := `{"task_id":"q1234567","task_revision":4,"plan_revision":3,"requirement_id":"rq_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","client_event_id":"obs-1","client_build_identity":"morde-pc.1.2.3","surface":"morde-pc:assistant","input_action":"Open the submitted candidate","expected_postcondition":"The updated result list is visible","observed_result":"pass","evidence_ref":{"kind":"step","id":"s1234567"}}`
	response := requestWithCookieBody(router, http.MethodPost, path, body, cookie, "https://portal.example.test")
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" || service.records != 1 ||
		service.principal.UserID != principal.UserID || service.principal.TokenID != principal.TokenID ||
		service.principal.ClientInstallationID != principal.ClientInstallationID || service.principal.Kind != identity.KindSession ||
		service.request.TaskID != "q1234567" || service.request.TaskRevision != 4 || service.request.PlanRevision != 3 ||
		service.request.ClientEventID != "obs-1" {
		t.Fatalf("candidate observation POST status=%d headers=%v calls=%d principal=%+v request=%+v body=%s",
			response.Code, response.Header(), service.records, service.principal, service.request, response.Body)
	}
	var created taskCandidateObservationPostResponse
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil || created.Replayed ||
		created.Item.ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified ||
		created.Item.Source != app.TaskCandidateObservationSourceClient || created.Item.WorkspaceManifestSHA256 == "" {
		t.Fatalf("candidate observation response=%s decode err=%v", response.Body, err)
	}

	service.created = false
	replayed := requestWithCookieBody(router, http.MethodPost, path, body, cookie, "https://portal.example.test")
	var replay taskCandidateObservationPostResponse
	if err := json.Unmarshal(replayed.Body.Bytes(), &replay); err != nil || replayed.Code != http.StatusOK || !replay.Replayed {
		t.Fatalf("candidate observation replay status=%d body=%s decode err=%v", replayed.Code, replayed.Body, err)
	}
}

func TestTaskCandidateObservationAPIRejectsPathBodyMismatchAndUntrustedIdentity(t *testing.T) {
	principal := identity.Principal{UserID: testUserID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: testTokenID, ClientInstallationID: "i1234567"}
	service := &taskCandidateObservationHTTPStub{created: true}
	router := taskCandidateObservationRouter(t, principal, service)
	cookie := &http.Cookie{Name: portalCookieName, Value: sessionCredential()}
	path := "/api/tasks/q1234567/candidate-observations"
	base := `"task_revision":4,"plan_revision":3,"requirement_id":"rq_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","client_event_id":"obs-1","client_build_identity":"morde-pc.1.2.3","surface":"morde-pc:assistant","input_action":"Open the submitted candidate","expected_postcondition":"The updated result list is visible","evidence_ref":{"kind":"step","id":"s1234567"}`
	tests := []struct {
		name string
		path string
		body string
	}{
		{name: "path body Task mismatch", path: path, body: `{"task_id":"q7654321",` + base + `}`},
		{name: "unexpected query", path: path + "?revision=4", body: `{"task_id":"q1234567",` + base + `}`},
		{name: "client supplied identity", path: path, body: `{"task_id":"q1234567","owner_id":"u1234567",` + base + `}`},
		{name: "invalid observation", path: path, body: `{"task_id":"q1234567","observed_result":"verified",` + base + `}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := service.records
			response := requestWithCookieBody(router, http.MethodPost, test.path, test.body, cookie, "https://portal.example.test")
			if response.Code != http.StatusBadRequest || service.records != before {
				t.Fatalf("invalid candidate observation status=%d calls=%d (before %d), body=%s",
					response.Code, service.records, before, response.Body)
			}
		})
	}

	withoutInstallation := principal
	withoutInstallation.ClientInstallationID = ""
	withoutInstallRouter := taskCandidateObservationRouter(t, withoutInstallation, &taskCandidateObservationHTTPStub{})
	unauthorized := requestWithCookieBody(withoutInstallRouter, http.MethodPost, path,
		`{"task_id":"q1234567",`+base+`}`, cookie, "https://portal.example.test")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("session without client installation status=%d body=%s, want 401", unauthorized.Code, unauthorized.Body)
	}
}

func TestTaskCandidateObservationAPIReadsOnlyExactCurrentRevision(t *testing.T) {
	principal := identity.Principal{UserID: testUserID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: testTokenID, ClientInstallationID: "i1234567"}
	service := &taskCandidateObservationHTTPStub{items: []app.TaskCandidateObservation{
		taskCandidateObservationHTTPValue(app.TaskCandidateObservationRequest{TaskID: "q1234567", TaskRevision: 4,
			PlanRevision: 3, RequirementID: task.PlanVerificationRequirementID("rq_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
			ClientEventID: "obs-1", ClientBuildIdentity: "morde-pc.1.2.3", Surface: "morde-pc:assistant",
			InputAction: "Open the submitted candidate", ExpectedPostcondition: "The updated result list is visible",
			ObservedResult: app.TaskCandidateObservationPass,
		})},
	}
	router := taskCandidateObservationRouter(t, principal, service)
	cookie := &http.Cookie{Name: portalCookieName, Value: sessionCredential()}
	path := "/api/tasks/q1234567/candidate-observations?task_revision=4&plan_revision=3"
	response := requestWithCookieBody(router, http.MethodGet, path, "", cookie, "https://portal.example.test")
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || service.reads != 1 ||
		service.readTask != "q1234567" || service.readRev != 4 || service.readPlan != 3 ||
		service.principal.ClientInstallationID != principal.ClientInstallationID {
		t.Fatalf("candidate observation GET status=%d headers=%v reads=%d task=%s rev=%d plan=%d body=%s",
			response.Code, response.Header(), service.reads, service.readTask, service.readRev, service.readPlan, response.Body)
	}
	var result taskCandidateObservationListResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Items) != 1 ||
		result.Truncated || result.Items[0].TaskID != "q1234567" ||
		result.Items[0].ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified {
		t.Fatalf("candidate observation list=%s decode err=%v", response.Body, err)
	}
	service.items = make([]app.TaskCandidateObservation, maxTaskCandidateObservationResponseItems+1)
	for index := range service.items {
		service.items[index] = taskCandidateObservationHTTPValue(app.TaskCandidateObservationRequest{
			TaskID: "q1234567", TaskRevision: 4, PlanRevision: 3,
			RequirementID: task.PlanVerificationRequirementID("rq_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
			ClientEventID: "obs-truncated", ClientBuildIdentity: "morde-pc.1.2.3", Surface: "morde-pc:assistant",
			InputAction: "Open the submitted candidate", ExpectedPostcondition: "The updated result list is visible",
			ObservedResult: app.TaskCandidateObservationPass,
		})
	}
	truncatedResponse := requestWithCookieBody(router, http.MethodGet, path, "", cookie, "https://portal.example.test")
	if err := json.Unmarshal(truncatedResponse.Body.Bytes(), &result); err != nil || truncatedResponse.Code != http.StatusOK ||
		len(result.Items) != maxTaskCandidateObservationResponseItems || !result.Truncated {
		t.Fatalf("candidate observation bounded list status=%d body=%s decode err=%v", truncatedResponse.Code,
			truncatedResponse.Body, err)
	}
	invalidQueries := []string{
		"task_revision=4", "task_revision=4&plan_revision=3&extra=x", "task_revision=4&task_revision=4&plan_revision=3",
		"task_revision=-1&plan_revision=3", "task_revision=4&plan_revision=0", "task_revision=4&plan_revision=wat",
	}
	for _, query := range invalidQueries {
		t.Run(query, func(t *testing.T) {
			before := service.reads
			response := requestWithCookieBody(router, http.MethodGet, "/api/tasks/q1234567/candidate-observations?"+query,
				"", cookie, "https://portal.example.test")
			if response.Code != http.StatusBadRequest || service.reads != before {
				t.Fatalf("invalid candidate observation read status=%d calls=%d (before %d), body=%s",
					response.Code, service.reads, before, response.Body)
			}
		})
	}
}

func taskCandidateObservationHTTPValue(request app.TaskCandidateObservationRequest) app.TaskCandidateObservation {
	return app.TaskCandidateObservation{ID: 12, TaskID: request.TaskID, OwnerID: testUserID, ObserverID: testUserID,
		ClientInstallationID: "i1234567", ClientPlatform: "desktop", TaskRevision: request.TaskRevision,
		PlanRevision: request.PlanRevision, RequirementID: request.RequirementID, RequirementManifestSHA256: strings.Repeat("a", 64),
		WorkspaceID: "w1234567", WorkspaceRevision: 10, WorkspaceManifestSHA256: strings.Repeat("b", 64),
		ClientEventID: request.ClientEventID, ClientBuildIdentity: request.ClientBuildIdentity,
		ClientBuildIdentityStatus: app.TaskCandidateObservationBuildUnverified, Surface: request.Surface,
		InputAction: request.InputAction, ExpectedPostcondition: request.ExpectedPostcondition,
		ObservedResult: request.ObservedResult, EvidenceRef: request.EvidenceRef, Source: app.TaskCandidateObservationSourceClient,
		ObservedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
}
