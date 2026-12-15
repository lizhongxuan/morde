package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type taskServiceStub struct {
	submitCommand                app.SubmitTaskCommand
	submitCalls                  int
	submitReplayed               bool
	acceptedConversationID       string
	acceptCommand                app.AcceptConversationMessageCommand
	acceptCalls                  int
	acceptReplayed               bool
	listRequest                  app.TaskListRequest
	listCalls                    int
	listPage                     app.TaskPage
	conversationTasks            app.TaskPage
	conversationTaskID           string
	conversationTaskView         app.ConversationTaskView
	conversationTaskCalls        int
	approvalConversationID       string
	approvalPage                 app.TaskApprovalPage
	approvalCalls                int
	getID                        string
	getPrincipal                 identity.Principal
	getDetails                   *app.TaskDetails
	stepDetail                   app.TaskStepDetail
	stepDetailCalls              int
	stepDetailTaskID             string
	stepDetailStepID             string
	outputCapturePage            app.TaskStepOutputCapturePage
	outputCaptureCalls           int
	outputCaptureTaskID          string
	outputCaptureStepID          string
	outputCaptureStream          string
	outputCaptureOffset          int
	outputCapturePrincipal       identity.Principal
	stepRetryResult              app.TaskStepRetryResult
	stepRetryCalls               int
	stepRetryTaskID              string
	stepRetryStepID              string
	stepRetryRevision            int64
	stepRetryAttempt             int64
	stepRetryIdempotency         string
	modelRecoveryTaskID          string
	modelRecoveryRevision        int64
	modelRecoveryEventSequence   int64
	modelRecoveryIdempotency     string
	modelRecoveryCalls           int
	modelRecoveryDetails         app.TaskDetails
	actionTaskID                 string
	action                       task.Action
	actionExpected               task.Status
	actionRevisionFence          *app.TaskActionRevisionFence
	actionKey                    string
	actionCalls                  int
	priorityCalls                int
	priorityTaskID               string
	priorityValue                task.QueuePriority
	priorityEventSequence        int64
	priorityKey                  string
	retryTaskID                  string
	retryItemID                  string
	retryKey                     string
	retryCalls                   int
	retryEligibilityCalls        int
	retryEligibilityProject      string
	retryEligibilityConversation string
	retryEligibilityMessage      string
	retryEligibilityInstance     string
	retryEligibilityPrincipal    identity.Principal
	retryEligibilityResult       app.ConversationMessageRetryEligibility
	responseTaskID               string
	responseID                   string
	responseVersion              int64
	responseDecision             task.PendingDecision
	responseKey                  string
	responseCalls                int
	clarificationTaskID          string
	clarificationID              string
	clarificationVersion         int64
	clarificationAnswer          string
	clarificationFileIntent      task.FileDeliveryIntent
	clarificationKey             string
	clarificationCalls           int
	structuredClarificationTask  string
	structuredClarificationID    string
	structuredClarificationVer   int64
	structuredClarification      []task.ClarificationAnswer
	structuredClarificationKey   string
	structuredClarificationCalls int
	events                       []task.Event
	eventPrincipal               identity.Principal
	eventStatus                  task.Status
	eventCurrentSequence         int64
	eventCalls                   int
	eventAfter                   int64
	eventErrorAfterCall          int
	eventPages                   []app.TaskEventPage
	revokeTaskID                 string
	revokeConnectorID            string
	revokeVersion                int64
	revokeCalls                  int
	err                          error
}

type conversationRecoveryTaskServiceStub struct {
	*taskServiceStub
	activePage     app.TaskPage
	resumeEvents   map[string]task.Event
	resumedTaskIDs []string
	resumeAfter    []int64
}

func (s *conversationRecoveryTaskServiceStub) ListConversationActiveTasks(_ context.Context, _ identity.Principal, _, id string, _ app.PageRequest) (app.TaskPage, error) {
	s.conversationTaskID = id
	return s.activePage, nil
}

func (s *conversationRecoveryTaskServiceStub) ListConversationTasks(_ context.Context, _ identity.Principal, _, id string, _ app.ConversationTaskView, _ app.PageRequest) (app.TaskPage, error) {
	s.conversationTaskID = id
	return s.activePage, nil
}

func (s *conversationRecoveryTaskServiceStub) ListEvents(_ context.Context, _ identity.Principal, taskID string, after int64, _ int32) (app.TaskEventPage, error) {
	s.resumedTaskIDs = append(s.resumedTaskIDs, taskID)
	s.resumeAfter = append(s.resumeAfter, after)
	event, ok := s.resumeEvents[taskID]
	if !ok {
		return app.TaskEventPage{}, domain.NewError(domain.CodeNotFound, "task not found")
	}
	page := app.TaskEventPage{Status: task.StatusQueued, CurrentSequence: event.Sequence}
	if event.Sequence > after {
		page.Items = []task.Event{event}
	}
	return page, nil
}

type observationTicketTaskServiceStub struct {
	*taskServiceStub
	principal identity.Principal
	taskID    string
	calls     int
	value     app.TaskWorkbenchObservationTicket
}

func (s *observationTicketTaskServiceStub) IssueWorkbenchObservationTicket(_ context.Context, principal identity.Principal, taskID string) (app.TaskWorkbenchObservationTicket, error) {
	s.calls++
	s.principal, s.taskID = principal, taskID
	return s.value, s.err
}

func (s *taskServiceStub) Submit(_ context.Context, _ identity.Principal, command app.SubmitTaskCommand) (app.TaskSubmissionResult, error) {
	s.submitCalls++
	s.submitCommand = command
	value := apiTestTask()
	value.HostID, value.ExecutionLocation, value.ApplicationID = command.HostID, "server", command.ApplicationID
	value.WorkspaceID, value.InputRevision = command.WorkspaceID, command.InputRevision
	value.WorkspaceCheckpointRevision = command.InputRevision
	if command.ModelID != "" {
		value.ModelID = command.ModelID
	}
	if command.Objective != "" {
		value.Objective = command.Objective
	}
	if command.ClientMessageID == "" {
		return app.TaskSubmissionResult{Task: value}, s.err
	}
	message := conversation.Message{
		ID: "m1234567", ConversationID: value.ConversationID, Role: conversation.RoleUser,
		Content: command.Objective, TaskID: value.ID, ClientMessageID: command.ClientMessageID,
		AttachmentIDs: append([]string(nil), command.AttachmentIDs...), Sequence: 1,
		DeliveryStatus: conversation.DeliveryApplied, CreatedAt: value.CreatedAt,
	}
	return app.TaskSubmissionResult{Task: value, Message: message, Replayed: s.submitReplayed}, s.err
}

func (s *taskServiceStub) AcceptConversationMessage(_ context.Context, _ identity.Principal, id string, command app.AcceptConversationMessageCommand) (conversation.Message, bool, error) {
	s.acceptCalls++
	s.acceptCommand, s.acceptedConversationID = command, id
	return conversation.Message{ID: "m1234567", ConversationID: id, Sequence: 1, Role: conversation.RoleUser,
		Content: command.Content, ClientMessageID: command.ClientMessageID, RoutingStatus: conversation.RoutingPending,
		DeliveryStatus: conversation.DeliveryPending, CreatedAt: time.Now().UTC()}, s.acceptReplayed, s.err
}

func (s *taskServiceStub) InitializeConversationMessageUpload(_ context.Context, _ identity.Principal, _ string, command app.InitializeConversationMessageUploadCommand) (app.ConversationMessageUpload, error) {
	return app.ConversationMessageUpload{ClientMessageID: command.ClientMessageID, State: "uploading", TotalBytes: command.TotalBytes, TotalChunks: command.TotalChunks}, s.err
}

func (s *taskServiceStub) PutConversationMessageChunk(_ context.Context, _ identity.Principal, _, _, _, _ string, _ int, _ []byte, _ string) error {
	return s.err
}

func (s *taskServiceStub) GetConversationMessageUpload(_ context.Context, _ identity.Principal, _, _, clientID, _ string) (app.ConversationMessageUpload, error) {
	return app.ConversationMessageUpload{ClientMessageID: clientID, State: "uploading"}, s.err
}

func (s *taskServiceStub) CommitConversationMessageUpload(_ context.Context, _ identity.Principal, _, conversationID, clientID, _, _ string) (conversation.Message, error) {
	return conversation.Message{ID: "m1234567", ConversationID: conversationID, Sequence: 1, Role: conversation.RoleUser,
		Content: "uploaded", ClientMessageID: clientID, RoutingStatus: conversation.RoutingPending,
		DeliveryStatus: conversation.DeliveryPending, CreatedAt: time.Now().UTC()}, s.err
}

func (s *taskServiceStub) AssociateConversationMessageAttachment(context.Context, identity.Principal, string, string, string, string, string) error {
	return s.err
}

func (s *taskServiceStub) RetryConversationMessageProcessing(context.Context, identity.Principal, string, string, string, string, string) error {
	return s.err
}

func (s *taskServiceStub) GetConversationMessageRetryEligibility(_ context.Context, principal identity.Principal, projectID, conversationID, messageID, instanceID string) (app.ConversationMessageRetryEligibility, error) {
	s.retryEligibilityCalls++
	s.retryEligibilityPrincipal = principal
	s.retryEligibilityProject, s.retryEligibilityConversation = projectID, conversationID
	s.retryEligibilityMessage, s.retryEligibilityInstance = messageID, instanceID
	if s.retryEligibilityResult.Reason == "" {
		s.retryEligibilityResult = app.ConversationMessageRetryEligibility{Eligible: false, Reason: app.ConversationMessageRetryReasonNotFailed}
	}
	return s.retryEligibilityResult, s.err
}

func (s *taskServiceStub) List(_ context.Context, _ identity.Principal, request app.TaskListRequest) (app.TaskPage, error) {
	s.listCalls++
	s.listRequest = request
	return s.listPage, s.err
}

func (s *taskServiceStub) ListConversationActiveTasks(_ context.Context, _ identity.Principal, _ string, id string, _ app.PageRequest) (app.TaskPage, error) {
	s.conversationTaskID = id
	return s.conversationTasks, s.err
}

func (s *taskServiceStub) ListConversationTasks(_ context.Context, _ identity.Principal, _ string, id string, view app.ConversationTaskView, _ app.PageRequest) (app.TaskPage, error) {
	s.conversationTaskCalls++
	s.conversationTaskID = id
	s.conversationTaskView = view
	return s.conversationTasks, s.err
}

func (s *taskServiceStub) ListTaskApprovals(_ context.Context, _ identity.Principal, conversationID string, _ app.PageRequest) (app.TaskApprovalPage, error) {
	s.approvalCalls++
	s.approvalConversationID = conversationID
	return s.approvalPage, s.err
}

func (s *taskServiceStub) Get(_ context.Context, principal identity.Principal, id string) (app.TaskDetails, error) {
	s.getID = id
	s.getPrincipal = principal
	if s.getDetails != nil {
		return *s.getDetails, s.err
	}
	return app.TaskDetails{Task: apiTestTask()}, s.err
}

func (s *taskServiceStub) GetStepDetail(_ context.Context, _ identity.Principal, taskID, stepID string) (app.TaskStepDetail, error) {
	s.stepDetailCalls++
	s.stepDetailTaskID, s.stepDetailStepID = taskID, stepID
	return s.stepDetail, s.err
}

func (s *taskServiceStub) GetStepOutputCapturePage(_ context.Context, principal identity.Principal, taskID, stepID, stream string, offset int) (app.TaskStepOutputCapturePage, error) {
	s.outputCaptureCalls++
	s.outputCaptureTaskID, s.outputCaptureStepID, s.outputCaptureStream, s.outputCaptureOffset = taskID, stepID, stream, offset
	s.outputCapturePrincipal = principal
	return s.outputCapturePage, s.err
}

func (s *taskServiceStub) RetryStep(_ context.Context, _ identity.Principal, taskID, stepID string, revision, attempt int64,
	idempotencyKey string) (app.TaskStepRetryResult, error) {
	s.stepRetryCalls++
	s.stepRetryTaskID, s.stepRetryStepID = taskID, stepID
	s.stepRetryRevision, s.stepRetryAttempt = revision, attempt
	s.stepRetryIdempotency = idempotencyKey
	return s.stepRetryResult, s.err
}

func (s *taskServiceStub) RetryTaskModelRecovery(_ context.Context, _ identity.Principal, taskID string,
	revision, eventSequence int64, idempotencyKey string) (app.TaskDetails, error) {
	s.modelRecoveryCalls++
	s.modelRecoveryTaskID, s.modelRecoveryRevision, s.modelRecoveryEventSequence = taskID, revision, eventSequence
	s.modelRecoveryIdempotency = idempotencyKey
	return s.modelRecoveryDetails, s.err
}

func (s *taskServiceStub) RequestAction(ctx context.Context, principal identity.Principal, taskID string, action task.Action, expected task.Status, key string) (app.TaskActionResult, error) {
	return s.RequestActionWithRevisionFence(ctx, principal, taskID, action, expected, nil, key)
}

func (s *taskServiceStub) RequestActionWithRevisionFence(_ context.Context, _ identity.Principal, taskID string, action task.Action, expected task.Status, revisionFence *app.TaskActionRevisionFence, key string) (app.TaskActionResult, error) {
	s.actionCalls++
	s.actionTaskID, s.action, s.actionExpected, s.actionRevisionFence, s.actionKey = taskID, action, expected, revisionFence, key
	return app.TaskActionResult{Task: apiTestTask(), Action: action, UnsettledOperationIDs: []string{"o1234567"}}, s.err
}

func (s *taskServiceStub) SetPriority(_ context.Context, _ identity.Principal, taskID string, priority task.QueuePriority, expectedEventSequence int64, key string) (task.Task, error) {
	s.priorityCalls++
	s.priorityTaskID, s.priorityValue, s.priorityEventSequence, s.priorityKey = taskID, priority, expectedEventSequence, key
	value := apiTestTask()
	value.QueuePriority, value.EventSequence = priority, expectedEventSequence+1
	return value, s.err
}

func (s *taskServiceStub) RetryBatchItem(_ context.Context, _ identity.Principal, taskID, batchItemID, idempotencyKey string) error {
	s.retryCalls++
	s.retryTaskID, s.retryItemID, s.retryKey = taskID, batchItemID, idempotencyKey
	return s.err
}

func (s *taskServiceStub) RespondToPendingRequest(_ context.Context, _ identity.Principal, taskID, pendingID string, version int64, decision task.PendingDecision, idempotencyKey string) error {
	s.responseCalls++
	s.responseTaskID, s.responseID, s.responseVersion, s.responseDecision, s.responseKey = taskID, pendingID, version, decision, idempotencyKey
	return s.err
}

func (s *taskServiceStub) AnswerClarificationRequest(_ context.Context, _ identity.Principal, taskID, clarificationID string, version int64,
	answer string, fileIntent task.FileDeliveryIntent, idempotencyKey string) error {
	s.clarificationCalls++
	s.clarificationTaskID, s.clarificationID, s.clarificationVersion = taskID, clarificationID, version
	s.clarificationAnswer, s.clarificationFileIntent, s.clarificationKey = answer, fileIntent, idempotencyKey
	return s.err
}

func (s *taskServiceStub) AnswerStructuredClarificationRequest(_ context.Context, _ identity.Principal, taskID, clarificationID string,
	version int64, answers []task.ClarificationAnswer, idempotencyKey string) error {
	s.structuredClarificationCalls++
	s.structuredClarificationTask, s.structuredClarificationID = taskID, clarificationID
	s.structuredClarificationVer, s.structuredClarificationKey = version, idempotencyKey
	s.structuredClarification = answers
	return s.err
}

func (s *taskServiceStub) ListEvents(_ context.Context, principal identity.Principal, _ string, after int64, _ int32) (app.TaskEventPage, error) {
	s.eventCalls++
	s.eventPrincipal = principal
	s.eventAfter = after
	if len(s.eventPages) > 0 {
		index := s.eventCalls - 1
		if index >= len(s.eventPages) {
			index = len(s.eventPages) - 1
		}
		return s.eventPages[index], s.err
	}
	status := s.eventStatus
	if status == "" {
		status = task.StatusQueued
	}
	current := s.eventCurrentSequence
	if current == 0 && len(s.events) > 0 {
		current = s.events[len(s.events)-1].Sequence
	}
	err := s.err
	if s.eventErrorAfterCall > 0 && s.eventCalls < s.eventErrorAfterCall {
		err = nil
	}
	return app.TaskEventPage{HostID: "h1234567", Status: status, CurrentSequence: current, Items: s.events}, err
}

func (s *taskServiceStub) RevokeMCPConnectorGrant(_ context.Context, _ identity.Principal, taskID, connectorID string, expectedVersion int64) (app.TaskMCPConnectorGrant, error) {
	s.revokeCalls++
	s.revokeTaskID, s.revokeConnectorID, s.revokeVersion = taskID, connectorID, expectedVersion
	return app.TaskMCPConnectorGrant{}, s.err
}

func TestTaskSubmitHandlerPassesRequestAndReturnsStableShape(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"host_id":"h1234567","workspace_id":"w1234567","input_revision":7,"mcp_connector_ids":["kbbbbbbb","kaaaaaaa"],"application_id":"wechat","model_id":"model-a","objective":"summarize files","file_delivery_intent":"none","batch_items":[{"key":"row-a","input":"save this result","file_delivery_intent":"required"},{"key":"row-b","input":"explain this result","file_delivery_intent":"none"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "retry-key-007")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || service.submitCalls != 1 || service.submitCommand.IdempotencyKey != "retry-key-007" || service.submitCommand.HostID != "h1234567" ||
		service.submitCommand.WorkspaceID != "w1234567" || service.submitCommand.InputRevision == nil || *service.submitCommand.InputRevision != 7 ||
		service.submitCommand.ApplicationID != "wechat" || service.submitCommand.ModelID != "model-a" || len(service.submitCommand.MCPConnectorIDs) != 2 ||
		service.submitCommand.MCPConnectorIDs[0] != "kbbbbbbb" || service.submitCommand.MCPConnectorIDs[1] != "kaaaaaaa" ||
		service.submitCommand.FileDeliveryIntent != task.FileDeliveryNone || len(service.submitCommand.BatchItems) != 2 ||
		service.submitCommand.BatchItems[0].FileDeliveryIntent != task.FileDeliveryRequired ||
		service.submitCommand.BatchItems[1].FileDeliveryIntent != task.FileDeliveryNone {
		t.Fatalf("status=%d calls=%d command=%#v body=%s", response.Code, service.submitCalls, service.submitCommand, response.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if string(body["application_id"]) != `"wechat"` {
		t.Fatalf("application_id = %s, want wechat", body["application_id"])
	}
	if string(body["workspace_id"]) != `"w1234567"` || string(body["input_revision"]) != `7` {
		t.Fatalf("workspace input snapshot = %s/%s", body["workspace_id"], body["input_revision"])
	}
	if string(body["workspace_checkpoint_revision"]) != `7` {
		t.Fatalf("workspace checkpoint = %s, want 7", body["workspace_checkpoint_revision"])
	}
	for _, field := range []string{"steps", "batch_items", "artifacts"} {
		if string(body[field]) != "[]" {
			t.Errorf("%s = %s, want []", field, body[field])
		}
	}
}

func TestTaskSubmitRejectsUnknownFieldsBeforeCallingService(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"host_id":"h1234567","model_id":"model-a","objective":"summarize","unexpected":true}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "retry-key-008")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || service.submitCalls != 0 {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, service.submitCalls, response.Body.String())
	}
}

func TestTaskSubmitRejectsInvalidFileDeliveryIntentsBeforeCallingService(t *testing.T) {
	for _, body := range []string{
		`{"model_id":"model-a","objective":"summarize","file_delivery_intent":"maybe"}`,
		`{"model_id":"model-a","objective":"summarize","file_delivery_intent":null}`,
		`{"model_id":"model-a","objective":"summarize","batch_items":[{"key":"row-a","input":"save","file_delivery_intent":"maybe"}]}`,
		`{"model_id":"model-a","objective":"summarize","batch_items":[{"key":"row-a","input":"save","file_delivery_intent":null}]}`,
	} {
		service := &taskServiceStub{}
		engine := taskAPIRouter(service, nil)
		request := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "retry-key-invalid-intent")
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || service.submitCalls != 0 {
			t.Errorf("body=%s status=%d submit_calls=%d", body, response.Code, service.submitCalls)
		}
	}
}

