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
)

type skillShareRoutesFake struct {
	principal      identity.Principal
	createSkillID  string
	createCommand  app.SkillShareCreateCommand
	listSkillID    string
	revokeSkillID  string
	revokeShareID  string
	revokeRevision int64
	created        app.SkillShareView
	listed         []app.SkillShareView
	revoked        app.SkillShareView
}

func (fake *skillShareRoutesFake) CreateShare(_ context.Context, principal identity.Principal, skillID string,
	command app.SkillShareCreateCommand) (app.SkillShareView, error) {
	fake.principal, fake.createSkillID, fake.createCommand = principal, skillID, command
	return fake.created, nil
}

func (fake *skillShareRoutesFake) ListShares(_ context.Context, principal identity.Principal,
	skillID string) ([]app.SkillShareView, error) {
	fake.principal, fake.listSkillID = principal, skillID
	return fake.listed, nil
}

func (fake *skillShareRoutesFake) RevokeShare(_ context.Context, principal identity.Principal,
	skillID, shareID string, expectedRevision int64) (app.SkillShareView, error) {
	fake.principal, fake.revokeSkillID, fake.revokeShareID, fake.revokeRevision = principal, skillID, shareID, expectedRevision
	return fake.revoked, nil
}

func TestSkillShareRoutesBindOwnerScopeAndHideMembershipFences(t *testing.T) {
	gin.SetMode(gin.TestMode)
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession}
	now := time.Unix(123, 0).UTC()
	fake := &skillShareRoutesFake{
		created: app.SkillShareView{ShareID: "ss_1234567", SkillID: "si_1234567", Version: 2,
			Digest: strings.Repeat("a", 64), Name: "Review", Description: "Review changes", ProjectID: "j1234567",
			MemberID: "u7654321", State: skillimport.ShareActive, Revision: 1, CreatedAt: now, UpdatedAt: now,
			OwnerStillCurrent: true, TargetMemberStillCurrent: true, Available: true},
		listed: []app.SkillShareView{{ShareID: "ss_1234567", SkillID: "si_1234567", Version: 2,
			Digest: strings.Repeat("a", 64), ProjectID: "j1234567", MemberID: "u7654321", State: skillimport.ShareActive,
			Revision: 1, CreatedAt: now, UpdatedAt: now, OwnerStillCurrent: true, TargetMemberStillCurrent: true, Available: true}},
		revoked: app.SkillShareView{ShareID: "ss_1234567", SkillID: "si_1234567", Version: 2,
			Digest: strings.Repeat("a", 64), ProjectID: "j1234567", MemberID: "u7654321", State: skillimport.ShareRevoked,
			Revision: 2, CreatedAt: now, UpdatedAt: now, RevokedAt: &now},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(principalKey, principal); c.Next() })
	RegisterSkillShareRoutes(router.Group("/api"), fake)

	create := httptest.NewRequest(http.MethodPost, "/api/skills/si_1234567/shares",
		strings.NewReader(`{"version":2,"expected_skill_revision":4,"project_id":"j1234567","member_id":"u7654321"}`))
	create.Header.Set("Content-Type", "application/json")
	create.Header.Set("Idempotency-Key", "o1234567")
	createResponse := httptest.NewRecorder()
	router.ServeHTTP(createResponse, create)
	if createResponse.Code != http.StatusOK || createResponse.Header().Get("Cache-Control") != "no-store" ||
		strings.Contains(createResponse.Body.String(), "owner_joined") || strings.Contains(createResponse.Body.String(), "target_member_joined") ||
		!strings.Contains(createResponse.Body.String(), `"available":true`) {
		t.Fatalf("create share response = %d %q %s", createResponse.Code, createResponse.Header().Get("Cache-Control"), createResponse.Body.String())
	}
	if fake.principal.UserID != principal.UserID || fake.createSkillID != "si_1234567" ||
		fake.createCommand.Version != 2 || fake.createCommand.ExpectedSkillRevision != 4 || fake.createCommand.ProjectID != "j1234567" ||
		fake.createCommand.MemberID != "u7654321" || fake.createCommand.IdempotencyKey != "o1234567" {
		t.Fatalf("create share command mapping = %+v / %+v", fake.principal, fake.createCommand)
	}

	list := httptest.NewRequest(http.MethodGet, "/api/skills/si_1234567/shares", nil)
	listResponse := httptest.NewRecorder()
	router.ServeHTTP(listResponse, list)
	if listResponse.Code != http.StatusOK || fake.listSkillID != "si_1234567" || !strings.HasPrefix(listResponse.Body.String(), "[") {
		t.Fatalf("list shares response = %d %s", listResponse.Code, listResponse.Body.String())
	}

	revoke := httptest.NewRequest(http.MethodDelete, "/api/skills/si_1234567/shares/ss_1234567", strings.NewReader(`{"expected_revision":1}`))
	revoke.Header.Set("Content-Type", "application/json")
	revokeResponse := httptest.NewRecorder()
	router.ServeHTTP(revokeResponse, revoke)
	if revokeResponse.Code != http.StatusOK || fake.revokeSkillID != "si_1234567" || fake.revokeShareID != "ss_1234567" || fake.revokeRevision != 1 ||
		!strings.Contains(revokeResponse.Body.String(), `"state":"revoked"`) {
		t.Fatalf("revoke share response = %d %s, mapped=%s/%s/%d", revokeResponse.Code, revokeResponse.Body.String(), fake.revokeSkillID, fake.revokeShareID, fake.revokeRevision)
	}
}

func TestSkillShareCreateRouteRequiresIdempotencyAndRejectsUnknownFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := &skillShareRoutesFake{}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	RegisterSkillShareRoutes(router.Group("/api"), fake)
	for _, testCase := range []struct {
		body   string
		key    string
		status int
	}{
		{body: `{"version":1,"expected_skill_revision":1,"project_id":"j1234567","owner_id":"u7654321"}`, key: "o1234567", status: http.StatusBadRequest},
		{body: `{"version":1,"expected_skill_revision":1,"project_id":"j1234567"}`, status: http.StatusBadRequest},
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/skills/si_1234567/shares", strings.NewReader(testCase.body))
		request.Header.Set("Content-Type", "application/json")
		if testCase.key != "" {
			request.Header.Set("Idempotency-Key", testCase.key)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != testCase.status {
			t.Fatalf("invalid share request status = %d, want %d: %s", response.Code, testCase.status, response.Body.String())
		}
	}
}
