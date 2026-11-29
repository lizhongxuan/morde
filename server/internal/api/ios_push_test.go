package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/notification"
)

type iosPushRoutesTestService struct {
	principal          identity.Principal
	token, environment string
	detailErr          error
}

func (s *iosPushRoutesTestService) Register(_ context.Context, p identity.Principal, token, environment string) error {
	s.principal, s.token, s.environment = p, token, environment
	if p.Kind != identity.KindClient {
		return domain.NewError(domain.CodeForbidden, "an iOS client credential is required")
	}
	return nil
}

func (s *iosPushRoutesTestService) Unregister(_ context.Context, p identity.Principal) error {
	s.principal = p
	return nil
}

func (s *iosPushRoutesTestService) Notification(_ context.Context, p identity.Principal, id string) (notification.Notification, int64, error) {
	s.principal = p
	return notification.Notification{ID: id, OwnerID: p.UserID, TaskID: "q1234567",
		EventSequence: 4, Kind: notification.KindApprovalRequired, Summary: "任务等待审批",
		RequestID: "r1234567", RequestVersion: 3, Actionable: true, CreatedAt: time.Now()}, 8, s.detailErr
}

func TestIOSPushAPIRoutesUseVerifiedInstallationAndCurrentRevision(t *testing.T) {
	services := newServices()
	deps := services.deps()
	deps.Notifications = &notificationAPITestService{}
	options := validOptions()
	withoutPush, err := New(deps, options)
	if err != nil {
		t.Fatal(err)
	}
	credential, _, err := identity.NewCredential(identity.KindClient, testTokenID)
	if err != nil {
		t.Fatal(err)
	}
	bearer := "Bearer " + credential
	path := "/api/notifications/push/ios"
	token := strings.Repeat("ab", 32)
	body := `{"device_token":"` + token + `","environment":"sandbox"}`
	if got := request(withoutPush, http.MethodPut, path, body, bearer, ""); got.Code != http.StatusNotFound {
		t.Fatalf("disabled registration status=%d, body=%s", got.Code, got.Body)
	}
	value := &iosPushRoutesTestService{}
	deps.IOSPush = value
	router, err := New(deps, validOptions())
	if err != nil {
		t.Fatal(err)
	}
	if got := request(router, http.MethodPut, path, body, bearer, ""); got.Code != http.StatusNoContent ||
		value.token != token || value.environment != "sandbox" || value.principal.ClientInstallationID != "i1234567" {
		t.Fatalf("register=%d, body=%s, principal=%+v", got.Code, got.Body, value.principal)
	}
	if got := request(router, http.MethodDelete, path, "", bearer, ""); got.Code != http.StatusNoContent ||
		value.principal.ClientInstallationID != "i1234567" {
		t.Fatalf("unregister=%d, body=%s, principal=%+v", got.Code, got.Body, value.principal)
	}
	detail := "/api/notifications/n1234567"
	if got := request(router, http.MethodGet, detail, "", bearer, ""); got.Code != http.StatusOK ||
		!strings.Contains(got.Body.String(), `"task_revision":8`) || strings.Contains(got.Body.String(), "r1234567") ||
		got.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("detail=%d, body=%s", got.Code, got.Body)
	}
	value.detailErr = domain.NewError(domain.CodeNotFound, "notification not found")
	if got := request(router, http.MethodGet, detail, "", bearer, ""); got.Code != http.StatusNotFound ||
		strings.Contains(got.Body.String(), "q1234567") {
		t.Fatalf("stale detail=%d, body=%s", got.Code, got.Body)
	}
}
