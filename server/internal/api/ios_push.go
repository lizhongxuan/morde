package api

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/notification"
)

type IOSPushNotificationService interface {
	Register(context.Context, identity.Principal, string, string) error
	Unregister(context.Context, identity.Principal) error
	Notification(context.Context, identity.Principal, string) (notification.Notification, int64, error)
}

func (h *api) registerIOSPush(group *gin.RouterGroup, service IOSPushNotificationService) {
	if service == nil {
		return
	}
	group.PUT("/notifications/push/ios", h.registerIOSPushDevice(service))
	group.DELETE("/notifications/push/ios", h.unregisterIOSPushDevice(service))
	group.GET("/notifications/:id", h.currentIOSPushNotification(service))
}

func (h *api) registerIOSPushDevice(service IOSPushNotificationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request struct {
			DeviceToken string `json:"device_token"`
			Environment string `json:"environment"`
		}
		if !decodeStrictJSON(c, &request) {
			return
		}
		if err := service.Register(c.Request.Context(), principal, request.DeviceToken, request.Environment); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

func (h *api) unregisterIOSPushDevice(service IOSPushNotificationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		if err := service.Unregister(c.Request.Context(), principal); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

func (h *api) currentIOSPushNotification(service IOSPushNotificationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		id, ok := safeID(c, "id", notification.ValidID)
		if !ok {
			return
		}
		event, revision, err := service.Notification(c.Request.Context(), principal, id)
		if err != nil {
			writeError(c, err)
			return
		}
		result, err := toNotificationResponse(principal, event)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, struct {
			notificationResponse
			TaskRevision int64 `json:"task_revision"`
		}{result, revision})
	}
}
