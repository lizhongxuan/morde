package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type conversationTurnGateStoreStub struct {
	gate      app.ConversationTurnGate
	gates     []app.ConversationTurnGate
	listed    int
	listConv  string
	listMsg   string
	response  app.StoredConversationTurnGateResponse
	responded int
	replayed  bool
	err       error
}

func (s *conversationTurnGateStoreStub) ListPendingConversationTurnGates(_ context.Context, _ identity.Principal,
	conversationID, messageID string) ([]app.ConversationTurnGate, error) {
	s.listed++
	s.listConv, s.listMsg = conversationID, messageID
	return s.gates, s.err
}

func (s *conversationTurnGateStoreStub) PendingConversationTurnGateQuestion(context.Context, app.ConversationRouteClaim) (string, bool, error) {
	return "", false, nil
}

func (s *conversationTurnGateStoreStub) CreateConversationTurnGate(context.Context, app.ConversationTurnGateCreate) (app.ConversationTurnGate, bool, error) {
	return app.ConversationTurnGate{}, false, nil
}

func (s *conversationTurnGateStoreStub) RespondConversationTurnGate(_ context.Context,
	response app.StoredConversationTurnGateResponse) (app.ConversationTurnGate, bool, error) {
	s.responded++
	s.response = response
	return s.gate, s.replayed, s.err
}

func (s *conversationTurnGateStoreStub) ReadResolvedConversationTurnGate(context.Context,
	app.MainConversationToolCall) (app.ConversationTurnGate, error) {
	return app.ConversationTurnGate{}, nil
}

func (s *conversationTurnGateStoreStub) ListResolvedConversationTurnGates(context.Context,
	app.ConversationRouteClaim) ([]app.ConversationTurnGate, error) {
	return []app.ConversationTurnGate{}, nil
}

func newConversationTurnGateAPIRouter(t *testing.T, store *conversationTurnGateStoreStub,
	conversations ConversationService) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewConversationTurnGateService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: "t1234567", Scopes: []identity.Scope{identity.ScopeTaskSubmit, identity.ScopeTaskControl}}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, principal)
		c.Next()
	})
	handler := &api{deps: Deps{ConversationTurnGates: service}}
	handler.registerConversations(engine.Group("/api"), conversations, nil)
	return engine
}

