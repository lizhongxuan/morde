package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type conversationResultConfirmationService interface {
	Confirm(context.Context, identity.Principal, app.ConversationResultConfirmation) (matched, recorded bool, err error)
}

func (h *api) confirmConversationResult(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	principal, ok := principalFrom(c)
	if !ok || (principal.Kind != identity.KindSession && principal.Kind != identity.KindClient) {
		unauthenticated(c)
		return
	}
	if !principal.HasScope(identity.ScopeTaskRead) {
		writeError(c, domain.NewError(domain.CodeForbidden, "task read scope is required"))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512)
	var confirmation app.ConversationResultConfirmation
	if !decodeStrictJSON(c, &confirmation) {
		return
	}
	if !confirmation.Valid() {
		writeError(c, domain.InvalidArgument("body", "invalid conversation result confirmation"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	matched, _, err := h.deps.ResultConfirmations.Confirm(ctx, principal, confirmation)
	if err != nil {
		writeError(c, err)
		return
	}
	if !matched {
		writeError(c, domain.NewError(domain.CodeNotFound, "published final Task result is unavailable"))
		return
	}
	c.Status(http.StatusNoContent)
}
