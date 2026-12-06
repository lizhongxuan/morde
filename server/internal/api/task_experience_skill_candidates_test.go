package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

type taskExperienceSkillCandidateServiceStub struct {
	principal  identity.Principal
	taskID     string
	claimID    string
	mutationID string
	object     personal.Object
	calls      int
	err        error
}

func (s *taskExperienceSkillCandidateServiceStub) CreateCandidate(_ context.Context, principal identity.Principal,
	taskID, claimID, mutationID string) (personal.Object, error) {
	s.principal, s.taskID, s.claimID, s.mutationID = principal, taskID, claimID, mutationID
	s.calls++
	return s.object, s.err
}

func taskExperienceSkillCandidateRouter(principal *identity.Principal,
	service TaskExperienceSkillCandidateService) *gin.Engine {
	router := gin.New()
	if principal != nil {
		router.Use(func(c *gin.Context) {
			c.Set(principalKey, *principal)
			c.Next()
		})
	}
	registerTaskExperienceSkillCandidateRoute(router.Group("/api"), service)
	return router
}

func TestTaskExperienceSkillCandidateRouteForwardsOnlyClaimSelection(t *testing.T) {
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
	service := &taskExperienceSkillCandidateServiceStub{object: personal.Object{ObjectType: personal.ObjectTypeSkillCandidate,
		ObjectID: "sk_0123abcd", Revision: 1, Body: json.RawMessage(`{"scope":"personal","status":"candidate"}`)}}
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/skill-candidates", strings.NewReader(`{"claim_id":"claim-1"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "task-skill-create-1")
	response := httptest.NewRecorder()
	taskExperienceSkillCandidateRouter(&principal, service).ServeHTTP(response, request)
	var body taskExperienceSkillCandidateResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK ||
		service.calls != 1 || !reflect.DeepEqual(service.principal, principal) || service.taskID != "q1234567" ||
		service.claimID != "claim-1" || service.mutationID != "task-skill-create-1" ||
		body.Object.ObjectID != service.object.ObjectID || body.Object.Revision != 1 {
		t.Fatalf("status=%d object=%+v service=%+v body=%s err=%v", response.Code, body.Object, service, response.Body, err)
	}
}

func TestTaskExperienceSkillCandidateRouteRejectsSourcePayloadAndMissingAuthorization(t *testing.T) {
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
	for _, test := range []struct {
		name      string
		principal *identity.Principal
		body      string
		key       string
		status    int
	}{
		{name: "client cannot provide source", principal: &principal, body: `{"claim_id":"claim-1","source":{"task_id":"q1234567"}}`, key: "task-skill-create-2", status: http.StatusBadRequest},
		{name: "missing key", principal: &principal, body: `{"claim_id":"claim-1"}`, status: http.StatusBadRequest},
		{name: "missing principal", body: `{"claim_id":"claim-1"}`, key: "task-skill-create-3", status: http.StatusUnauthorized},
		{name: "blank claim", principal: &principal, body: `{"claim_id":" "}`, key: "task-skill-create-4", status: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &taskExperienceSkillCandidateServiceStub{}
			request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/skill-candidates", strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			if test.key != "" {
				request.Header.Set("Idempotency-Key", test.key)
			}
			response := httptest.NewRecorder()
			taskExperienceSkillCandidateRouter(test.principal, service).ServeHTTP(response, request)
			if response.Code != test.status || service.calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s; want status=%d and no call", response.Code, service.calls, response.Body, test.status)
			}
		})
	}
}

func TestTaskExperienceSkillCandidateRouteMapsServiceErrors(t *testing.T) {
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
	service := &taskExperienceSkillCandidateServiceStub{err: domain.NewError(domain.CodeConflict, "result is no longer current")}
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/skill-candidates", strings.NewReader(`{"claim_id":"claim-1"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "task-skill-create-5")
	response := httptest.NewRecorder()
	taskExperienceSkillCandidateRouter(&principal, service).ServeHTTP(response, request)
	if response.Code != http.StatusConflict || service.calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s; want conflict", response.Code, service.calls, response.Body)
	}
}
