package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type eventTriggerDeliveryListService interface {
	List(context.Context, identity.Principal, string, int) ([]app.EventTriggerDeliveryView, error)
}

type eventTriggerDeliveryListResponse struct {
	Items []eventTriggerDeliveryResponse `json:"items"`
}

type eventTriggerDeliveryResponse struct {
	ReceiptID    string     `json:"receipt_id"`
	EventType    string     `json:"event_type"`
	Status       string     `json:"status"`
	Attempts     int        `json:"attempts"`
	ErrorCode    string     `json:"error_code,omitempty"`
	ReceivedAt   time.Time  `json:"received_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	DispatchedAt *time.Time `json:"dispatched_at,omitempty"`
}

func RegisterEventTriggerDeliveryRoutes(group *gin.RouterGroup, service eventTriggerDeliveryListService) {
	group.GET("/event-triggers/:id/deliveries", func(c *gin.Context) {
		principal, ok := eventTriggerPrincipal(c)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		limit := 50
		if raw := c.Query("limit"); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 || parsed > 100 {
				writeError(c, domain.InvalidArgument("limit", "delivery page size must be between 1 and 100"))
				return
			}
			limit = parsed
		}
		items, err := service.List(c.Request.Context(), principal, c.Param("id"), limit)
		if err != nil {
			writeError(c, err)
			return
		}
		response := eventTriggerDeliveryListResponse{Items: make([]eventTriggerDeliveryResponse, 0, len(items))}
		for _, item := range items {
			response.Items = append(response.Items, eventTriggerDeliveryResponse{
				ReceiptID: item.ReceiptID, EventType: item.EventType, Status: string(item.Status),
				Attempts: item.Attempts, ErrorCode: item.ErrorCode, ReceivedAt: item.ReceivedAt,
				UpdatedAt: item.UpdatedAt, DispatchedAt: item.DispatchedAt,
			})
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, response)
	})
}
