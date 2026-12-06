package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
)

type taskActivityRouteStub struct {
	pageRequest   app.TaskActivityRequest
	contentTaskID string
	contentID     string
	contentCursor string
	pageCalls     int
	contentCalls  int
	record        app.TaskActivityRecord
}

func (s *taskActivityRouteStub) GetTaskActivityPage(_ context.Context, _ identity.Principal, taskID string, request app.TaskActivityRequest) (app.TaskActivityPage, error) {
	s.pageCalls++
	s.pageRequest = request
	scope := "agent"
	if request.Scope == "unassigned" {
		scope = "unassigned"
	}
	items := []app.TaskActivityRecord{}
	if s.record.ID != "" {
		items = append(items, s.record)
	}
	return app.TaskActivityPage{TaskID: taskID, Scope: scope, Items: items, Watermarks: []app.TaskActivityWatermark{}}, nil
}

func (s *taskActivityRouteStub) GetTaskActivityContentPage(_ context.Context, _ identity.Principal, taskID, recordID, cursor string) (app.TaskActivityContentPage, error) {
	s.contentCalls++
	s.contentTaskID, s.contentID, s.contentCursor = taskID, recordID, cursor
	content := "saved activity"
	return app.TaskActivityContentPage{ID: recordID, Source: "dsh_checkpoint", Completeness: "complete", Content: &content}, nil
}

func taskActivityTestRouter(service TaskActivityRecordService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	(&api{}).registerTaskActivityRecords(engine.Group("/api"), service)
	return engine
}

func TestTaskActivityRoutesAreNoStoreAndPassScopedCursors(t *testing.T) {
	service := &taskActivityRouteStub{}
	engine := taskActivityTestRouter(service)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/tasks/q1234567/activity?agent_id=session-123&after_cursor=after-1", nil))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "private, no-store" ||
		response.Header().Get("Pragma") != "no-cache" || response.Header().Get("Referrer-Policy") != "no-referrer" ||
		service.pageCalls != 1 || service.pageRequest.AgentID != "session-123" || service.pageRequest.AfterCursor != "after-1" {
		t.Fatalf("activity page response=%d headers=%v body=%s request=%+v calls=%d", response.Code, response.Header(), response.Body.String(), service.pageRequest, service.pageCalls)
	}
	response = httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/tasks/q1234567/activity?scope=unassigned&cursor=history-1", nil))
	if response.Code != http.StatusOK || service.pageCalls != 2 || service.pageRequest.Scope != "unassigned" || service.pageRequest.Cursor != "history-1" {
		t.Fatalf("unassigned activity page response=%d body=%s request=%+v calls=%d", response.Code, response.Body.String(), service.pageRequest, service.pageCalls)
	}

	response = httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/tasks/q1234567/activity/act1_example?cursor=content-2", nil))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "private, no-store" ||
		response.Header().Get("Pragma") != "no-cache" || response.Header().Get("Referrer-Policy") != "no-referrer" ||
		service.contentCalls != 1 || service.contentTaskID != "q1234567" || service.contentID != "act1_example" || service.contentCursor != "content-2" ||
		!strings.Contains(response.Body.String(), `"content":"saved activity"`) {
		t.Fatalf("activity content response=%d headers=%v body=%s record=%q cursor=%q calls=%d", response.Code, response.Header(), response.Body.String(), service.contentID, service.contentCursor, service.contentCalls)
	}
}

func TestTaskActivityRoutesRejectAmbiguousQueryAndBody(t *testing.T) {
	service := &taskActivityRouteStub{}
	engine := taskActivityTestRouter(service)
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity?agent_id=session-123&scope=unassigned", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity?agent_id=session-123&agent_id=session-456", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity?scope=all", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity?scope=unassigned&cursor=one&after_cursor=two", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity?agent_id=session-123", strings.NewReader("{}")),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity/act1_example?unknown=x", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity/act1_example?cursor=one&cursor=two", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/activity/act1_example", strings.NewReader("{}")),
	} {
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("accepted invalid request %s: status=%d body=%s", request.URL.String(), response.Code, response.Body.String())
		}
	}
	if service.pageCalls != 0 || service.contentCalls != 0 {
		t.Fatalf("invalid activity requests reached the service: pages=%d contents=%d", service.pageCalls, service.contentCalls)
	}
}

func TestTaskActivityRoutesAcceptClientCredentials(t *testing.T) {
	for _, path := range []string{"/api/tasks/:id/activity", "/api/tasks/:id/activity/:record_id"} {
		if !clientCredentialRoute(http.MethodGet, path) {
			t.Fatalf("client credentials cannot read %s", path)
		}
	}
}

func TestTaskActivityRoutePreservesEvidenceAvailability(t *testing.T) {
	service := &taskActivityRouteStub{record: app.TaskActivityRecord{ID: "act1_tool", Type: "tool_operation",
		Title: "Run a Workspace command", Status: "succeeded", ContentState: "available",
		EvidenceState: "available", OutputCaptureState: "not_recorded"}}
	response := httptest.NewRecorder()
	taskActivityTestRouter(service).ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/tasks/q1234567/activity?agent_id=session-123", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"evidence_state":"available"`) ||
		!strings.Contains(response.Body.String(), `"output_capture_state":"not_recorded"`) {
		t.Fatalf("activity route dropped evidence availability: status=%d body=%s", response.Code, response.Body.String())
	}
}
