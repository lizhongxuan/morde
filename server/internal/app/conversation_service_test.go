package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
)

type conversationStoreStub struct {
	value        conversation.Conversation
	key          IdempotencyRecord
	filterHosts  []string
	filterSearch string
	listPage     *ConversationPage
	listPages    map[string]ConversationPage
	listRequests []PageRequest
	main         conversation.MainConversation
	mainRecord   IdempotencyRecord
	mainTarget   string
	mainExpected int64
	mainCalls    int
	mainReplayed bool
	mainErr      error
}

type conversationHistoryStoreStub struct {
	conversationStoreStub
	history     MessagePage
	historyErr  error
	historyCall struct {
		ownerID        string
		conversationID string
		page           PageRequest
	}
	receipt     conversation.Message
	receiptErr  error
	receiptCall [5]string
}

func (s *conversationHistoryStoreStub) ListMessages(_ context.Context, ownerID, conversationID string, page PageRequest) (MessagePage, error) {
	s.historyCall.ownerID = ownerID
	s.historyCall.conversationID = conversationID
	s.historyCall.page = page
	return s.history, s.historyErr
}

func (s *conversationHistoryStoreStub) FindConversationMessageByClientID(_ context.Context, ownerID, projectID, conversationID, key, instanceID string) (conversation.Message, bool, error) {
	s.receiptCall = [5]string{ownerID, projectID, conversationID, key, instanceID}
	return s.receipt, s.receipt.ID != "", s.receiptErr
}

func (s *conversationStoreStub) CreateConversation(_ context.Context, value conversation.Conversation, key IdempotencyRecord) (conversation.Conversation, bool, error) {
	s.value, s.key = value, key
	return value, false, nil
}

func (s *conversationStoreStub) GetConversation(_ context.Context, id, ownerID string) (conversation.Conversation, error) {
	if s.value.ID != id || s.value.OwnerID != ownerID {
		return conversation.Conversation{}, domain.NewError(domain.CodeNotFound, "conversation not found")
	}
	return s.value, nil
}

func (s *conversationStoreStub) ListConversations(_ context.Context, ownerID string, hostIDs []string, page PageRequest) (ConversationPage, error) {
	s.filterHosts = hostIDs
	s.filterSearch = page.Search
	s.listRequests = append(s.listRequests, page)
	if result, ok := s.listPages[page.Cursor]; ok {
		return result, nil
	}
	if s.listPage != nil {
		return *s.listPage, nil
	}
	if s.value.OwnerID != ownerID {
		return ConversationPage{Items: []conversation.Conversation{}}, nil
	}
	return ConversationPage{Items: []conversation.Conversation{s.value}}, nil
}

func (*conversationStoreStub) ListMessages(context.Context, string, string, PageRequest) (MessagePage, error) {
	return MessagePage{Items: []conversation.Message{}}, nil
}

func (*conversationStoreStub) CreateProjectConversation(context.Context, string, conversation.Conversation, IdempotencyRecord) (conversation.Conversation, bool, error) {
	return conversation.Conversation{}, false, domain.NewError(domain.CodeUnsupported, "project conversations are not configured in this fixture")
}

func (*conversationStoreStub) GetProjectConversation(context.Context, string, string, string) (conversation.Conversation, error) {
	return conversation.Conversation{}, domain.NewError(domain.CodeUnsupported, "project conversations are not configured in this fixture")
}

func (*conversationStoreStub) ListProjectConversations(context.Context, string, string, PageRequest) (ConversationPage, error) {
	return ConversationPage{}, domain.NewError(domain.CodeUnsupported, "project conversations are not configured in this fixture")
}

func (*conversationStoreStub) ListProjectConversationMessages(context.Context, string, string, string, PageRequest) (MessagePage, error) {
	return MessagePage{}, domain.NewError(domain.CodeUnsupported, "project conversations are not configured in this fixture")
}

func (s *conversationStoreStub) GetMainConversation(context.Context, string) (conversation.MainConversation, error) {
	s.mainCalls++
	return s.main, s.mainErr
}

