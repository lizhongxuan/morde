package app

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
)

const (
	projectConversationTestProject  = "j1234567"
	projectConversationTestID       = "c1234567"
	projectConversationTestInstance = "12345678-1234-4234-8234-123456789abc"
)

type projectConversationServiceStore struct {
	now           time.Time
	created       conversation.Conversation
	record        IdempotencyRecord
	read          conversation.Conversation
	conversations ConversationPage
	messages      MessagePage
	receipt       conversation.Message
	found         bool
	err           error
	args          []string
	page          PageRequest
	instance      string
}

func (s *projectConversationServiceStore) CreateProjectConversation(_ context.Context, actorID string, value conversation.Conversation, record IdempotencyRecord) (conversation.Conversation, bool, error) {
	s.args, s.created, s.record = []string{actorID}, value, record
	value.CreatedAt, value.UpdatedAt = s.now, s.now
	return value, false, s.err
}

func (s *projectConversationServiceStore) CreateProjectConversationForServiceInstance(ctx context.Context, actorID string, value conversation.Conversation, record IdempotencyRecord, instance string) (conversation.Conversation, bool, error) {
	s.instance = instance
	result, _, err := s.CreateProjectConversation(ctx, actorID, value, record)
	return result, true, err
}

func (s *projectConversationServiceStore) GetProjectConversation(_ context.Context, actorID, projectID, conversationID string) (conversation.Conversation, error) {
	s.args = []string{actorID, projectID, conversationID}
	return s.read, s.err
}

func (s *projectConversationServiceStore) ListProjectConversations(_ context.Context, actorID, projectID string, page PageRequest) (ConversationPage, error) {
	s.args, s.page = []string{actorID, projectID}, page
	return s.conversations, s.err
}

func (s *projectConversationServiceStore) ListProjectConversationMessages(_ context.Context, actorID, projectID, conversationID string, page PageRequest) (MessagePage, error) {
	s.args, s.page = []string{actorID, projectID, conversationID}, page
	return s.messages, s.err
}

func (s *projectConversationServiceStore) FindConversationMessageByClientID(_ context.Context, actorID, projectID, conversationID, clientID, instance string) (conversation.Message, bool, error) {
	s.args = []string{actorID, projectID, conversationID, clientID, instance}
	return s.receipt, s.found, s.err
}

type projectConversationTaskStub struct {
	principal identity.Principal
	projectID string
	chatID    string
	input     AcceptConversationMessageCommand
	view      ConversationTaskView
	page      PageRequest
}

func (s *projectConversationTaskStub) AcceptProjectMessage(_ context.Context, principal identity.Principal, projectID, chatID string, input AcceptConversationMessageCommand) (conversation.Message, bool, error) {
	s.principal, s.projectID, s.chatID, s.input = principal, projectID, chatID, input
	return conversation.Message{ID: "m1234567", ConversationID: chatID, ActorID: principal.UserID, Role: conversation.RoleUser, Content: input.Content}, true, nil
}

func (s *projectConversationTaskStub) ListConversationActiveTasks(ctx context.Context, principal identity.Principal, projectID, chatID string, page PageRequest) (TaskPage, error) {
	return s.ListConversationTasks(ctx, principal, projectID, chatID, ConversationTaskViewActive, page)
}

func (s *projectConversationTaskStub) ListConversationTasks(_ context.Context, principal identity.Principal, projectID, chatID string, view ConversationTaskView, page PageRequest) (TaskPage, error) {
	s.principal, s.projectID, s.chatID, s.view, s.page = principal, projectID, chatID, view, page
	return TaskPage{NextCursor: "next-task-page"}, nil
}

func newProjectConversationServiceFixture(t *testing.T) (*ProjectConversationService, *projectConversationServiceStore, *hostUsageProjectAccessStub, *projectConversationTaskStub) {
	t.Helper()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	store := &projectConversationServiceStore{now: now, read: conversation.Conversation{
		ID: projectConversationTestID, ProjectID: projectConversationTestProject, OwnerID: "u7654321", Title: "Planning", CreatedAt: now, UpdatedAt: now,
	}}
	access := &hostUsageProjectAccessStub{}
	tasks := &projectConversationTaskStub{}
	service, err := NewProjectConversationService(store, access, tasks)
	if err != nil {
		t.Fatal(err)
	}
	return service, store, access, tasks
}