func TestStandaloneTaskSubmitRejectsAttachmentIDs(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"model_id":"model-a","objective":"summarize","attachment_ids":["pa_0123456789abcdef0123456789abcdef"]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "standalone-attachment-01")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || service.submitCalls != 0 {
		t.Fatalf("status=%d submit=%d body=%s; want rejection before Task service", response.Code, service.submitCalls, response.Body.String())
	}
}

func TestCloudTaskResponseDoesNotRequireAHost(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"model_id":"model-a","objective":"continue in the cloud"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "cloud-task-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusAccepted || service.submitCommand.HostID != "" || string(body["execution_location"]) != `"server"` || body["host_id"] != nil {
		t.Fatalf("cloud task response = %d %s; command=%#v", response.Code, response.Body, service.submitCommand)
	}
}

func TestTaskActionRetriesOneBatchItem(t *testing.T) {
	service := &taskServiceStub{}
	registry := prometheus.NewRegistry()
	engine := taskAPIRouterWithMetrics(service, nil, registry)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/actions", strings.NewReader(`{"action":"retry_batch_item","batch_item_id":"b1234567"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "retry-key-101")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || service.retryCalls != 1 || service.retryTaskID != "q1234567" || service.retryItemID != "b1234567" || service.retryKey != "retry-key-101" {
		t.Fatalf("status=%d calls=%d task=%s item=%s key=%s body=%s", response.Code, service.retryCalls, service.retryTaskID, service.retryItemID, service.retryKey, response.Body.String())
	}
	if got := testWorkflowMetric(t, registry, "cloudhost_task_retries_total", "kind", "batch_item", "result", "accepted").GetCounter().GetValue(); got != 1 {
		t.Fatalf("accepted batch retry metric = %v, want 1", got)
	}
}

func TestTaskActionRespondsToExactPendingRequest(t *testing.T) {
	createdAt := time.Now().UTC().Add(-30 * time.Second)
	service := &taskServiceStub{getDetails: &app.TaskDetails{PendingRequest: &task.PendingRequest{
		ID: "r1234567", Version: 2, Status: task.PendingRequestPending, CreatedAt: createdAt,
	}}}
	registry := prometheus.NewRegistry()
	engine := taskAPIRouterWithMetrics(service, nil, registry)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/approvals/r1234567/responses", strings.NewReader(`{"version":2,"decision":"approve"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "approval-key-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || service.responseCalls != 1 || service.responseTaskID != "q1234567" ||
		service.responseID != "r1234567" || service.responseVersion != 2 || service.responseDecision != task.PendingDecisionApprove || service.responseKey != "approval-key-001" {
		t.Fatalf("status=%d calls=%d task=%s pending=%s version=%d decision=%s key=%s body=%s", response.Code, service.responseCalls,
			service.responseTaskID, service.responseID, service.responseVersion, service.responseDecision, service.responseKey, response.Body.String())
	}
	metric := testWorkflowMetric(t, registry, "cloudhost_task_approval_wait_seconds", "decision", "approve")
	if metric.GetHistogram().GetSampleCount() != 1 || metric.GetHistogram().GetSampleSum() < 29 {
		t.Fatalf("approval wait metric = %#v, want one sample of about 30s", metric.GetHistogram())
	}
}

func TestTaskActionAnswersExactClarification(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/inputs", strings.NewReader(`{"clarification_id":"r1234567","clarification_version":2,"answer":"Use staging","file_delivery_intent":"required"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "clarify-key-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body taskActionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusAccepted || service.clarificationCalls != 1 || service.clarificationTaskID != "q1234567" ||
		service.clarificationID != "r1234567" || service.clarificationVersion != 2 || service.clarificationAnswer != "Use staging" ||
		service.clarificationFileIntent != task.FileDeliveryRequired ||
		service.clarificationKey != "clarify-key-001" || body.TaskID != "q1234567" || body.Action != "answer_clarification" || body.Status != task.StatusQueued {
		t.Fatalf("status=%d calls=%d request=%#v response=%#v body=%s", response.Code, service.clarificationCalls, service, body, response.Body.String())
	}
}

func TestTaskStructuredClarificationUsesVersionedResponseContract(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost,
		"/api/v2/tasks/q1234567/clarifications/r1234567/responses",
		strings.NewReader(`{"version":3,"answers":[{"question_id":"environment","option_ids":["staging"],"text":"","skipped":false},{"question_id":"notes","option_ids":[],"text":"skip this","skipped":false}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "structured-clarify-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body taskActionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusAccepted || service.structuredClarificationCalls != 1 ||
		service.structuredClarificationTask != "q1234567" || service.structuredClarificationID != "r1234567" ||
		service.structuredClarificationVer != 3 || service.structuredClarificationKey != "structured-clarify-001" ||
		len(service.structuredClarification) != 2 || service.structuredClarification[0].QuestionID != "environment" ||
		len(service.structuredClarification[0].OptionIDs) != 1 || service.structuredClarification[0].OptionIDs[0] != "staging" ||
		service.structuredClarification[1].Text != "skip this" || body.Action != "answer_clarification" || body.Status != task.StatusQueued {
		t.Fatalf("status=%d calls=%d service=%#v response=%#v body=%s", response.Code, service.structuredClarificationCalls, service, body, response.Body.String())
	}
}

func TestTaskStructuredClarificationRejectsMissingAnswersBeforeService(t *testing.T) {
	for _, body := range []string{
		`{"version":1,"answers":[]}`,
		`{"version":0,"answers":[{"question_id":"environment"}]}`,
		`{"version":1,"answers":[{"question_id":"environment","text":"bad\u0000text"}]}`,
		`{"version":1,"answers":[{"question_id":"environment","unexpected":true}]}`,
	} {
		service := &taskServiceStub{}
		engine := taskAPIRouter(service, nil)
		request := httptest.NewRequest(http.MethodPost,
			"/api/v2/tasks/q1234567/clarifications/r1234567/responses", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "structured-clarify-invalid")
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || service.structuredClarificationCalls != 0 {
			t.Errorf("body=%s status=%d structured_clarification_calls=%d", body, response.Code, service.structuredClarificationCalls)
		}
	}
}

func TestTaskInputRejectsInvalidFileDeliveryIntentBeforeCallingService(t *testing.T) {
	for _, body := range []string{
		`{"clarification_id":"r1234567","clarification_version":1,"answer":"answer","file_delivery_intent":"unclear"}`,
		`{"clarification_id":"r1234567","clarification_version":1,"answer":"answer","file_delivery_intent":"maybe"}`,
		`{"clarification_id":"r1234567","clarification_version":1,"answer":"answer","file_delivery_intent":null}`,
	} {
		service := &taskServiceStub{}
		engine := taskAPIRouter(service, nil)
		request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/inputs", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "clarify-invalid-intent")
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || service.clarificationCalls != 0 {
			t.Errorf("body=%s status=%d clarification_calls=%d", body, response.Code, service.clarificationCalls)
		}
	}
}

func TestTaskActionRequestsPauseWithExpectedStatusAndReturnsUnsettledOperations(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/actions", strings.NewReader(`{"action":"pause","expected_status":"queued"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "pause-key-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body taskActionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusAccepted || service.actionCalls != 1 || service.actionTaskID != "q1234567" ||
		service.action != task.ActionPause || service.actionExpected != task.StatusQueued || service.actionKey != "pause-key-001" ||
		body.TaskID != "q1234567" || body.Action != string(task.ActionPause) || len(body.UnsettledOperationIDs) != 1 || body.UnsettledOperationIDs[0] != "o1234567" {
		t.Fatalf("status=%d calls=%d request=%#v response=%#v body=%s", response.Code, service.actionCalls, service, body, response.Body.String())
	}
}

func TestTaskActionRequestsRevisionFencedPause(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/actions", strings.NewReader(`{"action":"pause","expected_status":"queued","expected_current_revision":3,"expected_desired_revision":4}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "pause-revision-key-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || service.actionCalls != 1 || service.actionRevisionFence == nil ||
		service.actionRevisionFence.CurrentRevision != 3 || service.actionRevisionFence.DesiredRevision != 4 {
		t.Fatalf("status=%d calls=%d fence=%#v body=%s", response.Code, service.actionCalls, service.actionRevisionFence, response.Body.String())
	}
}

func TestTaskActionSetsQueuePriorityWithEventFence(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/actions", strings.NewReader(`{"action":"set_priority","queue_priority":"pinned","expected_event_sequence":4}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "priority-key-001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var body taskActionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusAccepted || service.priorityCalls != 1 || service.priorityTaskID != "q1234567" ||
		service.priorityValue != task.QueuePriorityPinned || service.priorityEventSequence != 4 || service.priorityKey != "priority-key-001" ||
		body.TaskID != "q1234567" || body.Action != "set_priority" || body.Status != task.StatusQueued ||
		body.QueuePriority != task.QueuePriorityPinned || body.EventSequence == nil || *body.EventSequence != 5 {
		t.Fatalf("status=%d calls=%d priority=%#v response=%#v body=%s", response.Code, service.priorityCalls, service, body, response.Body.String())
	}
}

func TestTaskActionRejectsUnsupportedOrExtendedRequests(t *testing.T) {
	for _, body := range []string{
		`{"action":"cancel","batch_item_id":"b1234567"}`,
		`{"action":"pause"}`,
		`{"action":"resume","expected_status":"running"}`,
		`{"action":"cancel","expected_status":"completed"}`,
		`{"action":"pause","expected_status":"running","batch_item_id":"b1234567"}`,
		`{"action":"pause","expected_status":"queued","expected_current_revision":3}`,
		`{"action":"cancel","expected_status":"running","expected_desired_revision":4}`,
		`{"action":"pause","expected_status":"queued","expected_current_revision":null}`,
		`{"action":"resume","expected_status":"paused","expected_current_revision":-1,"expected_desired_revision":4}`,
		`{"action":"retry_batch_item","batch_item_id":"b1234567","expected_current_revision":3,"expected_desired_revision":4}`,
		`{"action":"retry_batch_item","batch_item_id":"b1234567","force":true}`,
		`{"action":"retry_batch_item"}`,
		`{"action":"set_priority","queue_priority":"urgent","expected_event_sequence":4}`,
		`{"action":"set_priority","queue_priority":"pinned"}`,
		`{"action":"set_priority","queue_priority":"normal","expected_event_sequence":-1}`,
		`{"action":"set_priority","queue_priority":"background","expected_event_sequence":4,"expected_status":"queued"}`,
		`{"action":"respond","pending_id":"r1234567","pending_version":1,"decision":"maybe"}`,
		`{"action":"respond","pending_id":"bad","pending_version":1,"decision":"approve"}`,
		`{"action":"respond","pending_id":"r1234567","pending_version":0,"decision":"approve"}`,
		`{"action":"respond","batch_item_id":"b1234567","pending_id":"r1234567","pending_version":1,"decision":"approve"}`,
		`{"action":"answer_clarification","clarification_id":"r1234567","clarification_version":1,"answer":"ok","pending_id":"r7654321"}`,
		`{"action":"answer_clarification","clarification_id":"r1234567","clarification_version":0,"answer":"ok"}`,
		`{"action":"answer_clarification","clarification_id":"r1234567","clarification_version":1,"answer":"  "}`,
		`{"action":"answer_clarification","clarification_id":"r1234567","clarification_version":1,"answer":"a\u0000b"}`,
	} {
		service := &taskServiceStub{}
		engine := taskAPIRouter(service, nil)
		request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/actions", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "retry-key-102")
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || service.actionCalls != 0 || service.retryCalls != 0 || service.responseCalls != 0 || service.clarificationCalls != 0 {
			t.Errorf("body=%s status=%d action_calls=%d retry_calls=%d response_calls=%d clarification_calls=%d", body, response.Code, service.actionCalls, service.retryCalls, service.responseCalls, service.clarificationCalls)
		}
	}
}

func TestTaskResponseIncludesBatchAttemptAndArtifactAssociation(t *testing.T) {
	now := time.Now().UTC()
	view, err := toTaskResponse(app.TaskDetails{
		Task:       apiTestTask(),
		BatchItems: []task.BatchItem{{ID: "b1234567", TaskID: "q1234567", Key: "report", Status: task.BatchItemSucceeded, Attempt: 2}},
		Artifacts: []task.Artifact{{
			ID: "a1234567", TaskID: "q1234567", StepID: "s1234567", Label: "Report", Path: "reports/summary.txt",
			MediaType: "text/plain", BatchItemID: "b1234567", BatchAttempt: 1, CreatedAt: now,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.BatchItems) != 1 || view.BatchItems[0].Attempt != 2 || len(view.Artifacts) != 1 ||
		view.Artifacts[0].BatchItemID == nil || *view.Artifacts[0].BatchItemID != "b1234567" || view.Artifacts[0].BatchAttempt != 1 ||
		view.Artifacts[0].Verified || view.Artifacts[0].WorkspaceID != nil || view.Artifacts[0].WorkspaceRevision != nil ||
		view.Artifacts[0].SizeBytes != nil || view.Artifacts[0].SHA256 != nil {
		t.Fatalf("batch response metadata = %#v", view)
	}
}

func TestTaskResponseIncludesVersionedFormalOutcomeReference(t *testing.T) {
	revision := int64(3)
	current := apiTestTask()
	current.CurrentRevision, current.DesiredRevision = &revision, &revision
	value := app.TaskDetails{Task: current, Outcome: &app.TaskOutcome{
		TaskRevision: revision, Kind: app.TaskOutcomeKindFinal, MessageID: "m1234567",
	}}
	view, err := toTaskResponse(value)
	if err != nil || view.Outcome == nil || view.Outcome.Version != 1 || view.Outcome.State != "published" ||
		view.Outcome.TaskRevision != revision || view.Outcome.Kind != string(app.TaskOutcomeKindFinal) || view.Outcome.MessageID != "m1234567" {
		t.Fatalf("formal Task outcome response = %#v err=%v", view.Outcome, err)
	}
	encoded, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), "\"confirmation\":{\"state\":\"pending\",\"confirmed_at\":null}") {
		t.Fatalf("versioned formal outcome was not encoded: %s err=%v", encoded, err)
	}
	confirmedAt := time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC)
	value.Outcome.ConfirmedAt = &confirmedAt
	view, err = toTaskResponse(value)
	if err != nil || view.Outcome == nil || view.Outcome.Confirmation == nil ||
		view.Outcome.Confirmation.State != "confirmed" || view.Outcome.Confirmation.ConfirmedAt == nil ||
		!view.Outcome.Confirmation.ConfirmedAt.Equal(confirmedAt) {
		t.Fatalf("confirmed formal outcome response = %#v err=%v", view.Outcome, err)
	}

	value.Outcome.TaskRevision++
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("stale outcome revision was accepted: %v", err)
	}
	value.Outcome.TaskRevision = revision
	value.Outcome.Kind = "unknown"
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("unknown outcome kind was accepted: %v", err)
	}
}

func TestTaskResponseIncludesCurrentAttentionAndRejectsStaleAttention(t *testing.T) {
	current := apiTestTask()
	current.EventSequence = 7
	action := app.TaskAttentionActionApprove
	attention := &app.TaskAttention{Kind: app.TaskAttentionNeedsUserAction, Reason: "approval_required", Action: &action, EventSequence: 7}
	view, err := toTaskResponse(app.TaskDetails{Task: current, Attention: attention})
	if err != nil || view.Attention == nil || view.Attention.EventSequence != current.EventSequence || view.Attention.Action == nil || *view.Attention.Action != action {
		t.Fatalf("current attention response = %#v err=%v", view.Attention, err)
	}
	encoded, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), `"attention":{"kind":"needs_user_action"`) || !strings.Contains(string(encoded), `"event_sequence":7`) {
		t.Fatalf("Task response omitted its attention contract: %s err=%v", encoded, err)
	}

	attention.EventSequence++
	if _, err := toTaskResponse(app.TaskDetails{Task: current, Attention: attention}); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("stale attention response error = %v, want internal", err)
	}
}

func TestTaskResponseProjectsRunningStepScopedApprovalAndClarification(t *testing.T) {
	revision := int64(4)
	now := time.Now().UTC()
	current := apiTestTask()
	current.Status = task.StatusRunning
	current.CurrentRevision, current.DesiredRevision = &revision, &revision
	action := app.TaskAttentionActionApprove
	steps := []task.Step{{ID: "s2345678", TaskID: current.ID, Sequence: 2, Kind: "tool", Status: task.StepWaitingUser,
		Title: "Wait for approval", Summary: "Approve the exact action.", TaskRevision: &revision, CreatedAt: now}}
	pending := &task.PendingRequest{ID: "r1234567", TaskID: current.ID, Version: 3, WaitScope: task.WaitScopeStep,
		BlockedStepID: "s2345678", TaskRevision: &revision, Kind: "approval", Title: "Write file", Object: "report.txt",
		Content: "Create report.txt", Impact: "The authorized workspace will change.", CallID: "call-1", ToolName: "workspace_write",
		OperationKey: "op:call-1", RequestHash: make([]byte, 32), Status: task.PendingRequestPending,
		CreatedAt: now}
	view, err := toTaskResponse(app.TaskDetails{Task: current, Steps: steps, PendingRequest: pending,
		Attention: &app.TaskAttention{Kind: app.TaskAttentionNeedsUserAction, Reason: "approval_required", Action: &action, EventSequence: current.EventSequence}})
	if err != nil || view.Status != task.StatusRunning || view.PendingRequest == nil || view.PendingRequest.WaitScope != task.WaitScopeStep ||
		view.PendingRequest.BlockedStepID != "s2345678" || view.PendingRequest.TaskRevision == nil || *view.PendingRequest.TaskRevision != revision {
		t.Fatalf("running step approval response = %#v err=%v", view.PendingRequest, err)
	}
	parkedTask := current
	parkedTask.Status, parkedTask.WaitingReason, parkedTask.CurrentStep = task.StatusWaitingUser, "approval_required", "s2345678"
	view, err = toTaskResponse(app.TaskDetails{Task: parkedTask, Steps: steps, PendingRequest: pending,
		Attention: &app.TaskAttention{Kind: app.TaskAttentionNeedsUserAction, Reason: "approval_required", Action: &action, EventSequence: parkedTask.EventSequence}})
	if err != nil || view.Status != task.StatusWaitingUser || view.PendingRequest == nil || view.PendingRequest.WaitScope != task.WaitScopeStep {
		t.Fatalf("parked step approval response = %#v err=%v", view.PendingRequest, err)
	}
	parkedTask.CurrentStep = "s8765432"
	if _, err := toTaskResponse(app.TaskDetails{Task: parkedTask, Steps: steps, PendingRequest: pending,
		Attention: &app.TaskAttention{Kind: app.TaskAttentionNeedsUserAction, Reason: "approval_required", Action: &action, EventSequence: parkedTask.EventSequence}}); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("parked approval bound to another step was accepted: %v", err)
	}

	clarifyAction := app.TaskAttentionActionClarify
	clarificationSteps := []task.Step{
		{ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded, TaskRevision: &revision, CreatedAt: now},
		{ID: "s2345678", TaskID: current.ID, Sequence: 2, Kind: "clarification", Status: task.StepWaitingUser,
			Title: "Wait for answer", Summary: "Which source should I use?", TaskRevision: &revision, CreatedAt: now},
	}
	clarification := task.ClarificationRequest{ID: "r7654321", TaskID: current.ID, Version: 2, ModelStepID: "s1234567",
		WaitScope: task.WaitScopeStep, BlockedStepID: "s2345678", TaskRevision: &revision, CallID: "call-2", ToolName: "ask_user",
		RequestHash: make([]byte, 32), OperationKey: "op:call-2",
		Question: "Which source should I use?", Status: task.ClarificationPending, CreatedAt: now}
	view, err = toTaskResponse(app.TaskDetails{Task: current, Steps: clarificationSteps, ClarificationRequests: []task.ClarificationRequest{clarification},
		Attention: &app.TaskAttention{Kind: app.TaskAttentionNeedsUserAction, Reason: "clarification_required", Action: &clarifyAction, EventSequence: current.EventSequence}})
	if err != nil || view.Status != task.StatusRunning || view.ClarificationRequest == nil ||
		view.ClarificationRequest.WaitScope != task.WaitScopeStep || view.ClarificationRequest.BlockedStepID != "s2345678" ||
		view.ClarificationRequest.TaskRevision == nil || *view.ClarificationRequest.TaskRevision != revision {
		t.Fatalf("running step clarification response = %#v err=%v", view.ClarificationRequest, err)
	}
	parkedClarificationTask := current
	parkedClarificationTask.Status, parkedClarificationTask.WaitingReason, parkedClarificationTask.CurrentStep = task.StatusWaitingUser, "clarification_required", "s2345678"
	view, err = toTaskResponse(app.TaskDetails{Task: parkedClarificationTask, Steps: clarificationSteps,
		ClarificationRequests: []task.ClarificationRequest{clarification},
		Attention:             &app.TaskAttention{Kind: app.TaskAttentionNeedsUserAction, Reason: "clarification_required", Action: &clarifyAction, EventSequence: parkedClarificationTask.EventSequence}})
	if err != nil || view.Status != task.StatusWaitingUser || view.ClarificationRequest == nil || view.ClarificationRequest.WaitScope != task.WaitScopeStep {
		t.Fatalf("parked step clarification response = %#v err=%v", view.ClarificationRequest, err)
	}
}

