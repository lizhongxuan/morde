package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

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
	}
	c.Status(http.StatusNoContent)
}
