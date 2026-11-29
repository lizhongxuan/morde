package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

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

type deliveryReceiptOriginStub struct {
	calls  int
	taskID string
}

func (s *deliveryReceiptOriginStub) GetTaskObservabilityContext(_ context.Context, taskID string) (app.TaskObservabilityContext, bool, error) {
	s.calls++
	s.taskID = taskID
	return app.TaskObservabilityContext{OriginTraceID: "1234567890abcdef1234567890abcdef", OriginSpanID: "1234567890abcdef",
		RequestID: "task-input-request", MessageID: "m1234568"}, true, nil
}

func TestConversationDeliveryReceiptRoute(t *testing.T) {
	store := &deliveryReceiptRecorderStub{matched: true}
	deps := newServices().deps()
	deps.ConversationDeliveryReceipts = store
	origin := &deliveryReceiptOriginStub{}
	deps.DeliveryReceiptTraceOrigin = origin
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	core, logs := observer.New(zap.InfoLevel)
	options := validOptions()
	options.TracerProvider, options.Logger = tp, zap.New(core)
	router, err := New(deps, options)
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

	entries := logs.FilterMessage("conversation client display receipt recorded").All()
	if origin.calls != 1 || origin.taskID != "q1234567" || len(entries) != 1 {
		t.Fatalf("receipt telemetry unexpectedly collected replays or denied targets: lookups=%d logs=%d", origin.calls, len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["request_id"] != "task-input-request" || fields["trace_id"] != "1234567890abcdef1234567890abcdef" ||
		fields["status"] != "display_reported" || fields["source"] != "ios" {
		t.Fatalf("receipt telemetry isn't correlated to the original request: %+v", fields)
	}
	var correlated int
	for _, span := range exporter.GetSpans() {
		if span.Name == "morde.conversation.receipt" && span.SpanContext.TraceID().String() == fields["trace_id"] &&
			span.Parent.SpanID().String() == "1234567890abcdef" {
			correlated++
		}
	}
	if correlated != 1 {
		t.Fatalf("correlated receipt spans = %d, want one", correlated)
	}
}