func TestTaskResponseIncludesFencedExternalWaitOutcomeWithoutInternalIDs(t *testing.T) {
	revision := int64(2)
	current := apiTestTask()
	current.CurrentRevision, current.DesiredRevision = &revision, &revision
	current.Status, current.WaitingReason = task.StatusQueued, task.WaitingReasonExternalConditions
	recheckAt := time.Now().UTC().Add(30 * time.Minute)
	view, err := toTaskResponse(app.TaskDetails{Task: current, ExternalWait: &app.TaskExternalWaitOutcome{
		TaskRevision: revision, WaitSequence: 3, State: task.WaitStateActive,
		Requirements: []string{"Confirm the preview is usable."}, WakeEventTypes: []string{"device_online"},
		RecheckAt: &recheckAt, ExpiresAt: recheckAt.Add(time.Hour), ExpiryAction: task.WaitExpiryResume,
	}})
	if err != nil || view.ExternalWait == nil || view.ExternalWait.TaskRevision != revision ||
		view.ExternalWait.Requirements[0] != "Confirm the preview is usable." || view.ExternalWait.State != task.WaitStateActive {
		t.Fatalf("external wait response = %#v err=%v", view.ExternalWait, err)
	}
	encoded, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), `"external_wait":{"task_revision":2`) ||
		!strings.Contains(string(encoded), `"recheck_at":`) || !strings.Contains(string(encoded), `"expiry_action":"resume"`) ||
		strings.Contains(string(encoded), "internal_call") || strings.Contains(string(encoded), "internal_operation") ||
		strings.Contains(string(encoded), "rq_internal") {
		t.Fatalf("external wait API contract = %s err=%v", encoded, err)
	}

	current.Status, current.WaitingReason = task.StatusPaused, task.WaitingReasonExternalConditionsExpired
	expiredOutcome := &app.TaskExternalWaitOutcome{
		TaskRevision: revision, WaitSequence: 3, State: task.WaitStateExpired,
		Requirements: []string{"Confirm the preview is usable."}, WakeEventTypes: []string{"device_online"},
		ExpiresAt: recheckAt.Add(time.Hour), ExpiryAction: task.WaitExpiryPause,
	}
	view, err = toTaskResponse(app.TaskDetails{Task: current, ExternalWait: expiredOutcome})
	if err != nil || view.ExternalWait == nil || view.ExternalWait.State != task.WaitStateExpired {
		t.Fatalf("expired external wait API response = %#v err=%v", view.ExternalWait, err)
	}
	restricted, err := toTaskResponse(app.TaskDetails{Task: current, ExternalWait: expiredOutcome, ReadRestricted: true})
	if err != nil || restricted.ExternalWait != nil {
		t.Fatalf("restricted Task response exposed external wait = %#v err=%v", restricted.ExternalWait, err)
	}

	current.Status, current.WaitingReason = task.StatusRunning, ""
	if _, err := toTaskResponse(app.TaskDetails{Task: current, ExternalWait: expiredOutcome}); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("stale external wait API response error = %v, want internal", err)
	}
}

func TestTaskModelRecoveryRetryReturnsUpdatedTaskAndUsesRevisionFence(t *testing.T) {
	updated := apiTestTask()
	updated.Status = task.StatusQueued
	updated.EventSequence = 8
	revision := int64(2)
	updated.CurrentRevision, updated.DesiredRevision = &revision, &revision
	service := &taskServiceStub{modelRecoveryDetails: app.TaskDetails{Task: updated}}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/model-recovery-retries",
		strings.NewReader(`{"expected_revision":2,"expected_event_sequence":7}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "model-retry-0001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || service.modelRecoveryCalls != 1 || service.modelRecoveryTaskID != "q1234567" ||
		service.modelRecoveryRevision != 2 || service.modelRecoveryEventSequence != 7 || service.modelRecoveryIdempotency != "model-retry-0001" {
		t.Fatalf("status=%d calls=%d captured=%#v body=%s", response.Code, service.modelRecoveryCalls, service, response.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if string(body["id"]) != `"q1234567"` || string(body["status"]) != `"queued"` || string(body["event_sequence"]) != `8` {
		t.Fatalf("response did not return the updated Task snapshot: %s", response.Body.String())
	}

	service.modelRecoveryCalls = 0
	bad := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/model-recovery-retries",
		strings.NewReader(`{"expected_revision":2,"expected_event_sequence":7,"force":true}`))
	bad.Header.Set("Content-Type", "application/json")
	bad.Header.Set("Idempotency-Key", "model-retry-0002")
	badResponse := httptest.NewRecorder()
	engine.ServeHTTP(badResponse, bad)
	if badResponse.Code != http.StatusBadRequest || service.modelRecoveryCalls != 0 {
		t.Fatalf("unknown retry input was accepted: status=%d calls=%d body=%s", badResponse.Code, service.modelRecoveryCalls, badResponse.Body.String())
	}
}

func TestTaskResponseProjectsOnlyValidAgentActivityPair(t *testing.T) {
	progressedAt := time.Date(2026, time.December, 7, 3, 4, 5, 0, time.UTC)
	value := app.TaskDetails{Task: apiTestTask(), Agents: []app.TaskAgentExecution{{
		ID: "session01", DisplayName: "MAIN", TaskRevision: 1, Role: "main", Status: "running",
		ActivityProgressedAt: &progressedAt, ActivityPhase: "tool", ActivityState: "waiting",
	}}}
	view, err := toTaskResponse(value)
	if err != nil || len(view.Agents) != 1 || view.Agents[0].ActivityPhase == nil || *view.Agents[0].ActivityPhase != "tool" ||
		view.Agents[0].ActivityState == nil || *view.Agents[0].ActivityState != "waiting" {
		t.Fatalf("current waiting agent activity response = %#v, err=%v", view.Agents, err)
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"activity_phase":"tool"`) || !strings.Contains(string(encoded), `"activity_state":"waiting"`) ||
		!strings.Contains(string(encoded), `"activity_progressed_at":"2026-12-07T03:04:05Z"`) || strings.Contains(string(encoded), "activity_id") {
		t.Fatalf("agent activity JSON has unexpected fields: %s", encoded)
	}

	value.Agents[0].ActivityPhase, value.Agents[0].ActivityState = "", ""
	value.Agents[0].ActivityProgressedAt = nil
	view, err = toTaskResponse(value)
	if err != nil || len(view.Agents) != 1 || view.Agents[0].ActivityPhase != nil || view.Agents[0].ActivityState != nil {
		t.Fatalf("unknown agent activity should be omitted: %#v, err=%v", view.Agents, err)
	}

	for _, pair := range [][2]string{{"tool", ""}, {"", "waiting"}, {"unknown", "waiting"}, {"tool", "unknown"}} {
		value.Agents[0].ActivityPhase, value.Agents[0].ActivityState = pair[0], pair[1]
		invalidView, err := toTaskResponse(value)
		if err != nil || len(invalidView.Agents) != 1 || invalidView.Agents[0].ActivityPhase != nil || invalidView.Agents[0].ActivityState != nil {
			t.Errorf("invalid activity pair (%q,%q) was not omitted together: agents=%#v err=%v", pair[0], pair[1], invalidView.Agents, err)
		}
	}
	value.Agents[0].ActivityProgressedAt = &time.Time{}
	if _, err := toTaskResponse(value); err == nil {
		t.Fatal("zero activity_progressed_at was accepted")
	}
}

func TestTaskResponseIncludesVerifiedArtifactWorkspaceProof(t *testing.T) {
	now := time.Now().UTC()
	current := apiTestTask()
	current.WorkspaceID = "w1234567"
	revision := int64(3)
	current.InputRevision, current.WorkspaceCheckpointRevision = &revision, &revision
	digest := strings.Repeat("a", 64)
	value := app.TaskDetails{Task: current, Artifacts: []task.Artifact{{
		ID: "a1234567", TaskID: current.ID, StepID: "s1234567", Label: "Report", Path: "reports/summary.txt",
		MediaType: "text/plain", WorkspaceID: current.WorkspaceID, Revision: 4, SizeBytes: 12, SHA256: digest, CreatedAt: now,
	}}}
	view, err := toTaskResponse(value)
	if err != nil || len(view.Artifacts) != 1 {
		t.Fatalf("verified artifact response = %#v, err=%v", view.Artifacts, err)
	}
	artifact := view.Artifacts[0]
	if artifact.TaskRevision != 0 || !artifact.Verified || artifact.WorkspaceID == nil || *artifact.WorkspaceID != current.WorkspaceID ||
		artifact.WorkspaceRevision == nil || *artifact.WorkspaceRevision != 4 || artifact.SizeBytes == nil || *artifact.SizeBytes != 12 ||
		artifact.SHA256 == nil || *artifact.SHA256 != digest {
		t.Fatalf("artifact proof response = %#v", artifact)
	}

	value.Artifacts[0].TaskRevision = -1
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("artifact with negative Task revision was accepted: %v", err)
	}
	value.Artifacts[0].TaskRevision = 0

	value.Artifacts[0].SHA256 = ""
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("partial artifact proof returned %v", err)
	}
	value.Artifacts[0].SHA256 = digest
	value.Artifacts[0].WorkspaceID = "w7654321"
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("artifact proof from another Workspace returned %v", err)
	}
}

