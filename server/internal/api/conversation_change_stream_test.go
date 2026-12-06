package api

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

func TestConversationChangeStreamDeliversScopedHints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	changes := app.NewConversationChanges()
	conversations := &conversationServiceStub{}
	handler := &api{deps: Deps{Conversations: conversations, ConversationChanges: changes}}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	router.GET("/api/tasks/events/stream", handler.streamTaskEventsMultiplex(&taskServiceStub{}))
	server := httptest.NewServer(router)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		server.URL+"/api/tasks/events/stream?ids=&conversation_id=c1234567", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stream returned %d", response.StatusCode)
	}
	reader := bufio.NewReader(response.Body)
	readEvent := func() string {
		t.Helper()
		var event strings.Builder
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				t.Fatalf("read change hint: %v", readErr)
			}
			event.WriteString(line)
			if line == "\n" {
				return event.String()
			}
		}
	}
	if event := readEvent(); event != "event: conversation.changed\ndata: {}\n\n" {
		t.Fatalf("initial catch-up hint = %q", event)
	}
	changes.Notify("u1234567", "c1234567")
	if event := readEvent(); event != "event: conversation.changed\ndata: {}\n\n" {
		t.Fatalf("conversation change hint = %q", event)
	}
}

func TestConversationChangeStreamRequiresConversationAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := &api{deps: Deps{Conversations: &conversationServiceStub{err: domain.NewError(domain.CodeNotFound, "not found")},
		ConversationChanges: app.NewConversationChanges()}}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	router.GET("/api/tasks/events/stream", handler.streamTaskEventsMultiplex(&taskServiceStub{}))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/events/stream?ids=&conversation_id=c7654321", nil))
	if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "conversation.changed") {
		t.Fatalf("unauthorized conversation stream = %d %s", response.Code, response.Body.String())
	}
}
