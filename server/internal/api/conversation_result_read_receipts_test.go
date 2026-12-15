package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type conversationResultReadReceiptServiceStub struct {
	principal identity.Principal
	receipt   app.ConversationResultReadReceipt
	matched   bool
	recorded  bool
	calls     int
	err       error
}

func (s *conversationResultReadReceiptServiceStub) Record(_ context.Context, principal identity.Principal,
	receipt app.ConversationResultReadReceipt) (bool, bool, error) {
	s.calls++
	s.principal, s.receipt = principal, receipt
	return s.matched, s.recorded, s.err
}

func TestConversationResultReadReceiptRoute(t *testing.T) {
	service := &conversationResultReadReceiptServiceStub{matched: true, recorded: true}
	deps := newServices().deps()
	deps.ResultReadReceipts = service
	router, err := New(deps, validOptions())
	if err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: portalCookieName, Value: sessionCredential()}
	const path = "/api/conversation-result-read-receipts"
	const body = `{"conversation_id":"c1234567","task_id":"q1234567","task_revision":0,"message_id":"m1234567"}`
	send := func(body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		return requestWithCookieBody(router, http.MethodPost, path, body, cookie, "https://portal.example.test")
	}
	if response := send(body, &http.Cookie{Name: "unrelated", Value: "test"}); response.Code != http.StatusUnauthorized || service.calls != 0 {
		t.Fatalf("unauthenticated receipt = %d", response.Code)
	}
	for _, invalid := range []string{
		strings.Replace(body, `"task_revision":0,`, "", 1),
		strings.Replace(body, `"task_revision":0`, `"task_revision":-1`, 1),
		strings.TrimSuffix(body, "}") + `,"read_at":"2026-12-08T00:00:00Z"}`,
	} {
		if response := send(invalid, cookie); response.Code != http.StatusBadRequest || service.calls != 0 {
			t.Fatalf("invalid receipt accepted: %d %s", response.Code, response.Body)
		}
	}
	response := send(body, cookie)
	if response.Code != http.StatusNoContent || service.calls != 1 || service.receipt.TaskID != "q1234567" ||
		service.receipt.TaskRevision == nil || *service.receipt.TaskRevision != 0 || service.principal.UserID != testUserID {
		t.Fatalf("valid receipt = %d %s service=%+v", response.Code, response.Body, service)
	}
	service.recorded = false
	if response := send(body, cookie); response.Code != http.StatusNoContent || service.calls != 2 {
		t.Fatalf("idempotent replay = %d calls=%d", response.Code, service.calls)
	}
	service.err = domain.NewError(domain.CodeIdempotencyConflict, "different result anchor")
	if response := send(body, cookie); response.Code != http.StatusConflict {
		t.Fatalf("different anchor conflict = %d %s", response.Code, response.Body)
	}
	service.err = nil
	service.matched = false
	if response := send(body, cookie); response.Code != http.StatusNotFound {
		t.Fatalf("unpublished result = %d %s", response.Code, response.Body)
	}
}