func TestRespondToConversationTurnGateStoresEncryptedAnswerAndReturnsOnlyStatus(t *testing.T) {
	store := &conversationTurnGateStoreStub{gate: app.ConversationTurnGate{ID: "r1234567", ConversationID: "c1234567",
		MessageID: "m1234567", Version: 2, Kind: "clarification", Status: "answered"}}
	engine := newConversationTurnGateAPIRouter(t, store, nil)
	request := httptest.NewRequest(http.MethodPost,
		"/api/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses",
		strings.NewReader(`{"version":2,"answer":"请只检查 staging 环境。"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "turn-gate-answer-0001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body conversationTurnGateResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK ||
		body != (conversationTurnGateResponse{GateID: "r1234567", Version: 2, Kind: "clarification", Status: "answered"}) ||
		response.Header().Get("Cache-Control") != "private, no-store" || store.responded != 1 ||
		store.response.ConversationID != "c1234567" || store.response.MessageID != "m1234567" ||
		store.response.GateID != "r1234567" || store.response.Version != 2 || store.response.Idempotency.Key != "turn-gate-answer-0001" ||
		len(store.response.Ciphertext) == 0 || len(store.response.Digest) != 32 ||
		strings.Contains(response.Body.String(), "staging") || strings.Contains(response.Body.String(), "ciphertext") {
		t.Fatalf("answer response=%d %s, body=%#v stored=%#v err=%v", response.Code, response.Body, body, store.response, err)
	}
}

func TestListConversationTurnGatesReturnsOnlyPendingDisplayFields(t *testing.T) {
	store := &conversationTurnGateStoreStub{gates: []app.ConversationTurnGate{{
		ID: "r1234567", ConversationID: "c1234567", MessageID: "m1234567", Version: 3,
		Kind: "approval", Status: "pending", Approval: app.AgentApprovalRequest{Object: "Host desktop input",
			Content: "Enter the displayed text", Impact: "The active application may submit it.", RejectionConsequence: "No input is sent."},
		OwnerID: "u1234567", ActorID: "u1234567", SessionID: "internal-session", ToolName: "desktop_type",
		RequestDigest: []byte("request"), Host: app.ConversationTurnGateHost{ID: "h1234567"},
	}}}
	engine := newConversationTurnGateAPIRouter(t, store, nil)
	request := httptest.NewRequest(http.MethodGet,
		"/api/conversations/c1234567/messages/m1234567/turn-gates", nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body conversationTurnGatePageResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || len(body.Items) != 1 ||
		body.Items[0].GateID != "r1234567" || body.Items[0].Version != 3 || body.Items[0].Kind != "approval" ||
		body.Items[0].Status != "pending" || body.Items[0].Approval == nil || body.Items[0].Approval.Object != "Host desktop input" ||
		store.listed != 1 || store.listConv != "c1234567" || store.listMsg != "m1234567" ||
		strings.Contains(response.Body.String(), "internal-session") || strings.Contains(response.Body.String(), "request_digest") ||
		strings.Contains(response.Body.String(), "h1234567") || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Turn gate GET = %d %s, body=%#v err=%v", response.Code, response.Body, body, err)
	}
}

func TestRespondToConversationTurnGateAcceptsVersionedApprovalDecisionAndReplay(t *testing.T) {
	store := &conversationTurnGateStoreStub{gate: app.ConversationTurnGate{ID: "r1234567", ConversationID: "c1234567",
		MessageID: "m1234567", Version: 1, Kind: "approval", Status: "rejected"}, replayed: true}
	engine := newConversationTurnGateAPIRouter(t, store, nil)
	request := httptest.NewRequest(http.MethodPost,
		"/api/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses",
		strings.NewReader(`{"version":1,"decision":"reject"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "turn-gate-reject-0001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body conversationTurnGateResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK ||
		body != (conversationTurnGateResponse{GateID: "r1234567", Version: 1, Kind: "approval", Status: "rejected", Replayed: true}) ||
		store.responded != 1 || store.response.Decision != task.PendingDecisionReject || len(store.response.Ciphertext) != 0 || len(store.response.Digest) != 0 {
		t.Fatalf("approval response=%d %s, body=%#v stored=%#v err=%v", response.Code, response.Body, body, store.response, err)
	}
}

func TestRespondToConversationTurnGateAcceptsMatchingProjectConversation(t *testing.T) {
	store := &conversationTurnGateStoreStub{gate: app.ConversationTurnGate{ID: "r1234567", ConversationID: "c1234567",
		MessageID: "m1234567", Version: 1, Kind: "approval", Status: "approved"}}
	conversations := &conversationServiceStub{conversation: conversationFixture("c1234567", "j1234567")}
	engine := newConversationTurnGateAPIRouter(t, store, conversations)
	request := httptest.NewRequest(http.MethodPost,
		"/api/projects/j1234567/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses",
		strings.NewReader(`{"version":1,"decision":"approve"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "turn-gate-project-0001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || store.responded != 1 || conversations.getID != "c1234567" {
		t.Fatalf("project turn gate response=%d calls=%d conversation=%q body=%s", response.Code, store.responded,
			conversations.getID, response.Body.String())
	}
}

func TestRespondToConversationTurnGateRejectsMalformedOrMismatchedProjectRequests(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		body       string
		key        string
		projectID  string
		wantStatus int
	}{
		{name: "answer and decision", path: "/api/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses",
			body: `{"version":1,"answer":"yes","decision":"approve"}`, key: "turn-gate-invalid-0001", wantStatus: http.StatusBadRequest},
		{name: "missing idempotency key", path: "/api/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses",
			body: `{"version":1,"decision":"approve"}`, wantStatus: http.StatusBadRequest},
		{name: "wrong project route", path: "/api/projects/j7654321/conversations/c1234567/messages/m1234567/turn-gates/r1234567/responses",
			body: `{"version":1,"decision":"approve"}`, key: "turn-gate-project-0001", projectID: "j1234567", wantStatus: http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &conversationTurnGateStoreStub{gate: app.ConversationTurnGate{ID: "r1234567", ConversationID: "c1234567",
				MessageID: "m1234567", Version: 1, Kind: "approval", Status: "approved"}}
			conversationStub := &conversationServiceStub{conversation: conversationFixture("c1234567", test.projectID)}
			engine := newConversationTurnGateAPIRouter(t, store, conversationStub)
			request := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			if test.key != "" {
				request.Header.Set("Idempotency-Key", test.key)
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			if response.Code != test.wantStatus || store.responded != 0 {
				t.Fatalf("status=%d want=%d calls=%d body=%s", response.Code, test.wantStatus, store.responded, response.Body.String())
			}
		})
	}
}

func TestConversationTurnGateRoutesAcceptClientCredentials(t *testing.T) {
	for _, path := range []string{
		"/api/conversations/:id/messages/:message_id/turn-gates",
		"/api/projects/:id/conversations/:conversation_id/messages/:message_id/turn-gates",
	} {
		if !clientCredentialRoute(http.MethodGet, path) {
			t.Errorf("clientCredentialRoute(GET, %q) = false", path)
		}
	}
	for _, path := range []string{
		"/api/conversations/:id/messages/:message_id/turn-gates/:gate_id/responses",
		"/api/projects/:id/conversations/:conversation_id/messages/:message_id/turn-gates/:gate_id/responses",
	} {
		if !clientCredentialRoute(http.MethodPost, path) {
			t.Errorf("clientCredentialRoute(POST, %q) = false", path)
		}
	}
}

func conversationFixture(id, projectID string) conversation.Conversation {
	return conversation.Conversation{ID: id, OwnerID: "u1234567", ProjectID: projectID}
}