func TestTaskResponseIncludesValidatedAssistantMessageSnapshot(t *testing.T) {
	current := apiTestTask()
	current.Status = task.StatusRunning
	current.EventSequence = 8
	message := conversation.Message{
		ID: "m1234567", ConversationID: current.ConversationID, Sequence: 1, OwnerID: current.OwnerID,
		Role: conversation.RoleAssistant, Content: "Partial answer", TaskID: current.ID, CreatedAt: time.Now().UTC(),
	}
	value := app.TaskDetails{
		Task: current,
		AssistantMessage: &app.AssistantMessageSnapshot{
			Message: message, Status: app.AssistantMessageStreaming,
		},
	}
	view, err := toTaskResponse(value)
	if err != nil || view.AssistantMessage == nil || view.AssistantMessage.ID != message.ID ||
		view.AssistantMessage.Content != message.Content || view.AssistantMessage.Status != "streaming" ||
		view.EventSequence != current.EventSequence {
		t.Fatalf("assistant message snapshot response = %#v, err=%v", view.AssistantMessage, err)
	}
	largeMessage := message
	largeMessage.Content = strings.Repeat("长回复", app.MaxAssistantReplyBytes/len("长回复"))
	value.AssistantMessage = &app.AssistantMessageSnapshot{Message: largeMessage, Status: app.AssistantMessageStreaming}
	largeView, err := toTaskResponse(value)
	if err != nil || largeView.AssistantMessage == nil || largeView.AssistantMessage.Content != largeMessage.Content {
		t.Fatalf("2MiB assistant snapshot response = %#v, err=%v", largeView.AssistantMessage, err)
	}
	overLimitMessage := message
	overLimitMessage.Content = strings.Repeat("x", app.MaxAssistantReplyBytes+1)
	value.AssistantMessage = &app.AssistantMessageSnapshot{Message: overLimitMessage, Status: app.AssistantMessageStreaming}
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("oversized assistant snapshot response error = %v, want internal", err)
	}
	value.AssistantMessage = &app.AssistantMessageSnapshot{Message: message, Status: app.AssistantMessageStreaming}
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		ID       string `json:"id"`
		Sequence *int64 `json:"sequence"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(body["assistant_message"], &snapshot); err != nil ||
		snapshot.ID != message.ID || snapshot.Sequence == nil || *snapshot.Sequence != message.Sequence || snapshot.Status != "streaming" {
		t.Fatalf("assistant_message JSON = %s, err=%v", body["assistant_message"], err)
	}

	invalid := value
	invalidMessage := message
	invalidMessage.TaskID = "q8765432"
	invalid.AssistantMessage = &app.AssistantMessageSnapshot{Message: invalidMessage, Status: app.AssistantMessageStreaming}
	if _, err := toTaskResponse(invalid); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("mismatched assistant Task error = %v, want internal", err)
	}
	invalid = value
	invalidMessage = message
	invalidMessage.Sequence = 0
	invalid.AssistantMessage = &app.AssistantMessageSnapshot{Message: invalidMessage, Status: app.AssistantMessageStreaming}
	streamingView, err := toTaskResponse(invalid)
	if err != nil || streamingView.AssistantMessage == nil || streamingView.AssistantMessage.Sequence != nil {
		t.Fatalf("streaming assistant message without durable sequence = %#v, err=%v", streamingView.AssistantMessage, err)
	}
	streamingJSON, err := json.Marshal(streamingView)
	if err != nil {
		t.Fatal(err)
	}
	var streamingBody map[string]json.RawMessage
	if err := json.Unmarshal(streamingJSON, &streamingBody); err != nil {
		t.Fatal(err)
	}
	var streamingSnapshot map[string]json.RawMessage
	if err := json.Unmarshal(streamingBody["assistant_message"], &streamingSnapshot); err != nil {
		t.Fatal(err)
	}
	if _, exists := streamingSnapshot["sequence"]; exists {
		t.Fatalf("streaming assistant_message should omit an unknown sequence: %s", streamingBody["assistant_message"])
	}
	invalid.AssistantMessage.Status = app.AssistantMessageCompleted
	if _, err := toTaskResponse(invalid); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("completed assistant message without durable sequence error = %v, want internal", err)
	}
	invalid = value
	invalid.AssistantMessage = &app.AssistantMessageSnapshot{Message: message, Status: app.AssistantMessageStatus("unknown")}
	if _, err := toTaskResponse(invalid); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("unknown assistant snapshot status error = %v, want internal", err)
	}
}

func TestTaskResponseIncludesResultRevisionEvidence(t *testing.T) {
	current := apiTestTask()
	current.Status = task.StatusCompleted
	currentRevision, desiredRevision, eventSequence := int64(2), int64(2), int64(7)
	started := false
	current.CurrentRevision, current.DesiredRevision = &currentRevision, &desiredRevision
	message := conversation.Message{ID: "m1234567", ConversationID: current.ConversationID, Sequence: 1,
		OwnerID: current.OwnerID, Role: conversation.RoleAssistant, Content: "Answer", TaskID: current.ID, CreatedAt: time.Now().UTC()}
	value := app.TaskDetails{Task: current, CurrentRevisionStarted: &started, ResultMessagePublished: true, AssistantMessage: &app.AssistantMessageSnapshot{
		Message: message, Status: app.AssistantMessageCompleted, TaskRevision: &currentRevision, ResultEventSequence: &eventSequence,
	}}
	view, err := toTaskResponse(value)
	if err != nil || view.CurrentRevision == nil || *view.CurrentRevision != 2 || view.DesiredRevision == nil || *view.DesiredRevision != 2 ||
		view.CurrentRevisionStarted == nil || *view.CurrentRevisionStarted || !view.ResultMessagePublished || view.AssistantMessage == nil || view.AssistantMessage.TaskRevision == nil ||
		*view.AssistantMessage.TaskRevision != 2 || view.AssistantMessage.ResultEventSequence == nil || *view.AssistantMessage.ResultEventSequence != 7 {
		t.Fatalf("Task revision response = %+v, err=%v", view, err)
	}
	encoded, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), `"current_revision_started":false`) {
		t.Fatalf("false Task start evidence was omitted: %s err=%v", encoded, err)
	}
	value.Task.CurrentRevision, value.Task.DesiredRevision = nil, nil
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("Task start evidence without revision was accepted: %v", err)
	}
	value.Task.CurrentRevision, value.Task.DesiredRevision = &currentRevision, &desiredRevision
	value.Task.DesiredRevision = nil
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("incomplete Task revision projection was accepted: %v", err)
	}
	value.Task.DesiredRevision = &desiredRevision
	value.AssistantMessage.TaskRevision = nil
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("result event without Task revision was accepted: %v", err)
	}
}

func TestTaskResponseIncludesOnlyActivePendingApproval(t *testing.T) {
	now := time.Now().UTC()
	value := app.TaskDetails{
		Task: func() task.Task {
			result := apiTestTask()
			result.Status, result.WaitingReason = task.StatusWaitingUser, "approval_required"
			return result
		}(),
		PendingRequest: &task.PendingRequest{
			ID: "r1234567", TaskID: "q1234567", Version: 2, Kind: "approval", Title: "Approve file upload",
			Object: "report.txt", Content: "Upload this report?", Impact: "The file will leave this Host.",
			MediaPreviewOperationID: "o1234567",
			Status:                  task.PendingRequestPending, CreatedAt: now,
		},
	}
	view, err := toTaskResponse(value)
	if err != nil || view.PendingRequest == nil || view.PendingRequest.ID != "r1234567" || view.PendingRequest.Version != 2 ||
		view.PendingRequest.Status != "pending" || view.PendingRequest.Impact != "The file will leave this Host." || view.PendingRequest.MediaPreviewOperationID != "o1234567" ||
		!validTaskApprovalDisclosures(view.PendingRequest.Disclosures) || view.PendingRequest.Disclosures.Risk.State != "unknown" ||
		view.PendingRequest.Disclosures.ThisCost.State != "unknown" || view.PendingRequest.Disclosures.CumulativeCost.State != "unknown" ||
		view.PendingRequest.Disclosures.Alternatives.State != "unknown" || view.PendingRequest.Disclosures.Revocation.State != "unknown" {
		t.Fatalf("active pending request response = %#v, %v", view.PendingRequest, err)
	}
	encoded, err := json.Marshal(view.PendingRequest)
	if err != nil || !strings.Contains(string(encoded), `"status":"pending"`) || !strings.Contains(string(encoded), `"media_preview_operation_id":"o1234567"`) ||
		!strings.Contains(string(encoded), `"expires_at":null`) || !strings.Contains(string(encoded), `"this_cost":{"state":"unknown"`) ||
		!strings.Contains(string(encoded), `"alternatives":{"state":"unknown","options":[]}`) {
		t.Fatalf("pending media preview JSON = %s, err=%v", encoded, err)
	}
	value.PendingRequest.MediaPreviewOperationID = "invalid"
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("invalid media preview operation ID error = %v, want internal", err)
	}
	value.PendingRequest.MediaPreviewOperationID = "o1234567"
	value.PendingRequest.Status = task.PendingRequestApproved
	view, err = toTaskResponse(value)
	if err != nil || view.PendingRequest != nil {
		t.Fatalf("resolved pending request must not be offered again: %#v, %v", view.PendingRequest, err)
	}
}

func TestTaskResponseIncludesPendingApprovalEvidenceFields(t *testing.T) {
	now := time.Now().UTC()
	totalCost := int64(12345)
	value := app.TaskDetails{
		Task: func() task.Task {
			result := apiTestTask()
			result.Status, result.WaitingReason = task.StatusWaitingUser, "approval_required"
			return result
		}(),
		PendingRequest: &task.PendingRequest{
			ID: "r1234567", TaskID: "q1234567", Version: 2, Kind: "approval", Title: "Approve file upload",
			Object: "report.txt", Content: "Upload this report?", Impact: "The file will leave this Host.",
			Status: task.PendingRequestPending, CreatedAt: now,
			EvidencePointer: "step:s1234567", ThisCostMicros: nil, TotalCostMicros: &totalCost,
			TriggerRule:          task.ApprovalTriggerHostSensitiveTool,
			RejectionConsequence: "If you reject, the file is not uploaded and the task stops at this step.",
		},
	}
	view, err := toTaskResponse(value)
	if err != nil || view.PendingRequest == nil {
		t.Fatalf("task response with evidence fields error = %v, view = %#v", err, view.PendingRequest)
	}
	pending := view.PendingRequest
	if pending.EvidencePointer != "step:s1234567" || pending.ThisCostMicros != nil ||
		pending.TotalCostMicros == nil || *pending.TotalCostMicros != totalCost ||
		pending.TriggerRule != task.ApprovalTriggerHostSensitiveTool ||
		pending.RejectionConsequence != "If you reject, the file is not uploaded and the task stops at this step." {
		t.Fatalf("pending evidence fields = %#v", pending)
	}
	encoded, err := json.Marshal(pending)
	if err != nil || !strings.Contains(string(encoded), `"evidence_pointer":"step:s1234567"`) ||
		!strings.Contains(string(encoded), `"this_cost_micros":null`) ||
		!strings.Contains(string(encoded), `"total_cost_micros":12345`) ||
		!strings.Contains(string(encoded), `"trigger_rule":"host_sensitive_tool"`) {
		t.Fatalf("pending evidence JSON = %s, err=%v", encoded, err)
	}
	invalid := []struct {
		name  string
		apply func(*task.PendingRequest)
	}{
		{name: "bad evidence pointer", apply: func(p *task.PendingRequest) { p.EvidencePointer = "bogus" }},
		{name: "bad trigger rule", apply: func(p *task.PendingRequest) { p.TriggerRule = "bogus" }},
		{name: "negative total cost", apply: func(p *task.PendingRequest) { negative := int64(-1); p.TotalCostMicros = &negative }},
		{name: "negative this cost", apply: func(p *task.PendingRequest) { negative := int64(-1); p.ThisCostMicros = &negative }},
		{name: "over-long rejection consequence", apply: func(p *task.PendingRequest) {
			p.RejectionConsequence = strings.Repeat("x", 513)
		}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			tc.apply(value.PendingRequest)
			if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
				t.Fatalf("toTaskResponse() error = %v, want internal for %s", err, tc.name)
			}
			// Restore the valid evidence fields for the next case.
			value.PendingRequest.EvidencePointer = "step:s1234567"
			value.PendingRequest.TriggerRule = task.ApprovalTriggerHostSensitiveTool
			value.PendingRequest.TotalCostMicros = &totalCost
			value.PendingRequest.ThisCostMicros = nil
			value.PendingRequest.RejectionConsequence = "If you reject, the file is not uploaded and the task stops at this step."
		})
	}
}

func TestConversationMessageRetryEligibilityForwardsScopedIdentityAndResponse(t *testing.T) {
	for _, tc := range []struct {
		path      string
		projectID string
	}{
		{"/api/conversations/c1234567/messages/m1234567/retry-eligibility", ""},
		{"/api/projects/j1234567/conversations/c1234567/messages/m1234567/retry-eligibility", "j1234567"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			expected := app.ConversationMessageRetryEligibility{
				Eligible: true,
				Reason:   app.ConversationMessageRetryReasonAvailable,
				Warning:  app.ConversationMessageRetryWarningPersonalOutcomeUnknown,
			}
			tasks := &taskServiceStub{retryEligibilityResult: expected}
			router := taskAPIRouter(tasks, nil)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("X-Morde-Actor-ID", "u1234567")
			req.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)

			var actual app.ConversationMessageRetryEligibility
			if err := json.Unmarshal(resp.Body.Bytes(), &actual); err != nil {
				t.Fatalf("decode eligibility response: %v; body=%s", err, resp.Body.String())
			}
			if resp.Code != http.StatusOK || actual != expected || tasks.retryEligibilityCalls != 1 ||
				tasks.retryEligibilityProject != tc.projectID || tasks.retryEligibilityConversation != "c1234567" ||
				tasks.retryEligibilityMessage != "m1234567" || tasks.retryEligibilityInstance != "11111111-1111-4111-8111-111111111111" ||
				tasks.retryEligibilityPrincipal.UserID != "u1234567" {
				t.Fatalf("eligibility status=%d response=%+v calls=%d task=%+v body=%s",
					resp.Code, actual, tasks.retryEligibilityCalls, tasks, resp.Body.String())
			}
		})
	}
}

func TestConversationMessageRetryEligibilityRequiresActorAndServiceInstance(t *testing.T) {
	tasks := &taskServiceStub{}
	router := taskAPIRouter(tasks, nil)
	for _, tc := range []struct {
		name     string
		actor    string
		instance string
	}{
		{name: "missing actor", instance: "11111111-1111-4111-8111-111111111111"},
		{name: "missing instance", actor: "u1234567"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/messages/m1234567/retry-eligibility", nil)
			if tc.actor != "" {
				req.Header.Set("X-Morde-Actor-ID", tc.actor)
			}
			if tc.instance != "" {
				req.Header.Set("X-Morde-Service-Instance-ID", tc.instance)
			}
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			if resp.Code != http.StatusBadRequest || tasks.retryEligibilityCalls != 0 {
				t.Fatalf("missing required identity: status=%d calls=%d body=%s", resp.Code, tasks.retryEligibilityCalls, resp.Body.String())
			}
		})
	}
}

func TestConversationMessageRetryEligibilityOpenAPIContract(t *testing.T) {
	openAPI, err := os.ReadFile(filepath.Join("..", "..", "openapi", "portal.yaml"))
	if err != nil {
		t.Fatalf("read Portal OpenAPI schema: %v", err)
	}
	contract := string(openAPI)
	for _, expected := range []string{
		"/api/conversations/{id}/messages/{message_id}/retry-eligibility:",
		"operationId: getConversationMessageRetryEligibility",
		"/api/projects/{id}/conversations/{conversation_id}/messages/{message_id}/retry-eligibility:",
		"operationId: getProjectConversationMessageRetryEligibility",
		"ConversationMessageRetryEligibility:",
		"required: [retry_eligible, retry_reason]",
		"retry_warning:",
		"previous_personal_model_call_outcome_unknown",
		"eligibility may change before it is called",
	} {
		if !strings.Contains(contract, expected) {
			t.Fatalf("Portal OpenAPI retry eligibility contract is missing %q", expected)
		}
	}
}

func TestTaskApprovalDisclosuresRequireKnownValuesAndCostBasis(t *testing.T) {
	disclosures := unknownTaskApprovalDisclosures()
	risk, alternative, revocation := "May expose the selected file to the connected service.", "Review the file before export.", "The external service may not support undo."
	disclosures.Risk = taskApprovalDisclosureResponse{State: "known", Summary: &risk}
	disclosures.Alternatives = taskApprovalAlternativesDisclosureResponse{State: "known", Options: []string{alternative}}
	disclosures.Revocation = taskApprovalDisclosureResponse{State: "known", Summary: &revocation}
	amount, currency, basis := int64(1250), "CNY", "estimate"
	disclosures.ThisCost = taskApprovalCostDisclosureResponse{State: "known", AmountMicros: &amount, Currency: &currency, Basis: &basis}
	if !validTaskApprovalDisclosures(disclosures) {
		t.Fatal("complete evidence-backed approval disclosures were rejected")
	}
	disclosures.ThisCost.Basis = nil
	if validTaskApprovalDisclosures(disclosures) {
		t.Fatal("known cost without an estimate/settled basis was accepted")
	}
	disclosures = unknownTaskApprovalDisclosures()
	disclosures.Risk = taskApprovalDisclosureResponse{State: "unknown", Summary: &risk}
	if validTaskApprovalDisclosures(disclosures) {
		t.Fatal("unknown disclosure with an unsupported summary was accepted")
	}
}

func TestTaskPendingRequestOpenAPIIncludesDisclosureAvailability(t *testing.T) {
	openAPI, err := os.ReadFile(filepath.Join("..", "..", "openapi", "portal.yaml"))
	if err != nil {
		t.Fatalf("read Portal OpenAPI schema: %v", err)
	}
	contract := string(openAPI)
	start := strings.Index(contract, "    TaskPendingRequest:\n")
	end := strings.Index(contract[start+1:], "\n    TaskApprovalTextDisclosure:\n")
	if start < 0 || end < 0 {
		t.Fatal("Portal OpenAPI TaskPendingRequest schema is missing or unbounded")
	}
	pending := contract[start : start+1+end]
	for _, required := range []string{
		"required: [id, version, status, kind, title, object, content, impact, disclosures, expires_at]",
		"disclosures: { $ref: '#/components/schemas/TaskApprovalDisclosures' }",
		"expires_at: { type: [string, 'null']",
		"wait_scope: { type: string, enum: [whole, step]",
		"blocked_step_id: { $ref: '#/components/schemas/StepId'",
		"task_revision: { type: integer, format: int64, minimum: 0",
	} {
		if !strings.Contains(pending, required) {
			t.Fatalf("Portal OpenAPI TaskPendingRequest omits %q", required)
		}
	}
	clarificationStart := strings.Index(contract, "    TaskClarificationRequest:\n")
	if clarificationStart < 0 {
		t.Fatal("Portal OpenAPI TaskClarificationRequest schema is missing")
	}
	clarificationEnd := strings.Index(contract[clarificationStart+1:], "\n    TaskClarificationQuestionGroup:\n")
	if clarificationEnd < 0 {
		t.Fatal("Portal OpenAPI TaskClarificationRequest schema is missing or unbounded")
	}
	clarification := contract[clarificationStart : clarificationStart+1+clarificationEnd]
	for _, required := range []string{"wait_scope: { type: string, enum: [whole, step]", "blocked_step_id:", "task_revision:"} {
		if !strings.Contains(clarification, required) {
			t.Fatalf("Portal OpenAPI TaskClarificationRequest omits %q", required)
		}
	}
	for _, required := range []string{
		"required: [risk, this_cost, cumulative_cost, alternatives, revocation]",
		"enum: [known, unknown, not_applicable]",
		"enum: [estimate, settled, null]",
		"amount_micros:",
	} {
		if !strings.Contains(contract, required) {
			t.Fatalf("Portal OpenAPI approval disclosure contract omits %q", required)
		}
	}
}

func TestTaskResponseShowsOnlyServerExpiredApprovalAsExpired(t *testing.T) {
	now := time.Now().UTC()
	expiresAt := now.Add(-time.Minute)
	respondedAt := now
	current := apiTestTask()
	current.Status, current.WaitingReason = task.StatusQueued, ""
	value := app.TaskDetails{
		Task: current,
		PendingRequest: &task.PendingRequest{
			ID: "r1234567", TaskID: current.ID, Version: 2, Kind: "approval", Title: "Approve file write",
			Object: "report.txt", Content: "Write this file?", Impact: "The authorized Workspace will change.",
			Status: task.PendingRequestExpired, Decision: task.PendingDecisionReject,
			ExpiresAt: &expiresAt, RespondedAt: &respondedAt,
		},
	}
	view, err := toTaskResponse(value)
	if err != nil || view.PendingRequest == nil || view.PendingRequest.Status != "expired" || view.PendingRequest.ExpiresAt == nil ||
		!view.PendingRequest.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("expired approval response = %#v, err=%v", view.PendingRequest, err)
	}
	encoded, err := json.Marshal(view.PendingRequest)
	if err != nil || !strings.Contains(string(encoded), `"status":"expired"`) || !strings.Contains(string(encoded), `"expires_at":"`) {
		t.Fatalf("expired approval JSON = %s, err=%v", encoded, err)
	}

	value.PendingRequest.Status = task.PendingRequestRejected
	value.PendingRequest.ExpiresAt = nil
	if response, err := toTaskResponse(value); err != nil || response.PendingRequest != nil {
		t.Fatalf("ordinary rejection without expiry was exposed as expired: %#v err=%v", response.PendingRequest, err)
	}
}

func TestTaskResponseIncludesOnlyPendingClarificationForClarificationWait(t *testing.T) {
	current := apiTestTask()
	current.Status, current.WaitingReason = task.StatusWaitingUser, "clarification_required"
	value := app.TaskDetails{Task: current, ClarificationRequests: []task.ClarificationRequest{{
		ID: "r1234567", TaskID: current.ID, Version: 1, ModelStepID: "s1234567", CallID: "call-1", Question: "Which environment?", Status: task.ClarificationPending,
	}}}
	view, err := toTaskResponse(value)
	if err != nil || view.ClarificationRequest == nil || view.ClarificationRequest.ID != "r1234567" ||
		view.ClarificationRequest.Version != 1 || view.ClarificationRequest.Question != "Which environment?" {
		t.Fatalf("active clarification response = %#v, %v", view.ClarificationRequest, err)
	}
	value.ClarificationRequests[0].Status = task.ClarificationAnswered
	value.ClarificationRequests[0].Answer = "staging"
	view, err = toTaskResponse(value)
	if err != nil || view.ClarificationRequest != nil {
		t.Fatalf("answered clarification should not be offered again: %#v, %v", view.ClarificationRequest, err)
	}
}

func TestTaskResponseProjectsVersionBoundQuestionGroup(t *testing.T) {
	current := apiTestTask()
	current.Status, current.WaitingReason = task.StatusWaitingUser, "clarification_required"
	questions := []task.ClarificationQuestion{
		{ID: "environment", Prompt: "Which environment?", Type: task.ClarificationSingleChoice, Required: true,
			AllowSkip: false, Options: []task.ClarificationQuestionOption{{ID: "staging", Label: "Staging"}, {ID: "production", Label: "Production"}}},
		{ID: "notes", Prompt: "Any other requirements?", Type: task.ClarificationFreeText, Required: false, AllowSkip: true, Options: []task.ClarificationQuestionOption{}},
	}
	value := app.TaskDetails{Task: current, ClarificationRequests: []task.ClarificationRequest{{
		ID: "r1234567", TaskID: current.ID, Version: 4, ModelStepID: "s1234567", CallID: "call-ask-user",
		Question: "Please answer the following questions.", Questions: questions, Status: task.ClarificationPending,
	}}}
	view, err := toTaskResponse(value)
	if err != nil || view.ClarificationRequest == nil || view.ClarificationRequest.QuestionGroup == nil ||
		view.ClarificationRequest.QuestionGroup.ID != "r1234567" || view.ClarificationRequest.QuestionGroup.Version != 4 ||
		len(view.ClarificationRequest.QuestionGroup.Questions) != 2 || view.ClarificationRequest.QuestionGroup.Questions[0].Options[0].ID != "staging" ||
		view.ClarificationRequest.QuestionGroup.Questions[1].Options == nil {
		t.Fatalf("structured clarification projection = %#v err=%v", view.ClarificationRequest, err)
	}
	encoded, err := json.Marshal(view.ClarificationRequest)
	if err != nil || !strings.Contains(string(encoded), `"question_group":{"id":"r1234567","version":4`) ||
		!strings.Contains(string(encoded), `"allow_skip":true`) {
		t.Fatalf("structured clarification JSON = %s err=%v", encoded, err)
	}
	contract, err := os.ReadFile(filepath.Join("..", "..", "openapi", "portal.yaml"))
	if err != nil {
		t.Fatalf("read Portal OpenAPI contract: %v", err)
	}
	for _, required := range []string{
		"/api/v2/tasks/{id}/clarifications/{clarification_id}/responses:",
		"TaskClarificationQuestionGroup:", "TaskClarificationQuestion:", "TaskStructuredInputRequest:",
		"A skip does not grant approval or change Task authorization",
	} {
		if !strings.Contains(string(contract), required) {
			t.Fatalf("Portal OpenAPI structured clarification contract omits %q", required)
		}
	}
}

func TestTaskResponseProjectsRouteClarificationOnPausingOrPausedTask(t *testing.T) {
	for _, status := range []task.Status{task.StatusPausing, task.StatusPaused} {
		t.Run(string(status), func(t *testing.T) {
			current := apiTestTask()
			current.Status = status
			value := app.TaskDetails{Task: current, ClarificationRequests: []task.ClarificationRequest{{
				ID: "r1234567", TaskID: current.ID, Version: 2, ModelStepID: "s1234567",
				CallID: task.RouteFileDeliveryIntentClarificationCallID, Question: "Does this update need a file?", Status: task.ClarificationPending,
			}}}
			view, err := toTaskResponse(value)
			if err != nil || view.ClarificationRequest == nil || view.ClarificationRequest.CallID != task.RouteFileDeliveryIntentClarificationCallID ||
				view.ClarificationRequest.Version != 2 {
				t.Fatalf("route clarification projection = %#v err=%v", view.ClarificationRequest, err)
			}
		})
	}
	current := apiTestTask()
	value := app.TaskDetails{Task: current, ClarificationRequests: []task.ClarificationRequest{{
		ID: "r1234567", TaskID: current.ID, Version: 1, ModelStepID: "s1234567",
		CallID: task.RouteFileDeliveryIntentClarificationCallID, Question: "Does this update need a file?", Status: task.ClarificationPending,
	}}}
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("route clarification on an executing Task should remain hidden: %v", err)
	}
	current.Status = task.StatusPaused
	value.Task = current
	value.ClarificationRequests[0].CallID = app.FileDeliveryIntentClarificationCallID
	if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("ordinary clarification must remain limited to waiting_user Tasks: %v", err)
	}
}

func TestTaskResponseAllowsCancelledStepsAfterTaskStop(t *testing.T) {
	now := time.Now().UTC()
	taskValue := apiTestTask()
	taskValue.Status = task.StatusCancelled
	view, err := toTaskResponse(app.TaskDetails{Task: taskValue, Steps: []task.Step{{
		ID: "s1234567", TaskID: taskValue.ID, Sequence: 1, Kind: "tool", Status: task.StepCancelled, CreatedAt: now,
	}}})
	if err != nil || len(view.Steps) != 1 || view.Steps[0].Status != task.StepCancelled {
		t.Fatalf("cancelled Task with settled cancelled step response = %#v, %v", view.Steps, err)
	}
}

