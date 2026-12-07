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
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

type monitorAPIFake struct {
	createCommand app.CreateMonitorCommand
	ownerID       string
	key           string
	controlAction monitor.ControlAction
	controlKey    string
	page          app.PageRequest
	limit         int32
	controlRecord monitor.Record
	record        monitor.Record
	observations  []monitor.Observation
}

func (fake *monitorAPIFake) Create(_ context.Context, ownerID string, command app.CreateMonitorCommand, key string) (monitor.Record, bool, error) {
	fake.ownerID, fake.createCommand, fake.key = ownerID, command, key
	return fake.record, false, nil
}

func (fake *monitorAPIFake) Get(_ context.Context, ownerID, _ string) (monitor.Record, error) {
	fake.ownerID = ownerID
	return fake.record, nil
}

func (fake *monitorAPIFake) List(_ context.Context, ownerID string, _ monitor.Status, page app.PageRequest) (app.MonitorPage, error) {
	fake.ownerID, fake.page = ownerID, page
	return app.MonitorPage{Items: []monitor.Record{fake.record}, NextCursor: "next"}, nil
}

func (fake *monitorAPIFake) Control(_ context.Context, ownerID, _ string, action monitor.ControlAction, _ int64, key string) (monitor.Record, error) {
	fake.ownerID, fake.controlAction, fake.controlKey = ownerID, action, key
	return fake.controlRecord, nil
}

func (fake *monitorAPIFake) ObservationHistory(_ context.Context, ownerID, _ string, limit int32) ([]monitor.Observation, error) {
	fake.ownerID, fake.limit = ownerID, limit
	return fake.observations, nil
}

func TestMonitorRoutesCreateReadObserveAndControlOwnerScopedRecords(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	record := monitorRecordFixture(now)
	fake := &monitorAPIFake{record: record, controlRecord: record, observations: []monitor.Observation{{
		Outcome: monitor.OutcomeSatisfied, Reason: "matched", Evidence: monitor.Evidence{StateCode: "completed"}, CheckedAt: now,
	}}}
	router := gin.New()
	group := router.Group("/api", func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	RegisterMonitorRoutes(group, fake)

	body := `{"conversation_id":"c1234567","condition":{"kind":"task","task":{"task_id":"q1234567","task_revision":3,"subject":"task","expected_task_state":"completed"}},"policy":{"mode":"once","expires_at":"2026-12-08T12:00:00Z"},"action":{"kind":"notify","conversation_id":"c1234567"}}`
	create := httptest.NewRequest(http.MethodPost, "/api/monitors", strings.NewReader(body))
	create.Header.Set("Content-Type", "application/json")
	create.Header.Set("Idempotency-Key", "monitor-create-001")
	created := httptest.NewRecorder()
	router.ServeHTTP(created, create)
	if created.Code != http.StatusCreated || fake.ownerID != "u1234567" || fake.key != "monitor-create-001" ||
		fake.createCommand.Condition.Kind != monitor.ConditionTask || fake.createCommand.Condition.Task.TaskRevision != 3 {
		t.Fatalf("create status or command mismatch: %d %s command=%#v", created.Code, created.Body.String(), fake.createCommand)
	}

	list := httptest.NewRecorder()
	router.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/monitors?status=enabled&limit=10", nil))
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"next_cursor":"next"`) || fake.page.Limit != 10 {
		t.Fatalf("list response mismatch: status=%d body=%s page=%#v", list.Code, list.Body.String(), fake.page)
	}
	get := httptest.NewRecorder()
	router.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/monitors/n1234567", nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"conversation_id":"c1234567"`) {
		t.Fatalf("get response mismatch: status=%d body=%s", get.Code, get.Body.String())
	}
	observations := httptest.NewRecorder()
	router.ServeHTTP(observations, httptest.NewRequest(http.MethodGet, "/api/monitors/n1234567/observations?limit=1", nil))
	if observations.Code != http.StatusOK || !strings.Contains(observations.Body.String(), `"state_code":"completed"`) || fake.limit != 1 {
		t.Fatalf("observation response mismatch: status=%d body=%s limit=%d", observations.Code, observations.Body.String(), fake.limit)
	}
	action := httptest.NewRequest(http.MethodPost, "/api/monitors/n1234567/actions", strings.NewReader(`{"action":"pause","expected_version":1}`))
	action.Header.Set("Content-Type", "application/json")
	action.Header.Set("Idempotency-Key", "monitor-pause-001")
	actionResponse := httptest.NewRecorder()
	router.ServeHTTP(actionResponse, action)
	if actionResponse.Code != http.StatusOK || fake.controlAction != monitor.ControlPause || fake.controlKey != "monitor-pause-001" {
		t.Fatalf("control response mismatch: status=%d body=%s action=%s key=%q", actionResponse.Code, actionResponse.Body.String(), fake.controlAction, fake.controlKey)
	}
}

