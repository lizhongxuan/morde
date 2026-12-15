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

type conversationServiceStub struct {
	created          app.CreateConversationCommand
	createCalls      int
	createdValue     conversation.Conversation
	replayed         bool
	listCalls        int
	listPrincipal    identity.Principal
	listRequest      app.PageRequest
	listPage         app.ConversationPage
	getID            string
	getPrincipal     identity.Principal
	conversation     conversation.Conversation
	messageID        string
	messagePrincipal identity.Principal
	messagePage      app.MessagePage
	lookupID         string
	lookupPrincipal  identity.Principal
	lookupCalls      int
	lookupPage       app.MessagePage
	mainValue        conversation.MainConversation
	getMainCalls     int
	ensureCmd        app.EnsureMainConversationCommand
	ensureCalls      int
	setCmd           app.SetMainConversationCommand
	setCalls         int
	err              error
}

type conversationMessageCancelTaskStub struct {
	TaskService
	principal       identity.Principal
	projectID       string
	conversationID  string
	messageID       string
	serviceInstance string
	cancelCalls     int
	message         conversation.Message
	changed         bool
	err             error
}

func (s *conversationMessageCancelTaskStub) CancelConversationMessage(_ context.Context, principal identity.Principal,
	projectID, conversationID, messageID, serviceInstance string) (conversation.Message, bool, error) {
	s.cancelCalls++
	s.principal, s.projectID, s.conversationID, s.messageID, s.serviceInstance = principal, projectID, conversationID, messageID, serviceInstance
	return s.message, s.changed, s.err
}

func (s *conversationServiceStub) Create(_ context.Context, _ identity.Principal, command app.CreateConversationCommand) (conversation.Conversation, bool, error) {
	s.createCalls++
	s.created = command
	if s.createdValue.ID != "" {
		return s.createdValue, s.replayed, s.err
	}
	return conversation.Conversation{
		ID: "c1234567", OwnerID: "u1234567", HostID: command.HostID, Title: command.Title,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, s.replayed, s.err
}

func (s *conversationServiceStub) List(_ context.Context, principal identity.Principal, page app.PageRequest) (app.ConversationPage, error) {
	s.listCalls++
	s.listPrincipal = principal
	s.listRequest = page
	return s.listPage, s.err
}

func TestConversationListPassesSearchQueryToService(t *testing.T) {
	service := &conversationServiceStub{}
	response := httptest.NewRecorder()
	taskAPIRouter(nil, service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations?q=planning%20notes&limit=2", nil))
	if response.Code != http.StatusOK || service.listCalls != 1 || service.listRequest.Search != "planning notes" || service.listRequest.Limit != 2 ||
		service.listPrincipal.UserID != "u1234567" || service.listPrincipal.Kind != identity.KindSession {
		t.Fatalf("conversation list = %d %s; request=%+v calls=%d", response.Code, response.Body.String(), service.listRequest, service.listCalls)
	}
}

func (s *conversationServiceStub) Get(_ context.Context, principal identity.Principal, id string) (conversation.Conversation, error) {
	s.getID = id
	s.getPrincipal = principal
	if s.conversation.ID != "" {
		return s.conversation, s.err
	}
	now := time.Now().UTC()
	return conversation.Conversation{ID: id, OwnerID: "u1234567", HostID: "h1234567", CreatedAt: now, UpdatedAt: now}, s.err
}

func (s *conversationServiceStub) ListMessages(_ context.Context, principal identity.Principal, id string, _ app.PageRequest) (app.MessagePage, error) {
	s.messageID = id
	s.messagePrincipal = principal
	return s.messagePage, s.err
}

func (s *conversationServiceStub) FindMessageByClientID(_ context.Context, principal identity.Principal, id, clientID, _ string) (app.MessagePage, error) {
	s.messageID, s.lookupID = id, clientID
	s.lookupPrincipal = principal
	s.lookupCalls++
	return s.lookupPage, s.err
}

func TestConversationMessageLookupReturnsReceiptWithoutTask(t *testing.T) {
	service := &conversationServiceStub{lookupPage: app.MessagePage{Items: []conversation.Message{{
		ID: "m1234567", ConversationID: "c1234567", Sequence: 1, Role: conversation.RoleUser, Content: "hello",
		ClientMessageID: "client-message-001", RoutingStatus: conversation.RoutingPending,
		DeliveryStatus: conversation.DeliveryPending, CreatedAt: time.Now().UTC(),
	}}}}
	engine := taskAPIRouter(nil, service)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/messages?client_message_id=client-message-001", nil)
	request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
	request.Header.Set("X-Morde-Actor-ID", "u1234567")
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.lookupCalls != 1 || service.lookupID != "client-message-001" ||
		service.lookupPrincipal.UserID != "u1234567" ||
		!strings.Contains(response.Body.String(), `"routing_status":"pending"`) || strings.Contains(response.Body.String(), `"task_id":`) ||
		!strings.Contains(response.Body.String(), `"next_cursor":null`) {
		t.Fatalf("message receipt lookup = %d %s", response.Code, response.Body.String())
	}
}

func TestAcceptConversationMessageResponseModeDefaultsAndPassesThrough(t *testing.T) {
	for _, test := range []struct {
		name, rawMode, wantMode string
	}{
		{name: "omitted defaults to short", wantMode: "short"},
		{name: "explicit short", rawMode: `"short"`, wantMode: "short"},
		{name: "explicit long form", rawMode: `"long_form"`, wantMode: "long_form"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &taskServiceStub{}
			body := `{"client_message_id":"long-reply-001","content":"hello"`
			if test.rawMode != "" {
				body += `,"response_mode":` + test.rawMode
			}
			body += `}`
			request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/messages", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Morde-Actor-ID", "u1234567")
			request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
			request.Header.Set("Idempotency-Key", "long-reply-001")
			response := httptest.NewRecorder()
			taskAPIRouter(service, nil).ServeHTTP(response, request)
			if response.Code != http.StatusAccepted || service.acceptCalls != 1 || service.acceptCommand.ResponseMode != test.wantMode {
				t.Fatalf("response mode=%q status=%d calls=%d command=%+v body=%s", test.wantMode, response.Code,
					service.acceptCalls, service.acceptCommand, response.Body.String())
			}
		})
	}
}

