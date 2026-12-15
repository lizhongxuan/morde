package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
)

const eventTriggerConfigBodyLimit int64 = 32 << 10

type eventTriggerRoutesService interface {
	List(context.Context, identity.Principal) ([]app.EventTriggerView, error)
	Get(context.Context, identity.Principal, string) (app.EventTriggerView, error)
	Create(context.Context, identity.Principal, app.CreateEventTriggerCommand) (app.CreateEventTriggerResult, error)
	Update(context.Context, identity.Principal, string, app.UpdateEventTriggerCommand) (app.EventTriggerView, error)
	SetEnabled(context.Context, identity.Principal, string, bool, app.EventTriggerRevisionCommand) (app.EventTriggerView, error)
	RotateSecret(context.Context, identity.Principal, string, app.EventTriggerRevisionCommand) (app.CreateEventTriggerResult, error)
	Delete(context.Context, identity.Principal, string, app.EventTriggerRevisionCommand) error
}

type eventTriggerConfigRequest struct {
	Name                 string     `json:"name"`
	TargetConversationID string     `json:"target_conversation_id"`
	Protocol             string     `json:"protocol"`
	EventTypes           []string   `json:"event_types"`
	Action               string     `json:"action"`
	ActionEventType      string     `json:"action_event_type,omitempty"`
	Instruction          string     `json:"instruction"`
	AllowedTools         []string   `json:"allowed_tools"`
	ResourceIDs          []string   `json:"resource_ids"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
}

type eventTriggerUpdateRequest struct {
	eventTriggerConfigRequest
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

type eventTriggerActionRequest struct {
	Action           string `json:"action"`
	ExpectedRevision *int64 `json:"expected_revision"`
}

type eventTriggerConfigResponse struct {
	ID                   string     `json:"id"`
	Name                 string     `json:"name"`
	TargetConversationID string     `json:"target_conversation_id"`
	Protocol             string     `json:"protocol"`
	EventTypes           []string   `json:"event_types"`
	Action               string     `json:"action"`
	ActionEventType      string     `json:"action_event_type,omitempty"`
	Instruction          string     `json:"instruction"`
	AllowedTools         []string   `json:"allowed_tools"`
	ResourceIDs          []string   `json:"resource_ids"`
	Enabled              bool       `json:"enabled"`
	Revision             int64      `json:"revision"`
	SecretVersion        int64      `json:"secret_version"`
	HasSecret            bool       `json:"has_secret"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

type eventTriggerMutationResponse struct {
	Trigger eventTriggerConfigResponse `json:"trigger"`
	Secret  string                     `json:"secret,omitempty"`
}

// RegisterEventTriggerRoutes mounts owner-scoped trigger configuration routes.
// Secret material is only returned by create and rotate responses.
func RegisterEventTriggerRoutes(group *gin.RouterGroup, service eventTriggerRoutesService) {
	group.GET("/event-triggers", func(c *gin.Context) {
		principal, ok := eventTriggerPrincipal(c)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		items, err := service.List(c.Request.Context(), principal)
		if err != nil {
			writeError(c, err)
			return
		}
		response := make([]eventTriggerConfigResponse, 0, len(items))
		for _, item := range items {
			response = append(response, eventTriggerViewResponse(item))
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"items": response})
	})

	group.POST("/event-triggers", func(c *gin.Context) {
		principal, ok := eventTriggerPrincipal(c)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		var request eventTriggerConfigRequest
		if !decodeEventTriggerJSON(c, &request) {
			return
		}
		key, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		result, err := service.Create(c.Request.Context(), principal, app.CreateEventTriggerCommand{
			IdempotencyKey: key, Name: request.Name, TargetConversationID: request.TargetConversationID,
			Protocol:   eventtrigger.EventTriggerProtocol(request.Protocol),
			EventTypes: request.EventTypes, Action: eventtrigger.Action(request.Action), ActionEventType: request.ActionEventType,
			Instruction: request.Instruction, AllowedTools: request.AllowedTools, ResourceIDs: request.ResourceIDs,
			ExpiresAt: request.ExpiresAt,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusCreated, eventTriggerMutationResponse{Trigger: eventTriggerViewResponse(result.Trigger), Secret: result.Secret})
	})

	group.GET("/event-triggers/:id", func(c *gin.Context) {
		principal, ok := eventTriggerPrincipal(c)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		item, err := service.Get(c.Request.Context(), principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, eventTriggerViewResponse(item))
	})

	group.PATCH("/event-triggers/:id", func(c *gin.Context) {
		principal, ok := eventTriggerPrincipal(c)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		var request eventTriggerUpdateRequest
		if !decodeEventTriggerJSON(c, &request) {
			return
		}
		if request.ExpectedRevision == nil || *request.ExpectedRevision < 1 {
			writeError(c, invalidEventTriggerRequest("expected_revision"))
			return
		}
		config := request.eventTriggerConfigRequest
		item, err := service.Update(c.Request.Context(), principal, c.Param("id"), app.UpdateEventTriggerCommand{
			ExpectedRevision: *request.ExpectedRevision, Name: config.Name, TargetConversationID: config.TargetConversationID,
			Protocol:   eventtrigger.EventTriggerProtocol(config.Protocol),
			EventTypes: config.EventTypes, Action: eventtrigger.Action(config.Action), ActionEventType: config.ActionEventType,
			Instruction: config.Instruction, AllowedTools: config.AllowedTools, ResourceIDs: config.ResourceIDs,
			ExpiresAt: config.ExpiresAt,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, eventTriggerViewResponse(item))
	})

	group.DELETE("/event-triggers/:id", func(c *gin.Context) {
		principal, ok := eventTriggerPrincipal(c)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		var request struct {
			ExpectedRevision *int64 `json:"expected_revision"`
		}
		if !decodeEventTriggerJSON(c, &request) {
			return
		}
		if request.ExpectedRevision == nil || *request.ExpectedRevision < 1 {
			writeError(c, invalidEventTriggerRequest("expected_revision"))
			return
		}
		if err := service.Delete(c.Request.Context(), principal, c.Param("id"), app.EventTriggerRevisionCommand{ExpectedRevision: *request.ExpectedRevision}); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	group.POST("/event-triggers/:id/actions", func(c *gin.Context) {
		principal, ok := eventTriggerPrincipal(c)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		var request eventTriggerActionRequest
		if !decodeEventTriggerJSON(c, &request) {
			return
		}
		if request.ExpectedRevision == nil || *request.ExpectedRevision < 1 {
			writeError(c, invalidEventTriggerRequest("expected_revision"))
			return
		}
		revision := app.EventTriggerRevisionCommand{ExpectedRevision: *request.ExpectedRevision}
		switch request.Action {
		case "enable", "disable":
			item, err := service.SetEnabled(c.Request.Context(), principal, c.Param("id"), request.Action == "enable", revision)
			if err != nil {
				writeError(c, err)
				return
			}
			c.Header("Cache-Control", "no-store")
			c.JSON(http.StatusOK, eventTriggerViewResponse(item))
		case "rotate_secret":
			result, err := service.RotateSecret(c.Request.Context(), principal, c.Param("id"), revision)
			if err != nil {
				writeError(c, err)
				return
			}
			c.Header("Cache-Control", "no-store")
			c.JSON(http.StatusOK, eventTriggerMutationResponse{Trigger: eventTriggerViewResponse(result.Trigger), Secret: result.Secret})
		default:
			writeError(c, invalidEventTriggerRequest("action"))
		}
	})
}

func eventTriggerPrincipal(c *gin.Context) (identity.Principal, bool) {
	principal, ok := principalFrom(c)
	if !ok {
		unauthenticated(c)
		return identity.Principal{}, false
	}
	return principal, true
}

func decodeEventTriggerJSON(c *gin.Context, target any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, eventTriggerConfigBodyLimit)
	return decodeStrictJSON(c, target)
}

func eventTriggerViewResponse(value app.EventTriggerView) eventTriggerConfigResponse {
	return eventTriggerConfigResponse{
		ID: value.ID, Name: value.Name, TargetConversationID: value.TargetConversationID,
		Protocol:   string(value.Protocol),
		EventTypes: append([]string{}, value.EventTypes...), Action: string(value.Action), ActionEventType: value.ActionEventType,
		Instruction: value.Instruction, AllowedTools: append([]string{}, value.AllowedTools...),
		ResourceIDs: append([]string{}, value.ResourceIDs...), Enabled: value.Enabled, Revision: value.Revision,
		SecretVersion: value.SecretVersion, HasSecret: value.HasSecret, ExpiresAt: value.ExpiresAt,
		CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt,
	}
}

func invalidEventTriggerRequest(field string) error {
	return domain.InvalidArgument(field, "event trigger request is invalid")
}