func TestMonitorRoutesRequireCurrentScopeAndRejectInvalidBodies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("/api", func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindClient, Scopes: []identity.Scope{identity.ScopeTaskRead}})
		c.Next()
	})
	RegisterMonitorRoutes(group, &monitorAPIFake{})
	request := httptest.NewRequest(http.MethodPost, "/api/monitors", strings.NewReader(`{"unexpected":true}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("client without submit scope returned %d %s", response.Code, response.Body.String())
	}
}

func TestMonitorRoutesRequireServerCapturedFileBaseline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("/api", func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession,
			Scopes: []identity.Scope{identity.ScopeTaskSubmit}})
		c.Next()
	})
	fake := &monitorAPIFake{record: monitorRecordFixture(time.Now().UTC())}
	RegisterMonitorRoutes(group, fake)

	callerBaseline := `{"conversation_id":"c1234567","condition":{"kind":"file","file":{"root":{"kind":"workspace","id":"w1234567"},"path":"reports/status.txt","predicate":"changes","baseline":{"exists":true,"sha256_hex":"abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"}}},"policy":{"mode":"once","expires_at":"2026-12-08T12:00:00Z"},"action":{"kind":"notify","conversation_id":"c1234567"}}`
	request := httptest.NewRequest(http.MethodPost, "/api/monitors", strings.NewReader(callerBaseline))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "monitor-caller-baseline-001")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("caller supplied baseline returned %d %s", response.Code, response.Body.String())
	}
	if fake.createCommand.Condition.File != nil {
		t.Fatalf("caller-supplied baseline reached the monitor service: %#v", fake.createCommand)
	}

	serverCapture := `{"conversation_id":"c1234567","condition":{"kind":"file","file":{"root":{"kind":"workspace","id":"w1234567"},"path":"reports/status.txt","predicate":"changes"}},"policy":{"mode":"once","expires_at":"2026-12-08T12:00:00Z"},"action":{"kind":"notify","conversation_id":"c1234567"}}`
	request = httptest.NewRequest(http.MethodPost, "/api/monitors", strings.NewReader(serverCapture))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "monitor-server-baseline-001")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || fake.createCommand.Condition.File == nil || fake.createCommand.Condition.File.Baseline != nil {
		t.Fatalf("baseline capture request returned %d %s command=%#v", response.Code, response.Body.String(), fake.createCommand)
	}
}

func monitorRecordFixture(now time.Time) monitor.Record {
	next := now
	return monitor.Record{Monitor: monitor.Monitor{OwnerID: "u1234567", ConversationID: "c1234567", Status: monitor.StatusEnabled,
		Condition: monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{TaskID: "q1234567", TaskRevision: 3,
			Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted}},
		Policy: monitor.Policy{Mode: monitor.ModeOnce, ExpiresAt: now.Add(time.Hour)},
		Action: monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"}, Version: 1, AuthorizationVersion: 1},
		ID: "n1234567", Generation: 1, LeaseVersion: 0, NextCheckAt: &next, CreatedAt: now, UpdatedAt: now}
}