func TestGetTaskReturnsChildAndClarificationSteps(t *testing.T) {
	now := time.Now().UTC()
	modelStepID := "s1234567"
	clarificationStepID := "s1234568"
	childStepID := "s1234569"
	progressStepID := "s1234570"
	clarificationID := "r1234567"
	taskValue := apiTestTask()
	taskValue.Status = task.StatusWaitingUser
	taskValue.WaitingReason = "clarification_required"
	service := &taskServiceStub{getDetails: &app.TaskDetails{
		Task: taskValue,
		Steps: []task.Step{
			{ID: modelStepID, TaskID: taskValue.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded, Title: "Ask model", Summary: "Need a required detail.", CreatedAt: now},
			{ID: clarificationStepID, TaskID: taskValue.ID, Sequence: 2, Kind: "clarification", Status: task.StepWaitingUser, Title: "Clarification", Summary: "Which environment?", CreatedAt: now},
			{ID: childStepID, TaskID: taskValue.ID, Sequence: 3, Kind: "subagent", Status: task.StepRunning, Title: "Child Agent", Summary: "Working on a child task.", CreatedAt: now},
			{ID: progressStepID, TaskID: taskValue.ID, Sequence: 4, Kind: "progress", Status: task.StepSucceeded, Title: "开始处理", Summary: "正在处理你的请求。", CreatedAt: now},
		},
		ClarificationRequests: []task.ClarificationRequest{{
			ID: clarificationID, TaskID: taskValue.ID, Version: 1, ModelStepID: modelStepID,
			CallID:   app.FileDeliveryIntentClarificationCallID,
			Question: "Do you need a file saved or only a chat answer?", Status: task.ClarificationPending,
		}},
	}}
	engine := taskAPIRouter(service, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+taskValue.ID, nil))
	if response.Code != http.StatusOK || service.getID != taskValue.ID {
		t.Fatalf("GET task status=%d id=%q body=%s", response.Code, service.getID, response.Body.String())
	}
	var body struct {
		Steps []struct {
			Kind string `json:"kind"`
		} `json:"steps"`
		ClarificationRequest *struct {
			ID       string `json:"id"`
			CallID   string `json:"call_id"`
			Question string `json:"question"`
		} `json:"clarification_request"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, step := range body.Steps {
		kinds[step.Kind] = true
	}
	if !kinds["subagent"] || !kinds["clarification"] || !kinds["progress"] || body.ClarificationRequest == nil ||
		body.ClarificationRequest.ID != clarificationID || body.ClarificationRequest.CallID != app.FileDeliveryIntentClarificationCallID ||
		body.ClarificationRequest.Question != "Do you need a file saved or only a chat answer?" {
		t.Fatalf("GET task omitted child/clarification contract: %#v", body)
	}
}

func TestGetTaskCountsStepsExcludingBudget(t *testing.T) {
	now := time.Now().UTC()
	current := apiTestTask()
	view, err := toTaskResponse(app.TaskDetails{
		Task: current,
		Steps: []task.Step{
			{ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded, Title: "Model", CreatedAt: now},
			{ID: "s1234568", TaskID: current.ID, Sequence: 2, Kind: "budget", Status: task.StepSucceeded, Title: "Budget", CreatedAt: now},
			{ID: "s1234569", TaskID: current.ID, Sequence: 3, Kind: "tool", Status: task.StepFailed, Title: "Tool", CreatedAt: now},
			{ID: "s1234570", TaskID: current.ID, Sequence: 4, Kind: "progress", Status: task.StepRunning, Title: "Progress", CreatedAt: now},
		},
	})
	if err != nil || view.StepCount != 3 || view.CompletedStepCount != 1 {
		t.Fatalf("task step counts = (%d, %d), err=%v; want (3, 1)", view.StepCount, view.CompletedStepCount, err)
	}
}

func TestTaskStepProjectionDisablesRetryAfterAttemptExists(t *testing.T) {
	current := apiTestTask()
	now := time.Now().UTC()
	revision := int64(0)
	source := task.Step{ID: "s1234567", TaskID: current.ID, Sequence: 1, Attempt: 1, Kind: "tool", Status: task.StepFailed,
		Title: "Read selected file", FailureReason: "not_dispatched", Retryable: true, AgentSessionID: "session-1",
		TaskRevision: &revision, ToolName: "file_read", Phase: "prepare", CreatedAt: now}
	available, err := toTaskResponse(app.TaskDetails{Task: current, Steps: []task.Step{source}})
	if err != nil || len(available.Steps) != 1 || !available.Steps[0].Retryable {
		t.Fatalf("failed TaskStep before retry projection=%+v err=%v; want retryable", available.Steps, err)
	}
	attempt := task.Step{ID: "s7654321", TaskID: current.ID, Sequence: 2, Attempt: 2, RetryOfStepID: source.ID,
		Kind: "tool", Status: task.StepQueued, Title: "Retry read selected file", CreatedAt: now}
	reserved, err := toTaskResponse(app.TaskDetails{Task: current, Steps: []task.Step{source, attempt}})
	if err != nil || len(reserved.Steps) != 2 || reserved.Steps[0].Retryable || reserved.Steps[1].Retryable ||
		reserved.Steps[1].RetryOfStepID == nil || *reserved.Steps[1].RetryOfStepID != source.ID {
		t.Fatalf("TaskStep retry projection after attempt=%+v err=%v; want source no longer retryable", reserved.Steps, err)
	}
}

func TestTaskDetailAllowsRestrictedStepDetails(t *testing.T) {
	current := apiTestTask()
	view, err := toTaskResponse(app.TaskDetails{Task: current, Steps: []task.Step{{
		ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "tool", Status: task.StepSucceeded,
		Title: "Workspace action", Summary: "The Workspace resource is not available with the current permissions.",
		ToolName: "morde_workspace_file_read", DetailState: "restricted", CreatedAt: time.Now().UTC(),
	}}})
	if err != nil || len(view.Steps) != 1 || view.Steps[0].DetailState != "restricted" {
		t.Fatalf("restricted TaskStep response=%+v err=%v", view.Steps, err)
	}
}

func TestTaskStepDetailRouteIsNoStoreAndRejectsQueryOrBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &taskServiceStub{stepDetail: app.TaskStepDetail{
		TaskID: "q1234567", StepID: "s1234567", EventSequence: 8, ToolName: "morde_web_read",
		DetailState: "available", ContentEvidence: &app.TaskStepContentEvidence{
			SHA256: strings.Repeat("a", 64), Preview: "Public search result with source URL: https://example.test/article", Truncated: true,
		},
		SourceLocations: []app.TaskStepSourceLocation{{ID: "src_" + strings.Repeat("b", 32), Kind: "public_web_page", URI: "https://example.test/article",
			State: "requested_uri_only", ContentSHA256: strings.Repeat("a", 64)}},
	}}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	(&api{}).registerTasks(engine.Group("/api"), service)

	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567", nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
		response.Header().Get("Pragma") != "no-cache" || response.Header().Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(response.Body.String(), `"detail_state":"available"`) ||
		!strings.Contains(response.Body.String(), `"content_evidence":{"sha256":"`+strings.Repeat("a", 64)+`","preview":"Public search result with source URL: https://example.test/article","truncated":true}`) ||
		!strings.Contains(response.Body.String(), `"source_locations":[{"id":"src_`+strings.Repeat("b", 32)+`","kind":"public_web_page","uri":"https://example.test/article","state":"requested_uri_only","content_sha256":"`+strings.Repeat("a", 64)+`"}]`) ||
		service.stepDetailCalls != 1 ||
		service.stepDetailTaskID != "q1234567" || service.stepDetailStepID != "s1234567" {
		t.Fatalf("step detail response=%d headers=%v body=%s calls=%d", response.Code, response.Header(), response.Body.String(), service.stepDetailCalls)
	}

	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567?include=secret", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567", strings.NewReader("{}")),
	} {
		response = httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("step detail accepted query/body: status=%d body=%s", response.Code, response.Body.String())
		}
	}
	if service.stepDetailCalls != 1 {
		t.Fatalf("invalid detail requests reached service %d times", service.stepDetailCalls-1)
	}
}

func TestTaskStepOutputCaptureRouteReturnsCompletePagesAndMetadataOnlyStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &taskServiceStub{outputCapturePage: app.TaskStepOutputCapturePage{
		Stream: "stdout", State: app.TaskStepOutputCaptureStateComplete, Offset: 5, NextOffset: 13,
		TotalBytes: 20, SourceBytes: 21, Data: []byte("redacted"), EOF: false, Complete: true,
	}}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	(&api{}).registerTasks(engine.Group("/api"), service)

	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output?stream=stdout&offset=5", nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
		response.Header().Get("Pragma") != "no-cache" || response.Header().Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(response.Body.String(), `"state":"complete"`) || !strings.Contains(response.Body.String(), `"data":"redacted"`) ||
		strings.Contains(response.Body.String(), "cmVkYWN0ZWQ=") || strings.Contains(response.Body.String(), "identity") ||
		service.outputCaptureCalls != 1 || service.outputCaptureTaskID != "q1234567" || service.outputCaptureStepID != "s1234567" ||
		service.outputCaptureStream != "stdout" || service.outputCaptureOffset != 5 || service.outputCapturePrincipal.UserID != "u1234567" {
		t.Fatalf("complete output response=%d headers=%v body=%s service=%+v", response.Code, response.Header(), response.Body.String(), service)
	}

	for _, state := range []app.TaskStepOutputCaptureState{
		app.TaskStepOutputCaptureStateSourceTruncated, app.TaskStepOutputCaptureStateCapacityTruncated,
		app.TaskStepOutputCaptureStateNotRecorded, app.TaskStepOutputCaptureStateFailed,
	} {
		service.outputCapturePage = app.TaskStepOutputCapturePage{Stream: "stderr", State: state}
		response = httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
			"/api/tasks/q1234567/steps/s1234567/output?stream=stderr", nil))
		var object map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &object); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || len(object) != 3 || object["stream"] != "stderr" || object["state"] != string(state) ||
			object["complete"] != false || object["data"] != nil || object["offset"] != nil || object["total_bytes"] != nil ||
			object["source_bytes"] != nil || object["identity"] != nil || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("metadata-only state %q response=%d body=%s", state, response.Code, response.Body.String())
		}
	}
}

func TestTaskStepOutputCaptureRouteRejectsInvalidQueryAndBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &taskServiceStub{outputCapturePage: app.TaskStepOutputCapturePage{Stream: "stdout", State: app.TaskStepOutputCaptureStateNotRecorded}}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	(&api{}).registerTasks(engine.Group("/api"), service)
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output?stream=stdout&stream=stderr", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output?stream=stdout&offset=-1", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output?stream=stdout&offset=02", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output?stream=stdout&offset=2097153", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output?stream=stdout&other=x", nil),
		httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/steps/s1234567/output?stream=stdout", strings.NewReader("{}")),
	} {
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("invalid output query/body accepted: status=%d body=%s", response.Code, response.Body.String())
		}
	}
	if service.outputCaptureCalls != 0 {
		t.Fatalf("invalid requests reached output service %d times", service.outputCaptureCalls)
	}
}

func TestTaskStepOutputCaptureRouteIsWiredThroughProductionAPI(t *testing.T) {
	service := &taskServiceStub{outputCapturePage: app.TaskStepOutputCapturePage{
		Stream: "stdout", State: app.TaskStepOutputCaptureStateComplete, Offset: 3, NextOffset: 11,
		TotalBytes: 11, SourceBytes: 11, Data: []byte("tail-end"), EOF: true, Complete: true,
	}}
	services := newServices()
	services.tasks = service
	router := newRouter(t, services, Options{})

	credential, _, err := identity.NewCredential(identity.KindSession, testTokenID)
	if err != nil {
		t.Fatal(err)
	}
	response := requestWithCookie(router, http.MethodGet,
		"/api/tasks/q1234567/steps/s1234567/output?stream=stdout&offset=3",
		&http.Cookie{Name: portalCookieName, Value: credential}, "")
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(response.Body.String(), `"state":"complete"`) ||
		!strings.Contains(response.Body.String(), `"data":"tail-end"`) ||
		service.outputCaptureCalls != 1 || service.outputCaptureTaskID != "q1234567" ||
		service.outputCaptureStepID != "s1234567" || service.outputCaptureStream != "stdout" ||
		service.outputCaptureOffset != 3 || service.outputCapturePrincipal.UserID != testUserID ||
		service.outputCapturePrincipal.Kind != identity.KindSession {
		t.Fatalf("production API output route response=%d headers=%v body=%s calls=%d principal=%#v",
			response.Code, response.Header(), response.Body.String(), service.outputCaptureCalls, service.outputCapturePrincipal)
	}
}

func TestTaskStepRetryRouteBindsRequestAndRejectsReplacementArguments(t *testing.T) {
	service := &taskServiceStub{stepRetryResult: app.TaskStepRetryResult{TaskID: "q1234567", SourceStepID: "s1234567",
		AttemptStepID: "s7654321", Attempt: 2, Status: "queued"}}
	registry := prometheus.NewRegistry()
	engine := taskAPIRouterWithMetrics(service, nil, registry)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/steps/s1234567/retries",
		strings.NewReader(`{"expected_task_revision":4,"expected_attempt":1}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "step-retry-0001")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || response.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(response.Body.String(), `"attempt_step_id":"s7654321"`) || service.stepRetryCalls != 1 ||
		service.stepRetryTaskID != "q1234567" || service.stepRetryStepID != "s1234567" || service.stepRetryRevision != 4 ||
		service.stepRetryAttempt != 1 || service.stepRetryIdempotency != "step-retry-0001" {
		t.Fatalf("step retry response=%d headers=%v body=%s service=%+v", response.Code, response.Header(), response.Body.String(), service)
	}
	if got := testWorkflowMetric(t, registry, "cloudhost_task_retries_total", "kind", "step", "result", "accepted").GetCounter().GetValue(); got != 1 {
		t.Fatalf("accepted step retry metric = %v, want 1", got)
	}

	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/steps/s1234567/retries?force=true", strings.NewReader(`{"expected_task_revision":4,"expected_attempt":1}`)),
		httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/steps/s1234567/retries", strings.NewReader(`{"expected_task_revision":4,"expected_attempt":1,"arguments":{"path":"different"}}`)),
		httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/steps/s1234567/retries", strings.NewReader(`{"expected_task_revision":4,"expected_attempt":1,"expected_request_digest":"`+strings.Repeat("a", 64)+`"}`)),
		httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/steps/s1234567/retries", strings.NewReader(`{"expected_task_revision":4,"expected_attempt":0}`)),
	} {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "step-retry-0001")
		response = httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("invalid step retry request reached response=%d body=%s", response.Code, response.Body.String())
		}
	}
	if service.stepRetryCalls != 1 {
		t.Fatalf("invalid retry requests reached service: %d calls", service.stepRetryCalls-1)
	}
}

func TestListTasksReturnsStepCounts(t *testing.T) {
	value := apiTestTask()
	value.StepCount = 3
	value.CompletedStepCount = 1
	triggerMessageID := "m8765432"
	service := &taskServiceStub{listPage: app.TaskPage{
		Items: []task.Task{value},
		K2Projections: map[string]app.TaskK2Projection{value.ID: {
			Dependencies: []app.Dependency{{TaskID: "q7654321", RequiredRevision: 2, TaskStatus: task.StatusCompleted, Satisfied: true}},
			ChildJobs:    []app.ChildJob{{JobID: "dsh-child-1", TaskStepID: "s1234567", Title: "Research", TaskRevision: 3, Status: task.StepRunning}},
			ResultReview: &app.ResultReview{State: "pending", SourceTaskID: value.ID, SourceTaskRevision: 3,
				SourceEventSequence: 9, TriggerMessageID: &triggerMessageID},
			Validation: app.TaskValidationSummary{State: app.TaskValidationPending},
		}},
	}}
	engine := taskAPIRouter(service, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks?limit=20", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Items []struct {
			StepCount          int64                     `json:"step_count"`
			CompletedStepCount int64                     `json:"completed_step_count"`
			Dependencies       []taskDependencyResponse  `json:"dependencies"`
			ChildJobs          []taskChildJobResponse    `json:"child_jobs"`
			ResultReview       *taskResultReviewResponse `json:"result_review"`
			Validation         taskValidationResponse    `json:"validation"`
		} `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 || body.Items[0].StepCount != 3 || body.Items[0].CompletedStepCount != 1 ||
		len(body.Items[0].Dependencies) != 1 || body.Items[0].Dependencies[0].TaskID != "q7654321" || !body.Items[0].Dependencies[0].Satisfied ||
		len(body.Items[0].ChildJobs) != 1 || body.Items[0].ChildJobs[0].JobID != "dsh-child-1" ||
		body.Items[0].Validation.State != app.TaskValidationPending ||
		body.Items[0].ResultReview == nil || body.Items[0].ResultReview.State != "pending" || body.Items[0].ResultReview.SourceTaskID != value.ID ||
		body.Items[0].ResultReview.TriggerMessageID == nil || *body.Items[0].ResultReview.TriggerMessageID != triggerMessageID {
		t.Fatalf("task summary counts and K2 projection = %#v", body.Items)
	}
}

func TestTaskValidationSummaryDefaultsPendingAndRejectsUnknownState(t *testing.T) {
	current := apiTestTask()
	response, err := toTaskResponse(app.TaskDetails{Task: current})
	if err != nil || response.Validation.State != app.TaskValidationPending {
		t.Fatalf("task validation = %#v, err=%v; want pending until trusted review exists", response.Validation, err)
	}
	for _, state := range []app.TaskValidationState{
		app.TaskValidationPending, app.TaskValidationPass, app.TaskValidationPassNotes, app.TaskValidationFail,
	} {
		response, err := toTaskResponse(app.TaskDetails{Task: current, Validation: app.TaskValidationSummary{State: state}})
		if err != nil || response.Validation.State != state {
			t.Fatalf("task validation state %q = %#v, err=%v", state, response.Validation, err)
		}
	}
	if _, err := toTaskResponse(app.TaskDetails{Task: current, Validation: app.TaskValidationSummary{State: "verified"}}); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("unknown task validation state err=%v, want internal error", err)
	}
}

func TestTaskValidationEvidenceIsDetailOnlyAndBoundToResult(t *testing.T) {
	current := apiTestTask()
	current.Status = task.StatusCompleted
	currentRevision, desiredRevision := int64(2), int64(2)
	current.CurrentRevision, current.DesiredRevision = &currentRevision, &desiredRevision
	current.EventSequence = 9
	current.Result = "Changed file and verified it."
	digest := sha256.Sum256([]byte(current.Result))
	evidence := &app.TaskValidationEvidenceRecord{
		TaskRevision: currentRevision, EventSequence: 7, ResultSHA256: hex.EncodeToString(digest[:]),
		Claims: []app.TaskValidationEvidenceClaimRecord{{ID: "c1", StartByte: 0, EndByte: int32(len(current.Result)), EvidenceRefs: []app.TaskValidationEvidenceRefRecord{
			{Kind: app.TaskValidationEvidenceAction, ID: "s1234567", TaskRevision: currentRevision, Sequence: 4, CallID: "call-4"},
			{Kind: app.TaskValidationEvidenceSideEffect, ID: "a1234567", TaskRevision: currentRevision, Sequence: 5, CallID: "write-1"},
		}}},
	}
	response, err := toTaskResponse(app.TaskDetails{Task: current, ValidationEvidence: evidence})
	if err != nil || response.ValidationDetail == nil || response.ValidationDetail.EventSequence != 7 {
		t.Fatalf("task validation evidence response = %#v, err=%v", response.ValidationDetail, err)
	}
	encoded, err := json.Marshal(response)
	if err != nil || !strings.Contains(string(encoded), `"validation_detail"`) || !strings.Contains(string(encoded), `"result_sha256"`) ||
		!strings.Contains(string(encoded), `"call_id":"write-1"`) {
		t.Fatalf("task detail omitted validation evidence: %s err=%v", encoded, err)
	}
	summary, err := toTaskSummaryResponseWithK2(current, app.TaskK2Projection{})
	if err != nil {
		t.Fatal(err)
	}
	summaryJSON, err := json.Marshal(summary)
	if err != nil || strings.Contains(string(summaryJSON), `"validation_detail"`) {
		t.Fatalf("Task summary unexpectedly includes evidence detail: %s err=%v", summaryJSON, err)
	}
	evidence.TaskRevision = 1
	if _, err := toTaskResponse(app.TaskDetails{Task: current, ValidationEvidence: evidence}); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("stale Task validation evidence error = %v, want internal", err)
	}
}

func TestTaskResponseCarriesHarnessWaitOutcome(t *testing.T) {
	value := apiTestTask()
	value.Status = task.StatusQueued
	value.WaitingReason = "harness_wait"
	revision := int64(0)
	value.CurrentRevision = &revision
	value.DesiredRevision = &revision
	nextCheck := time.Now().UTC().Add(15 * time.Minute)
	details := app.TaskDetails{Task: value, HarnessWait: &app.TaskHarnessWaitOutcome{
		TaskID: "q1234567", TaskRevision: 0, WaitSeq: 1,
		Reason: "waiting for the external report job", ExternalRef: "report-job-1",
		NextCheckAt: nextCheck, OnExpiry: app.TaskHarnessWaitOnExpiryDeliverPartial,
		State: app.TaskHarnessWaitStateWaiting,
	}}
	response, err := toTaskResponse(details)
	if err != nil {
		t.Fatalf("Task response with harness wait outcome: %v", err)
	}
	if response.HarnessWait == nil || response.HarnessWait.Reason != "waiting for the external report job" ||
		response.HarnessWait.ExternalRef != "report-job-1" || !response.HarnessWait.NextCheckAt.Equal(nextCheck) ||
		response.HarnessWait.WaitSeq != 1 || response.HarnessWait.OnExpiry != "deliver_partial" {
		t.Fatalf("Task harness wait outcome = %#v", response.HarnessWait)
	}
	encoded, err := json.Marshal(response)
	if err != nil || !strings.Contains(string(encoded), `"harness_wait"`) || !strings.Contains(string(encoded), `"next_check_at"`) {
		t.Fatalf("Task response JSON omitted harness wait outcome: %s err=%v", encoded, err)
	}
}

func TestTaskResponseRejectsHarnessWaitOutcomeForAnotherTask(t *testing.T) {
	value := apiTestTask()
	value.Status = task.StatusQueued
	value.WaitingReason = "harness_wait"
	revision := int64(0)
	value.CurrentRevision = &revision
	value.DesiredRevision = &revision
	details := app.TaskDetails{Task: value, HarnessWait: &app.TaskHarnessWaitOutcome{
		TaskID: "q7654321", TaskRevision: 0, WaitSeq: 1, Reason: "waiting for the external report job",
		NextCheckAt: time.Now().UTC().Add(15 * time.Minute), OnExpiry: app.TaskHarnessWaitOnExpiryDeliverPartial,
		State: app.TaskHarnessWaitStateWaiting,
	}}
	if _, err := toTaskResponse(details); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("harness wait outcome for another task: err=%v, want internal", err)
	}
}

func TestTaskSummaryCarriesSafeWaitReason(t *testing.T) {
	value := apiTestTask()
	value.Status = task.StatusWaitingUser
	value.WaitingReason = "model_budget_capacity"
	response, err := toTaskSummaryResponseWithK2(value, app.TaskK2Projection{})
	if err != nil || response.WaitingReason == nil || *response.WaitingReason != value.WaitingReason {
		t.Fatalf("Task summary wait reason = %v, err=%v; want %q", response.WaitingReason, err, value.WaitingReason)
	}
	encoded, err := json.Marshal(response)
	if err != nil || !strings.Contains(string(encoded), `"waiting_reason":"model_budget_capacity"`) {
		t.Fatalf("Task summary JSON omitted safe wait reason: %s err=%v", encoded, err)
	}
}

func TestGetTaskConversationTarget(t *testing.T) {
	for _, tt := range []struct {
		name, projectID, expectedKind string
		restricted, notFound          bool
	}{
		{name: "personal", expectedKind: "personal"},
		{name: "project", projectID: "j1234567", expectedKind: "project"},
		{name: "restricted status", projectID: "j1234567", restricted: true},
		{name: "revoked membership", projectID: "j1234567", notFound: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			current := apiTestTask()
			current.ProjectID = tt.projectID
			service := &taskServiceStub{getDetails: &app.TaskDetails{Task: current, ReadRestricted: tt.restricted}}
			if tt.notFound {
				service.err = domain.NewError(domain.CodeNotFound, "task not found")
			}
			engine := taskAPIRouter(service, nil)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+current.ID, nil))
			var body struct {
				Target *taskConversationTargetResponse `json:"conversation_target"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if tt.notFound {
				if response.Code != http.StatusNotFound || body.Target != nil {
					t.Fatalf("revoked reader got status=%d target=%#v", response.Code, body.Target)
				}
				return
			}
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if tt.expectedKind == "" {
				if body.Target != nil {
					t.Fatalf("unexpected target %#v", body.Target)
				}
				return
			}
			want := taskConversationTargetResponse{Kind: tt.expectedKind,
				ConversationID: current.ConversationID, ProjectID: tt.projectID}
			if body.Target == nil || *body.Target != want {
				t.Fatalf("target=%#v, want %#v", body.Target, want)
			}
		})
	}
}