func TestProjectConversationCreateUsesActorAndServiceInstance(t *testing.T) {
	ctx := context.Background()
	principal := taskTestPrincipal()
	service, store, access, _ := newProjectConversationServiceFixture(t)
	command := CreateProjectConversationCommand{Title: "  版本讨论  ", IdempotencyKey: "new-chat-123", ServiceInstanceID: projectConversationTestInstance}
	created, replayed, err := service.Create(ctx, principal, projectConversationTestProject, command)
	if err != nil || !replayed || !domain.ValidConversationID(created.ID) || created.Title != "版本讨论" || created.ProjectID != projectConversationTestProject {
		t.Fatalf("create = %+v, replayed=%t, err=%v", created, replayed, err)
	}
	if access.minimum != project.RoleMember || access.projectID != projectConversationTestProject || access.principal.UserID != principal.UserID ||
		!reflect.DeepEqual(store.args, []string{principal.UserID}) || store.created.OwnerID != principal.UserID || store.instance != projectConversationTestInstance ||
		store.record.OwnerID != principal.UserID || store.record.Key != command.IdempotencyKey || store.record.ResourceID != created.ID || len(store.record.RequestHash) != 32 {
		t.Fatalf("scoped create forwarded wrong identity: access=%+v, args=%v, conversation=%+v, record=%+v, instance=%q", access, store.args, store.created, store.record, store.instance)
	}

	command.ServiceInstanceID = ""
	_, replayed, err = service.Create(ctx, principal, projectConversationTestProject, command)
	if err != nil || replayed {
		t.Fatalf("unscoped create = replayed %t, err %v", replayed, err)
	}

	for _, tc := range []struct {
		name    string
		command CreateProjectConversationCommand
	}{
		{name: "title too long", command: CreateProjectConversationCommand{Title: strings.Repeat("界", 121), IdempotencyKey: "new-chat-123"}},
		{name: "bad idempotency key", command: CreateProjectConversationCommand{Title: "Review", IdempotencyKey: "not a key"}},
		{name: "invalid service instance", command: CreateProjectConversationCommand{Title: "Review", IdempotencyKey: "new-chat-123", ServiceInstanceID: "unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.args = nil
			if _, _, err := service.Create(ctx, principal, projectConversationTestProject, tc.command); domain.CodeOf(err) != domain.CodeInvalidArgument || store.args != nil {
				t.Fatalf("invalid create reached storage or returned wrong error: args=%v, err=%v", store.args, err)
			}
		})
	}
}

func TestProjectConversationPagesRejectInvalidStorageResults(t *testing.T) {
	ctx := context.Background()
	principal := taskTestPrincipal()
	service, store, access, _ := newProjectConversationServiceFixture(t)
	otherProject := store.read
	otherProject.ProjectID = "j7654321"
	for _, tc := range []struct {
		name string
		page ConversationPage
	}{
		{name: "nil items", page: ConversationPage{}},
		{name: "other project", page: ConversationPage{Items: []conversation.Conversation{otherProject}}},
		{name: "duplicate conversation", page: ConversationPage{Items: []conversation.Conversation{store.read, store.read}}},
		{name: "oversized cursor", page: ConversationPage{Items: []conversation.Conversation{}, NextCursor: strings.Repeat("x", 1025)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.conversations = tc.page
			if got, err := service.List(ctx, principal, projectConversationTestProject, PageRequest{}); domain.CodeOf(err) != domain.CodeInternal || len(got.Items) != 0 {
				t.Fatalf("invalid conversation page escaped: %+v, %v", got, err)
			}
		})
	}
	store.conversations = ConversationPage{Items: []conversation.Conversation{store.read}, NextCursor: "conversation-page-2"}
	if got, err := service.List(ctx, principal, projectConversationTestProject, PageRequest{Cursor: "page-1"}); err != nil || !reflect.DeepEqual(got, store.conversations) ||
		access.minimum != project.RoleViewer || !reflect.DeepEqual(store.args, []string{principal.UserID, projectConversationTestProject}) ||
		store.page != (PageRequest{Limit: defaultPageSize, Cursor: "page-1"}) {
		t.Fatalf("list = %+v, args=%v, page=%+v, role=%q, err=%v", got, store.args, store.page, access.minimum, err)
	}
	store.read = otherProject
	if _, err := service.Get(ctx, principal, projectConversationTestProject, projectConversationTestID); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("get accepted a conversation from another project: %v", err)
	}
}

