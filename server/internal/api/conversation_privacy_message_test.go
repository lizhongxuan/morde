package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type privacyProjectConversationStub struct {
	*projectConversationRoutesStub
	messages app.MessagePage
	tasks    app.TaskPage
}

func (s *privacyProjectConversationStub) ListMessages(context.Context, identity.Principal, string, string, app.PageRequest) (app.MessagePage, error) {
	return s.messages, nil
}

func (s *privacyProjectConversationStub) ListTasksWithView(context.Context, identity.Principal, string, string,
	app.ConversationTaskView, app.PageRequest) (app.TaskPage, error) {
	return s.tasks, nil
}

func TestConversationMessageAndTaskEndpointsExposeBlockedPlaceholder(t *testing.T) {
	message := conversation.Message{ID: "m1234567", ConversationID: "c1234567", OwnerID: "u1234567", ActorID: "u1234567",
		Role: conversation.RoleAssistant, TaskID: "q1234567", Sequence: 1, CreatedAt: time.Now().UTC(),
		Content: "会话因隐私设置变化而中断，任务结果未投递到聊天。请新建空白会话并重新描述你的请求。"}
	current := apiTestTask()
	current.ConversationDeliveryBlockedReason = "privacy_context_blocked"
	current.Objective, current.DisplayTitle, current.Result = "private objective", "private title", "private result"
	page := app.MessagePage{Items: []conversation.Message{message}}
	taskPage := app.TaskPage{Items: []task.Task{current}}
	personal := taskAPIRouter(&taskServiceStub{conversationTasks: taskPage}, &conversationServiceStub{messagePage: page})
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
	project := projectConversationAPIRouter(&principal, &privacyProjectConversationStub{
		projectConversationRoutesStub: &projectConversationRoutesStub{}, messages: page, tasks: taskPage})
	tests := []struct {
		name  string
		path  string
		serve http.Handler
		want  string
	}{
		{"personal messages", "/api/conversations/c1234567/messages", personal, "隐私设置变化"},
		{"project messages", "/api/projects/j1234567/conversations/c1234567/messages", project, "隐私设置变化"},
		{"personal tasks", "/api/conversations/c1234567/tasks", personal, "privacy_context_blocked"},
		{"project tasks", "/api/projects/j1234567/conversations/c1234567/tasks", project, "privacy_context_blocked"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			test.serve.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(body, test.want) || strings.Contains(body, "private ") {
				t.Fatalf("privacy projection endpoint = %d %s", response.Code, body)
			}
		})
	}
}
