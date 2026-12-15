package api

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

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

type multiTerminalTaskEventsService struct {
	*taskServiceStub
	mu     sync.Mutex
	calls  map[string]int
	pages  map[string]app.TaskEventPage
	events map[string]task.Event
}

func newMultiTerminalTaskEventsService() *multiTerminalTaskEventsService {
	now := time.Now().UTC()
	return &multiTerminalTaskEventsService{
		taskServiceStub: &taskServiceStub{},
		calls:           make(map[string]int),
		pages: map[string]app.TaskEventPage{
			"q1234567": {Status: task.StatusCompleted, CurrentSequence: 2},
			"q7654321": {Status: task.StatusCancelled, CurrentSequence: 3},
		},
		events: map[string]task.Event{
			"q1234567": {TaskID: "q1234567", Sequence: 2, Type: "task.result", CreatedAt: now, Payload: []byte(`{"status":"completed"}`)},
			"q7654321": {TaskID: "q7654321", Sequence: 3, Type: "task.status", CreatedAt: now, Payload: []byte(`{"status":"cancelled"}`)},
		},
	}
}

func (s *multiTerminalTaskEventsService) ListEvents(_ context.Context, _ identity.Principal, taskID string, after int64, _ int32) (app.TaskEventPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[taskID]++
	page := s.pages[taskID]
	if event, ok := s.events[taskID]; ok && after < event.Sequence {
		page.Items = []task.Event{event}
	}
	return page, nil
}

func (s *multiTerminalTaskEventsService) callCount(taskID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[taskID]
}

func TestMultiplexedTaskEventsExitImmediatelyWhenAllTasksTerminalOnInitialBatch(t *testing.T) {
	service := newMultiTerminalTaskEventsService()
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	request := httptest.NewRequest(http.MethodGet,
		"/api/tasks/events/stream?ids=q1234567,q7654321&after=%7B%22q1234567%22%3A1%2C%22q7654321%22%3A2%7D", nil)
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
		t.Fatal("multiplexed terminal Task stream hung instead of terminating after initial flush")
	}
	body := response.Body.String()
	if response.Code != http.StatusOK ||
		!strings.Contains(body, `"task_id":"q1234567"`) || !strings.Contains(body, `"sequence":2`) ||
		!strings.Contains(body, `"status":"completed"`) ||
		!strings.Contains(body, `"task_id":"q7654321"`) || !strings.Contains(body, `"sequence":3`) ||
		!strings.Contains(body, `"status":"cancelled"`) ||
		strings.Contains(body, ": keep-alive") {
		t.Fatalf("multiplexed terminal stream output invalid: code=%d body=%s", response.Code, body)
	}
	if service.callCount("q1234567") != 1 || service.callCount("q7654321") != 1 {
		t.Fatalf("unexpected ListEvents polls on terminal tasks: q1=%d q2=%d",
			service.callCount("q1234567"), service.callCount("q7654321"))
	}
}

func TestMultiplexedTaskEventsConversationStreamStaysOpenWithoutPollingTerminalTasks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	changes := app.NewConversationChanges()
	service := newMultiTerminalTaskEventsService()
	handler := &api{deps: Deps{Conversations: &conversationServiceStub{}, ConversationChanges: changes}}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	router.GET("/api/tasks/events/stream", handler.streamTaskEventsMultiplex(service))
	server := httptest.NewServer(router)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), multiplexedTaskEventPollInterval+3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		server.URL+"/api/tasks/events/stream?ids=q1234567,q7654321&after=%7B%22q1234567%22%3A1%2C%22q7654321%22%3A2%7D&conversation_id=c1234567", nil)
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
				t.Fatalf("read SSE event: %v", readErr)
			}
			event.WriteString(line)
			if line == "\n" {
				return event.String()
			}
		}
	}
	initial := readEvent() + readEvent() + readEvent()
	if !strings.Contains(initial, `"task_id":"q1234567"`) || !strings.Contains(initial, `"task_id":"q7654321"`) ||
		!strings.Contains(initial, "event: conversation.changed\ndata: {}\n\n") {
		t.Fatalf("initial events missing terminal tasks or conversation hint: %q", initial)
	}
	changes.Notify("u1234567", "c1234567")
	if event := readEvent(); event != "event: conversation.changed\ndata: {}\n\n" {
		t.Fatalf("first live conversation update = %q", event)
	}
	// Wait past one full poll interval to confirm finished tasks are never polled again.
	time.Sleep(multiplexedTaskEventPollInterval + 200*time.Millisecond)
	changes.Notify("u1234567", "c1234567")
	if event := readEvent(); event != "event: conversation.changed\ndata: {}\n\n" {
		t.Fatalf("post-interval conversation update = %q", event)
	}
	if service.callCount("q1234567") != 1 || service.callCount("q7654321") != 1 {
		t.Fatalf("finished tasks were polled while waiting for conversation updates: q1=%d q2=%d",
			service.callCount("q1234567"), service.callCount("q7654321"))
	}
	cancel()
}