func TestGetTaskRouteDoesNotCacheValidationDetails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	current := apiTestTask()
	service := &taskServiceStub{getDetails: &app.TaskDetails{Task: current}}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: current.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession})
		c.Next()
	})
	(&api{}).registerTasks(engine.Group("/api"), service)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+current.ID, nil))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Task detail response status=%d cache-control=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
}

func TestTaskDetailMapsDependenciesChildJobsAndResultReview(t *testing.T) {
	current := apiTestTask()
	replyMessageID := "m1234567"
	triggerMessageID := "m2345678"
	view, err := toTaskResponse(app.TaskDetails{
		Task:         current,
		Dependencies: []app.Dependency{{TaskID: "q7654321", RequiredRevision: 2, TaskStatus: task.StatusCompleted, Satisfied: true}},
		ChildJobs:    []app.ChildJob{{JobID: "dsh-child-1", TaskStepID: "s1234567", Title: "Research", TaskRevision: 3, Status: task.StepRunning}},
		ResultReview: &app.ResultReview{
			State: "published", SourceTaskID: current.ID, SourceTaskRevision: 3, SourceEventSequence: 9,
			TriggerMessageID: &triggerMessageID, ReplyMessageID: &replyMessageID,
		},
	})
	if err != nil || len(view.Dependencies) != 1 || view.Dependencies[0] != (taskDependencyResponse{
		TaskID: "q7654321", RequiredRevision: 2, TaskStatus: task.StatusCompleted, Satisfied: true,
	}) || len(view.ChildJobs) != 1 || view.ChildJobs[0] != (taskChildJobResponse{
		JobID: "dsh-child-1", TaskStepID: "s1234567", Title: "Research", TaskRevision: 3, Status: task.StepRunning,
	}) || view.ResultReview == nil || view.ResultReview.State != "published" ||
		view.ResultReview.SourceTaskID != current.ID || view.ResultReview.SourceTaskRevision != 3 ||
		view.ResultReview.SourceEventSequence != 9 || view.ResultReview.TriggerMessageID == nil ||
		*view.ResultReview.TriggerMessageID != triggerMessageID || view.ResultReview.ReplyMessageID == nil || *view.ResultReview.ReplyMessageID != replyMessageID {
		t.Fatalf("coordination detail response = %#v, err=%v", view, err)
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Dependencies []json.RawMessage `json:"dependencies"`
		ChildJobs    []json.RawMessage `json:"child_jobs"`
		ResultReview struct {
			TriggerMessageID *string `json:"trigger_message_id"`
			ReplyMessageID   *string `json:"reply_message_id"`
		} `json:"result_review"`
	}
	if err := json.Unmarshal(encoded, &body); err != nil || len(body.Dependencies) != 1 || len(body.ChildJobs) != 1 ||
		body.ResultReview.TriggerMessageID == nil || *body.ResultReview.TriggerMessageID != triggerMessageID ||
		body.ResultReview.ReplyMessageID == nil || *body.ResultReview.ReplyMessageID != replyMessageID {
		t.Fatalf("coordination detail JSON = %s, err=%v", encoded, err)
	}

	view, err = toTaskResponse(app.TaskDetails{Task: current, ResultReview: &app.ResultReview{
		State: "pending", SourceTaskID: current.ID, SourceTaskRevision: 0, SourceEventSequence: 1,
	}})
	if err != nil || view.ResultReview == nil || view.ResultReview.TriggerMessageID != nil || view.ResultReview.ReplyMessageID != nil {
		t.Fatalf("null review reply message = %#v, err=%v", view.ResultReview, err)
	}
	encoded, err = json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), `"trigger_message_id":null`) || !strings.Contains(string(encoded), `"reply_message_id":null`) {
		t.Fatalf("nullable review message IDs JSON = %s, err=%v", encoded, err)
	}
}

func TestTaskDetailRejectsInvalidCoordinationFields(t *testing.T) {
	base := func() app.TaskDetails {
		current := apiTestTask()
		return app.TaskDetails{
			Task:         current,
			Dependencies: []app.Dependency{{TaskID: "q7654321", RequiredRevision: 2, TaskStatus: task.StatusRunning}},
			ChildJobs:    []app.ChildJob{{JobID: "dsh-child-1", TaskStepID: "s1234567", Title: "Research", TaskRevision: 3, Status: task.StepRunning}},
			ResultReview: &app.ResultReview{State: "processing", SourceTaskID: current.ID, SourceTaskRevision: 3, SourceEventSequence: 9},
		}
	}
	cases := []struct {
		name   string
		mutate func(*app.TaskDetails)
	}{
		{"dependency task id", func(v *app.TaskDetails) { v.Dependencies[0].TaskID = "bad" }},
		{"dependency revision", func(v *app.TaskDetails) { v.Dependencies[0].RequiredRevision = -1 }},
		{"dependency status", func(v *app.TaskDetails) { v.Dependencies[0].TaskStatus = "unknown" }},
		{"child job id", func(v *app.TaskDetails) { v.ChildJobs[0].JobID = "" }},
		{"child job id length", func(v *app.TaskDetails) { v.ChildJobs[0].JobID = strings.Repeat("a", 129) }},
		{"child step id", func(v *app.TaskDetails) { v.ChildJobs[0].TaskStepID = "bad" }},
		{"child task revision", func(v *app.TaskDetails) { v.ChildJobs[0].TaskRevision = -1 }},
		{"child status", func(v *app.TaskDetails) { v.ChildJobs[0].Status = "unknown-status" }},
		{"review state", func(v *app.TaskDetails) { v.ResultReview.State = "unknown" }},
		{"review source task id", func(v *app.TaskDetails) { v.ResultReview.SourceTaskID = "bad" }},
		{"review source revision", func(v *app.TaskDetails) { v.ResultReview.SourceTaskRevision = -1 }},
		{"review event sequence", func(v *app.TaskDetails) { v.ResultReview.SourceEventSequence = 0 }},
		{"review trigger message id", func(v *app.TaskDetails) { invalid := "bad"; v.ResultReview.TriggerMessageID = &invalid }},
		{"review reply message id", func(v *app.TaskDetails) { invalid := "bad"; v.ResultReview.ReplyMessageID = &invalid }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			value := base()
			test.mutate(&value)
			if _, err := toTaskResponse(value); domain.CodeOf(err) != domain.CodeInternal {
				t.Fatalf("invalid coordination data error = %v, want internal", err)
			}
		})
	}
}

func TestGetTaskIncludesSnapshotEventSequence(t *testing.T) {
	taskValue := apiTestTask()
	taskValue.EventSequence = 42
	service := &taskServiceStub{getDetails: &app.TaskDetails{Task: taskValue}}
	engine := taskAPIRouter(service, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+taskValue.ID, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET task status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		EventSequence int64 `json:"event_sequence"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.EventSequence != taskValue.EventSequence {
		t.Fatalf("event_sequence=%d, want %d", body.EventSequence, taskValue.EventSequence)
	}

	taskValue.EventSequence = -1
	service.getDetails.Task = taskValue
	response = httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+taskValue.ID, nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("negative event_sequence status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestTaskReadRoutesPassAuthenticatedPrincipal(t *testing.T) {
	other := identity.Principal{UserID: "u7654321", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t7654321"}
	service := &taskServiceStub{err: domain.NewError(domain.CodeNotFound, "task not found")}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, other)
		c.Next()
	})
	(&api{}).registerTasks(engine.Group("/api"), service)

	for _, path := range []string{"/api/tasks/q1234567", "/api/tasks/q1234567/events"} {
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("GET %s response=%d body=%s", path, response.Code, response.Body.String())
		}
	}
	if service.getPrincipal.UserID != other.UserID || service.getPrincipal.Kind != other.Kind || service.getPrincipal.TokenID != other.TokenID ||
		service.eventPrincipal.UserID != other.UserID || service.eventPrincipal.Kind != other.Kind || service.eventPrincipal.TokenID != other.TokenID {
		t.Fatalf("task read principals were not preserved: get=%+v events=%+v", service.getPrincipal, service.eventPrincipal)
	}
}

func TestTaskResponseIncludesPendingStopAndUnsettledOperations(t *testing.T) {
	now := time.Now().UTC()
	current := apiTestTask()
	current.Status = task.StatusCancelling
	view, err := toTaskResponse(app.TaskDetails{
		Task: current,
		StopRequest: &task.StopRequest{
			ID: "x1234567", TaskID: current.ID, Action: task.ActionCancel,
			Status: task.StopRequestPending, SafeAfter: now,
		},
		StopOperationIDs: []string{"o1234567"},
	})
	if err != nil || view.StopRequest == nil || view.StopRequest.ID != "x1234567" ||
		view.StopRequest.Status != task.StopRequestPending || len(view.StopRequest.UnsettledOperationIDs) != 1 || view.StopRequest.UnsettledOperationIDs[0] != "o1234567" {
		t.Fatalf("pending stop response = %#v, err=%v", view.StopRequest, err)
	}
	view, err = toTaskResponse(app.TaskDetails{
		Task: current,
		StopRequest: &task.StopRequest{
			ID: "x1234567", TaskID: current.ID, Action: task.ActionCancel,
			Status: task.StopRequestCompleted, SafeAfter: now,
		},
		StopOperationIDs: []string{"o1234567"},
	})
	if err == nil || view.StopRequest != nil {
		t.Fatalf("completed stop must not include unrelated unsettled operations: %#v err=%v", view.StopRequest, err)
	}
}

func TestTaskResponseAcceptsRevokedStatusOnlyTaskSnapshot(t *testing.T) {
	current := apiTestTask()
	current.Status = task.StatusCancelling
	current.Result = ""
	current.CurrentStep = ""
	view, err := toTaskResponse(app.TaskDetails{Task: current})
	if err != nil || view.Status != task.StatusCancelling || view.ModelID != current.ModelID || view.ExecutionLocation != current.ExecutionLocation ||
		view.Budget.ActiveSeconds != current.Budget.ActiveSeconds || view.Budget.ToolCalls != current.Budget.ToolCalls ||
		view.Budget.ModelTokens != current.Budget.ModelTokens || view.Result != nil || len(view.Steps) != 0 || len(view.Artifacts) != 0 {
		t.Fatalf("revoked status-only Task response = %#v, err=%v", view, err)
	}
}

func TestTaskListRejectsInvalidAndDuplicatePageLimits(t *testing.T) {
	for _, target := range []string{"/api/tasks?limit=101", "/api/tasks?limit=10&limit=20"} {
		service := &taskServiceStub{}
		engine := taskAPIRouter(service, nil)
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusBadRequest || service.listCalls != 0 {
			t.Errorf("%s status=%d list calls=%d body=%s", target, response.Code, service.listCalls, response.Body.String())
		}
	}
}

func TestTaskListReturnsNullCursorAndEmptyItems(t *testing.T) {
	engine := taskAPIRouter(&taskServiceStub{}, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	var body struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor json.RawMessage   `json:"next_cursor"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || body.Items == nil || string(body.NextCursor) != "null" {
		t.Fatalf("status=%d items=%#v next_cursor=%s", response.Code, body.Items, body.NextCursor)
	}
}

func TestSubmitTaskCannotAttachDirectlyToConversation(t *testing.T) {
	service := &taskServiceStub{}
	request := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(
		`{"model_id":"model-a","objective":"do the next step","conversation_id":"c1234567"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "independent-task-001")
	response := httptest.NewRecorder()
	taskAPIRouter(service, nil).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || service.submitCalls != 0 {
		t.Fatalf("direct conversation Task submission returned %d with %d service calls: %s", response.Code, service.submitCalls, response.Body.String())
	}
}

func TestConversationMessageRequiresMatchingIdempotencyKey(t *testing.T) {
	service := &taskServiceStub{}
	request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/messages", strings.NewReader(`{"client_message_id":"message-0001","content":"继续"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "different-key-0001")
	request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
	request.Header.Set("X-Morde-Actor-ID", "u1234567")
	response := httptest.NewRecorder()
	taskAPIRouter(service, nil).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || service.submitCalls != 0 || service.acceptCalls != 0 {
		t.Fatalf("mismatched idempotency key = %d submit=%d accept=%d: %s", response.Code, service.submitCalls, service.acceptCalls, response.Body.String())
	}
}

func TestConversationMessageIsAcceptedBeforeRouting(t *testing.T) {
	service := &taskServiceStub{acceptReplayed: true}
	request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/messages", strings.NewReader("{\"client_message_id\":\"message-0001\",\"previous_client_message_id\":\"message-0000\",\"reference_task_id\":\"q1234567\",\"host_id\":\"h1234567\",\"workspace_id\":\"w1234567\",\"change_task_target\":true,\"mcp_connector_ids\":[\"kbbbbbbb\"],\"client_attachment_ids\":[\"client-file-0001\"],\"application_id\":\"wechat\",\"model_id\":\"model-a\",\"time_zone\":\"Asia/Shanghai\",\"content\":\"hello\"}"))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "message-0001")
	request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
	request.Header.Set("X-Morde-Actor-ID", "u1234567")
	response := httptest.NewRecorder()
	taskAPIRouter(service, nil).ServeHTTP(response, request)
	var body acceptedConversationMessageResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusAccepted ||
		service.acceptCalls != 1 || service.submitCalls != 0 || service.acceptedConversationID != "c1234567" ||
		service.acceptCommand.ServiceInstanceID != "11111111-1111-4111-8111-111111111111" ||
		service.acceptCommand.IdempotencyKey != "message-0001" || service.acceptCommand.ClientMessageID != "message-0001" ||
		service.acceptCommand.PreviousClientMessageID != "message-0000" || service.acceptCommand.ReferenceTaskID != "q1234567" ||
		service.acceptCommand.HostID != "h1234567" || service.acceptCommand.WorkspaceID != "w1234567" ||
		!service.acceptCommand.ChangeTaskTarget ||
		len(service.acceptCommand.MCPConnectorIDs) != 1 || service.acceptCommand.MCPConnectorIDs[0] != "kbbbbbbb" ||
		len(service.acceptCommand.ClientAttachmentIDs) != 1 || service.acceptCommand.ClientAttachmentIDs[0] != "client-file-0001" ||
		service.acceptCommand.ApplicationID != "wechat" || service.acceptCommand.ModelID != "model-a" || service.acceptCommand.TimeZone != "Asia/Shanghai" ||
		service.acceptCommand.Content != "hello" || body.Message.ID != "m1234567" ||
		body.Message.ClientMessageID != "message-0001" || body.Message.TaskID != "" ||
		body.Message.ConversationID != "c1234567" || body.Message.RoutingStatus != conversation.RoutingPending ||
		body.Message.DeliveryStatus != conversation.DeliveryPending || !body.Replayed {
		t.Fatalf("accept conversation message: status=%d body=%s response=%#v service=%#v err=%v", response.Code, response.Body.String(), body, service, err)
	}
}

func TestOversizedConversationMessageIsRejectedBeforeAcceptance(t *testing.T) {
	service := &taskServiceStub{}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"})
		c.Next()
	})
	handler := &api{options: Options{APIMaxBodyBytes: 128}}
	group := engine.Group("/api", handler.limitBody)
	handler.registerConversations(group, nil, service)

	body := `{"client_message_id":"message-0001","content":"` + strings.Repeat("x", 200) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/messages", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "message-0001")
	request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
	request.Header.Set("X-Morde-Actor-ID", "u1234567")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge || service.acceptCalls != 0 || service.submitCalls != 0 {
		t.Fatalf("oversized conversation message = %d, accept calls=%d submit calls=%d: %s",
			response.Code, service.acceptCalls, service.submitCalls, response.Body.String())
	}
}

