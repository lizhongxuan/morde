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
	"morde/server/internal/domain/skillimport"
	"morde/server/internal/domain/vault"
)

type skillImportRoutesFake struct {
	preview app.SkillImportPreviewCommand
	confirm app.SkillImportConfirmCommand
	view    app.SkillImportView
}

func (fake *skillImportRoutesFake) Preview(_ context.Context, principal identity.Principal, command app.SkillImportPreviewCommand) (app.SkillImportPreviewView, error) {
	fake.preview = command
	return app.SkillImportPreviewView{
		PreviewID: "o1234567", ManifestSHA256: strings.Repeat("a", 64),
		Files:     []skillimport.FileInfo{{Path: "SKILL.md", Size: 12, SHA256: strings.Repeat("b", 64)}},
		FileCount: 1, TotalBytes: 12, ExpiresAt: time.Unix(60, 0).UTC(), State: skillimport.PreviewPending,
	}, nil
}

func (fake *skillImportRoutesFake) Confirm(_ context.Context, principal identity.Principal, command app.SkillImportConfirmCommand) (app.SkillImportView, error) {
	fake.confirm = command
	return fake.view, nil
}

func (fake *skillImportRoutesFake) List(context.Context, identity.Principal) ([]app.SkillImportView, error) {
	return []app.SkillImportView{fake.view}, nil
}

func (fake *skillImportRoutesFake) SetEnabled(_ context.Context, _ identity.Principal, _ string, revision int64, enabled bool) (app.SkillImportView, error) {
	fake.view.Revision = revision + 1
	fake.view.Enabled = enabled
	return fake.view, nil
}

type vaultRoutesFake struct {
	view  app.SecretView
	value string
}

func (fake *vaultRoutesFake) Create(_ context.Context, _ identity.Principal, command app.CreateSecretCommand) (app.SecretView, bool, error) {
	fake.value = string(command.Value)
	return fake.view, false, nil
}

func (fake *vaultRoutesFake) List(context.Context, identity.Principal) ([]app.SecretView, error) {
	return []app.SecretView{fake.view}, nil
}

func (fake *vaultRoutesFake) Rotate(_ context.Context, _ identity.Principal, _ string, command app.RotateSecretCommand) (app.SecretView, bool, error) {
	fake.value = string(command.Value)
	fake.view.Version = command.ExpectedVersion + 1
	return fake.view, true, nil
}

func (fake *vaultRoutesFake) Revoke(_ context.Context, _ identity.Principal, _ string, command app.RevokeSecretCommand) (app.SecretView, bool, error) {
	fake.view.Status = vault.StatusRevoked
	fake.view.Version = command.ExpectedVersion + 1
	return fake.view, true, nil
}

func personalExtensionRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	return router
}

func TestSkillImportRoutesReturnMetadataAndRequireIdempotency(t *testing.T) {
	fake := &skillImportRoutesFake{view: app.SkillImportView{
		SkillID: "si_1234567", Version: 1, Digest: strings.Repeat("c", 64), Name: "Review", Description: "Review changes",
		Enabled: false, Revision: 1, CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(),
	}}
	router := personalExtensionRouter()
	RegisterSkillImportRoutes(router.Group("/api"), fake)

	preview := httptest.NewRequest(http.MethodPost, "/api/skill-imports/preview", strings.NewReader(`{"files":[{"path":"SKILL.md","attachment_id":"a1234567"}]}`))
	preview.Header.Set("Content-Type", "application/json")
	preview.Header.Set("Idempotency-Key", "o1234567")
	previewResponse := httptest.NewRecorder()
	router.ServeHTTP(previewResponse, preview)
	if previewResponse.Code != http.StatusOK || previewResponse.Header().Get("Cache-Control") != "no-store" || strings.Contains(previewResponse.Body.String(), "content") {
		t.Fatalf("preview status/cache/body = %d/%q/%s", previewResponse.Code, previewResponse.Header().Get("Cache-Control"), previewResponse.Body.String())
	}
	if fake.preview.IdempotencyKey != "o1234567" || len(fake.preview.Files) != 1 || fake.preview.Files[0].AttachmentID != "a1234567" {
		t.Fatalf("preview command was not mapped correctly: %#v", fake.preview)
	}

	confirm := httptest.NewRequest(http.MethodPost, "/api/skill-imports", strings.NewReader(`{"preview_id":"o1234567","manifest_sha256":"`+strings.Repeat("a", 64)+`"}`))
	confirm.Header.Set("Content-Type", "application/json")
	confirm.Header.Set("Idempotency-Key", "o2234567")
	confirmResponse := httptest.NewRecorder()
	router.ServeHTTP(confirmResponse, confirm)
	if confirmResponse.Code != http.StatusOK || confirmResponse.Header().Get("Cache-Control") != "no-store" || strings.Contains(confirmResponse.Body.String(), "SKILL.md") {
		t.Fatalf("confirm status/cache/body = %d/%q/%s", confirmResponse.Code, confirmResponse.Header().Get("Cache-Control"), confirmResponse.Body.String())
	}
	if fake.confirm.PreviewID != "o1234567" || fake.confirm.IdempotencyKey != "o2234567" {
		t.Fatalf("confirm command was not mapped correctly: %#v", fake.confirm)
	}

	missingKey := httptest.NewRequest(http.MethodPost, "/api/skill-imports", strings.NewReader(`{"preview_id":"o1234567","manifest_sha256":"`+strings.Repeat("a", 64)+`"}`))
	missingKey.Header.Set("Content-Type", "application/json")
	missingKeyResponse := httptest.NewRecorder()
	router.ServeHTTP(missingKeyResponse, missingKey)
	if missingKeyResponse.Code != http.StatusBadRequest {
		t.Fatalf("missing idempotency key status = %d, body=%s", missingKeyResponse.Code, missingKeyResponse.Body.String())
	}
}

