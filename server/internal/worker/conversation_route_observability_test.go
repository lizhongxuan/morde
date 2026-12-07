package worker

import (
	"context"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type routeObservabilityOrigin struct {
	value   app.TaskObservabilityContext
	address [3]string
}

func (o *routeObservabilityOrigin) GetConversationRouteObservabilityContext(_ context.Context, owner, conversation, message string) (app.TaskObservabilityContext, bool, error) {
	o.address = [3]string{owner, conversation, message}
	return o.value, true, nil
}

func TestConversationRouteObservabilityCorrelatesRetryAndAppliedDirectReply(t *testing.T) {
	worker, stub := newRouteWorkerTest(t)
	stub.claim.Message.OwnerID = "u1234567"
	stub.claim.Message.ConversationID = "c1234567"
	stub.snapshot.Context.Content = "PRIVATE_MESSAGE_DO_NOT_RECORD"
	const (
		traceID = "1234567890abcdef1234567890abcdef"
		spanID  = "1234567890abcdef"
		request = "request-route-1"
	)
	origin := &routeObservabilityOrigin{value: app.TaskObservabilityContext{
		OriginTraceID: traceID, OriginSpanID: spanID, RequestID: request, MessageID: stub.claim.Message.ID,
	}}
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	core, logs := observer.New(zap.DebugLevel)
	worker.options.ObservabilityContext, worker.options.TracerProvider, worker.options.Logger = origin, provider, zap.New(core)

	stub.decision.InvalidOutput = true
	if worked, err := worker.RunOnce(context.Background()); !worked || err != nil || len(stub.applied) != 0 {
		t.Fatalf("model repair not requeued: %t, %v", worked, err)
	}
	stub.decision = app.ConversationRouteDecision{
		Action: app.ConversationRouteReply, Reply: "PRIVATE_REPLY_DO_NOT_RECORD",
		ModelOutput: `{"action":"reply","task_id":"","question":"","reply":"PRIVATE_REPLY_DO_NOT_RECORD"}`,
	}
	if worked, err := worker.RunOnce(context.Background()); !worked || err != nil || len(stub.applied) != 1 || stub.applied[0].TaskID != "" {
		t.Fatalf("direct reply did not apply without a Task: %t %v", worked, err)
	}
	if origin.address != [3]string{"u1234567", "c1234567", "m1234567"} {
		t.Fatal("looked up the wrong conversation route scope")
	}
	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("expected 2 correlated route attempts, got %d", len(spans))
	}
	expectedEvents := [][]string{
		{"route_context_loading_started", "route_snapshot_loaded", "route_model_resolved", "route_context_ready", "route_classification_started", "route_classification_completed", "route_model_retry"},
		{"route_context_loading_started", "route_snapshot_loaded", "route_model_resolved", "route_context_ready", "route_classification_started", "route_classification_completed", "route_applied"},
	}
	for i, events := range expectedEvents {
		span := spans[i]
		if span.Name != "morde.conversation.route" || span.SpanContext.TraceID().String() != traceID ||
			span.Parent.SpanID().String() != spanID || len(span.Events) != len(events) {
			t.Fatalf("attempt %d not correctly correlated: %+v", i, span)
		}
		for eventIndex, event := range events {
			if span.Events[eventIndex].Name != event {
				t.Fatalf("attempt %d event %d = %q, want %q", i, eventIndex, span.Events[eventIndex].Name, event)
			}
		}
		for _, traceEvent := range span.Events {
			for _, field := range traceEvent.Attributes {
				if strings.Contains(field.Value.String(), "PRIVATE_") {
					t.Fatal("trace contains conversation data")
				}
			}
		}
	}
	entries := logs.FilterMessage("conversation route outcome").All()
	if len(entries) != 2 || entries[0].ContextMap()["request_id"] != request || entries[1].ContextMap()["trace_id"] != traceID ||
		entries[0].ContextMap()["failure_code"] != "invalid_model_output" || entries[1].ContextMap()["status"] != "reply" {
		t.Fatalf("incorrect correlated outcomes: %v", entries)
	}

	// A stale or mismatched link must not mark a different request as failed.
	origin.value.MessageID = "m8765432"
	stub.classifyErr = domain.NewError(domain.CodeUnauthenticated, "PRIVATE_PROVIDER_DO_NOT_RECORD")
	if worked, err := worker.RunOnce(context.Background()); !worked || err != nil || len(stub.failures) != 1 {
		t.Fatalf("missing diagnostic metadata affected route handling: %t %v", worked, err)
	}
	if len(exporter.GetSpans()) != 2 || logs.FilterMessage("conversation route outcome").Len() != 2 {
		t.Fatal("wrong message acquired correlated trace")
	}
}