func (s *conversationStoreStub) EnsureMainConversation(_ context.Context, value conversation.Conversation, record IdempotencyRecord) (conversation.MainConversation, bool, error) {
	s.mainCalls++
	s.mainRecord = record
	if s.main.Status == conversation.MainConversationUninitialized {
		s.main = conversation.MainConversation{Status: conversation.MainConversationReady, ConversationID: value.ID, Version: 1}
	}
	return s.main, s.mainReplayed, s.mainErr
}

func (s *conversationStoreStub) SetMainConversation(_ context.Context, ownerID, conversationID string, expectedVersion int64, record IdempotencyRecord) (conversation.MainConversation, bool, error) {
	s.mainCalls++
	s.mainRecord = record
	s.mainTarget, s.mainExpected = conversationID, expectedVersion
	if record.OwnerID != ownerID {
		return conversation.MainConversation{}, false, domain.NewError(domain.CodeNotFound, "conversation not found")
	}
	s.main = conversation.MainConversation{Status: conversation.MainConversationReady, ConversationID: conversationID, Version: expectedVersion + 1}
	return s.main, s.mainReplayed, s.mainErr
}

func TestConversationServiceDoesNotBindConversationToHost(t *testing.T) {
	store := &conversationStoreStub{}
	if _, ok := any(store).(TaskStore); ok {
		t.Fatal("conversation-only fixture unexpectedly implements the task store")
	}
	authorizer := &taskAuthorizerStub{}
	service, err := NewConversationService(store, authorizer)
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	value, _, err := service.Create(context.Background(), principal, CreateConversationCommand{
		Title: "personal work", IdempotencyKey: "conversation-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	if value.HostID != "" || authorizer.calls != 0 || store.key.OwnerID != principal.UserID {
		t.Fatalf("unexpected Host or authorization for personal conversation: %+v", value)
	}
	page, err := service.List(context.Background(), principal, PageRequest{})
	if err != nil || len(page.Items) != 1 || store.filterHosts != nil {
		t.Fatalf("account conversation list = %+v, %v", page, err)
	}
	page, err = service.List(context.Background(), principal, PageRequest{Search: "  work  "})
	if err != nil || len(page.Items) != 1 || store.filterSearch != "work" {
		t.Fatalf("searched conversation list = %+v, %v; search=%q", page, err, store.filterSearch)
	}
	if _, err := service.List(context.Background(), principal, PageRequest{Search: string(make([]byte, 121))}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("oversized conversation search error = %v", err)
	}
	other := principal
	other.UserID = "u7654321"
	if _, err := service.Get(context.Background(), other, value.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("another account accessed the conversation: %v", err)
	}
}

func TestConversationServiceListsOwnedHistoryInChronologicalOrder(t *testing.T) {
	ctx := context.Background()
	owner := taskTestPrincipal()
	const conversationID = "c1234567"
	store := &conversationHistoryStoreStub{
		conversationStoreStub: conversationStoreStub{value: conversation.Conversation{ID: conversationID, OwnerID: owner.UserID}},
		history:               MessagePage{Items: []conversation.Message{{ID: "m2222222"}, {ID: "m1111111"}}, NextCursor: "older-messages"},
	}
	service, err := NewConversationService(store, &taskAuthorizerStub{})
	if err != nil {
		t.Fatal(err)
	}
	other := owner
	other.UserID = "u7654321"
	if _, err := service.ListMessages(ctx, other, conversationID, PageRequest{}); domain.CodeOf(err) != domain.CodeNotFound || store.historyCall.ownerID != "" {
		t.Fatalf("another user's history read reached the store: call=%+v, err=%v", store.historyCall, err)
	}
	if _, err := service.ListMessages(ctx, owner, conversationID, PageRequest{Limit: maxPageSize + 1}); domain.CodeOf(err) != domain.CodeInvalidArgument || store.historyCall.ownerID != "" {
		t.Fatalf("out-of-range history request reached the store: call=%+v, err=%v", store.historyCall, err)
	}
	result, err := service.ListMessages(ctx, owner, conversationID, PageRequest{Cursor: "starting-page"})
	if err != nil || len(result.Items) != 2 || result.Items[0].ID != "m1111111" || result.Items[1].ID != "m2222222" ||
		result.NextCursor != "older-messages" || store.historyCall.ownerID != owner.UserID ||
		store.historyCall.conversationID != conversationID || store.historyCall.page != (PageRequest{Limit: defaultPageSize, Cursor: "starting-page"}) {
		t.Fatalf("history result=%+v, call=%+v, err=%v", result, store.historyCall, err)
	}
	store.historyErr = errors.New("message storage unavailable")
	if result, err := service.ListMessages(ctx, owner, conversationID, PageRequest{Limit: 2}); !errors.Is(err, store.historyErr) || len(result.Items) != 0 {
		t.Fatalf("history after storage failure = %+v, %v", result, err)
	}
}

func TestConversationServiceLooksUpReceiptsOnlyForCurrentOwner(t *testing.T) {
	ctx := context.Background()
	owner := taskTestPrincipal()
	const conversationID = "c1234567"
	const clientID = "client-message-123"
	const instanceID = "12345678-1234-4234-8234-123456789abc"
	store := &conversationHistoryStoreStub{
		conversationStoreStub: conversationStoreStub{value: conversation.Conversation{ID: conversationID, OwnerID: owner.UserID}},
		receipt:               conversation.Message{ID: "m1234567", ConversationID: conversationID, OwnerID: owner.UserID},
	}
	service, err := NewConversationService(store, &taskAuthorizerStub{})
	if err != nil {
		t.Fatal(err)
	}
	other := owner
	other.UserID = "u7654321"
	if _, err := service.FindMessageByClientID(ctx, other, conversationID, clientID, instanceID); domain.CodeOf(err) != domain.CodeNotFound || store.receiptCall != ([5]string{}) {
		t.Fatalf("another user's receipt read reached the store: call=%v, err=%v", store.receiptCall, err)
	}
	for _, tc := range []struct {
		clientID   string
		instanceID string
	}{
		{clientID: "short", instanceID: instanceID},
		{clientID: clientID, instanceID: "invalid"},
	} {
		if _, err := service.FindMessageByClientID(ctx, owner, conversationID, tc.clientID, tc.instanceID); domain.CodeOf(err) != domain.CodeInvalidArgument || store.receiptCall != ([5]string{}) {
			t.Fatalf("invalid receipt lookup reached the store: call=%v, err=%v", store.receiptCall, err)
		}
	}
	result, err := service.FindMessageByClientID(ctx, owner, conversationID, clientID, instanceID)
	if err != nil || len(result.Items) != 1 || result.Items[0].ID != store.receipt.ID ||
		store.receiptCall != ([5]string{owner.UserID, "", conversationID, clientID, instanceID}) {
		t.Fatalf("receipt result=%+v, call=%v, err=%v", result, store.receiptCall, err)
	}
	store.receiptErr = errors.New("receipt storage unavailable")
	if result, err := service.FindMessageByClientID(ctx, owner, conversationID, clientID, instanceID); !errors.Is(err, store.receiptErr) || len(result.Items) != 0 {
		t.Fatalf("receipt after storage failure = %+v, %v", result, err)
	}
	unsupported, err := NewConversationService(&store.conversationStoreStub, &taskAuthorizerStub{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unsupported.FindMessageByClientID(ctx, owner, conversationID, clientID, instanceID); domain.CodeOf(err) != domain.CodeUnsupported {
		t.Fatalf("receipt lookup without an adapter = %v", err)
	}
}

func TestConversationListFiltersHostsOutsideCurrentAuthorization(t *testing.T) {
	store := &conversationStoreStub{}
	authorizer := &taskAuthorizerStub{hostErrors: map[string]error{
		"hblocked": domain.NewError(domain.CodeForbidden, "host access denied"),
	}}
	store.listPage = &ConversationPage{Items: []conversation.Conversation{
		{ID: "cvisible", OwnerID: "u1234567", HostID: "hvisible"},
		{ID: "cblocked", OwnerID: "u1234567", HostID: "hblocked"},
		{ID: "cnohost1", OwnerID: "u1234567"},
	}}
	service, err := NewConversationService(store, authorizer)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.List(context.Background(), taskTestPrincipal(), PageRequest{Limit: 10, Search: "plan"})
	if err != nil || len(result.Items) != 2 || result.Items[0].ID != "cvisible" || result.Items[1].ID != "cnohost1" || result.NextCursor != "" {
		t.Fatalf("authorized conversations = %+v, %v", result, err)
	}
}

func TestConversationSearchPaginatesAfterHostAuthorization(t *testing.T) {
	base := time.Date(2026, time.November, 12, 9, 0, 0, 0, time.UTC)
	firstRawPage := make([]conversation.Conversation, maxPageSize)
	for index := range firstRawPage {
		firstRawPage[index] = conversation.Conversation{
			ID: fmt.Sprintf("c%07d", index), OwnerID: "u1234567", HostID: "hblocked",
			UpdatedAt: base.Add(-time.Duration(index) * time.Second),
		}
	}
	firstRawPage[maxPageSize-1].ID = "cvisib01"
	firstRawPage[maxPageSize-1].HostID = "hvisible"
	rawCursor := EncodePageCursor(firstRawPage[maxPageSize-1].UpdatedAt, firstRawPage[maxPageSize-1].ID)
	secondRawPage := []conversation.Conversation{
		{ID: "cblock02", OwnerID: "u1234567", HostID: "hblocked", UpdatedAt: base.Add(-100 * time.Second)},
		{ID: "cvisib02", OwnerID: "u1234567", HostID: "hvisible", UpdatedAt: base.Add(-101 * time.Second)},
		{ID: "cvisib03", OwnerID: "u1234567", HostID: "hvisible", UpdatedAt: base.Add(-102 * time.Second)},
	}
	visibleSecondCursor := EncodePageCursor(secondRawPage[1].UpdatedAt, secondRawPage[1].ID)
	store := &conversationStoreStub{listPages: map[string]ConversationPage{
		"":                  {Items: firstRawPage, NextCursor: rawCursor},
		rawCursor:           {Items: secondRawPage},
		visibleSecondCursor: {Items: secondRawPage[2:]},
	}}
	authorizer := &taskAuthorizerStub{hostErrors: map[string]error{
		"hblocked": domain.NewError(domain.CodeForbidden, "host access denied"),
	}}
	service, err := NewConversationService(store, authorizer)
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.List(context.Background(), taskTestPrincipal(), PageRequest{Limit: 2, Search: "meeting"})
	if err != nil || len(page.Items) != 2 || page.Items[0].ID != "cvisib01" || page.Items[1].ID != "cvisib02" || page.NextCursor != visibleSecondCursor {
		t.Fatalf("first authorized conversation page = %+v, err=%v", page, err)
	}
	if len(store.listRequests) != 2 || store.listRequests[0].Limit != maxPageSize || store.listRequests[0].Search != "meeting" ||
		store.listRequests[1].Cursor != rawCursor || store.listRequests[1].Limit != maxPageSize {
		t.Fatalf("raw storage pages did not continue across filtered rows: %+v", store.listRequests)
	}
	page, err = service.List(context.Background(), taskTestPrincipal(), PageRequest{Limit: 2, Cursor: page.NextCursor, Search: "meeting"})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "cvisib03" || page.NextCursor != "" ||
		store.listRequests[len(store.listRequests)-1].Cursor != visibleSecondCursor {
		t.Fatalf("second authorized conversation page = %+v, err=%v requests=%+v", page, err, store.listRequests)
	}
}

func TestConversationServiceChecksOptionalHostAndClientIdentity(t *testing.T) {
	store := &conversationStoreStub{}
	authorizer := &taskAuthorizerStub{err: domain.NewError(domain.CodeForbidden, "not authorized")}
	service, err := NewConversationService(store, authorizer)
	if err != nil {
		t.Fatal(err)
	}
	client := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindClient,
		TokenID: "t1234567", ClientInstallationID: "i1234567",
	}
	_, _, err = service.Create(context.Background(), client, CreateConversationCommand{
		HostID: "h1234567", IdempotencyKey: "conversation-123",
	})
	if domain.CodeOf(err) != domain.CodeForbidden || authorizer.calls != 1 || store.value.ID != "" {
		t.Fatalf("unauthorized Host should not create conversation: %v", err)
	}
	client.ClientInstallationID = ""
	_, _, err = service.Create(context.Background(), client, CreateConversationCommand{IdempotencyKey: "conversation-456"})
	if domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("missing client installation should be rejected: %v", err)
	}

	owner := taskTestPrincipal()
	input := CreateConversationCommand{IdempotencyKey: "conversation-789", ServiceInstanceID: "invalid"}
	if _, _, err := service.Create(context.Background(), owner, input); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("invalid service instance should be rejected: %v", err)
	}
	input.ServiceInstanceID = "12345678-1234-4234-8234-123456789abc"
	if _, _, err := service.Create(context.Background(), owner, input); domain.CodeOf(err) != domain.CodeUnsupported || store.value.ID != "" {
		t.Fatalf("scoped request fell back to unscoped creation: conversation=%+v, err=%v", store.value, err)
	}
}