func TestAcceptConversationMessageResponseModeRejectsInvalidOrUnknownFields(t *testing.T) {
	for _, body := range []string{
		`{"client_message_id":"long-reply-001","content":"hello","response_mode":"unbounded"}`,
		`{"client_message_id":"long-reply-001","content":"hello","response_mode":null}`,
		`{"client_message_id":"long-reply-001","content":"hello","response_mode":1}`,
		`{"client_message_id":"long-reply-001","content":"hello","response_mode":"short","unknown":true}`,
	} {
		service := &taskServiceStub{}
		request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/messages", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Morde-Actor-ID", "u1234567")
		request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
		request.Header.Set("Idempotency-Key", "long-reply-001")
		response := httptest.NewRecorder()
		taskAPIRouter(service, nil).ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || service.acceptCalls != 0 {
			t.Fatalf("invalid response-mode request accepted: status=%d calls=%d body=%s", response.Code, service.acceptCalls, response.Body.String())
		}
	}
}

func TestCancelConversationMessageReturnsAcceptedEnvelopeForPersonalAndProject(t *testing.T) {
	for _, test := range []struct {
		name, path, projectID string
		changed, replayed     bool
	}{
		{name: "personal first cancellation", path: "/api/conversations/c1234567/messages/m1234567/cancel", changed: true},
		{name: "project idempotent replay", path: "/api/projects/j1234567/conversations/c1234567/messages/m1234567/cancel", projectID: "j1234567", replayed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			message := conversation.Message{ID: "m1234567", ConversationID: "c1234567", OwnerID: "u1234567", ActorID: "u1234567",
				Role: conversation.RoleUser, Content: "long answer", ClientMessageID: "long-reply-001", Sequence: 1,
				RoutingStatus: conversation.RoutingRouted, DeliveryStatus: conversation.DeliveryApplied, CreatedAt: time.Now().UTC()}
			service := &conversationMessageCancelTaskStub{TaskService: &taskServiceStub{}, message: message, changed: test.changed}
			request := httptest.NewRequest(http.MethodPost, test.path, nil)
			request.Header.Set("X-Morde-Actor-ID", "u1234567")
			request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
			response := httptest.NewRecorder()
			taskAPIRouter(service, nil).ServeHTTP(response, request)
			if response.Code != http.StatusAccepted || service.cancelCalls != 1 || service.principal.UserID != "u1234567" ||
				service.projectID != test.projectID || service.conversationID != "c1234567" || service.messageID != "m1234567" ||
				service.serviceInstance != "11111111-1111-4111-8111-111111111111" ||
				strings.Contains(response.Body.String(), `"replayed":true`) != test.replayed {
				t.Fatalf("cancel status=%d calls=%d service=%+v body=%s", response.Code, service.cancelCalls, service, response.Body.String())
			}
			if test.projectID != "" && (!strings.Contains(response.Body.String(), `"owner_id":"u1234567"`) || !strings.Contains(response.Body.String(), `"actor_id":"u1234567"`)) {
				t.Fatalf("project cancel did not return project message envelope: %s", response.Body.String())
			}
		})
	}
}

