package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type privacyTaskEventsService struct {
	*taskServiceStub
	reason string
	event  task.Event
}

func (s *privacyTaskEventsService) ListEvents(_ context.Context, _ identity.Principal, taskID string, after int64, _ int32) (app.TaskEventPage, error) {
	page := app.TaskEventPage{Status: task.StatusCompleted, CurrentSequence: s.event.Sequence, ConversationDeliveryBlockedReason: s.reason}
	if taskID == s.event.TaskID && after < s.event.Sequence {
		page.Items = []task.Event{s.event}
	}
	return page, nil
}

func TestTaskEventStreamsRedactBlockedHistoryAndKeepCursors(t *testing.T) {
	for _, route := range []string{
		"/api/tasks/q1234567/events?after=1",
		"/api/tasks/events/stream?ids=q1234567&after=%7B%22q1234567%22%3A1%7D",
	} {
		for _, blocked := range []bool{false, true} {
			name := route + " unblocked"
			reason := ""
			if blocked {
				name, reason = route+" blocked", "privacy_context_blocked"
			}
			t.Run(name, func(t *testing.T) {
				service := &privacyTaskEventsService{taskServiceStub: &taskServiceStub{}, reason: reason,
					event: task.Event{TaskID: "q1234567", Sequence: 2, Type: "task.status",
						CreatedAt: time.Now().UTC(), Payload: []byte(`{"status":"running"}`)}}
				response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
				request := httptest.NewRequest(http.MethodGet, route, nil)
				ctx, cancel := context.WithCancel(request.Context())
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					taskAPIRouter(service, nil).ServeHTTP(response, request.WithContext(ctx))
				}()
				select {
				case <-done:
				case <-time.After(500 * time.Millisecond):
					cancel()
					<-done
					t.Fatal("terminal event stream did not close after advancing its cursor")
				}
				body := response.Body.String()
				if response.Code != http.StatusOK || !strings.Contains(body, "id: 2") || !strings.Contains(body, `"sequence":2`) {
					t.Fatalf("event cursor lost: code=%d body=%s", response.Code, body)
				}
				if blocked && (!strings.Contains(body, `"payload":{}`) || strings.Contains(body, `"status":"running"`)) {
					t.Fatalf("blocked event leaked payload: %s", body)
				}
				if !blocked && !strings.Contains(body, `"payload":{"status":"running"}`) {
					t.Fatalf("ordinary Task event changed: %s", body)
				}
				if string(service.event.Payload) != `{"status":"running"}` {
					t.Fatal("redaction mutated the service's event data")
				}
			})
		}
	}
}

type mixedPrivacyTaskEventsService struct{ *taskServiceStub }

func (*mixedPrivacyTaskEventsService) ListEvents(_ context.Context, _ identity.Principal, taskID string, after int64, _ int32) (app.TaskEventPage, error) {
	status, reason := task.StatusRunning, ""
	if taskID == "q1234567" {
		status, reason = task.StatusCompleted, "privacy_context_blocked"
	}
	page := app.TaskEventPage{Status: status, CurrentSequence: 1, ConversationDeliveryBlockedReason: reason}
	if after == 0 {
		page.Items = []task.Event{{TaskID: taskID, Sequence: 1, Type: "task.status", CreatedAt: time.Now().UTC(),
			Payload: []byte(`{"status":"running"}`)}}
	}
	return page, nil
}

func TestMultiplexedTaskEventsStayOpenWhileAnyTaskIsActive(t *testing.T) {
	service := &mixedPrivacyTaskEventsService{taskServiceStub: &taskServiceStub{}}
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/events/stream?ids=q1234567,q7654321", nil)
	ctx, cancel := context.WithCancel(request.Context())
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		taskAPIRouter(service, nil).ServeHTTP(response, request.WithContext(ctx))
	}()
	select {
	case <-done:
		cancel()
		t.Fatal("mixed Task stream closed while one Task was active")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	<-done
	body := response.Body.String()
	if response.Code != http.StatusOK || !strings.Contains(body, `"task_id":"q1234567"`) ||
		!strings.Contains(body, `"task_id":"q7654321"`) || !strings.Contains(body, `"payload":{}`) ||
		!strings.Contains(body, `"payload":{"status":"running"}`) {
		t.Fatalf("mixed Task stream did not preserve safe events: %s", body)
	}
}

func TestBlockedTaskEventsRemoveAllHistoricalPayloads(t *testing.T) {
	page := app.TaskEventPage{ConversationDeliveryBlockedReason: "privacy_context_blocked", Items: []task.Event{
		{Sequence: 1, Type: "task.step", Payload: []byte(`{"summary":"private step"}`)},
		{Sequence: 2, Type: "task.message", Payload: []byte(`{"message_id":"m1234567"}`)},
		{Sequence: 3, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	}}
	redacted := redactBlockedConversationTaskEvents(page)
	for index, event := range redacted.Items {
		if event.Sequence != page.Items[index].Sequence || event.Type != page.Items[index].Type || string(event.Payload) != `{}` {
			t.Fatalf("historical event was not safely redacted: %+v", event)
		}
	}
	if string(page.Items[0].Payload) != `{"summary":"private step"}` {
		t.Fatal("redaction changed the original stored event")
	}
}
