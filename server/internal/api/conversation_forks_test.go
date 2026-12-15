package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
)

type conversationForkAPITestService struct {
	*taskServiceStub
	command app.CreateConversationForkCommand
	result  app.ConversationForkRecord
	replay  bool
	calls   int
}

func (s *conversationForkAPITestService) CreateConversationFork(_ context.Context, _ identity.Principal,
	command app.CreateConversationForkCommand) (app.ConversationForkRecord, bool, error) {
	s.calls++
	s.command = command
	return s.result, s.replay, nil
}

func TestCreateConversationForkRoutesSupportPersonalAndProjectScopes(t *testing.T) {
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
	createdAt := time.Now().UTC()
	service := &conversationForkAPITestService{taskServiceStub: &taskServiceStub{}, result: app.ConversationForkRecord{
		Conversation:         conversation.Conversation{ID: "c7654321", OwnerID: principal.UserID, Title: "会话分支", CreatedAt: createdAt, UpdatedAt: createdAt},
		SourceConversationID: "c1234567", SourceMessageID: "m1234567", SourceVariantGroupID: "m7654321",
		SourceVariantVersion: 3, SourceMessageSequence: 12, CopiedMessageCount: 4, ContextTruncated: true,
	}}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(principalKey, principal)
		c.Next()
	})
	(&api{}).registerConversations(router.Group("/api"), nil, service)

	body := `{"anchor_message_id":"m1234567","anchor_variant_group_id":"m7654321","anchor_variant_version":3}`
	request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/forks", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "conversation-fork-api-01")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var personal conversationForkResponse
	if err := json.Unmarshal(response.Body.Bytes(), &personal); err != nil || response.Code != http.StatusCreated ||
		personal.Conversation.ID != "c7654321" || personal.Source.VariantVersion != 3 || personal.CopiedMessageCount != 4 ||
		!personal.ContextTruncated || personal.Replayed || service.calls != 1 || service.command.ProjectID != "" ||
		service.command.AnchorMessageID != "m1234567" || service.command.IdempotencyKey != "conversation-fork-api-01" {
		t.Fatalf("personal conversation fork = %d %s response=%#v command=%#v err=%v", response.Code, response.Body, personal, service.command, err)
	}

	service.replay = true
	service.result.Conversation.ProjectID = "j1234567"
	request = httptest.NewRequest(http.MethodPost, "/api/projects/j1234567/conversations/c1234567/forks", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "conversation-fork-api-02")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var shared projectConversationForkResponse
	if err := json.Unmarshal(response.Body.Bytes(), &shared); err != nil || response.Code != http.StatusOK ||
		shared.Conversation.ID != "c7654321" || shared.Conversation.ProjectID != "j1234567" || !shared.Replayed ||
		service.calls != 2 || service.command.ProjectID != "j1234567" || service.command.ConversationID != "c1234567" {
		t.Fatalf("project conversation fork replay = %d %s response=%#v command=%#v err=%v", response.Code, response.Body, shared, service.command, err)
	}

	request = httptest.NewRequest(http.MethodPost, "/api/projects/j1234567/conversations/c1234567/forks", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || service.calls != 2 {
		t.Fatalf("missing fork idempotency key = %d %s calls=%d", response.Code, response.Body, service.calls)
	}
}