func TestConversationServiceReadsEnsuresAndSwitchesMainConversation(t *testing.T) {
	store := &conversationStoreStub{main: conversation.MainConversation{Status: conversation.MainConversationUninitialized}}
	service, err := NewConversationService(store, &taskAuthorizerStub{})
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	value, err := service.GetMain(context.Background(), principal)
	if err != nil || value.Status != conversation.MainConversationUninitialized || store.mainCalls != 1 {
		t.Fatalf("read uninitialized main conversation = %+v, calls=%d, err=%v", value, store.mainCalls, err)
	}
	value, replayed, err := service.EnsureMain(context.Background(), principal, EnsureMainConversationCommand{IdempotencyKey: "main-ensure-001"})
	if err != nil || replayed || value.Status != conversation.MainConversationReady || value.ConversationID == "" || value.Version != 1 ||
		store.mainCalls != 2 || store.mainRecord.OwnerID != principal.UserID || store.mainRecord.Operation != "main_conversation.ensure" ||
		store.mainRecord.Key != "main-ensure-001" || len(store.mainRecord.RequestHash) != 32 {
		t.Fatalf("ensure main conversation = %+v, replay=%t, calls=%d, record=%+v, err=%v", value, replayed, store.mainCalls, store.mainRecord, err)
	}
	value, replayed, err = service.SetMain(context.Background(), principal, SetMainConversationCommand{
		ConversationID: "c7654321", ExpectedVersion: value.Version, IdempotencyKey: "main-switch-001",
	})
	if err != nil || replayed || value.Status != conversation.MainConversationReady || value.ConversationID != "c7654321" || value.Version != 2 ||
		store.mainCalls != 3 || store.mainTarget != "c7654321" || store.mainExpected != 1 || store.mainRecord.Operation != "main_conversation.set" {
		t.Fatalf("switch main conversation = %+v, replay=%t, calls=%d, record=%+v, err=%v", value, replayed, store.mainCalls, store.mainRecord, err)
	}
}

func TestConversationServiceValidatesMainConversationMutations(t *testing.T) {
	store := &conversationStoreStub{main: conversation.MainConversation{Status: conversation.MainConversationUninitialized}}
	service, err := NewConversationService(store, &taskAuthorizerStub{})
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	if _, _, err := service.EnsureMain(context.Background(), principal, EnsureMainConversationCommand{IdempotencyKey: "short"}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("short ensure key should be rejected: %v", err)
	}
	if _, _, err := service.SetMain(context.Background(), principal, SetMainConversationCommand{
		ConversationID: "bad", ExpectedVersion: -1, IdempotencyKey: "main-switch-002",
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("invalid main conversation target/version should be rejected: %v", err)
	}
	if store.mainCalls != 0 {
		t.Fatalf("invalid mutations reached the store %d times", store.mainCalls)
	}
	principal.Scopes = []identity.Scope{identity.ScopeTaskSubmit}
	principal.Kind = identity.KindAPIKey
	if _, err := service.GetMain(context.Background(), principal); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("main conversation read without task read scope should fail: %v", err)
	}
}
