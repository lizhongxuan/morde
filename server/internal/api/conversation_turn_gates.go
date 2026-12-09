package api

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

type ConversationTurnGateRoutesService interface {
	List(context.Context, identity.Principal, string, string) ([]app.ConversationTurnGate, error)
	Respond(context.Context, identity.Principal, app.ConversationTurnGateResponse) (app.ConversationTurnGate, bool, error)
}

type conversationTurnGateResponseRequest struct {
	Version  int64                `json:"version"`
	Decision task.PendingDecision `json:"decision,omitempty"`
	Answer   string               `json:"answer,omitempty"`
}

type conversationTurnGateResponse struct {
	GateID   string `json:"gate_id"`
	Version  int64  `json:"version"`
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	Replayed bool   `json:"replayed"`
}

type conversationTurnGatePageResponse struct {
	Items []conversationTurnGateView `json:"items"`
}

type conversationTurnGateView struct {
	GateID      string                    `json:"gate_id"`
	Version     int64                     `json:"version"`
	Kind        string                    `json:"kind"`
	Status      string                    `json:"status"`
	Question    string                    `json:"question,omitempty"`
	Approval    *app.AgentApprovalRequest `json:"approval,omitempty"`
	ExpiresAt   *time.Time                `json:"expires_at,omitempty"`
	RespondedAt *time.Time                `json:"responded_at,omitempty"`
}

func (h *api) listConversationTurnGates(service ConversationTurnGateRoutesService,
	conversations ConversationService, projectScoped bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		conversationID, messageID, ok := conversationTurnGateRouteIdentity(c, principal, conversations, projectScoped)
		if !ok {
			return
		}
		gates, err := service.List(c.Request.Context(), principal, conversationID, messageID)
		if err != nil {
			writeError(c, err)
			return
		}
		if len(gates) > 128 {
			writeError(c, domain.NewError(domain.CodeInternal, "Turn requests are unavailable"))
			return
		}
		items := make([]conversationTurnGateView, 0, len(gates))
		for _, gate := range gates {
			view, valid := conversationTurnGateProjection(gate, conversationID, messageID)
			if !valid {
				writeError(c, domain.NewError(domain.CodeInternal, "Turn request details are invalid"))
				return
			}
			items = append(items, view)
		}
		c.Header("Cache-Control", "private, no-store")
		c.JSON(http.StatusOK, conversationTurnGatePageResponse{Items: items})
	}
}

func (h *api) respondToConversationTurnGate(service ConversationTurnGateRoutesService,
	conversations ConversationService, projectScoped bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		conversationID, messageID, ok := conversationTurnGateRouteIdentity(c, principal, conversations, projectScoped)
		if !ok {
			return
		}
		gateID, ok := safeIDParam(c, "gate_id", "gate_id", domain.ValidPendingRequestID)
		if !ok {
			return
		}
		var request conversationTurnGateResponseRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		hasDecision := request.Decision == task.PendingDecisionApprove || request.Decision == task.PendingDecisionReject
		hasAnswer := request.Answer != ""
		if request.Version < 1 || hasDecision == hasAnswer ||
			(request.Decision != "" && !hasDecision) {
			writeError(c, domain.InvalidArgument("turn_gate", "provide one answer or one approve/reject decision with a positive version"))
			return
		}
		idempotencyKey, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		gate, replayed, err := service.Respond(c.Request.Context(), principal, app.ConversationTurnGateResponse{
			ConversationID: conversationID, MessageID: messageID, GateID: gateID, Version: request.Version,
			Decision: request.Decision, Answer: request.Answer, IdempotencyKey: idempotencyKey,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		validResolution := hasAnswer && gate.Kind == "clarification" && gate.Status == "answered"
		if hasDecision && gate.Kind == "approval" {
			validResolution = request.Decision == task.PendingDecisionApprove && gate.Status == "approved" ||
				request.Decision == task.PendingDecisionReject && gate.Status == "rejected"
		}
		if gate.ID != gateID || gate.ConversationID != conversationID || gate.MessageID != messageID || gate.Version != request.Version || !validResolution {
			writeError(c, domain.NewError(domain.CodeInternal, "Turn response result is invalid"))
			return
		}
		c.Header("Cache-Control", "private, no-store")
		c.JSON(http.StatusOK, conversationTurnGateResponse{GateID: gate.ID, Version: gate.Version,
			Kind: gate.Kind, Status: gate.Status, Replayed: replayed})
	}
}

func conversationTurnGateRouteIdentity(c *gin.Context, principal identity.Principal,
	conversations ConversationService, projectScoped bool) (string, string, bool) {
	projectID, conversationID := "", c.Param("id")
	if projectScoped {
		projectID, conversationID = c.Param("id"), c.Param("conversation_id")
		if !project.ValidID(projectID) {
			writeError(c, domain.NewError(domain.CodeNotFound, "project not found"))
			return "", "", false
		}
	}
	if !domain.ValidConversationID(conversationID) {
		writeError(c, domain.NewError(domain.CodeNotFound, "conversation not found"))
		return "", "", false
	}
	if conversations != nil {
		conversationValue, err := conversations.Get(c.Request.Context(), principal, conversationID)
		if err != nil {
			writeError(c, err)
			return "", "", false
		}
		if conversationValue.ID != conversationID || conversationValue.ProjectID != projectID {
			writeError(c, domain.NewError(domain.CodeNotFound, "conversation not found"))
			return "", "", false
		}
	}
	messageID, ok := safeIDParam(c, "message_id", "message_id", domain.ValidMessageID)
	return conversationID, messageID, ok
}

func conversationTurnGateProjection(gate app.ConversationTurnGate, conversationID, messageID string) (conversationTurnGateView, bool) {
	if !domain.ValidPendingRequestID(gate.ID) || gate.ConversationID != conversationID || gate.MessageID != messageID ||
		gate.Version < 1 || gate.Status != "pending" || (gate.ExpiresAt != nil && gate.ExpiresAt.IsZero()) || gate.RespondedAt != nil {
		return conversationTurnGateView{}, false
	}
	view := conversationTurnGateView{GateID: gate.ID, Version: gate.Version, Kind: gate.Kind,
		Status: gate.Status, ExpiresAt: gate.ExpiresAt}
	switch gate.Kind {
	case "clarification":
		if !utf8.ValidString(gate.Question) || strings.TrimSpace(gate.Question) == "" ||
			strings.ContainsRune(gate.Question, '\x00') || utf8.RuneCountInString(gate.Question) > 4096 ||
			gate.Approval != (app.AgentApprovalRequest{}) {
			return conversationTurnGateView{}, false
		}
		view.Question = gate.Question
	case "approval":
		if gate.Question != "" || !validConversationTurnGateApproval(gate.Approval) {
			return conversationTurnGateView{}, false
		}
		approval := gate.Approval
		view.Approval = &approval
	default:
		return conversationTurnGateView{}, false
	}
	return view, true
}

func validConversationTurnGateApproval(value app.AgentApprovalRequest) bool {
	for _, field := range []string{value.Object, value.Content, value.Impact, value.RejectionConsequence} {
		if !utf8.ValidString(field) || strings.ContainsRune(field, '\x00') || utf8.RuneCountInString(field) > 512 {
			return false
		}
	}
	return strings.TrimSpace(value.Object) != "" && strings.TrimSpace(value.Content) != "" && strings.TrimSpace(value.Impact) != ""
}