func TestCancelConversationMessageRequiresActorInstanceAndEmptyBody(t *testing.T) {
	for _, test := range []struct {
		name       string
		actor      string
		instance   string
		body       string
		wantStatus int
	}{
		{name: "missing actor", instance: "11111111-1111-4111-8111-111111111111", wantStatus: http.StatusBadRequest},
		{name: "wrong actor", actor: "u7654321", instance: "11111111-1111-4111-8111-111111111111", wantStatus: http.StatusForbidden},
		{name: "missing service instance", actor: "u1234567", wantStatus: http.StatusBadRequest},
		{name: "body is rejected", actor: "u1234567", instance: "11111111-1111-4111-8111-111111111111", body: `{}`, wantStatus: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &conversationMessageCancelTaskStub{TaskService: &taskServiceStub{}, message: conversation.Message{}}
			request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/messages/m1234567/cancel", strings.NewReader(test.body))
			if test.actor != "" {
				request.Header.Set("X-Morde-Actor-ID", test.actor)
			}
			if test.instance != "" {
				request.Header.Set("X-Morde-Service-Instance-ID", test.instance)
			}
			response := httptest.NewRecorder()
			taskAPIRouter(service, nil).ServeHTTP(response, request)
			if response.Code != test.wantStatus || service.cancelCalls != 0 {
				t.Fatalf("invalid cancellation request status=%d calls=%d body=%s", response.Code, service.cancelCalls, response.Body.String())
			}
		})
	}
}

func (s *conversationServiceStub) GetMain(context.Context, identity.Principal) (conversation.MainConversation, error) {
	s.getMainCalls++
	if s.mainValue.Status == "" {
		return conversation.MainConversation{Status: conversation.MainConversationUninitialized}, s.err
	}
	return s.mainValue, s.err
}

func (s *conversationServiceStub) EnsureMain(_ context.Context, _ identity.Principal, command app.EnsureMainConversationCommand) (conversation.MainConversation, bool, error) {
	s.ensureCalls++
	s.ensureCmd = command
	if s.mainValue.Status == "" || s.mainValue.Status == conversation.MainConversationUninitialized {
		s.mainValue = conversation.MainConversation{Status: conversation.MainConversationReady, ConversationID: "c1234567", Version: 1}
	}
	return s.mainValue, false, s.err
}