func TestConversationMessageExpiredSessionDoesNotAcceptAndReloginReplaysStableID(t *testing.T) {
	const (
		conversationID  = "c1234567"
		clientMessageID = "message-expired-0001"
		instanceID      = "11111111-1111-4111-8111-111111111111"
	)
	body := `{"client_message_id":"message-expired-0001","content":"继续"}`
	path := "/api/conversations/" + conversationID + "/messages"
	cookie := &http.Cookie{Name: portalCookieName, Value: sessionCredential()}
	newRequest := func(router *gin.Engine) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		request.Host = "portal.example.test"
		request.RemoteAddr = "192.0.2.1:12345"
		request.AddCookie(cookie)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://portal.example.test")
		request.Header.Set("X-Morde-Actor-ID", testUserID)
		request.Header.Set("X-Morde-Service-Instance-ID", instanceID)
		request.Header.Set("Idempotency-Key", clientMessageID)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	expiredService := &taskServiceStub{}
	expired := newServices()
	expired.tasks = expiredService
	expired.verifier = verifierStub{err: domain.NewError(domain.CodeUnauthenticated, "session expired")}
	expiredResponse := newRequest(newRouter(t, expired, Options{}))
	if expiredResponse.Code != http.StatusUnauthorized || expiredService.acceptCalls != 0 {
		t.Fatalf("expired session message = %d accept_calls=%d: %s", expiredResponse.Code, expiredService.acceptCalls, expiredResponse.Body)
	}

	reloggedService := &taskServiceStub{acceptReplayed: true}
	relogged := newServices()
	relogged.tasks = reloggedService
	reloggedResponse := newRequest(newRouter(t, relogged, Options{}))
	var accepted acceptedConversationMessageResponse
	if err := json.Unmarshal(reloggedResponse.Body.Bytes(), &accepted); err != nil ||
		reloggedResponse.Code != http.StatusAccepted || reloggedService.acceptCalls != 1 ||
		accepted.Message.ClientMessageID != clientMessageID || !accepted.Replayed {
		t.Fatalf("relogin retry = status %d accepted=%+v accept_calls=%d err=%v body=%s",
			reloggedResponse.Code, accepted, reloggedService.acceptCalls, err, reloggedResponse.Body)
	}
}

func TestConversationTaskSubmissionRouteIsRemoved(t *testing.T) {
	service := &taskServiceStub{}
	request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/tasks", strings.NewReader(`{}`))
	response := httptest.NewRecorder()
	taskAPIRouter(service, nil).ServeHTTP(response, request)
	if response.Code != http.StatusNotFound || service.submitCalls != 0 || service.acceptCalls != 0 {
		t.Fatalf("removed conversation Task route returned %d, submit calls=%d, accept calls=%d", response.Code, service.submitCalls, service.acceptCalls)
	}
}

func TestConversationActiveTasksIncludesCursor(t *testing.T) {
	value := apiTestTask()
	value.EventSequence = 7
	service := &taskServiceStub{conversationTasks: app.TaskPage{
		Items: []task.Task{value}, NextCursor: "next",
		PendingCount: 2,
		K2Projections: map[string]app.TaskK2Projection{value.ID: {
			Dependencies: []app.Dependency{{TaskID: "q7654321", RequiredRevision: 2, TaskStatus: task.StatusRunning}},
			ChildJobs:    []app.ChildJob{{JobID: "dsh-child-2", TaskStepID: "s1234568", Title: "Draft", TaskRevision: 1, Status: task.StepSucceeded}},
			ResultReview: &app.ResultReview{State: "published", SourceTaskID: value.ID, SourceTaskRevision: 1, SourceEventSequence: 7},
		}},
	}}
	response := httptest.NewRecorder()
	taskAPIRouter(service, nil).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/tasks?limit=1", nil))
	var body struct {
		Items []struct {
			taskSummaryResponse
			EventSequence int64 `json:"event_sequence"`
		} `json:"items"`
		NextCursor   string `json:"next_cursor"`
		PendingCount int64  `json:"pending_count"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK ||
		service.conversationTaskID != "c1234567" || service.conversationTaskView != app.ConversationTaskViewActive || len(body.Items) != 1 || body.Items[0].ID != value.ID ||
		body.Items[0].EventSequence != 7 || body.NextCursor != "next" || len(body.Items[0].Dependencies) != 1 ||
		body.Items[0].Dependencies[0].TaskStatus != task.StatusRunning || len(body.Items[0].ChildJobs) != 1 ||
		body.Items[0].ChildJobs[0].TaskRevision != 1 || body.PendingCount != 2 || body.Items[0].ResultReview == nil ||
		body.Items[0].ResultReview.State != "published" {
		t.Fatalf("active tasks response=%d body=%s err=%v", response.Code, response.Body.String(), err)
	}
}

func TestConversationTasksAcceptsRecentViewAndRejectsInvalidViews(t *testing.T) {
	service := &taskServiceStub{conversationTasks: app.TaskPage{Items: []task.Task{apiTestTask()}}}
	engine := taskAPIRouter(service, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/tasks?view=recent", nil))
	if response.Code != http.StatusOK || service.conversationTaskView != app.ConversationTaskViewRecent {
		t.Fatalf("recent tasks response=%d view=%q body=%s", response.Code, service.conversationTaskView, response.Body.String())
	}
	response = httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/tasks?view=panel", nil))
	if response.Code != http.StatusOK || service.conversationTaskView != app.ConversationTaskViewPanel {
		t.Fatalf("panel tasks response=%d view=%q body=%s", response.Code, service.conversationTaskView, response.Body.String())
	}
	calls := service.conversationTaskCalls
	response = httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/conversations/c1234567/tasks?view=all", nil))
	if response.Code != http.StatusBadRequest || service.conversationTaskCalls != calls {
		t.Fatalf("invalid view response=%d list calls=%d want=%d body=%s", response.Code, service.conversationTaskCalls, calls, response.Body.String())
	}
}

func TestTaskApprovalListReturnsAuthorizedSnapshotShapeAndFilter(t *testing.T) {
	now := time.Now().UTC()
	service := &taskServiceStub{approvalPage: app.TaskApprovalPage{
		Items: []app.TaskApproval{{TaskID: "q1234567", ConversationID: "c1234567", ProjectID: "j1234567", HostID: "h1234567",
			TaskStatus: task.StatusWaitingUser, TaskEventSeq: 9, TaskUpdatedAt: now,
			Request: task.PendingRequest{ID: "r1234567", TaskID: "q1234567", Version: 2, Kind: "approval", Title: "Confirm access",
				Object: "Workspace", Content: "Read selected file", Impact: "File content may be disclosed", Status: task.PendingRequestApproved,
				Decision: task.PendingDecisionApprove, CreatedAt: now, RespondedAt: &now}}}, NextCursor: "next", PendingCount: 3,
	}}
	engine := taskAPIRouter(service, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/me/task-approvals?conversation_id=c1234567&limit=1", nil))
	var body taskApprovalPageResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || service.approvalCalls != 1 ||
		response.Header().Get("Cache-Control") != "private, no-store" || response.Header().Get("Pragma") != "no-cache" ||
		service.approvalConversationID != "c1234567" || len(body.Items) != 1 || body.NextCursor == nil || *body.NextCursor != "next" || body.PendingCount != 3 ||
		body.Items[0].Approval.Status != "approved" || body.Items[0].Approval.Decision != task.PendingDecisionApprove || body.Items[0].ProjectID == nil ||
		*body.Items[0].ProjectID != "j1234567" || body.Items[0].TaskEventSequence != 9 || strings.Contains(response.Body.String(), "request_hash") || strings.Contains(response.Body.String(), "tool_name") {
		t.Fatalf("task approvals = %d %s page=%#v err=%v", response.Code, response.Body.String(), body, err)
	}
}

func TestTaskApprovalSnapshotReturnsExpiredStatusForPastPendingRequest(t *testing.T) {
	now := time.Now().UTC()
	expiresAt := now.Add(-time.Minute)
	value := app.TaskApproval{
		TaskID: "q1234567", ConversationID: "c1234567", TaskStatus: task.StatusWaitingUser, TaskEventSeq: 2, TaskUpdatedAt: now,
		Request: task.PendingRequest{ID: "r1234567", TaskID: "q1234567", Version: 1, Kind: "approval", Title: "Confirm access",
			Object: "Workspace", Content: "Read selected file", Impact: "File content may be disclosed", Status: task.PendingRequestPending,
			CreatedAt: now.Add(-2 * time.Minute), ExpiresAt: &expiresAt},
	}
	response, err := toTaskApprovalResponse(value)
	if err != nil || response.Approval.Status != string(task.PendingRequestExpired) || response.Approval.Decision != "" {
		t.Fatalf("expired pending snapshot = %#v err=%v", response, err)
	}
}

func TestTaskApprovalSnapshotIncludesEvidenceFields(t *testing.T) {
	now := time.Now().UTC()
	totalCost := int64(12345)
	value := app.TaskApproval{
		TaskID: "q1234567", ConversationID: "c1234567", TaskStatus: task.StatusWaitingUser, TaskEventSeq: 2, TaskUpdatedAt: now,
		Request: task.PendingRequest{ID: "r1234567", TaskID: "q1234567", Version: 1, Kind: "approval", Title: "Confirm access",
			Object: "Workspace", Content: "Read selected file", Impact: "File content may be disclosed", Status: task.PendingRequestPending,
			CreatedAt: now, EvidencePointer: "step:s1234567", ThisCostMicros: nil, TotalCostMicros: &totalCost,
			TriggerRule:          task.ApprovalTriggerExternalMCPTool,
			RejectionConsequence: "If you reject, the service is not called and the task stops at this step."},
	}
	response, err := toTaskApprovalResponse(value)
	if err != nil {
		t.Fatal(err)
	}
	approval := response.Approval
	if approval.EvidencePointer != "step:s1234567" || approval.ThisCostMicros != nil ||
		approval.TotalCostMicros == nil || *approval.TotalCostMicros != totalCost ||
		approval.TriggerRule != task.ApprovalTriggerExternalMCPTool ||
		approval.RejectionConsequence != "If you reject, the service is not called and the task stops at this step." {
		t.Fatalf("approval snapshot evidence fields = %#v", approval)
	}
	encoded, err := json.Marshal(approval)
	if err != nil || !strings.Contains(string(encoded), `"this_cost_micros":null`) ||
		!strings.Contains(string(encoded), `"total_cost_micros":12345`) {
		t.Fatalf("approval snapshot evidence JSON = %s, err=%v", encoded, err)
	}
}

func TestConversationActiveTasksResumeEachTaskFromItsOwnEventCursor(t *testing.T) {
	conversationID := "c1234567"
	taskIDs := []string{"q1234567", "q7654321"}
	messageIDs := []string{"m1234567", "m7654321"}
	turnIDs := []string{"s1234567", "s7654321"}
	cursors := []int64{7, 12}
	now := time.Now().UTC()
	tasks := make([]task.Task, len(taskIDs))
	resumeEvents := make(map[string]task.Event, len(taskIDs))
	for i, taskID := range taskIDs {
		value := apiTestTask()
		value.ID, value.ConversationID, value.EventSequence = taskID, conversationID, cursors[i]
		tasks[i] = value
		payload, err := json.Marshal(map[string]string{
			"role": "assistant", "message_id": messageIDs[i], "turn_id": turnIDs[i], "delta": "resumed answer",
		})
		if err != nil {
			t.Fatal(err)
		}
		resumeEvents[taskID] = task.Event{TaskID: taskID, Sequence: cursors[i] + 1, Type: "task.message", Payload: payload, CreatedAt: now}
	}
	service := &conversationRecoveryTaskServiceStub{
		taskServiceStub: &taskServiceStub{},
		activePage:      app.TaskPage{Items: tasks}, resumeEvents: resumeEvents,
	}
	engine := taskAPIRouter(service, nil)
	discovery := httptest.NewRecorder()
	engine.ServeHTTP(discovery, httptest.NewRequest(http.MethodGet, "/api/conversations/"+conversationID+"/tasks", nil))
	var recovered struct {
		Items []struct {
			ID            string `json:"id"`
			EventSequence int64  `json:"event_sequence"`
		} `json:"items"`
	}
	if err := json.Unmarshal(discovery.Body.Bytes(), &recovered); err != nil || discovery.Code != http.StatusOK || len(recovered.Items) != len(taskIDs) {
		t.Fatalf("discover active conversation tasks: status=%d body=%s err=%v", discovery.Code, discovery.Body.String(), err)
	}

	for i, item := range recovered.Items {
		if item.ID != taskIDs[i] || item.EventSequence != cursors[i] {
			t.Fatalf("discovered task %d=%+v, want id=%s cursor=%d", i, item, taskIDs[i], cursors[i])
		}
		request := httptest.NewRequest(http.MethodGet, "/api/tasks/"+item.ID+"/events", nil)
		request.Header.Set("Last-Event-ID", strconv.FormatInt(item.EventSequence, 10))
		requestContext, cancel := context.WithCancel(request.Context())
		request = request.WithContext(requestContext)
		timer := time.AfterFunc(30*time.Millisecond, cancel)
		response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		engine.ServeHTTP(response, request)
		timer.Stop()
		cancel()
		resumed := resumeEvents[item.ID]
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "id: "+strconv.FormatInt(resumed.Sequence, 10)) ||
			strings.Contains(response.Body.String(), "resumed answer") ||
			service.resumedTaskIDs[i] != item.ID || service.resumeAfter[i] != item.EventSequence {
			t.Fatalf("resume task %s after %d: status=%d target=%v cursor=%v body=%s", item.ID, item.EventSequence,
				response.Code, service.resumedTaskIDs, service.resumeAfter, response.Body.String())
		}
	}
}

func TestConversationMessageRejectsLegacyFieldsAndInvalidRequest(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	for _, body := range []string{
		`{"client_message_id":"different-key","content":"hello"}`,
		`{"client_message_id":"retry-key-009","mode":"new","content":"hello"}`,
		`{"client_message_id":"retry-key-009","expected_task_id":"q1234567","content":"hello"}`,
		`{"client_message_id":"retry-key-009","input_revision":3,"content":"hello"}`,
		`{"client_message_id":"retry-key-009","attachment_ids":["pa_00000000000000000000000000000001"],"content":"hello"}`,
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/conversations/c1234567/messages", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "retry-key-009")
		request.Header.Set("X-Morde-Service-Instance-ID", "11111111-1111-4111-8111-111111111111")
		request.Header.Set("X-Morde-Actor-ID", "u1234567")
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || service.acceptCalls != 0 || service.submitCalls != 0 {
			t.Fatalf("invalid message body %s: status=%d accept_calls=%d submit_calls=%d", body, response.Code, service.acceptCalls, service.submitCalls)
		}
	}
}

func TestTaskMCPConnectorGrantRevokeUsesExpectedGrantVersion(t *testing.T) {
	service := &taskServiceStub{}
	engine := taskAPIRouter(service, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/tasks/q1234567/mcp-connectors/kaaaaaaa?expected_grant_version=3", nil))
	if response.Code != http.StatusNoContent || service.revokeCalls != 1 || service.revokeTaskID != "q1234567" ||
		service.revokeConnectorID != "kaaaaaaa" || service.revokeVersion != 3 {
		t.Fatalf("status=%d calls=%d revoke=(%s,%s,%d) body=%s", response.Code, service.revokeCalls,
			service.revokeTaskID, service.revokeConnectorID, service.revokeVersion, response.Body.String())
	}
	for _, query := range []string{"", "?expected_grant_version=0", "?expected_grant_version=1&expected_grant_version=2"} {
		invalid := httptest.NewRecorder()
		engine.ServeHTTP(invalid, httptest.NewRequest(http.MethodDelete, "/api/tasks/q1234567/mcp-connectors/kaaaaaaa"+query, nil))
		if invalid.Code != http.StatusBadRequest || service.revokeCalls != 1 {
			t.Errorf("query %q status=%d calls=%d body=%s", query, invalid.Code, service.revokeCalls, invalid.Body.String())
		}
	}
}

func TestTaskEventCursorParsingAndHeaderResume(t *testing.T) {
	for _, value := range []string{"", "-1", "+1", "1x", "9223372036854775808"} {
		if _, err := parseEventCursor(value); err == nil {
			t.Errorf("parseEventCursor(%q) succeeded", value)
		}
	}
	gin.SetMode(gin.TestMode)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=4", nil)
	context.Request.Header.Set("Last-Event-ID", "7")
	got, ok := eventCursor(context)
	if !ok || got != 7 {
		t.Fatalf("eventCursor() = %d, %t; want 7, true", got, ok)
	}
	context.Request = httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=9", nil)
	context.Request.Header.Set("Last-Event-ID", "7")
	got, ok = eventCursor(context)
	if !ok || got != 9 {
		t.Fatalf("eventCursor() = %d, %t; want 9, true", got, ok)
	}
}

func TestTaskEventsStreamOrderedSSEAndClearsWriteDeadline(t *testing.T) {
	service := &taskServiceStub{events: []task.Event{{
		TaskID: "q1234567", Sequence: 1, Type: "task.status", Payload: []byte(`{"status":"queued"}`), CreatedAt: time.Now().UTC(),
	}}}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil)
	requestContext, cancel := context.WithCancel(request.Context())
	request = request.WithContext(requestContext)
	timer := time.AfterFunc(25*time.Millisecond, cancel)
	defer func() {
		timer.Stop()
		cancel()
	}()
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.deadlineCalls != 1 {
		t.Fatalf("status=%d deadline calls=%d body=%s", response.Code, response.deadlineCalls, response.Body.String())
	}
	for _, expected := range []string{"id: 1", "event: task.status", `"sequence":1`, `"payload":{"status":"queued"}`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("SSE response missing %q: %s", expected, response.Body.String())
		}
	}
}

func TestTaskEventsResumeAfterLastEventIDWithoutStreamingAssistantContent(t *testing.T) {
	service := &taskServiceStub{events: []task.Event{{
		TaskID: "q1234567", Sequence: 8, Type: "task.message",
		Payload:   []byte(`{"role":"assistant","message_id":"m1234567","turn_id":"s1234567","delta":"Hello "}`),
		CreatedAt: time.Now().UTC(),
	}}}
	registry := prometheus.NewRegistry()
	engine := taskAPIRouterWithMetrics(service, nil, registry)
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events", nil)
	request.Header.Set("Last-Event-ID", "7")
	requestContext, cancel := context.WithCancel(request.Context())
	request = request.WithContext(requestContext)
	timer := time.AfterFunc(25*time.Millisecond, cancel)
	defer func() {
		timer.Stop()
		cancel()
	}()
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.eventAfter != 7 {
		t.Fatalf("status=%d after=%d body=%s", response.Code, service.eventAfter, response.Body.String())
	}
	for _, expected := range []string{"id: 8", "event: task.message", `"message_id":"m1234567"`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("resumed SSE response missing %q: %s", expected, response.Body.String())
		}
	}
	if strings.Contains(response.Body.String(), "Hello ") || strings.Contains(response.Body.String(), `"delta"`) {
		t.Fatalf("unreviewed assistant content was exposed in SSE: %s", response.Body.String())
	}
	if got := testWorkflowMetric(t, registry, "cloudhost_task_event_resume_requests_total", "result", "resumed").GetCounter().GetValue(); got != 1 {
		t.Fatalf("resumed event stream metric = %v, want 1", got)
	}
}

func TestTaskEventsPreserveUnknownSafeEnvelopeWithEmptyPayload(t *testing.T) {
	service := &taskServiceStub{events: []task.Event{{
		TaskID: "q1234567", Sequence: 9, Type: "task.future_update",
		Payload:   []byte(`{"secret":"must not be forwarded","status":"future"}`),
		CreatedAt: time.Now().UTC(),
	}}}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=8", nil)
	requestContext, cancel := context.WithCancel(request.Context())
	request = request.WithContext(requestContext)
	timer := time.AfterFunc(25*time.Millisecond, cancel)
	defer func() {
		timer.Stop()
		cancel()
	}()
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, request)
	body := response.Body.String()
	for _, expected := range []string{"id: 9", "event: task.future_update", `"sequence":9`, `"type":"task.future_update"`, `"payload":{}`} {
		if !strings.Contains(body, expected) {
			t.Errorf("unknown event SSE response missing %q: %s", expected, body)
		}
	}
	if response.Code != http.StatusOK || service.eventAfter != 8 || strings.Contains(body, "must not be forwarded") || strings.Contains(body, `"status":"future"`) {
		t.Fatalf("unknown event was rejected or payload leaked: status=%d after=%d body=%s", response.Code, service.eventAfter, body)
	}
}

func TestTaskEventsClosesAfterReplayingTerminalCursor(t *testing.T) {
	service := &taskServiceStub{eventStatus: task.StatusCompleted, eventCurrentSequence: 1, events: []task.Event{{
		TaskID: "q1234567", Sequence: 1, Type: "task.status", Payload: []byte(`{"status":"completed"}`), CreatedAt: time.Now().UTC(),
	}}}
	engine := taskAPIRouter(service, nil)
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil))
	if response.Code != http.StatusOK || service.eventCalls != 1 || !strings.Contains(response.Body.String(), "id: 1\nevent: task.status") {
		t.Fatalf("terminal replay status=%d calls=%d body=%s", response.Code, service.eventCalls, response.Body.String())
	}
}

func TestTaskEventsStopsEventSourceWhenTerminalCursorIsCurrent(t *testing.T) {
	service := &taskServiceStub{eventStatus: task.StatusCancelled, eventCurrentSequence: 7}
	engine := taskAPIRouter(service, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=7", nil))
	if response.Code != http.StatusNoContent || service.eventCalls != 1 || strings.Contains(response.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("terminal cursor status=%d calls=%d headers=%#v body=%s", response.Code, service.eventCalls, response.Header(), response.Body.String())
	}
}

func TestTaskEventsEmitsSnapshotWhenTerminalHistoryIsMissing(t *testing.T) {
	service := &taskServiceStub{eventStatus: task.StatusCompleted, eventCurrentSequence: 7}
	engine := taskAPIRouter(service, nil)
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil))
	if response.Code != http.StatusOK || response.deadlineCalls != 1 || service.eventCalls != 1 || !strings.Contains(response.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stale terminal cursor status=%d calls=%d headers=%#v body=%s", response.Code, service.eventCalls, response.Header(), response.Body.String())
	}
	for _, expected := range []string{"id: 7", "event: task.snapshot_required", `data: {"sequence":7}`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("snapshot recovery response missing %q: %s", expected, response.Body.String())
		}
	}
}

func TestTaskEventsEmitsSnapshotForRevokedNonterminalTask(t *testing.T) {
	service := &taskServiceStub{
		eventStatus:          task.StatusCancelling,
		eventCurrentSequence: 7,
	}
	engine := taskAPIRouter(service, nil)
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil))
	if response.Code != http.StatusOK || response.deadlineCalls != 1 || service.eventCalls != 1 ||
		!strings.Contains(response.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d deadline calls=%d event calls=%d headers=%#v body=%s",
			response.Code, response.deadlineCalls, service.eventCalls, response.Header(), response.Body.String())
	}
	for _, expected := range []string{"id: 7", "event: task.snapshot_required", `data: {"sequence":7}`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("revoked Task snapshot response missing %q: %s", expected, response.Body.String())
		}
	}
}

func TestTaskEventsEmitsSnapshotWhenRevocationHidesNewEventsDuringStream(t *testing.T) {
	statusEvent := task.Event{TaskID: "q1234567", Sequence: 1, Type: "task.status",
		Payload: []byte(`{"status":"waiting_user"}`), CreatedAt: time.Now().UTC()}
	service := &taskServiceStub{eventPages: []app.TaskEventPage{
		{Status: task.StatusWaitingUser, CurrentSequence: 1, Items: []task.Event{statusEvent}},
		{Status: task.StatusCancelling, CurrentSequence: 2},
	}}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil)
	requestContext, cancel := context.WithCancel(request.Context())
	request = request.WithContext(requestContext)
	timer := time.AfterFunc(1800*time.Millisecond, cancel)
	defer func() {
		timer.Stop()
		cancel()
	}()
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.deadlineCalls != 1 || service.eventCalls != 2 {
		t.Fatalf("status=%d deadline calls=%d event calls=%d body=%s",
			response.Code, response.deadlineCalls, service.eventCalls, response.Body.String())
	}
	for _, expected := range []string{"id: 1", "event: task.status", "id: 2", "event: task.snapshot_required", `data: {"sequence":2}`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("revoked Task stream response missing %q: %s", expected, response.Body.String())
		}
	}
}

func TestTaskEventsEmitsSnapshotCursorWhenHistoryExpired(t *testing.T) {
	service := &taskServiceStub{
		eventCurrentSequence: 8,
		err:                  domain.NewError(domain.CodeEventCursorExpired, "event cursor has expired"),
	}
	engine := taskAPIRouter(service, nil)
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=3", nil))
	if response.Code != http.StatusOK || response.deadlineCalls != 1 || service.eventAfter != 3 ||
		!strings.HasPrefix(response.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d deadline calls=%d after=%d headers=%#v body=%s", response.Code, response.deadlineCalls, service.eventAfter, response.Header(), response.Body.String())
	}
	for _, expected := range []string{"id: 8", "event: task.snapshot_required", `data: {"sequence":8}`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("snapshot recovery response missing %q: %s", expected, response.Body.String())
		}
	}
}

func TestTaskEventsEmitsSnapshotWhenCursorExpiresDuringStream(t *testing.T) {
	service := &taskServiceStub{
		eventCurrentSequence: 8,
		eventErrorAfterCall:  2,
		events: []task.Event{{TaskID: "q1234567", Sequence: 4, Type: "task.status",
			Payload: []byte(`{"status":"running"}`), CreatedAt: time.Now().UTC()}},
		err: domain.NewError(domain.CodeEventCursorExpired, "event cursor has expired"),
	}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=3", nil)
	requestContext, cancel := context.WithCancel(request.Context())
	request = request.WithContext(requestContext)
	timer := time.AfterFunc(1500*time.Millisecond, cancel)
	defer func() {
		timer.Stop()
		cancel()
	}()
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.deadlineCalls != 1 || service.eventCalls != 2 {
		t.Fatalf("status=%d deadline calls=%d event calls=%d body=%s", response.Code, response.deadlineCalls, service.eventCalls, response.Body.String())
	}
	for _, expected := range []string{"id: 8", "event: task.snapshot_required", `data: {"sequence":8}`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("snapshot recovery response missing %q: %s", expected, response.Body.String())
		}
	}
}

func TestTaskEventsDoNotExposeModelToolArgumentsOrDuplicateText(t *testing.T) {
	service := &taskServiceStub{events: []task.Event{{
		TaskID: "q1234567", Sequence: 1, Type: "task.step",
		Payload:   []byte(`{"step_id":"s1234567","detail":{"text":"assistant private text","tool_calls":[{"name":"lookup","arguments":"secret"}],"output":"private tool output","usage_known":true}}`),
		CreatedAt: time.Now().UTC(),
	}}}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil)
	requestContext, cancel := context.WithCancel(request.Context())
	request = request.WithContext(requestContext)
	timer := time.AfterFunc(25*time.Millisecond, cancel)
	defer func() {
		timer.Stop()
		cancel()
	}()
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusOK || strings.Contains(body, "secret") || strings.Contains(body, "assistant private text") ||
		strings.Contains(body, "tool_calls") || strings.Contains(body, "private tool output") || strings.Contains(body, `"output"`) {
		t.Fatalf("status=%d exposed internal model detail: %s", response.Code, body)
	}
	if !strings.Contains(body, `"usage_known":true`) {
		t.Fatalf("safe progress detail was removed: %s", body)
	}
}

func TestTaskStepEventSanitizationFailsClosedOnUnexpectedShapes(t *testing.T) {
	tests := []struct {
		name           string
		payload        string
		expectedPublic string
	}{
		{
			name:           "scalar detail",
			payload:        `{"step_id":"s1234567","output":"private root output","detail":"private scalar detail"}`,
			expectedPublic: `"detail":{}`,
		},
		{
			name:           "array detail",
			payload:        `{"step_id":"s1234567","detail":["private array detail"]}`,
			expectedPublic: `"detail":{}`,
		},
		{
			name:           "non-object root",
			payload:        `["private root payload"]`,
			expectedPublic: `"payload":{}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &taskServiceStub{eventStatus: task.StatusRunning, events: []task.Event{{
				TaskID: "q1234567", Sequence: 1, Type: "task.step", Payload: []byte(test.payload), CreatedAt: time.Now().UTC(),
			}}}
			engine := taskAPIRouter(service, nil)
			request := httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil)
			requestContext, cancel := context.WithCancel(request.Context())
			request = request.WithContext(requestContext)
			timer := time.AfterFunc(25*time.Millisecond, cancel)
			defer func() {
				timer.Stop()
				cancel()
			}()
			response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			engine.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(body, "id: 1\nevent: task.step") ||
				!strings.Contains(body, test.expectedPublic) || strings.Contains(body, "private") {
				t.Fatalf("status=%d malformed Task event was leaked or dropped: %s", response.Code, body)
			}
		})
	}
}

