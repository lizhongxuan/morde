package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type conversationDeliveryReceiptRecorder interface {
	RecordConversationDeliveryReceipt(context.Context, string, app.ConversationDeliveryReceipt) (matched, recorded bool, err error)
}

func (h *api) recordConversationDeliveryReceipt(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	p, ok := principalFrom(c)
	if !ok || (p.Kind != identity.KindSession && p.Kind != identity.KindClient) {
		unauthenticated(c)
		return
	}
	if !p.HasScope(identity.ScopeTaskRead) {
		writeError(c, domain.NewError(domain.CodeForbidden, "task read scope is required"))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512)
	var value app.ConversationDeliveryReceipt
	if !decodeStrictJSON(c, &value) {
		return
	}
	if !value.Valid() {
		writeError(c, domain.InvalidArgument("body", "invalid conversation delivery receipt"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	matched, recorded, err := h.deps.ConversationDeliveryReceipts.RecordConversationDeliveryReceipt(ctx, p.UserID, value)
	if err != nil {
		writeError(c, err)
		return
	}
	if !matched {
		writeError(c, domain.NewError(domain.CodeNotFound, "delivery receipt target is unavailable"))
		return
	}
	if recorded {
		span := trace.SpanFromContext(c.Request.Context())
		span.SetAttributes(
			attribute.String("morde.operation", "conversation_final_applied"),
			attribute.String("morde.source", value.Surface),
			attribute.String("morde.conversation_id", value.ConversationID),
			attribute.String("morde.task_id", value.TaskID),
			attribute.Int64("morde.task_revision", *value.TaskRevision),
			attribute.String("morde.message_id", value.MessageID))
		h.traceRecordedConversationReceipt(c.Request.Context(), value)
	}
	c.Status(http.StatusNoContent)
}

// traceRecordedConversationReceipt mirrors only a newly persisted client receipt
// into the original accepted request trace. It does not prove a human read it.
func (h *api) traceRecordedConversationReceipt(ctx context.Context, value app.ConversationDeliveryReceipt) {
	if h.deps.DeliveryReceiptTraceOrigin == nil || h.options.TracerProvider == nil || h.options.Logger == nil {
		return
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	origin, found, err := h.deps.DeliveryReceiptTraceOrigin.GetTaskObservabilityContext(lookupCtx, value.TaskID)
	if err != nil || !found || origin.RequestID == "" {
		return
	}
	traceID, err := trace.TraceIDFromHex(origin.OriginTraceID)
	if err != nil {
		return
	}
	spanID, err := trace.SpanIDFromHex(origin.OriginSpanID)
	if err != nil {
		return
	}
	parent := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, Remote: true,
	})
	if !parent.IsValid() {
		return
	}
	_, span := h.options.TracerProvider.Tracer("morde/server/internal/api").Start(trace.ContextWithRemoteSpanContext(ctx, parent),
		"morde.conversation.receipt", trace.WithAttributes(
			attribute.String("morde.operation", "conversation_final_applied"),
			attribute.String("morde.status", "display_reported"),
			attribute.String("morde.request_id", origin.RequestID),
			attribute.String("morde.source", value.Surface),
			attribute.String("morde.task_id", value.TaskID),
			attribute.Int64("morde.task_revision", *value.TaskRevision),
			attribute.String("morde.message_id", value.MessageID)))
	defer span.End()
	h.options.Logger.Info("conversation client display receipt recorded",
		zap.String("trace_id", traceID.String()), zap.String("span_id", span.SpanContext().SpanID().String()),
		zap.String("request_id", origin.RequestID), zap.String("task_id", value.TaskID),
		zap.String("message_id", value.MessageID), zap.String("source", value.Surface),
		zap.String("operation", "conversation_final_applied"), zap.String("status", "display_reported"))
}
