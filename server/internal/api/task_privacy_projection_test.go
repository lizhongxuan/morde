package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestBlockedTaskSummaryAndDetailWithholdPrivateContent(t *testing.T) {
	current := apiTestTask()
	current.Status = task.StatusRunning
	current.ConversationDeliveryBlockedReason = "privacy_context_blocked"
	current.Result = "private task result"
	current.Objective = "private task objective"
	current.DisplayTitle = "private task title"
	current.CurrentStep = "s1234567"
	revision := int64(1)
	current.CurrentRevision, current.DesiredRevision = &revision, &revision
	details := app.TaskDetails{Task: current, ConversationDeliveryBlockedReason: "privacy_context_blocked",
		Steps: []task.Step{{ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded,
			Title: "private step", Summary: "private step result", CreatedAt: time.Now().UTC()}},
		Outcome:                &app.TaskOutcome{TaskRevision: revision, Kind: app.TaskOutcomeKindFinal, MessageID: "m1234567"},
		ResultMessagePublished: true}
	view, err := toTaskResponse(details)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	body := string(encoded)
	if view.Status != task.StatusRunning || view.ConversationDeliveryBlockedReason == nil ||
		*view.ConversationDeliveryBlockedReason != "privacy_context_blocked" || view.Result != nil || view.Outcome != nil ||
		view.AssistantMessage != nil || view.PendingRequest != nil || len(view.Steps) != 0 || len(view.Artifacts) != 0 ||
		strings.Contains(body, "private") || !strings.Contains(body, `"conversation_delivery_blocked_reason":"privacy_context_blocked"`) {
		t.Fatalf("blocked Task leaked or changed its status: %s", body)
	}
	service := &taskServiceStub{getDetails: &details, listPage: app.TaskPage{Items: []task.Task{current}}}
	router := taskAPIRouter(service, nil)
	for _, path := range []string{"/api/tasks", "/api/tasks/" + current.ID} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"conversation_delivery_blocked_reason":"privacy_context_blocked"`) ||
			strings.Contains(response.Body.String(), "private") {
			t.Fatalf("blocked Task endpoint %s exposed content or missed status: %d %s", path, response.Code, response.Body.String())
		}
	}
}

func TestUnblockedTaskProjectionPreservesResult(t *testing.T) {
	current := apiTestTask()
	current.Result = "available task result"
	view, err := toTaskResponse(app.TaskDetails{Task: current})
	if err != nil || view.Result == nil || *view.Result != current.Result || view.ConversationDeliveryBlockedReason != nil {
		t.Fatalf("unblocked Task projection changed: %#v %v", view, err)
	}
}