func TestTaskEventPayloadsExposeOnlyTypeAllowlistedFields(t *testing.T) {
	tests := []struct {
		name      string
		typeName  string
		payload   string
		allowed   []string
		forbidden []string
	}{
		{"status", "task.status", `{"status":"running","reason":"retry","lease_version":8,"secret":"hidden"}`, []string{"status", "reason"}, []string{"lease_version", "secret"}},
		{"step", "task.step", `{"step_id":"s1234567","status":"running","tool":"file_read","title":"Reading files","summary":"Inspecting authorized project files","detail":{"usage_known":true,"output":"private output","secret":"hidden"},"text":"private text"}`, []string{"step_id", "status", "tool", "title", "summary", "detail"}, []string{"text", "secret"}},
		{"operation", "task.operation", `{"operation_id":"o1234567","status":"unknown","requires_reconciliation":true,"provider_url":"https://private.invalid"}`, []string{"operation_id", "status", "requires_reconciliation"}, []string{"provider_url"}},
		{"message", "task.message", `{"role":"assistant","message_id":"m1234567","done":true,"delta":"draft text","content":"unreviewed result"}`, []string{"role", "message_id", "done"}, []string{"delta", "content"}},
		{"batch item", "task.batch_item", `{"batch_item_id":"b1234567","status":"failed","attempt":2,"result":"private result","error":"private error"}`, []string{"batch_item_id", "status", "attempt"}, []string{"result", "error"}},
		{"artifact", "task.artifact", `{"artifact_id":"a1234567","path":"report.txt","sha256":"abc","source_call_id":"write-1","task_revision":7,"data_base64":"private bytes"}`, []string{"artifact_id", "path", "sha256"}, []string{"source_call_id", "task_revision", "data_base64"}},
		{"waiting user", "task.waiting_user", `{"status":"waiting_user","reason":"approval_required","detail":{"content":"private approval"}}`, []string{"status", "reason"}, []string{"detail"}},
		{"response", "task.response", `{"decision":"approve","status":"queued","pending_id":"r1234567","answer":"private answer"}`, []string{"decision", "status", "pending_id"}, []string{"answer"}},
		{"result", "task.result", `{"status":"completed","reason":"done","result":"unreviewed result","error":"private error","validation_evidence":{"claims":["private evidence"]}}`, []string{"status", "reason"}, []string{"result", "error", "validation_evidence"}},
		{"plan", "task.plan", `{"step_id":"s1234567","sequence":4,"task_revision":2,"plan_revision":3,"plan":{"goal":"private plan"},"detail":{"call_id":"private call"}}`, []string{"step_id", "sequence", "task_revision", "plan_revision"}, []string{"goal", "call_id"}},
		{"priority", "task.priority", `{"priority":"pinned","previous_priority":"normal","private":"never expose"}`, []string{"priority", "previous_priority"}, []string{"private"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := publicTaskEventPayload(task.Event{Type: test.typeName, Payload: []byte(test.payload)})
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]json.RawMessage
			if err := json.Unmarshal(payload, &decoded); err != nil {
				t.Fatalf("public payload is invalid JSON: %v", err)
			}
			for _, key := range test.allowed {
				if _, ok := decoded[key]; !ok {
					t.Errorf("allowlisted field %q was removed: %s", key, payload)
				}
			}
			for _, key := range test.forbidden {
				if _, ok := decoded[key]; ok || strings.Contains(string(payload), key) {
					t.Errorf("private field %q survived projection: %s", key, payload)
				}
			}
			if test.typeName == "task.step" && !strings.Contains(string(payload), `"usage_known":true`) {
				t.Errorf("safe step detail was removed: %s", payload)
			}
		})
	}
}

func TestTaskEventPayloadsDropUnexpectedValueShapes(t *testing.T) {
	payload, err := publicTaskEventPayload(task.Event{Type: "task.step", Payload: []byte(
		`{"step_id":"s1234567","status":{"credential":"nested-secret"},"title":"Read file","summary":["private-array"],"detail":{"tool":{"secret":"nested-tool-secret"},"usage_known":true,"phase":["private-phase"]}}`,
	)})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("public payload is invalid JSON: %v", err)
	}
	if _, ok := decoded["status"]; ok {
		t.Errorf("object-shaped status survived projection: %s", payload)
	}
	if _, ok := decoded["summary"]; ok {
		t.Errorf("array-shaped summary survived projection: %s", payload)
	}
	if !strings.Contains(string(payload), `"step_id":"s1234567"`) || !strings.Contains(string(payload), `"title":"Read file"`) ||
		!strings.Contains(string(payload), `"usage_known":true`) || strings.Contains(string(payload), "nested-secret") ||
		strings.Contains(string(payload), "nested-tool-secret") || strings.Contains(string(payload), "private-phase") {
		t.Fatalf("projection removed known scalar data or leaked nested unknown values: %s", payload)
	}
}

func TestTaskEventsRejectInvalidBatchBeforeStartingSSE(t *testing.T) {
	now := time.Now().UTC()
	service := &taskServiceStub{events: []task.Event{
		{TaskID: "q1234567", Sequence: 1, Type: "task.status", Payload: []byte(`{"status":"queued"}`), CreatedAt: now},
		{TaskID: "q1234567", Sequence: 3, Type: "task.status", Payload: []byte(`{"status":"running"}`), CreatedAt: now},
	}}
	engine := taskAPIRouter(service, nil)
	response := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil))
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "id: 1") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	service.events = []task.Event{{
		TaskID: "q1234567", Sequence: 1, Type: "task.future\r\nid: 99", Payload: []byte(`{"secret":"hidden"}`), CreatedAt: now,
	}}
	response = &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/q1234567/events?after=0", nil))
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "id: 1") {
		t.Fatalf("unsafe event type was written to SSE: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestIssueWorkbenchObservationTicketRequiresPortalSessionAndDoesNotCache(t *testing.T) {
	service := &observationTicketTaskServiceStub{
		taskServiceStub: &taskServiceStub{},
		value:           app.TaskWorkbenchObservationTicket{Ticket: "opaque-ticket", TaskID: "q1234567", HostID: "h1234567", ExpiresAt: time.Now().UTC().Add(time.Minute)},
	}
	engine := taskAPIRouter(service, nil)
	request := httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/workbench-observation-ticket", nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("ticket response = %d headers=%#v body=%s", response.Code, response.Header(), response.Body)
	}
	if service.calls != 1 || service.taskID != "q1234567" || service.principal.Kind != identity.KindSession || service.principal.UserID != "u1234567" {
		t.Fatalf("ticket service call = %#v, calls=%d", service.principal, service.calls)
	}
	var decoded app.TaskWorkbenchObservationTicket
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil || decoded.Ticket != service.value.Ticket || decoded.HostID != service.value.HostID {
		t.Fatalf("ticket response decode = %#v err=%v", decoded, err)
	}
	for _, target := range []string{
		"/api/tasks/q1234567/workbench-observation-ticket?unexpected=1",
	} {
		bad := httptest.NewRecorder()
		engine.ServeHTTP(bad, httptest.NewRequest(http.MethodPost, target, nil))
		if bad.Code != http.StatusBadRequest {
			t.Errorf("ticket request %s = %d, want 400", target, bad.Code)
		}
	}
	badBody := httptest.NewRecorder()
	engine.ServeHTTP(badBody, httptest.NewRequest(http.MethodPost, "/api/tasks/q1234567/workbench-observation-ticket", strings.NewReader("{}")))
	if badBody.Code != http.StatusBadRequest || service.calls != 1 {
		t.Fatalf("ticket body request = %d calls=%d, want rejected before service", badBody.Code, service.calls)
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlineCalls int
}

func (w *deadlineRecorder) SetWriteDeadline(time.Time) error {
	w.deadlineCalls++
	return nil
}

func taskAPIRouter(tasks TaskService, conversations ConversationService) *gin.Engine {
	return taskAPIRouterWithMetrics(tasks, conversations, prometheus.NewRegistry())
}

func taskAPIRouterWithMetrics(tasks TaskService, conversations ConversationService, registry prometheus.Registerer) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(principalKey, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"})
		c.Next()
	})
	group := engine.Group("/api")
	workflow, err := newWorkflowMetrics(registry)
	if err != nil {
		panic(err)
	}
	handler := &api{options: Options{ServiceInstanceID: "11111111-1111-4111-8111-111111111111"}, workflow: workflow}
	handler.registerTasks(group, tasks)
	if ticketService, ok := tasks.(TaskWorkbenchObservationTicketService); ok {
		handler.registerTaskWorkbenchObservationTickets(group, ticketService)
	}
	handler.registerConversations(group, conversations, tasks)
	return engine
}

func testWorkflowMetric(t *testing.T, registry prometheus.Gatherer, name string, labels ...string) *dto.Metric {
	t.Helper()
	if len(labels)%2 != 0 {
		t.Fatal("metric labels must be name/value pairs")
	}
	want := make(map[string]string, len(labels)/2)
	for i := 0; i < len(labels); i += 2 {
		want[labels[i]] = labels[i+1]
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			got := make(map[string]string, len(metric.GetLabel()))
			for _, label := range metric.GetLabel() {
				got[label.GetName()] = label.GetValue()
			}
			match := len(got) == len(want)
			for key, value := range want {
				match = match && got[key] == value
			}
			if match {
				return metric
			}
		}
	}
	t.Fatalf("metric %s with labels %v was not gathered", name, want)
	return nil
}

func apiTestTask() task.Task {
	now := time.Now().UTC()
	return task.Task{
		ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", ExecutionLocation: "server", ConversationID: "c1234567",
		ModelID: "model-a", Objective: "summarize files", Status: task.StatusQueued,
		Budget:    task.Budget{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: 50000},
		CreatedAt: now, UpdatedAt: now,
	}
}

func TestTaskBillingProjectionPreservesCostStatesAndRejectsInconsistentTotals(t *testing.T) {
	actual := int64(75)
	value := &app.TaskBilling{ModelCalls: 4, Costs: []app.TaskCostSummary{
		{State: "settled", Currency: "USD", Calls: 1, RateVersions: []int64{2}, ReservedMicros: 100, ActualMicros: &actual},
		{State: "estimated", Currency: "USD", Calls: 1, RateVersions: []int64{3}, ReservedMicros: 25},
		{State: "unknown", Currency: "USD", Calls: 1, RateVersions: []int64{3}, ReservedMicros: 40},
		{State: "byok", Calls: 1},
	}}
	response, err := toTaskBillingResponse(value)
	if err != nil || response.ModelCalls != 4 || len(response.Costs) != 4 || response.Costs[0].ActualMicros == nil || *response.Costs[0].ActualMicros != actual {
		t.Fatalf("valid Task billing projection = %#v, %v", response, err)
	}
	value.ModelCalls++
	if _, err := toTaskBillingResponse(value); err == nil {
		t.Fatal("billing call count that does not match its buckets was accepted")
	}
}