func TestVaultRoutesNeverReturnSecretValues(t *testing.T) {
	secretValue := "sensitive-vault-value"
	fake := &vaultRoutesFake{view: app.SecretView{
		ID: "v1234567", Name: "Deployment", Scope: vault.Scope{
			TargetKind: vault.TargetHost, TargetID: "h1234567", Capability: vault.CapabilityHostCommand, Purpose: vault.PurposeAPIKey,
		}, Version: 1, Status: vault.StatusActive, CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(),
	}}
	router := personalExtensionRouter()
	RegisterVaultRoutes(router.Group("/api"), fake)

	create := httptest.NewRequest(http.MethodPost, "/api/vault/secrets", strings.NewReader(`{"name":"Deployment","scope":{"target_kind":"host","target_id":"h1234567","capability":"host.command","purpose":"api_key"},"value":"`+secretValue+`"}`))
	create.Header.Set("Content-Type", "application/json")
	create.Header.Set("Idempotency-Key", "o1234567")
	createResponse := httptest.NewRecorder()
	router.ServeHTTP(createResponse, create)
	if createResponse.Code != http.StatusOK || createResponse.Header().Get("Cache-Control") != "no-store" || strings.Contains(createResponse.Body.String(), secretValue) {
		t.Fatalf("create status/cache/body = %d/%q/%s", createResponse.Code, createResponse.Header().Get("Cache-Control"), createResponse.Body.String())
	}
	if fake.value != secretValue {
		t.Fatalf("create secret was not passed to the service")
	}

	rotate := httptest.NewRequest(http.MethodPut, "/api/vault/secrets/v1234567", strings.NewReader(`{"expected_version":1,"value":"`+secretValue+`"}`))
	rotate.Header.Set("Content-Type", "application/json")
	rotate.Header.Set("Idempotency-Key", "o2234567")
	rotateResponse := httptest.NewRecorder()
	router.ServeHTTP(rotateResponse, rotate)
	if rotateResponse.Code != http.StatusOK || rotateResponse.Header().Get("Cache-Control") != "no-store" || strings.Contains(rotateResponse.Body.String(), secretValue) {
		t.Fatalf("rotate status/cache/body = %d/%q/%s", rotateResponse.Code, rotateResponse.Header().Get("Cache-Control"), rotateResponse.Body.String())
	}

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/vault/secrets"},
		{http.MethodDelete, "/api/vault/secrets/v1234567"},
	} {
		request := httptest.NewRequest(route.method, route.path, nil)
		if route.method == http.MethodDelete {
			request = httptest.NewRequest(route.method, route.path, strings.NewReader(`{"expected_version":2}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Idempotency-Key", "o3234567")
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), secretValue) {
			t.Fatalf("%s %s status/cache/body = %d/%q/%s", route.method, route.path, response.Code, response.Header().Get("Cache-Control"), response.Body.String())
		}
	}
}

func TestPersonalSkillAndVaultRoutesAreAllowedForClientCredentialsOnlyAsUserActions(t *testing.T) {
	allowed := []struct{ method, path string }{
		{http.MethodPost, "/api/skill-imports/preview"},
		{http.MethodPost, "/api/skill-imports"},
		{http.MethodGet, "/api/skills"},
		{http.MethodPost, "/api/skills/:id/actions"},
		{http.MethodGet, "/api/skills/:id/shares"},
		{http.MethodPost, "/api/skills/:id/shares"},
		{http.MethodDelete, "/api/skills/:id/shares/:share_id"},
		{http.MethodGet, "/api/vault/secrets"},
		{http.MethodPost, "/api/vault/secrets"},
		{http.MethodPut, "/api/vault/secrets/:id"},
		{http.MethodDelete, "/api/vault/secrets/:id"},
	}
	for _, route := range allowed {
		if !clientCredentialRoute(route.method, route.path) {
			t.Errorf("clientCredentialRoute(%q, %q) = false", route.method, route.path)
		}
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/skills/:id/actions"},
		{http.MethodGet, "/api/vault/secrets"},
	} {
		if clientScheduleGrantRoute(route.method, route.path) {
			t.Errorf("clientScheduleGrantRoute(%q, %q) = true", route.method, route.path)
		}
	}
}
