package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
)

type eventTriggerAPIFake struct {
	view   app.EventTriggerView
	secret string
	owner  string
}

func (fake *eventTriggerAPIFake) List(_ context.Context, principal identity.Principal) ([]app.EventTriggerView, error) {
	fake.owner = principal.UserID
	return []app.EventTriggerView{fake.view}, nil
}

func (fake *eventTriggerAPIFake) Get(_ context.Context, principal identity.Principal, id string) (app.EventTriggerView, error) {
	fake.owner = principal.UserID
	if id != fake.view.ID {
		return app.EventTriggerView{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	return fake.view, nil
}

func (fake *eventTriggerAPIFake) Create(_ context.Context, principal identity.Principal, command app.CreateEventTriggerCommand) (app.CreateEventTriggerResult, error) {
	fake.owner = principal.UserID
	if command.IdempotencyKey == "" {
		return app.CreateEventTriggerResult{}, domain.InvalidArgument("Idempotency-Key", "required")
	}
	fake.view.Revision = 1
	fake.secret = "one-time-secret"
	return app.CreateEventTriggerResult{Trigger: fake.view, Secret: fake.secret}, nil
}

func (fake *eventTriggerAPIFake) Update(_ context.Context, principal identity.Principal, id string, command app.UpdateEventTriggerCommand) (app.EventTriggerView, error) {
	fake.owner = principal.UserID
	fake.view.Revision = command.ExpectedRevision + 1
	return fake.view, nil
}

func (fake *eventTriggerAPIFake) SetEnabled(_ context.Context, principal identity.Principal, _ string, enabled bool, command app.EventTriggerRevisionCommand) (app.EventTriggerView, error) {
	fake.owner = principal.UserID
	fake.view.Enabled = enabled
	fake.view.Revision = command.ExpectedRevision + 1
	return fake.view, nil
}

func (fake *eventTriggerAPIFake) RotateSecret(_ context.Context, principal identity.Principal, _ string, command app.EventTriggerRevisionCommand) (app.CreateEventTriggerResult, error) {
	fake.owner = principal.UserID
	fake.view.Revision = command.ExpectedRevision + 1
	fake.view.SecretVersion++
	fake.secret = "rotated-secret"
	return app.CreateEventTriggerResult{Trigger: fake.view, Secret: fake.secret}, nil
}

func (fake *eventTriggerAPIFake) Delete(_ context.Context, principal identity.Principal, _ string, _ app.EventTriggerRevisionCommand) error {
	fake.owner = principal.UserID
	return nil
}

func TestEventTriggerRoutesRevealSecretOnlyOnCreateAndRotation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := &eventTriggerAPIFake{view: app.EventTriggerView{
		ID: "e1234567", Name: "Deploy notifications", TargetConversationID: "c1234567",
		EventTypes: []string{"build.failed"}, Action: eventtrigger.ActionPostOnly, Instruction: "Report status",
		Enabled: true, Revision: 1, SecretVersion: 1, HasSecret: true, CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(),
	}}
	router := gin.New()
	group := router.Group("/api", func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	RegisterEventTriggerRoutes(group, fake)

	createBody := `{"name":"Deploy notifications","target_conversation_id":"c1234567","event_types":["build.failed"],"action":"post_only","instruction":"Report status","allowed_tools":[],"resource_ids":[]}`
	create := httptest.NewRequest(http.MethodPost, "/api/event-triggers", strings.NewReader(createBody))
	create.Header.Set("Content-Type", "application/json")
	create.Header.Set("Idempotency-Key", "o1234567")
	createResponse := httptest.NewRecorder()
	router.ServeHTTP(createResponse, create)
	if createResponse.Code != http.StatusCreated || createResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create status/cache = %d/%q, body=%s", createResponse.Code, createResponse.Header().Get("Cache-Control"), createResponse.Body.String())
	}
	var created eventTriggerMutationResponse
	if err := json.Unmarshal(createResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Secret != "one-time-secret" || created.Trigger.ID != fake.view.ID || fake.owner != "u1234567" {
		t.Fatalf("create response or owner mismatch: %#v owner=%q", created, fake.owner)
	}

	patchBody := `{"expected_revision":1,"name":"Deploy alerts","target_conversation_id":"c1234567","event_types":["build.failed"],"action":"post_only","instruction":"Report status","allowed_tools":[],"resource_ids":[]}`
	patchRequest := httptest.NewRequest(http.MethodPatch, "/api/event-triggers/e1234567", strings.NewReader(patchBody))
	patchRequest.Header.Set("Content-Type", "application/json")
	patchResponse := httptest.NewRecorder()
	router.ServeHTTP(patchResponse, patchRequest)
	if patchResponse.Code != http.StatusOK || patchResponse.Header().Get("Cache-Control") != "no-store" ||
		strings.Contains(patchResponse.Body.String(), "one-time-secret") {
		t.Fatalf("patch status/cache/secret = %d/%q/%s", patchResponse.Code, patchResponse.Header().Get("Cache-Control"), patchResponse.Body.String())
	}

	for _, path := range []string{"/api/event-triggers", "/api/event-triggers/e1234567"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "one-time-secret") || strings.Contains(response.Body.String(), "rotated-secret") {
			t.Fatalf("GET %s leaked secret or failed: status=%d body=%s", path, response.Code, response.Body.String())
		}
	}

	rotate := httptest.NewRequest(http.MethodPost, "/api/event-triggers/e1234567/actions", strings.NewReader(`{"action":"rotate_secret","expected_revision":1}`))
	rotate.Header.Set("Content-Type", "application/json")
	rotateResponse := httptest.NewRecorder()
	router.ServeHTTP(rotateResponse, rotate)
	var rotated eventTriggerMutationResponse
	if err := json.Unmarshal(rotateResponse.Body.Bytes(), &rotated); err != nil {
		t.Fatal(err)
	}
	if rotateResponse.Code != http.StatusOK || rotateResponse.Header().Get("Cache-Control") != "no-store" || rotated.Secret != "rotated-secret" || rotated.Trigger.SecretVersion != 2 {
		t.Fatalf("rotation response mismatch: status=%d body=%s", rotateResponse.Code, rotateResponse.Body.String())
	}
	request := httptest.NewRequest(http.MethodGet, "/api/event-triggers/e1234567", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "rotated-secret") {
		t.Fatalf("post-rotation GET leaked the new secret or failed: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestEventTriggerRoutesRequireRevisionForMutationAndRejectUnknownAction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := &eventTriggerAPIFake{view: app.EventTriggerView{ID: "e1234567"}}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
	})
	RegisterEventTriggerRoutes(router.Group("/api"), fake)

	for _, body := range []string{`{"action":"enable"}`, `{"action":"invented","expected_revision":1}`} {
		request := httptest.NewRequest(http.MethodPost, "/api/event-triggers/e1234567/actions", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("action %s status = %d; want 400, body=%s", body, response.Code, response.Body.String())
		}
	}
}
