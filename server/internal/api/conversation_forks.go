package api

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
)

type conversationForkService interface {
	CreateConversationFork(context.Context, identity.Principal, app.CreateConversationForkCommand) (app.ConversationForkRecord, bool, error)
}

type createConversationForkRequest struct {
	AnchorMessageID      string `json:"anchor_message_id"`
	AnchorVariantGroupID string `json:"anchor_variant_group_id"`
	AnchorVariantVersion int64  `json:"anchor_variant_version"`
	Title                string `json:"title,omitempty"`
}

type conversationForkSourceResponse struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	VariantGroupID string `json:"variant_group_id"`
	VariantVersion int64  `json:"variant_version"`
	Sequence       int64  `json:"sequence"`
}

type conversationForkResponse struct {
	Conversation       conversationResponse           `json:"conversation"`
	Source             conversationForkSourceResponse `json:"source"`
	CopiedMessageCount int                            `json:"copied_message_count"`
	ContextTruncated   bool                           `json:"context_truncated"`
	Replayed           bool                           `json:"replayed"`
}

type projectConversationForkResponse struct {
	Conversation       projectConversationResponse    `json:"conversation"`
	Source             conversationForkSourceResponse `json:"source"`
	CopiedMessageCount int                            `json:"copied_message_count"`
	ContextTruncated   bool                           `json:"context_truncated"`
	Replayed           bool                           `json:"replayed"`
}

func (h *api) createConversationFork(service conversationForkService, projectScoped bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		projectID, conversationID := "", c.Param("id")
		if projectScoped {
			projectID, conversationID = c.Param("id"), c.Param("conversation_id")
			if !project.ValidID(projectID) {
				writeError(c, domain.NewError(domain.CodeNotFound, "project not found"))
				return
			}
		}
		if !domain.ValidConversationID(conversationID) {
			writeError(c, domain.NewError(domain.CodeNotFound, "conversation not found"))
			return
		}
		instanceID, ok := optionalOutboxCreationScope(c, principal)
		if !ok {
			return
		}
		var request createConversationForkRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		if !domain.ValidMessageID(request.AnchorMessageID) || !domain.ValidMessageID(request.AnchorVariantGroupID) || request.AnchorVariantVersion < 1 {
			writeError(c, domain.NewError(domain.CodeNotFound, "conversation message version not found"))
			return
		}
		key, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		value, replayed, err := service.CreateConversationFork(c.Request.Context(), principal, app.CreateConversationForkCommand{
			ProjectID: projectID, ConversationID: conversationID, AnchorMessageID: request.AnchorMessageID,
			AnchorVariantGroupID: request.AnchorVariantGroupID, AnchorVariantVersion: request.AnchorVariantVersion,
			Title: request.Title, IdempotencyKey: key, ServiceInstanceID: instanceID,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		branch := value.Conversation
		if !domain.ValidConversationID(branch.ID) || branch.OwnerID != principal.UserID || branch.ProjectID != projectID ||
			branch.HostID != "" || branch.CreatedAt.IsZero() || branch.UpdatedAt.IsZero() || value.SourceConversationID != conversationID ||
			value.SourceMessageID != request.AnchorMessageID || value.SourceVariantGroupID != request.AnchorVariantGroupID ||
			value.SourceVariantVersion != request.AnchorVariantVersion || value.SourceMessageSequence < 1 || value.CopiedMessageCount < 1 {
			writeError(c, domain.NewError(domain.CodeInternal, "internal error"))
			return
		}
		source := conversationForkSourceResponse{ConversationID: value.SourceConversationID, MessageID: value.SourceMessageID,
			VariantGroupID: value.SourceVariantGroupID, VariantVersion: value.SourceVariantVersion, Sequence: value.SourceMessageSequence}
		status := http.StatusCreated
		if replayed {
			status = http.StatusOK
		}
		if projectScoped {
			c.JSON(status, projectConversationForkResponse{Conversation: projectConversationResponse{ID: branch.ID, ProjectID: branch.ProjectID,
				OwnerID: branch.OwnerID, Title: branch.Title, ModelID: branch.ModelID, CreatedAt: branch.CreatedAt, UpdatedAt: branch.UpdatedAt},
				Source: source, CopiedMessageCount: value.CopiedMessageCount, ContextTruncated: value.ContextTruncated, Replayed: replayed})
			return
		}
		c.JSON(status, conversationForkResponse{Conversation: conversationResponse{ID: branch.ID, Scope: "personal", IsMain: false,
			Title: branch.Title, CreatedAt: branch.CreatedAt, UpdatedAt: branch.UpdatedAt}, Source: source,
			CopiedMessageCount: value.CopiedMessageCount, ContextTruncated: value.ContextTruncated, Replayed: replayed})
	}
}