func TestProjectConversationMessagesBindReceiptAndHistoryToCurrentScope(t *testing.T) {
	ctx := context.Background()
	principal := taskTestPrincipal()
	service, store, access, _ := newProjectConversationServiceFixture(t)
	first := conversation.Message{ID: "m1234567", ConversationID: projectConversationTestID, OwnerID: store.read.OwnerID,
		ActorID: principal.UserID, Role: conversation.RoleUser, CreatedAt: store.now}
	second := conversation.Message{ID: "m7654321", ConversationID: projectConversationTestID, OwnerID: store.read.OwnerID,
		ActorID: store.read.OwnerID, Role: conversation.RoleAssistant, CreatedAt: store.now.Add(time.Second)}
	store.messages = MessagePage{Items: []conversation.Message{second, first}, NextCursor: "older-page"}
	page, err := service.ListMessages(ctx, principal, projectConversationTestProject, projectConversationTestID, PageRequest{Limit: 2})
	if err != nil || page.NextCursor != "older-page" || !reflect.DeepEqual(page.Items, []conversation.Message{first, second}) ||
		access.minimum != project.RoleViewer || !reflect.DeepEqual(store.args, []string{principal.UserID, projectConversationTestProject, projectConversationTestID}) {
		t.Fatalf("history=%+v, args=%v, role=%q, err=%v", page, store.args, access.minimum, err)
	}
	other := second
	other.ConversationID = "c7654321"
	store.messages = MessagePage{Items: []conversation.Message{other, first}}
	if page, err := service.ListMessages(ctx, principal, projectConversationTestProject, projectConversationTestID, PageRequest{}); domain.CodeOf(err) != domain.CodeInternal || len(page.Items) != 0 {
		t.Fatalf("message from another conversation escaped through history: %+v, %v", page, err)
	}

	store.receipt, store.found = first, true
	receipt, err := service.FindMessageByClientID(ctx, principal, projectConversationTestProject, projectConversationTestID, "send-123456", projectConversationTestInstance)
	if err != nil || !reflect.DeepEqual(receipt.Items, []conversation.Message{first}) ||
		!reflect.DeepEqual(store.args, []string{principal.UserID, projectConversationTestProject, projectConversationTestID, "send-123456", projectConversationTestInstance}) {
		t.Fatalf("receipt=%+v, lookup=%v, err=%v", receipt, store.args, err)
	}
	store.found = false
	if receipt, err := service.FindMessageByClientID(ctx, principal, projectConversationTestProject, projectConversationTestID, "send-123456", projectConversationTestInstance); err != nil || receipt.Items == nil || len(receipt.Items) != 0 {
		t.Fatalf("missing receipt must return an empty page: %+v, %v", receipt, err)
	}
	access.err = domain.NewError(domain.CodeForbidden, "project read grant was revoked")
	store.args = nil
	if _, err := service.FindMessageByClientID(ctx, principal, projectConversationTestProject, projectConversationTestID, "send-123456", projectConversationTestInstance); domain.CodeOf(err) != domain.CodeForbidden || store.args != nil {
		t.Fatalf("revoked member reached storage or returned wrong error: args=%v, err=%v", store.args, err)
	}
}

func TestProjectConversationTaskRequestsKeepProjectScope(t *testing.T) {
	ctx := context.Background()
	principal := taskTestPrincipal()
	service, _, access, tasks := newProjectConversationServiceFixture(t)
	message, replayed, err := service.AcceptMessage(ctx, principal, projectConversationTestProject, projectConversationTestID,
		AcceptConversationMessageCommand{ProjectID: "j7654321", ClientMessageID: "send-123456", Content: "Review changes"})
	if err != nil || !replayed || message.ID != "m1234567" || access.minimum != project.RoleMember || tasks.input.ProjectID != projectConversationTestProject ||
		tasks.input.ClientMessageID != "send-123456" || tasks.principal.UserID != principal.UserID || tasks.projectID != projectConversationTestProject || tasks.chatID != projectConversationTestID {
		t.Fatalf("append outside expected scope: message=%+v replayed=%t role=%q call=%+v err=%v", message, replayed, access.minimum, tasks, err)
	}
	for _, view := range []ConversationTaskView{ConversationTaskViewActive, ConversationTaskViewRecent, ConversationTaskViewPanel} {
		page := PageRequest{Limit: 7, Cursor: "prior-tasks"}
		result, err := service.ListTasksWithView(ctx, principal, projectConversationTestProject, projectConversationTestID, view, page)
		if err != nil || result.NextCursor != "next-task-page" || tasks.view != view || tasks.page != page ||
			tasks.projectID != projectConversationTestProject || tasks.chatID != projectConversationTestID || tasks.principal.UserID != principal.UserID {
			t.Fatalf("list tasks view %q: result=%+v call=%+v err=%v", view, result, tasks, err)
		}
	}
}
