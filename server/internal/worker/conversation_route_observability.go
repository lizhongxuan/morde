package worker

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const conversationRouteTraceLookupTimeout = 100 * time.Millisecond

type conversationRouteDiagnosticKey struct{}

// Stage names are fixed constants at the call sites. Never attach message,
// prompt, model output, or other user content to these timing events.
func conversationRouteStage(ctx context.Context, stage string) {
	if _, ok := ctx.Value(conversationRouteDiagnosticKey{}).(*zap.Logger); ok {
		trace.SpanFromContext(ctx).AddEvent(stage)
	}
}

func (w *ConversationRouteWorker) startConversationRouteTrace(ctx context.Context, claim app.ConversationRouteClaim) (context.Context, func(error)) {
	if w.options.TracerProvider == nil || w.options.ObservabilityContext == nil {
		return ctx, func(error) {}
	}
	input := claim.Message
	lookupCtx, cancel := context.WithTimeout(ctx, conversationRouteTraceLookupTimeout)
	origin, found, err := w.options.ObservabilityContext.GetConversationRouteObservabilityContext(lookupCtx, input.OwnerID, input.ConversationID, input.ID)
	cancel()
	parent, valid := cloudDSHOriginSpanContext(origin)
	if err != nil || !found || !valid || origin.MessageID != input.ID || origin.RequestID == "" {
		// A diagnostic outage may never block or retry the accepted user message.
		return ctx, func(error) {}
	}
	// Keep the queued route visible under the original HTTP trace, like final
	// delivery; the phase and attempt distinguish it from synchronous HTTP.
	ctx = trace.ContextWithRemoteSpanContext(ctx, parent)
	ctx, span := w.options.TracerProvider.Tracer("morde/server/internal/worker").Start(ctx, "morde.conversation.route",
		trace.WithAttributes(attribute.String("morde.operation", "conversation_route"),
			attribute.String("morde.phase", "async_route"), attribute.String("morde.source", "dsh"),
			attribute.String("morde.request_id", origin.RequestID), attribute.String("morde.message_id", input.ID),
			attribute.String("morde.conversation_id", input.ConversationID), attribute.Int64("morde.attempt", claim.RouteAttempt+1)))
	logger := w.options.Logger.With(zap.String("request_id", origin.RequestID), zap.String("message_id", input.ID),
		zap.String("conversation_id", input.ConversationID), zap.Int64("attempt", claim.RouteAttempt+1),
		zap.String("trace_id", span.SpanContext().TraceID().String()), zap.String("span_id", span.SpanContext().SpanID().String()),
		zap.String("operation", "conversation_route"), zap.String("source", "dsh"))
	ctx = context.WithValue(ctx, conversationRouteDiagnosticKey{}, logger)
	return ctx, func(err error) {
		if err != nil {
			span.SetStatus(codes.Error, "route worker returned an error")
		}
		span.End()
	}
}

func (w *ConversationRouteWorker) conversationRouteTraceEvent(ctx context.Context, event, status, failure string) {
	logger, ok := ctx.Value(conversationRouteDiagnosticKey{}).(*zap.Logger)
	if !ok {
		return
	}
	fields := []attribute.KeyValue{attribute.String("morde.status", status)}
	logFields := []zap.Field{zap.String("stage", event), zap.String("status", status)}
	if failure != "" {
		fields = append(fields, attribute.String("morde.failure_code", failure))
		logFields = append(logFields, zap.String("failure_code", failure))
	}
	span := trace.SpanFromContext(ctx)
	span.AddEvent(event, trace.WithAttributes(fields...))
	if event == "route_failed" {
		span.SetStatus(codes.Error, "conversation routing failed")
		logger.Warn("conversation route outcome", logFields...)
		return
	}
	logger.Info("conversation route outcome", logFields...)
}

func (w *ConversationRouteWorker) applyObservedConversationRoute(ctx context.Context, claim app.ConversationRouteClaim,
	snapshot app.ConversationRouteSnapshot, decision app.ConversationRouteDecision) error {
	err := w.options.Actions.ApplyConversationRoute(ctx, claim, snapshot, decision)
	if err != nil {
		if w.metrics != nil && decision.Action == app.ConversationRouteReply {
			w.metrics.replyOutcomes.WithLabelValues("failed").Inc()
		}
		w.conversationRouteTraceEvent(ctx, "route_apply_failed", "not_applied", string(domain.CodeOf(err)))
		return err
	}
	if w.metrics != nil {
		if decision.Action == app.ConversationRouteReply {
			w.metrics.replyOutcomes.WithLabelValues("applied").Inc()
			if !claim.Message.CreatedAt.IsZero() {
				repliedAt := time.Now().UTC()
				if claim.Message.CreatedAt.Before(repliedAt) {
					w.metrics.acceptedToReply.Observe(repliedAt.Sub(claim.Message.CreatedAt).Seconds())
				}
			}
		}
		if decision.Acknowledge {
			w.metrics.taskAcknowledgements.WithLabelValues("request_persisted").Inc()
		}
	}
	w.options.Changes.Notify(claim.Message.OwnerID, claim.Message.ConversationID)
	// Only log decisions coming from the bounded contract, never reply text.
	w.conversationRouteTraceEvent(ctx, "route_applied", conversationRouteActionLabel(decision), "")
	return nil
}
