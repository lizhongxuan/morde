package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
)

type eventTriggerDeliveryListFake struct {
	owner     string
	triggerID string
	limit     int
	views     []app.EventTriggerDeliveryView
	err       error
}

func (fake *eventTriggerDeliveryListFake) List(_ context.Context, principal identity.Principal, triggerID string, limit int) ([]app.EventTriggerDeliveryView, error) {
	fake.owner, fake.triggerID, fake.limit = principal.UserID, triggerID, limit
	return fake.views, fake.err
}

func TestEventTriggerDeliveryRoutesListSafeReceiptMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fake := &eventTriggerDeliveryListFake{views: []app.EventTriggerDeliveryView{{
		ReceiptID: "o1234567", EventType: "build.completed", Status: eventtrigger.DeliveryDispatched,
		Attempts: 1, ReceivedAt: now, UpdatedAt: now, DispatchedAt: &now,
	}}}
	router := gin.New()
	group := router.Group("/api", func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	RegisterEventTriggerDeliveryRoutes(group, fake)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/event-triggers/e1234567/deliveries?limit=12", nil))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
		fake.owner != "u1234567" || fake.triggerID != "e1234567" || fake.limit != 12 ||
		!strings.Contains(response.Body.String(), `"status":"dispatched"`) ||
		strings.Contains(response.Body.String(), "payload") || strings.Contains(response.Body.String(), "secret") {
		t.Fatalf("delivery list response mismatch: status=%d cache=%q owner=%q trigger=%q limit=%d body=%s",
			response.Code, response.Header().Get("Cache-Control"), fake.owner, fake.triggerID, fake.limit, response.Body.String())
	}
}

func TestEventTriggerDeliveryRoutesRejectInvalidLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("/api", func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	RegisterEventTriggerDeliveryRoutes(group, &eventTriggerDeliveryListFake{})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/event-triggers/e1234567/deliveries?limit=101", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid delivery limit returned %d %s", response.Code, response.Body.String())
	}

	fake := &eventTriggerDeliveryListFake{err: domain.NewError(domain.CodeNotFound, "event trigger not found")}
	router = gin.New()
	group = router.Group("/api", func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	RegisterEventTriggerDeliveryRoutes(group, fake)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/event-triggers/e1234567/deliveries", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing owner-scoped trigger returned %d %s", response.Code, response.Body.String())
	}
}
