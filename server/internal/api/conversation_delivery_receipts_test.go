package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"morde/server/internal/app"
)

type deliveryReceiptRecorderStub struct {
	matched bool
	calls   int
	value   app.ConversationDeliveryReceipt
	actor   string
}

func (s *deliveryReceiptRecorderStub) RecordConversationDeliveryReceipt(_ context.Context, actor string, value app.ConversationDeliveryReceipt) (bool, bool, error) {
	s.calls++
	s.actor, s.value = actor, value
	return s.matched, s.calls == 1, nil
}

func TestConversationDeliveryReceiptRoute(t *testing.T) {
	store := &deliveryReceiptRecorderStub{matched: true}
	deps := newServices().deps()
	deps.ConversationDeliveryReceipts = store
	router, err := New(deps, validOptions())
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/conversation-delivery-receipts"
	const body = `{"conversation_id":"c1234567","task_id":"q1234567","task_revision":0,"message_id":"m1234567","surface":"ios"}`
	cookie := &http.Cookie{Name: portalCookieName, Value: sessionCredential()}
	send := func(body string) int {
		return requestWithCookieBody(router, http.MethodPost, path, body, cookie, "https://portal.example.test").Code
	}
	if got := requestWithCookieBody(router, http.MethodPost, path, body, &http.Cookie{Name: "unrelated", Value: "test"}, "https://portal.example.test").Code; got != 401 || store.calls != 0 {
		t.Fatalf("unauthenticated receipt = %d", got)
	}
	for _, bad := range []string{
		strings.Replace(body, `"task_revision":0,`, "", 1),
		strings.Replace(body, `"task_revision":0`, `"task_revision":-1`, 1),
		strings.Replace(body, `"task_revision":0`, `"task_revision":9007199254740992`, 1),
		strings.Replace(body, `"ios"`, `"other"`, 1),
		strings.TrimSuffix(body, "}") + `,"content":"not allowed"}`,
	} {
		if got := send(bad); got != 400 {
			t.Fatalf("invalid receipt accepted: %d", got)
		}
	}
	if got := send(body); got != 204 || store.calls != 1 || store.actor != testUserID ||
		store.value.TaskRevision == nil || *store.value.TaskRevision != 0 || store.value.Surface != "ios" {
		t.Fatalf("valid receipt = %d; store=%+v", got, store)
	}
	if got := send(body); got != 204 || store.calls != 2 {
		t.Fatalf("replayed receipt = %d", got)
	}
	store.matched = false
	if got := send(body); got != 404 {
		t.Fatalf("unverified target status = %d", got)
	}
}
