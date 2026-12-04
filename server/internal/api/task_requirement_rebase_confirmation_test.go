package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type taskRequirementRebaseConfirmationAPITestService struct {
	*taskServiceStub
	principal identity.Principal
	taskID    string
	input     app.TaskRequirementRebaseConfirmationInput
	result    app.TaskRequirementRebaseConfirmation
	calls     int
	err       error
}

func (s *taskRequirementRebaseConfirmationAPITestService) ConfirmTaskRequirementRebaseDisposition(_ context.Context,
	principal identity.Principal, taskID string, input app.TaskRequirementRebaseConfirmationInput) (app.TaskRequirementRebaseConfirmation, error) {
	s.principal, s.taskID, s.input = principal, taskID, input
	s.calls++
	return s.result, s.err
}

func TestConfirmTaskRequirementRebaseDispositionRequiresExactStrongFence(t *testing.T) {
	gin.SetMode(gin.TestMode)
	digest := strings.Repeat("a", 64)
	confirmedAt := time.Date(2026, 11, 30, 1, 2, 3, 0, time.UTC)
	service := &taskRequirementRebaseConfirmationAPITestService{taskServiceStub: &taskServiceStub{}, result: app.TaskRequirementRebaseConfirmation{
		TaskID: "q1234567", TaskRevision: 3, PlanRevision: 2, PlanEventSequence: 19,
		PriorTaskRevision: 2, PriorPlanRevision: 1, PriorManifestDigest: strings.Repeat("b", 64),
		CurrentManifestDigest: strings.Repeat("c", 64), PriorRequirementID: task.PlanVerificationRequirementID("rq_" + strings.Repeat("1", 64)),
		Action: task.PlanRequirementRebaseRedo, CurrentRequirementIDs: []task.PlanVerificationRequirementID{task.PlanVerificationRequirementID("rq_" + strings.Repeat("2", 64))},
		DispositionDigest: digest, ConfirmedAt: confirmedAt,
	}}
	principal := identity.Principal{UserID: testUserID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: testTokenID}
	engine := taskRequirementConfirmationTestRouter(service, &principal)
	body := `{"expected_task_revision":3,"expected_plan_revision":2,"expected_plan_event_sequence":19,"prior_requirement_id":"rq_` + strings.Repeat("1", 64) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/requirement-rebase/confirm", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", `"`+digest+`"`)
	request.Header.Set("Idempotency-Key", "confirm-rebase-item-19")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.calls != 1 {
		t.Fatalf("confirmation status=%d calls=%d body=%s; want 200 and one call", response.Code, service.calls, response.Body)
	}
	if service.principal.UserID != principal.UserID || service.principal.Kind != principal.Kind || service.taskID != "q1234567" ||
		service.input.TaskRevision != 3 || service.input.PlanRevision != 2 || service.input.PlanEventSequence != 19 ||
		service.input.PriorRequirementID != service.result.PriorRequirementID || service.input.DispositionDigest != digest ||
		service.input.IdempotencyKey != "confirm-rebase-item-19" {
		t.Fatalf("confirmation service received wrong authenticated fence: principal=%+v task=%q input=%+v",
			service.principal, service.taskID, service.input)
	}
	responseBody := response.Body.String()
	if !strings.Contains(responseBody, `"action":"redo"`) || !strings.Contains(responseBody, `"current_requirement_ids":["rq_`+strings.Repeat("2", 64)+`"]`) ||
		strings.Contains(responseBody, "confirmed_by_user_id") || strings.Contains(responseBody, "task_authorization_version") ||
		response.Header().Get("ETag") != `"`+digest+`"` || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("confirmation response is incomplete or leaks internal identity: %s", responseBody)
	}
}

func TestConfirmTaskRequirementRebaseDispositionRejectsMalformedOrUnfencedRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &taskRequirementRebaseConfirmationAPITestService{taskServiceStub: &taskServiceStub{}}
	principal := identity.Principal{UserID: testUserID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: testTokenID}
	validBody := `{"expected_task_revision":3,"expected_plan_revision":2,"expected_plan_event_sequence":19,"prior_requirement_id":"rq_` + strings.Repeat("1", 64) + `"}`
	tests := []struct {
		name         string
		principal    *identity.Principal
		body         string
		query        string
		key          string
		ifMatch      string
		extraIfMatch []string
	}{
		{name: "missing authentication", body: validBody, key: "confirm-rebase-item", ifMatch: `"` + strings.Repeat("a", 64) + `"`},
		{name: "client action injection", principal: &principal,
			body: `{"expected_task_revision":3,"expected_plan_revision":2,"expected_plan_event_sequence":19,"prior_requirement_id":"rq_` + strings.Repeat("1", 64) + `","action":"remove"}`,
			key:  "confirm-rebase-item", ifMatch: `"` + strings.Repeat("a", 64) + `"`},
		{name: "client target injection", principal: &principal,
			body: `{"expected_task_revision":3,"expected_plan_revision":2,"expected_plan_event_sequence":19,"prior_requirement_id":"rq_` + strings.Repeat("1", 64) + `","current_requirement_ids":[]}`,
			key:  "confirm-rebase-item", ifMatch: `"` + strings.Repeat("a", 64) + `"`},
		{name: "missing If-Match", principal: &principal, body: validBody, key: "confirm-rebase-item"},
		{name: "weak If-Match", principal: &principal, body: validBody, key: "confirm-rebase-item", ifMatch: "W/\"" + strings.Repeat("a", 64) + "\""},
		{name: "repeated If-Match", principal: &principal, body: validBody, key: "confirm-rebase-item",
			ifMatch: `"` + strings.Repeat("a", 64) + `"`, extraIfMatch: []string{`"` + strings.Repeat("a", 64) + `"`}},
		{name: "missing idempotency", principal: &principal, body: validBody, ifMatch: `"` + strings.Repeat("a", 64) + `"`},
		{name: "query string", principal: &principal, body: validBody, query: "?action=remove", key: "confirm-rebase-item", ifMatch: `"` + strings.Repeat("a", 64) + `"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			engine := taskRequirementConfirmationTestRouter(service, test.principal)
			request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/requirement-rebase/confirm"+test.query, strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			if test.ifMatch != "" {
				request.Header.Set("If-Match", test.ifMatch)
			}
			for _, value := range test.extraIfMatch {
				request.Header.Add("If-Match", value)
			}
			if test.key != "" {
				request.Header.Set("Idempotency-Key", test.key)
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			if response.Code < http.StatusBadRequest || service.calls != 0 {
				t.Fatalf("status=%d service calls=%d body=%s; want request rejected before service", response.Code, service.calls, response.Body)
			}
		})
	}
}

func TestConfirmTaskRequirementRebaseDispositionPropagatesStaleConflict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &taskRequirementRebaseConfirmationAPITestService{taskServiceStub: &taskServiceStub{}, err: domain.NewError(domain.CodeConflict, "stale disposition")}
	principal := identity.Principal{UserID: testUserID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: testTokenID}
	engine := taskRequirementConfirmationTestRouter(service, &principal)
	body := `{"expected_task_revision":3,"expected_plan_revision":2,"expected_plan_event_sequence":19,"prior_requirement_id":"rq_` + strings.Repeat("1", 64) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/requirement-rebase/confirm", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", `"`+strings.Repeat("a", 64)+`"`)
	request.Header.Set("Idempotency-Key", "confirm-rebase-item")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusConflict || service.calls != 1 {
		t.Fatalf("stale confirmation status=%d calls=%d body=%s; want 409 and one call", response.Code, service.calls, response.Body)
	}
}