func (s *conversationServiceStub) SetMain(_ context.Context, _ identity.Principal, command app.SetMainConversationCommand) (conversation.MainConversation, bool, error) {
	s.setCalls++
	s.setCmd = command
	s.mainValue = conversation.MainConversation{Status: conversation.MainConversationReady, ConversationID: command.ConversationID, Version: command.ExpectedVersion + 1}
	return s.mainValue, false, s.err
}

func TestConversationCreateHandlerUsesIdempotencyAndReturnsReplayStatus(t *testing.T) {
	service := &conversationServiceStub{replayed: true}
	engine := taskAPIRouter(nil, service)
	request := httptest.NewRequest(http.MethodPost, "/api/conversations", strings.NewReader(`{"host_id":"h1234567","title":"  sprint notes  "}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "retry-key-010")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.createCalls != 1 || service.created.HostID != "h1234567" || service.created.IdempotencyKey != "retry-key-010" {
		t.Fatalf("status=%d calls=%d command=%#v body=%s", response.Code, service.createCalls, service.created, response.Body.String())
	}
}

func TestConversationCreateDoesNotRequireAHost(t *testing.T) {
	service := &conversationServiceStub{}
	engine := taskAPIRouter(nil, service)
	request := httptest.NewRequest(http.MethodPost, "/api/conversations", strings.NewReader(`{"title":"cloud work"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "cloud-conv-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || service.createCalls != 1 || service.created.HostID != "" {
		t.Fatalf("hostless conversation = %d %s, command=%#v", response.Code, response.Body, service.created)
	}
}

func TestMainConversationHandlersUseReadonlyGetAndIdempotentMutations(t *testing.T) {
	service := &conversationServiceStub{mainValue: conversation.MainConversation{Status: conversation.MainConversationUninitialized}}
	engine := taskAPIRouter(nil, service)
	read := httptest.NewRecorder()
	engine.ServeHTTP(read, httptest.NewRequest(http.MethodGet, "/api/me/main-conversation", nil))
	if read.Code != http.StatusOK || service.getMainCalls != 1 || service.ensureCalls != 0 ||
		!strings.Contains(read.Body.String(), `"status":"uninitialized"`) || !strings.Contains(read.Body.String(), `"version":0`) {
		t.Fatalf("read main conversation = %d %s, calls=%d/%d", read.Code, read.Body.String(), service.getMainCalls, service.ensureCalls)
	}

	ensure := httptest.NewRequest(http.MethodPost, "/api/me/main-conversation/ensure", nil)
	ensure.Header.Set("Idempotency-Key", "main-ensure-001")
	ensured := httptest.NewRecorder()
	engine.ServeHTTP(ensured, ensure)
	if ensured.Code != http.StatusOK || service.ensureCalls != 1 || service.ensureCmd.IdempotencyKey != "main-ensure-001" ||
		!strings.Contains(ensured.Body.String(), `"status":"ready"`) || !strings.Contains(ensured.Body.String(), `"conversation_id":"c1234567"`) {
		t.Fatalf("ensure main conversation = %d %s, calls=%d command=%+v", ensured.Code, ensured.Body.String(), service.ensureCalls, service.ensureCmd)
	}

	switchRequest := httptest.NewRequest(http.MethodPut, "/api/me/main-conversation", strings.NewReader(`{"conversation_id":"c7654321","expected_version":1}`))
	switchRequest.Header.Set("Content-Type", "application/json")
	switchRequest.Header.Set("Idempotency-Key", "main-switch-001")
	switched := httptest.NewRecorder()
	engine.ServeHTTP(switched, switchRequest)
	if switched.Code != http.StatusOK || service.setCalls != 1 || service.setCmd.ConversationID != "c7654321" ||
		service.setCmd.ExpectedVersion != 1 || service.setCmd.IdempotencyKey != "main-switch-001" ||
		!strings.Contains(switched.Body.String(), `"version":2`) {
		t.Fatalf("switch main conversation = %d %s, calls=%d command=%+v", switched.Code, switched.Body.String(), service.setCalls, service.setCmd)
	}
}

func TestMainConversationEnsureRejectsMissingKeyAndSwitchRequiresVersion(t *testing.T) {
	service := &conversationServiceStub{}
	engine := taskAPIRouter(nil, service)
	missingKey := httptest.NewRecorder()
	engine.ServeHTTP(missingKey, httptest.NewRequest(http.MethodPost, "/api/me/main-conversation/ensure", nil))
	if missingKey.Code != http.StatusBadRequest || service.ensureCalls != 0 {
		t.Fatalf("ensure without key = %d %s, calls=%d", missingKey.Code, missingKey.Body.String(), service.ensureCalls)
	}
	missingVersion := httptest.NewRequest(http.MethodPut, "/api/me/main-conversation", strings.NewReader(`{"conversation_id":"c1234567"}`))
	missingVersion.Header.Set("Content-Type", "application/json")
	missingVersion.Header.Set("Idempotency-Key", "main-switch-002")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, missingVersion)
	if response.Code != http.StatusBadRequest || service.setCalls != 0 {
		t.Fatalf("switch without expected version = %d %s, calls=%d", response.Code, response.Body.String(), service.setCalls)
	}
}

func TestConversationListReturnsEmptyItemsAndNullCursor(t *testing.T) {
	engine := taskAPIRouter(nil, &conversationServiceStub{})
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations", nil))
	var body struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor json.RawMessage   `json:"next_cursor"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || body.Items == nil || string(body.NextCursor) != "null" {
		t.Fatalf("status=%d items=%#v cursor=%s body=%s", response.Code, body.Items, body.NextCursor, response.Body.String())
	}
}

func TestConversationResponsesIncludePersonalScopeAndMainIdentity(t *testing.T) {
	now := time.Now().UTC()
	service := &conversationServiceStub{
		mainValue:    conversation.MainConversation{Status: conversation.MainConversationReady, ConversationID: "c1234567", Version: 3},
		listPage:     app.ConversationPage{Items: []conversation.Conversation{{ID: "c1234567", OwnerID: "u1234567", CreatedAt: now, UpdatedAt: now}}},
		conversation: conversation.Conversation{ID: "c1234567", OwnerID: "u1234567", CreatedAt: now, UpdatedAt: now},
	}
	engine := taskAPIRouter(nil, service)
	list := httptest.NewRecorder()
	engine.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/conversations", nil))
	var listed conversationPageResponse
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if list.Code != http.StatusOK || len(listed.Items) != 1 || listed.Items[0].Scope != "personal" || !listed.Items[0].IsMain {
		t.Fatalf("conversation list response = %d %+v, body=%s", list.Code, listed, list.Body.String())
	}
	get := httptest.NewRecorder()
	engine.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567", nil))
	var single conversationResponse
	if err := json.Unmarshal(get.Body.Bytes(), &single); err != nil {
		t.Fatal(err)
	}
	if get.Code != http.StatusOK || single.Scope != "personal" || !single.IsMain || service.getPrincipal.UserID != "u1234567" {
		t.Fatalf("single conversation response = %d %+v, principal=%+v, body=%s", get.Code, single, service.getPrincipal, get.Body.String())
	}
}

func TestConversationMessagesReturnSequence(t *testing.T) {
	older := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	service := &conversationServiceStub{messagePage: app.MessagePage{Items: []conversation.Message{
		{ID: "m1234567", ConversationID: "c1234567", Sequence: 1, Role: conversation.RoleUser, Content: "first", TaskID: "q1234567", DeliveryStatus: conversation.DeliveryPending, CreatedAt: older},
		{ID: "m7654321", ConversationID: "c1234567", Sequence: 2, Role: conversation.RoleAssistant, Content: "second", TaskID: "q1234567", DeliveryStatus: conversation.DeliveryApplied, CreatedAt: newer},
	}}}
	engine := taskAPIRouter(nil, service)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/messages", nil))
	var body struct {
		Items []messageResponse `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || len(body.Items) != 2 || body.Items[0].Content != "first" || body.Items[1].Content != "second" ||
		body.Items[0].Sequence != 1 || body.Items[1].Sequence != 2 ||
		body.Items[0].DeliveryStatus != conversation.DeliveryPending || body.Items[1].DeliveryStatus != conversation.DeliveryApplied || service.messageID != "c1234567" ||
		service.messagePrincipal.UserID != "u1234567" || service.messagePrincipal.Kind != identity.KindSession {
		t.Fatalf("status=%d messages=%#v id=%s body=%s", response.Code, body.Items, service.messageID, response.Body.String())
	}
}

func TestConversationMessagesReturnTasklessImportedHistoryAndAttachmentIDs(t *testing.T) {
	message := conversation.Message{
		ID: "m1234567", ConversationID: "c1234567", Sequence: 1, Role: conversation.RoleUser,
		Content: "Imported question", AttachmentIDs: []string{"pa_0123456789abcdef0123456789abcdef"},
		DeliveryStatus: conversation.DeliveryApplied,
		CreatedAt:      time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC),
	}
	engine := taskAPIRouter(nil, &conversationServiceStub{messagePage: app.MessagePage{Items: []conversation.Message{message}}})
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/messages", nil))
	var body struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || len(body.Items) != 1 {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
	if _, exists := body.Items[0]["task_id"]; exists {
		t.Fatalf("taskless imported message returned a Task ID field: %s", response.Body)
	}
	var attachmentIDs []string
	if err := json.Unmarshal(body.Items[0]["attachment_ids"], &attachmentIDs); err != nil ||
		len(attachmentIDs) != 1 || attachmentIDs[0] != message.AttachmentIDs[0] {
		t.Fatalf("attachment IDs = %#v, body=%s, err=%v", attachmentIDs, response.Body, err)
	}
}

func TestConversationCreateRejectsUnknownFields(t *testing.T) {
	service := &conversationServiceStub{}
	engine := taskAPIRouter(nil, service)
	request := httptest.NewRequest(http.MethodPost, "/api/conversations", strings.NewReader(`{"host_id":"h1234567","extra":"no"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "retry-key-011")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || service.createCalls != 0 {
		t.Fatalf("status=%d create calls=%d body=%s", response.Code, service.createCalls, response.Body.String())
	}
}

func TestLegacyMessageClientsDoNotReceiveTaskStartPlans(t *testing.T) {
	items := []conversation.Message{
		{ID: "m1234567", Role: conversation.RoleAssistant, MessageKind: conversation.MessageKindTaskStartPlan},
		{ID: "m2345678", Role: conversation.RoleAssistant, MessageKind: conversation.MessageKindTaskProgress},
		{ID: "m3456789", Role: conversation.RoleAssistant},
	}
	if got := visibleConversationMessagesForClient(items); len(got) != 1 || got[0].ID != "m3456789" {
		t.Fatalf("legacy message projection = %+v", got)
	}
	if got := visibleConversationMessagesForClient(items, conversation.MessageKindTaskStartPlan,
		conversation.MessageKindTaskProgress); len(got) != 3 || got[0].MessageKind != conversation.MessageKindTaskStartPlan ||
		got[1].MessageKind != conversation.MessageKindTaskProgress {
		t.Fatalf("opted-in message projection = %+v", got)
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/messages", nil)
	if supportsTaskStartPlanMessages(c) {
		t.Fatal("client without feature negotiation received task-start plan capability")
	}
	c.Request.Header.Set(conversationMessageKindsHeader, "task_start_plan")
	if !supportsTaskStartPlanMessages(c) {
		t.Fatal("client feature negotiation was not recognized")
	}
	c.Request.Header.Set(conversationMessageKindsHeader, "task_start_plan, task_progress")
	if !supportsConversationMessageKind(c, conversation.MessageKindTaskProgress) {
		t.Fatal("comma-separated task_progress negotiation was not recognized")
	}
}
