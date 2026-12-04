package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type taskStoreStub struct {
	TaskStore
	conversations          map[string]conversation.Conversation
	submissions            []TaskSubmission
	created                []conversation.Conversation
	listHostIDs            []string
	listTasksPage          TaskPage
	listTaskView           ConversationTaskView
	taskApprovalsPage      TaskApprovalPage
	taskApprovalsActorID   string
	taskApprovalsHostIDs   []string
	taskApprovalsFilter    string
	listConvPage           ConversationPage
	messagePage            MessagePage
	details                TaskDetails
	retryRecord            IdempotencyRecord
	retryTaskID            string
	retryItemID            string
	retryCalls             int
	retryRecords           []IdempotencyRecord
	pendingRecord          IdempotencyRecord
	pendingTaskID          string
	pendingID              string
	pendingVersion         int64
	pendingDecision        task.PendingDecision
	pendingCalls           int
	clarificationRecord    IdempotencyRecord
	clarificationTaskID    string
	clarificationID        string
	clarificationVersion   int64
	clarificationAnswer    string
	clarificationIntent    task.FileDeliveryIntent
	clarificationObjective string
	clarificationCalls     int
	answerRecord           IdempotencyRecord
	answerTaskID           string
	answerID               string
	answerVersion          int64
	answers                []task.ClarificationAnswer
	answerCalls            int
	actionResult           TaskActionResult
	actionRecord           IdempotencyRecord
	actionTaskID           string
	action                 task.Action
	actionExpected         task.Status
	actionRevisionFence    *TaskActionRevisionFence
	actionRequestID        string
	actionCalls            int
	events                 []task.Event
	eventPage              *TaskEventPage
	eventPageErr           error
	storeErr               error
	grantRevokeCalls       int
	grantOwnerID           string
	grantTaskID            string
	grantConnectorID       string
	grantVersion           int64
	grantRevoked           TaskMCPConnectorGrant
	validationClaimCurrent *bool
	validationClaimErr     error
}

func TestConversationTaskListFiltersPendingCountByCurrentHostAuthorization(t *testing.T) {
	store := &taskStoreStub{
		conversations: map[string]conversation.Conversation{
			"c1234567": {ID: "c1234567", OwnerID: "u1234567"},
		},
		listTasksPage: TaskPage{
			Items: []task.Task{
				{ID: "q1234567", OwnerID: "u1234567", ConversationID: "c1234567", HostID: "h1234567", Status: task.StatusWaitingUser},
				{ID: "qhostles", OwnerID: "u1234567", ConversationID: "c1234567", Status: task.StatusWaitingUser},
			},
			PendingCountsByHostID: map[string]int64{"h1234567": 2, "h7654321": 9, "": 3},
		},
	}
	authorizer := &taskAuthorizerStub{hostErrors: map[string]error{"h7654321": domain.NewError(domain.CodeForbidden, "host not authorized")}}
	service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer}

	page, err := service.ListConversationTasks(context.Background(), taskTestPrincipal(), "", "c1234567", ConversationTaskViewActive, PageRequest{Limit: 10})
	if err != nil || page.PendingCount != 5 || page.PendingCountsByHostID != nil || store.listTaskView != ConversationTaskViewActive || len(page.Items) != 2 {
		t.Fatalf("visible conversation tasks = %+v, %v", page, err)
	}
	if _, err := service.ListConversationTasks(context.Background(), taskTestPrincipal(), "", "c1234567", ConversationTaskView("all"), PageRequest{}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("invalid conversation task view error = %v", err)
	}
}

func TestTaskApprovalListFiltersByCurrentReadOrControlAuthorizationAndCountsAllPages(t *testing.T) {
	now := time.Now().UTC()
	store := &taskStoreStub{taskApprovalsPage: TaskApprovalPage{
		Items: []TaskApproval{
			{TaskID: "q1234567", ConversationID: "c1234567", HostID: "h1234567", TaskStatus: task.StatusWaitingUser, TaskEventSeq: 3,
				TaskUpdatedAt: now, Request: task.PendingRequest{ID: "r1234567", TaskID: "q1234567", Version: 1, Kind: "approval", Title: "Read file",
					Object: "Workspace", Content: "Read one file", Impact: "File content is visible", Status: task.PendingRequestApproved,
					Decision: task.PendingDecisionApprove, CreatedAt: now, RespondedAt: &now}},
			{TaskID: "q7654321", ConversationID: "c1234567", HostID: "h7654321", TaskStatus: task.StatusWaitingUser, TaskEventSeq: 4,
				TaskUpdatedAt: now, Request: task.PendingRequest{ID: "r7654321", TaskID: "q7654321", Version: 1, Kind: "approval", Title: "Read file",
					Object: "Workspace", Content: "Read one file", Impact: "File content is visible", Status: task.PendingRequestPending, CreatedAt: now}},
			{TaskID: "q6543210", ConversationID: "c1234567", HostID: "h7654321", TaskStatus: task.StatusCancelled, TaskEventSeq: 5,
				TaskUpdatedAt: now, Request: task.PendingRequest{ID: "r6543210", TaskID: "q6543210", Version: 1, Kind: "approval", Title: "Read file",
					Object: "Workspace", Content: "Read one file", Impact: "File content is visible", Status: task.PendingRequestCancelled, CreatedAt: now, RespondedAt: &now}},
		}, NextCursor: "next", PendingCountsByHostID: map[string]int64{"h1234567": 2, "h7654321": 7, "": 1},
	}}
	authorizer := &taskApprovalScopeAuthorizer{denyControlHost: "h7654321"}
	service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer}

	page, err := service.ListTaskApprovals(context.Background(), taskTestPrincipal(), "c1234567", PageRequest{Limit: 10})
	if err != nil || len(page.Items) != 2 || page.Items[0].Request.Status != task.PendingRequestApproved || page.Items[1].Request.Status != task.PendingRequestCancelled || page.PendingCount != 3 ||
		page.PendingCountsByHostID != nil || page.NextCursor != "next" || store.taskApprovalsActorID != "u1234567" ||
		store.taskApprovalsFilter != "c1234567" || store.taskApprovalsHostIDs != nil {
		t.Fatalf("authorized task approval page = %+v err=%v store=%+v", page, err, store)
	}
	if scopes := authorizer.scopeByHost["h1234567"]; len(scopes) != 2 || scopes[0] != taskReadScope || scopes[1] != taskControlScope {
		t.Fatalf("handled approval and pending count did not use their required scopes: %#v", authorizer.scopeByHost)
	}
	if scopes := authorizer.scopeByHost["h7654321"]; len(scopes) != 3 || scopes[0] != taskControlScope || scopes[1] != taskReadScope || scopes[2] != taskControlScope {
		t.Fatalf("approval records were checked with unexpected scopes: %#v", authorizer.scopeByHost)
	}
	if _, err := service.ListTaskApprovals(context.Background(), taskTestPrincipal(), "invalid", PageRequest{}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("invalid conversation filter error = %v", err)
	}
}

type taskApprovalScopeAuthorizer struct {
	denyControlHost string
	scopeByHost     map[string][]identity.Scope
}

func (a *taskApprovalScopeAuthorizer) AuthorizeTaskAction(_ context.Context, _ string, _ identity.Kind, _ string, hostID string, _ []identity.Scope, scope identity.Scope) error {
	if a.scopeByHost == nil {
		a.scopeByHost = make(map[string][]identity.Scope)
	}
	a.scopeByHost[hostID] = append(a.scopeByHost[hostID], scope)
	if hostID == a.denyControlHost && scope == taskControlScope {
		return domain.NewError(domain.CodeForbidden, "task control is unavailable")
	}
	return nil
}

func (a *taskApprovalScopeAuthorizer) AuthorizeTaskExecution(ctx context.Context, principal identity.Principal, hostID string, scope identity.Scope) (task.Authorization, error) {
	if err := a.AuthorizeTaskAction(ctx, principal.UserID, principal.Kind, principal.TokenID, hostID, principal.Scopes, scope); err != nil {
		return task.Authorization{}, err
	}
	return task.Authorization{Kind: string(principal.Kind), TokenID: principal.TokenID, Version: 1}, nil
}

type taskWorkspaceStoreStub struct {
	*taskStoreStub
	value            workspace.Workspace
	files            []workspace.File
	emptyDirectories []string
	directories      []workspace.Directory
	manifestOwners   []string
}

func (s *taskWorkspaceStoreStub) GetWorkspace(_ context.Context, id string) (workspace.Workspace, error) {
	if id != s.value.ID {
		return workspace.Workspace{}, domain.NewError(domain.CodeNotFound, "workspace not found")
	}
	return s.value, nil
}

func (s *taskWorkspaceStoreStub) GetWorkspaceManifestPage(_ context.Context, id string, revision int64, _ string, after string, limit int32) (workspace.ManifestPage, error) {
	if id != s.value.ID || revision > s.value.Revision || limit < 1 {
		return workspace.ManifestPage{}, domain.NewError(domain.CodeNotFound, "workspace manifest not found")
	}
	type item struct {
		path string
		file *workspace.File
	}
	items := make([]item, 0, len(s.files)+len(s.emptyDirectories))
	for index := range s.files {
		file := s.files[index]
		items = append(items, item{path: file.Path, file: &file})
	}
	for _, directory := range s.emptyDirectories {
		items = append(items, item{path: directory})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].path < items[j].path })
	start := 0
	for start < len(items) && items[start].path <= after {
		start++
	}
	end := min(start+int(limit), len(items))
	page := workspace.ManifestPage{
		WorkspaceID: id, Revision: revision, Files: []workspace.File{}, EmptyDirectories: []string{},
		Directories: append([]workspace.Directory(nil), s.directories...),
	}
	for _, value := range items[start:end] {
		if value.file != nil {
			page.Files = append(page.Files, *value.file)
		} else {
			page.EmptyDirectories = append(page.EmptyDirectories, value.path)
		}
	}
	if end < len(items) {
		cursor := workspace.EncodeManifestCursor(workspace.ManifestCursor{Revision: revision, After: items[end-1].path})
		page.NextCursor = &cursor
	}
	return page, nil
}

func (s *taskWorkspaceStoreStub) GetWorkspaceManifestPageForOwner(ctx context.Context, ownerID, id string, revision int64, prefix, after string, limit int32) (workspace.ManifestPage, error) {
	s.manifestOwners = append(s.manifestOwners, ownerID)
	return s.GetWorkspaceManifestPage(ctx, id, revision, prefix, after, limit)
}

func (s *taskStoreStub) CreateConversation(_ context.Context, value conversation.Conversation, _ IdempotencyRecord) (conversation.Conversation, bool, error) {
	s.created = append(s.created, value)
	return value, false, s.storeErr
}

func (s *taskStoreStub) GetConversation(_ context.Context, id, ownerID string) (conversation.Conversation, error) {
	value, ok := s.conversations[id]
	if !ok || value.OwnerID != ownerID {
		return conversation.Conversation{}, domain.NewError(domain.CodeNotFound, "conversation not found")
	}
	return value, nil
}

func (s *taskStoreStub) ListConversations(_ context.Context, _ string, hostIDs []string, _ PageRequest) (ConversationPage, error) {
	s.listHostIDs = hostIDs
	return s.listConvPage, s.storeErr
}

func (s *taskStoreStub) ListMessages(context.Context, string, string, PageRequest) (MessagePage, error) {
	return s.messagePage, s.storeErr
}

func (s *taskStoreStub) SubmitTask(_ context.Context, submission TaskSubmission) (TaskSubmissionResult, error) {
	s.submissions = append(s.submissions, submission)
	if s.storeErr != nil {
		return TaskSubmissionResult{}, s.storeErr
	}
	return TaskSubmissionResult{
		Conversation: conversation.Conversation{ID: submission.Task.ConversationID, OwnerID: submission.Task.OwnerID, HostID: submission.Task.HostID},
		Message:      submission.Message, Task: submission.Task,
	}, nil
}

func (s *taskStoreStub) GetTask(context.Context, string, string) (TaskDetails, error) {
	return s.details, s.storeErr
}

func (s *taskStoreStub) IsCurrentTaskValidationReviewClaim(context.Context, TaskValidationReviewClaim) (bool, error) {
	if s.validationClaimErr != nil {
		return false, s.validationClaimErr
	}
	return s.validationClaimCurrent == nil || *s.validationClaimCurrent, nil
}

type pendingExpiryTaskStoreStub struct {
	*taskStoreStub
	initialDetails  TaskDetails
	expiredDetails  TaskDetails
	getCalls        int
	expireCalls     int
	expireActorID   string
	expireTaskID    string
	expirePendingID string
	expireVersion   int64
	expireChanged   bool
	expireErr       error
}

func (s *pendingExpiryTaskStoreStub) GetTask(context.Context, string, string) (TaskDetails, error) {
	s.getCalls++
	if s.getCalls == 1 {
		return s.initialDetails, s.storeErr
	}
	return s.expiredDetails, s.storeErr
}

func (s *pendingExpiryTaskStoreStub) ExpirePendingRequest(_ context.Context, actorID, taskID, pendingID string, version int64) (bool, error) {
	s.expireCalls++
	s.expireActorID, s.expireTaskID, s.expirePendingID, s.expireVersion = actorID, taskID, pendingID, version
	return s.expireChanged, s.expireErr
}

func (s *taskStoreStub) RevokeTaskMCPConnectorGrant(_ context.Context, ownerID, taskID, connectorID string, expectedVersion int64) (TaskMCPConnectorGrant, error) {
	s.grantRevokeCalls++
	s.grantOwnerID, s.grantTaskID, s.grantConnectorID, s.grantVersion = ownerID, taskID, connectorID, expectedVersion
	return s.grantRevoked, s.storeErr
}

func (s *taskStoreStub) ListTaskMCPConnectorGrants(context.Context, string, string) ([]TaskMCPConnectorGrant, error) {
	return nil, s.storeErr
}

func (s *taskStoreStub) SetTaskMCPConnectorToolSchema(context.Context, string, string, string, int64, []byte, []byte) (TaskMCPConnectorGrant, error) {
	return s.grantRevoked, s.storeErr
}

func (s *taskStoreStub) ListTasks(_ context.Context, _ string, filter TaskListRequest) (TaskPage, error) {
	s.listHostIDs = filter.HostIDs
	return s.listTasksPage, s.storeErr
}

func (s *taskStoreStub) ListTaskApprovals(_ context.Context, actorID string, hostIDs []string, conversationID string, _ PageRequest) (TaskApprovalPage, error) {
	s.taskApprovalsActorID, s.taskApprovalsHostIDs, s.taskApprovalsFilter = actorID, hostIDs, conversationID
	return s.taskApprovalsPage, s.storeErr
}

func (s *taskStoreStub) ListConversationActiveTasks(_ context.Context, _ string, _, _ string, hostIDs []string, _ PageRequest) (TaskPage, error) {
	s.listHostIDs = hostIDs
	return s.listTasksPage, s.storeErr
}

func (s *taskStoreStub) ListConversationTasks(_ context.Context, _ string, _, _ string, hostIDs []string, view ConversationTaskView, _ PageRequest) (TaskPage, error) {
	s.listHostIDs = hostIDs
	s.listTaskView = view
	return s.listTasksPage, s.storeErr
}

func (s *taskStoreStub) ListTaskEvents(context.Context, string, string, int64, int32) ([]task.Event, error) {
	return s.events, s.storeErr
}

func (s *taskStoreStub) GetTaskEventPage(_ context.Context, _ string, _ string, _ int64, _ int32) (TaskEventPage, error) {
	pageErr := s.eventPageErr
	if pageErr == nil {
		pageErr = s.storeErr
	}
	if s.eventPage != nil {
		return *s.eventPage, pageErr
	}
	status := s.details.Task.Status
	if status == "" {
		status = task.StatusQueued
	}
	var current int64
	if len(s.events) > 0 {
		current = s.events[len(s.events)-1].Sequence
	}
	return TaskEventPage{HostID: s.details.Task.HostID, Status: status, CurrentSequence: current, Items: s.events}, pageErr
}

func (s *taskStoreStub) RetryFailedBatchItem(_ context.Context, record IdempotencyRecord, taskID, batchItemID string) error {
	s.retryCalls++
	s.retryRecord, s.retryTaskID, s.retryItemID = record, taskID, batchItemID
	s.retryRecords = append(s.retryRecords, record)
	return s.storeErr
}

func (s *taskStoreStub) RespondToPendingRequest(_ context.Context, record IdempotencyRecord, taskID, pendingID string, version int64, decision task.PendingDecision) error {
	s.pendingCalls++
	s.pendingRecord, s.pendingTaskID, s.pendingID, s.pendingVersion, s.pendingDecision = record, taskID, pendingID, version, decision
	return s.storeErr
}

func (s *taskStoreStub) AnswerClarificationRequest(_ context.Context, record IdempotencyRecord, taskID, clarificationID string, version int64, answer string, intent task.FileDeliveryIntent, objective string) error {
	s.clarificationCalls++
	s.clarificationRecord, s.clarificationTaskID, s.clarificationID, s.clarificationVersion, s.clarificationAnswer = record, taskID, clarificationID, version, answer
	s.clarificationIntent, s.clarificationObjective = intent, objective
	return s.storeErr
}

func (s *taskStoreStub) AnswerStructuredClarificationRequest(_ context.Context, record IdempotencyRecord, taskID, clarificationID string,
	version int64, answers []task.ClarificationAnswer) error {
	s.answerCalls++
	s.answerRecord, s.answerTaskID = record, taskID
	s.answerID, s.answerVersion = clarificationID, version
	s.answers = answers
	return s.storeErr
}

func (s *taskStoreStub) RequestTaskAction(_ context.Context, record IdempotencyRecord, taskID string, action task.Action, expected task.Status, revisionFence *TaskActionRevisionFence, requestID string) (TaskActionResult, error) {
	s.actionCalls++
	s.actionRecord, s.actionTaskID, s.action, s.actionExpected, s.actionRevisionFence, s.actionRequestID = record, taskID, action, expected, revisionFence, requestID
	if s.storeErr != nil {
		return TaskActionResult{}, s.storeErr
	}
	return s.actionResult, nil
}

type modelCatalogStub struct {
	configured bool
	err        error
	ownerID    string
	modelID    string
}

func (s *modelCatalogStub) IsConfiguredModel(_ context.Context, ownerID, modelID string) (bool, error) {
	s.ownerID, s.modelID = ownerID, modelID
	return s.configured, s.err
}

func TestTaskServiceSubmitCreatesHostBoundConversationAndIdempotencyHash(t *testing.T) {
	store := &taskStoreStub{}
	authorizer := &taskAuthorizerStub{}
	models := &modelCatalogStub{configured: true}
	service, err := NewTaskService(store, authorizer, models)
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	command := SubmitTaskCommand{
		HostID: "h1234567", ModelID: " model-a ", Objective: "review this project",
		IdempotencyKey: "retry-key-001", BatchItems: []BatchItemInput{},
	}
	first, err := service.Submit(context.Background(), principal, command)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Submit(context.Background(), principal, command)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.submissions) != 2 {
		t.Fatalf("SubmitTask calls = %d, want 2", len(store.submissions))
	}
	a, b := store.submissions[0], store.submissions[1]
	if a.Conversation == nil || a.Task.ConversationID != a.Conversation.ID || a.Conversation.HostID != a.Task.HostID || a.Message.ConversationID != a.Task.ConversationID {
		t.Fatalf("new conversation is not Host-bound: %#v", a)
	}
	if a.Task.ModelID != "model-a" || a.Task.Status != task.StatusQueued || a.Task.Budget != (task.Budget{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: 50000}) {
		t.Fatalf("task normalization = %#v", a.Task)
	}
	if a.InitialEvent.Type != "task.status" || !json.Valid(a.InitialEvent.Payload) || a.Idempotency.Operation != "task.submit" || !bytes.Equal(a.Idempotency.RequestHash, b.Idempotency.RequestHash) {
		t.Fatalf("submission event/hash is invalid: %#v", a)
	}
	if first.Task.ID == "" || second.Task.ID == "" || models.ownerID != principal.UserID || models.modelID != "model-a" || authorizer.lastScope != identity.ScopeTaskSubmit {
		t.Fatalf("missing owner/model/authorization validation: first=%#v second=%#v model=%#v auth=%#v", first, second, models, authorizer)
	}
	if a.Task.Authorization.Kind != string(identity.KindSession) || a.Task.Authorization.TokenID != principal.TokenID {
		t.Fatalf("authorization snapshot = %#v", a.Task.Authorization)
	}
}

func TestTaskServicePreservesStructuredFileDeliveryIntentAndHashesIt(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	command := SubmitTaskCommand{
		ModelID: "model-a", Objective: "Explain what caused the error and save a PDF report.",
		FileDeliveryIntent: task.FileDeliveryNone,
		BatchItems:         []BatchItemInput{{Key: "row-a", Input: "Explain the result, but only answer in chat.", FileDeliveryIntent: task.FileDeliveryUnclear}},
		IdempotencyKey:     "intent-structured-001",
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	first := store.submissions[0]
	if first.Task.FileDeliveryIntent != task.FileDeliveryNone || len(first.BatchItems) != 1 ||
		first.BatchItems[0].FileDeliveryIntent != task.FileDeliveryUnclear {
		t.Fatalf("structured file delivery intent was not preserved: Task=%q items=%#v", first.Task.FileDeliveryIntent, first.BatchItems)
	}
	command.FileDeliveryIntent = task.FileDeliveryUnclear
	command.BatchItems[0].FileDeliveryIntent = task.FileDeliveryNone
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	second := store.submissions[1]
	if bytes.Equal(first.Idempotency.RequestHash, second.Idempotency.RequestHash) {
		t.Fatal("changing structured Task and batch file delivery intents did not change idempotency request hash")
	}
}

func TestTaskServiceDefaultsAndValidatesStructuredFileDeliveryIntent(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	defaultCommand := SubmitTaskCommand{
		ModelID: "model-a", Objective: "The wording asks for a saved file, but the structured intent is none.",
		IdempotencyKey: "intent-default-none-01", BatchItems: []BatchItemInput{{Key: "row-a", Input: "save this later"}},
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), defaultCommand); err != nil {
		t.Fatal(err)
	}
	got := store.submissions[0]
	if got.Task.FileDeliveryIntent != task.FileDeliveryNone || len(got.BatchItems) != 1 || got.BatchItems[0].FileDeliveryIntent != task.FileDeliveryNone {
		t.Fatalf("omitted structured intent was not defaulted to none: Task=%q items=%#v", got.Task.FileDeliveryIntent, got.BatchItems)
	}
	explicitNone := defaultCommand
	explicitNone.FileDeliveryIntent = task.FileDeliveryNone
	explicitNone.BatchItems = []BatchItemInput{{Key: "row-a", Input: "save this later", FileDeliveryIntent: task.FileDeliveryNone}}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), explicitNone); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(store.submissions[0].Idempotency.RequestHash, store.submissions[1].Idempotency.RequestHash) {
		t.Fatal("omitted and explicit none intents produced different request hashes")
	}
	for _, invalid := range []task.FileDeliveryIntent{"maybe"} {
		if _, err := service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
			ModelID: "model-a", Objective: "do work", FileDeliveryIntent: invalid, IdempotencyKey: "intent-invalid-task-01",
		}); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Fatalf("invalid Task intent %q error = %v", invalid, err)
		}
		if _, err := service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
			ModelID: "model-a", Objective: "do work", BatchItems: []BatchItemInput{{Key: "row-a", Input: "item", FileDeliveryIntent: invalid}},
			IdempotencyKey: "intent-invalid-item-01",
		}); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Fatalf("invalid item intent %q error = %v", invalid, err)
		}
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		ModelID: "model-a", Objective: "do work", FileDeliveryIntent: task.FileDeliveryRequired,
		IdempotencyKey: "intent-required-no-workspace-01",
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("required Task intent without Workspace error = %v", err)
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		ModelID: "model-a", Objective: "do work", BatchItems: []BatchItemInput{{Key: "row-a", Input: "item", FileDeliveryIntent: task.FileDeliveryRequired}},
		IdempotencyKey: "intent-required-item-no-workspace-01",
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("required batch item intent without Workspace error = %v", err)
	}
}

func TestTaskServiceSubmitsUnclearFileIntentAsAnswerableClarification(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		ModelID: "model-a", Objective: "Write a report about the project.", FileDeliveryIntent: task.FileDeliveryUnclear,
		IdempotencyKey: "intent-clarify-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	submission := store.submissions[0]
	if submission.Task.Status != task.StatusWaitingUser || submission.Task.WaitingReason != "clarification_required" ||
		submission.Task.FileDeliveryIntent != task.FileDeliveryUnclear || len(submission.InitialSteps) != 2 ||
		submission.InitialClarificationRequest == nil || submission.InitialClarificationRequest.Status != task.ClarificationPending ||
		submission.InitialClarificationRequest.CallID != FileDeliveryIntentClarificationCallID ||
		submission.Task.CurrentStep != submission.InitialSteps[1].ID || submission.InitialEvent.Type != "task.waiting_user" {
		t.Fatalf("unclear file intent did not create an answerable initial state: %#v", submission)
	}
}

func TestTaskServiceSubmitsUnclearBatchItemIntentAsTargetedClarification(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		ModelID: "model-a", Objective: "Review the records.", IdempotencyKey: "intent-clarify-item-01",
		BatchItems: []BatchItemInput{{Key: "row-a", Input: "Prepare a report about this record.", FileDeliveryIntent: task.FileDeliveryUnclear}},
	})
	if err != nil {
		t.Fatal(err)
	}
	submission := store.submissions[0]
	request := submission.InitialClarificationRequest
	if submission.Task.Status != task.StatusWaitingUser || submission.Task.FileDeliveryIntent != task.FileDeliveryNone ||
		len(submission.BatchItems) != 1 || submission.BatchItems[0].FileDeliveryIntent != task.FileDeliveryUnclear ||
		request == nil || request.BatchItemID != submission.BatchItems[0].ID || request.BatchAttempt != 1 ||
		request.CallID != FileDeliveryIntentClarificationCallID || request.Status != task.ClarificationPending {
		t.Fatalf("batch item unclear intent was not bound to its versioned target: submission=%#v", submission)
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		ModelID: "model-a", Objective: "Review the records.", FileDeliveryIntent: task.FileDeliveryUnclear,
		IdempotencyKey: "intent-clarify-ambiguous-01",
		BatchItems:     []BatchItemInput{{Key: "row-a", Input: "Prepare a report.", FileDeliveryIntent: task.FileDeliveryUnclear}},
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("simultaneous Task and batch unclear intents error = %v", err)
	}
}

func TestTaskServiceResolvesFileDeliveryClarificationFromAnswer(t *testing.T) {
	for _, test := range []struct {
		name      string
		answer    string
		intent    task.FileDeliveryIntent
		want      task.FileDeliveryIntent
		wantErr   domain.ErrorCode
		workspace string
	}{
		{name: "structured required despite contradictory free text", answer: "I do not need a file, just answer in chat", intent: task.FileDeliveryRequired, want: task.FileDeliveryRequired, workspace: "w1234567"},
		{name: "structured none despite file wording", answer: "Please create and deliver a PDF", intent: task.FileDeliveryNone, want: task.FileDeliveryNone, workspace: "w1234567"},
		{name: "unclear is not a resolution", answer: "看着办", intent: task.FileDeliveryUnclear, wantErr: domain.CodeInvalidArgument, workspace: "w1234567"},
		{name: "missing structured resolution", answer: "需要交付文件", wantErr: domain.CodeInvalidArgument, workspace: "w1234567"},
		{name: "required without workspace", answer: "需要交付文件", intent: task.FileDeliveryRequired, wantErr: domain.CodeInvalidArgument},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &taskStoreStub{details: TaskDetails{
				Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", WorkspaceID: test.workspace,
					Objective: "Write a report about the project.", FileDeliveryIntent: task.FileDeliveryUnclear},
				ClarificationRequests: []task.ClarificationRequest{{
					ID: "r1234567", TaskID: "q1234567", Version: 1, CallID: FileDeliveryIntentClarificationCallID,
					Status: task.ClarificationPending,
				}},
			}}
			service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
			if err != nil {
				t.Fatal(err)
			}
			err = service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 1, test.answer, test.intent, "file-answer-001")
			if test.wantErr != "" {
				if domain.CodeOf(err) != test.wantErr || store.clarificationCalls != 0 {
					t.Fatalf("answer error=%v writes=%d, want %s and no write", err, store.clarificationCalls, test.wantErr)
				}
				return
			}
			if err != nil || store.clarificationCalls != 1 || store.clarificationIntent != test.want ||
				!strings.Contains(store.clarificationObjective, "Write a report about the project.") ||
				!strings.Contains(store.clarificationObjective, test.answer) {
				t.Fatalf("resolved answer error=%v intent=%q objective=%q", err, store.clarificationIntent, store.clarificationObjective)
			}
		})
	}
}

func TestTaskServiceResolvesRouteFileDeliveryClarificationWithoutChangingObjective(t *testing.T) {
	for _, status := range []task.Status{task.StatusPausing, task.StatusPaused} {
		t.Run(string(status), func(t *testing.T) {
			revision := int64(4)
			store := &taskStoreStub{details: TaskDetails{
				Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", WorkspaceID: "w1234567",
					InputRevision: &revision, WorkspaceCheckpointRevision: &revision, ContextDigest: bytes.Repeat([]byte{7}, 32),
					Status: status, Objective: "Revise the report.", FileDeliveryIntent: task.FileDeliveryNone},
				ClarificationRequests: []task.ClarificationRequest{{
					ID: "r1234567", TaskID: "q1234567", Version: 2,
					CallID: task.RouteFileDeliveryIntentClarificationCallID, Status: task.ClarificationPending,
				}},
			}}
			service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
			if err != nil {
				t.Fatal(err)
			}
			answer := "不要生成文件，只在聊天里回答"
			if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 2,
				answer, task.FileDeliveryRequired, "route-intent-answer-001"); err != nil {
				t.Fatal(err)
			}
			if store.clarificationCalls != 1 || store.clarificationIntent != task.FileDeliveryRequired || store.clarificationObjective != "" ||
				store.clarificationTaskID != "q1234567" || store.clarificationID != "r1234567" || store.clarificationVersion != 2 {
				t.Fatalf("route clarification did not forward only the structured answer: %#v", store)
			}
		})
	}
}

func TestTaskServiceRejectsRouteRequiredWithoutCompleteWorkspaceSnapshot(t *testing.T) {
	for _, status := range []task.Status{task.StatusPausing, task.StatusPaused} {
		t.Run(string(status), func(t *testing.T) {
			store := &taskStoreStub{details: TaskDetails{
				Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", Status: status,
					Objective: "Revise the report."},
				ClarificationRequests: []task.ClarificationRequest{{
					ID: "r1234567", TaskID: "q1234567", Version: 1,
					CallID: task.RouteFileDeliveryIntentClarificationCallID, Status: task.ClarificationPending,
				}},
			}}
			service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
			if err != nil {
				t.Fatal(err)
			}
			err = service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 1,
				"需要文件", task.FileDeliveryRequired, "route-intent-no-workspace")
			if domain.CodeOf(err) != domain.CodeInvalidArgument || store.clarificationCalls != 0 {
				t.Fatalf("route required without complete Workspace snapshot: err=%v calls=%d", err, store.clarificationCalls)
			}
		})
	}
	store := &taskStoreStub{details: TaskDetails{
		Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", Status: task.StatusRunning,
			Objective: "Revise the report."},
		ClarificationRequests: []task.ClarificationRequest{{
			ID: "r1234567", TaskID: "q1234567", Version: 1,
			CallID: task.RouteFileDeliveryIntentClarificationCallID, Status: task.ClarificationPending,
		}},
	}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 1,
		"只要聊天回答", task.FileDeliveryNone, "route-intent-running-task"); domain.CodeOf(err) != domain.CodeConflict || store.clarificationCalls != 0 {
		t.Fatalf("route clarification answered before Task pauses: err=%v calls=%d", err, store.clarificationCalls)
	}
}

func TestTaskServiceResolvesBatchFileDeliveryClarificationOnlyForItsExactItem(t *testing.T) {
	store := &taskStoreStub{details: TaskDetails{
		Task:       task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", WorkspaceID: "w1234567", Objective: "Review records."},
		BatchItems: []task.BatchItem{{ID: "b1234567", TaskID: "q1234567", Key: "row-a", Input: "prepare a report", Attempt: 1, FileDeliveryIntent: task.FileDeliveryUnclear}},
		ClarificationRequests: []task.ClarificationRequest{{ID: "r1234567", TaskID: "q1234567", Version: 3,
			CallID: FileDeliveryIntentClarificationCallID, BatchItemID: "b1234567", BatchAttempt: 1, Status: task.ClarificationPending}},
	}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	answer := "Please create a report, but do not save a file."
	if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 3,
		answer, task.FileDeliveryNone, "batch-file-answer-001"); err != nil {
		t.Fatal(err)
	}
	if store.clarificationIntent != task.FileDeliveryNone || store.clarificationObjective != "Review records.\n\nUser clarification about file delivery: "+answer {
		t.Fatalf("batch clarification did not forward structured resolution: intent=%q objective=%q", store.clarificationIntent, store.clarificationObjective)
	}
	firstHash := append([]byte(nil), store.clarificationRecord.RequestHash...)
	if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 3,
		answer, task.FileDeliveryRequired, "batch-file-answer-001"); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(firstHash, store.clarificationRecord.RequestHash) {
		t.Fatal("changing structured clarification intent did not change idempotency request hash")
	}
	store.details.BatchItems = append(store.details.BatchItems, task.BatchItem{ID: "b8765432", TaskID: "q1234567", Key: "row-b", Input: "write", Attempt: 1, FileDeliveryIntent: task.FileDeliveryUnclear})
	if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 3,
		answer, task.FileDeliveryNone, "batch-file-answer-002"); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("ambiguous batch clarification error = %v", err)
	}
}

func TestTaskServiceDelegatesStaleFileDeliveryClarificationVersionToStore(t *testing.T) {
	for _, test := range []struct {
		name    string
		version int64
		status  task.ClarificationStatus
		intent  task.FileDeliveryIntent
	}{
		{name: "stale version", version: 2, status: task.ClarificationPending, intent: task.FileDeliveryUnclear},
		{name: "already answered", version: 3, status: task.ClarificationAnswered, intent: task.FileDeliveryNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &taskStoreStub{details: TaskDetails{
				Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", Objective: "Write a report.", FileDeliveryIntent: test.intent},
				ClarificationRequests: []task.ClarificationRequest{{ID: "r1234567", TaskID: "q1234567", Version: test.version,
					CallID: FileDeliveryIntentClarificationCallID, Status: test.status}},
			}}
			service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
			if err != nil {
				t.Fatal(err)
			}
			err = service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 3,
				"answer", task.FileDeliveryNone, "stale-file-answer-001")
			if err != nil || store.clarificationCalls != 1 {
				t.Fatalf("stale file clarification was not delegated to the versioned Store check: err=%v calls=%d", err, store.clarificationCalls)
			}
		})
	}
}

func TestTaskServiceNormalizesAndHashesMCPConnectorSelection(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	command := SubmitTaskCommand{
		HostID: "h1234567", ModelID: "model-a", Objective: "use an explicit connector",
		MCPConnectorIDs: []string{"kzzzzzzz", "kaaaaaaa"}, IdempotencyKey: "connector-selection-01",
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	first := store.submissions[0]
	if len(first.MCPConnectorIDs) != 2 || first.MCPConnectorIDs[0] != "kaaaaaaa" || first.MCPConnectorIDs[1] != "kzzzzzzz" {
		t.Fatalf("connector IDs were not normalized: %#v", first.MCPConnectorIDs)
	}
	command.MCPConnectorIDs = []string{"kbbbbbbb"}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first.Idempotency.RequestHash, store.submissions[1].Idempotency.RequestHash) {
		t.Fatal("different connector selections produced the same idempotency request hash")
	}
}

func TestTaskServiceRevokeConnectorGrantAuthorizesSessionAndClient(t *testing.T) {
	store := &taskStoreStub{
		details:      TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567"}},
		grantRevoked: TaskMCPConnectorGrant{TaskID: "q1234567", OwnerID: "u1234567", ConnectorID: "kaaaaaaa", GrantVersion: 2},
	}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, principal := range []identity.Principal{
		taskTestPrincipal(),
		{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindClient, TokenID: "t7654321", ClientInstallationID: "i1234567"},
	} {
		grant, err := service.RevokeMCPConnectorGrant(context.Background(), principal, "q1234567", "kaaaaaaa", 1)
		if err != nil || grant.GrantVersion != 2 {
			t.Fatalf("RevokeMCPConnectorGrant(%s) = %#v, %v", principal.Kind, grant, err)
		}
	}
	if store.grantRevokeCalls != 2 || store.grantOwnerID != "u1234567" || store.grantTaskID != "q1234567" ||
		store.grantConnectorID != "kaaaaaaa" || store.grantVersion != 1 || authorizer.lastScope != taskControlScope {
		t.Fatalf("grant revoke authorization/store call = %#v %#v", store, authorizer)
	}
	invalid := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindDevice, TokenID: "t7654321"}
	if _, err := service.RevokeMCPConnectorGrant(context.Background(), invalid, "q1234567", "kaaaaaaa", 1); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("device principal revoke error = %v", err)
	}
	if store.grantRevokeCalls != 2 {
		t.Fatalf("invalid principal reached grant store: calls=%d", store.grantRevokeCalls)
	}
}

func TestTaskServicePinsCommittedWorkspaceManifestAndHashesInputRevision(t *testing.T) {
	emptyDigest := sha256.Sum256(nil)
	files := []workspace.File{
		{Path: "a.txt", SHA256: hex.EncodeToString(emptyDigest[:]), Mode: 0644, Chunks: []workspace.Chunk{}},
		{Path: "b.txt", SHA256: hex.EncodeToString(emptyDigest[:]), Mode: 0644, Chunks: []workspace.Chunk{}},
	}
	store := &taskWorkspaceStoreStub{
		taskStoreStub: &taskStoreStub{},
		value:         workspace.Workspace{ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady, Revision: 2},
		files:         files,
	}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(1)
	command := SubmitTaskCommand{
		HostID: "h1234567", WorkspaceID: store.value.ID, InputRevision: &revision,
		ModelID: "model-a", Objective: "edit the project", IdempotencyKey: "workspace-submit-001",
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	if len(store.manifestOwners) != 1 || store.manifestOwners[0] != taskTestPrincipal().UserID {
		t.Fatalf("Workspace manifest owner scope = %#v, want %q", store.manifestOwners, taskTestPrincipal().UserID)
	}
	first := store.submissions[0]
	expectedDigest, err := workspace.ManifestSHA256(files)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest, _ := hex.DecodeString(expectedDigest)
	if first.Task.WorkspaceID != store.value.ID || first.Task.InputRevision == nil || *first.Task.InputRevision != 1 || !bytes.Equal(first.Task.ContextDigest, wantDigest) {
		t.Fatalf("task input snapshot = %#v, digest=%x want=%x", first.Task, first.Task.ContextDigest, wantDigest)
	}

	revision = 2
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first.Idempotency.RequestHash, store.submissions[1].Idempotency.RequestHash) {
		t.Fatal("changing the pinned Workspace revision did not change the idempotency request hash")
	}

	revision = 3
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); domain.CodeOf(err) != domain.CodeWorkspaceConflict || len(store.submissions) != 2 {
		t.Fatalf("uncommitted Workspace revision error=%v submissions=%d", err, len(store.submissions))
	}
	command.InputRevision = nil
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); domain.CodeOf(err) != domain.CodeInvalidArgument || len(store.submissions) != 2 {
		t.Fatalf("missing Workspace revision error=%v submissions=%d", err, len(store.submissions))
	}
}

func TestTaskServicePinsHostlessWorkspaceInputSnapshot(t *testing.T) {
	emptyDigest := sha256.Sum256(nil)
	files := []workspace.File{{Path: "notes.txt", SHA256: hex.EncodeToString(emptyDigest[:]), Mode: 0644, Chunks: []workspace.Chunk{}}}
	store := &taskWorkspaceStoreStub{
		taskStoreStub: &taskStoreStub{},
		value:         workspace.Workspace{ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady, Revision: 1},
		files:         files,
	}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(1)
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		WorkspaceID: store.value.ID, InputRevision: &revision, ModelID: "model-a", Objective: "summarize the Workspace notes",
		IdempotencyKey: "hostless-workspace-submit-01",
	}); err != nil {
		t.Fatalf("Submit() Hostless Workspace task: %v", err)
	}
	if len(store.submissions) != 1 || store.submissions[0].Task.HostID != "" || store.submissions[0].Task.WorkspaceID != store.value.ID ||
		store.submissions[0].Task.InputRevision == nil || *store.submissions[0].Task.InputRevision != revision ||
		len(store.submissions[0].Task.ContextDigest) != sha256.Size || len(store.manifestOwners) != 1 || store.manifestOwners[0] != "u1234567" {
		t.Fatalf("Hostless Workspace task snapshot = %#v, manifest owners=%#v", store.submissions, store.manifestOwners)
	}
}

func TestTaskServiceIncludesEmptyDirectoriesInInputDigest(t *testing.T) {
	store := &taskWorkspaceStoreStub{
		taskStoreStub:    &taskStoreStub{},
		value:            workspace.Workspace{ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady, Revision: 1},
		emptyDirectories: []string{"cache", "docs/empty"},
	}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(1)
	command := SubmitTaskCommand{
		HostID: "h1234567", WorkspaceID: store.value.ID, InputRevision: &revision,
		ModelID: "model-a", Objective: "inspect the workspace", IdempotencyKey: "workspace-empty-dir-input",
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	expected, err := workspace.ManifestTreeSHA256(nil, store.emptyDirectories)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := hex.DecodeString(expected)
	if !bytes.Equal(store.submissions[0].Task.ContextDigest, want) {
		t.Fatalf("Task input digest = %x; want directory-aware %x", store.submissions[0].Task.ContextDigest, want)
	}
}

func TestTaskServiceInputDigestIncludesNativeFileAndDirectoryMetadata(t *testing.T) {
	emptyDigest := sha256.Sum256(nil)
	file := workspace.File{
		Path: "src/main.go", SHA256: hex.EncodeToString(emptyDigest[:]), Mode: 0o640, Chunks: []workspace.Chunk{},
		MetadataKnown: true, Xattrs: []workspace.ExtendedAttribute{{Name: "user.note", Value: []byte("file-value")}},
		ACL: &workspace.NativeACL{Platform: "linux", Format: "linux-posix-acl-v1", Data: []byte{1}},
	}
	rootMode, rootTime := uint32(0o750), int64(10)
	srcMode, srcTime := uint32(0o750), int64(20)
	store := &taskWorkspaceStoreStub{
		taskStoreStub:    &taskStoreStub{},
		value:            workspace.Workspace{ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady, Revision: 1},
		files:            []workspace.File{file},
		emptyDirectories: []string{"cache"},
		directories: []workspace.Directory{
			{Path: ".", Mode: &rootMode, ModTimeNS: &rootTime, MetadataKnown: true,
				Xattrs: []workspace.ExtendedAttribute{{Name: "user.note", Value: []byte("root-value")}}},
			{Path: "cache", Mode: &srcMode, ModTimeNS: &srcTime, MetadataKnown: true},
			{Path: "src", Mode: &srcMode, ModTimeNS: &srcTime, MetadataKnown: true,
				ACL: &workspace.NativeACL{Platform: "linux", Format: "linux-posix-acl-v1", Data: []byte{2}}},
		},
	}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(1)
	command := SubmitTaskCommand{
		HostID: "h1234567", WorkspaceID: store.value.ID, InputRevision: &revision,
		ModelID: "model-a", Objective: "inspect native metadata", IdempotencyKey: "workspace-native-meta-input",
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	wantDigest, err := workspace.ManifestTreeWithMetadataSHA256(store.files, store.emptyDirectories, store.directories)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := hex.DecodeString(wantDigest)
	if !bytes.Equal(store.submissions[0].Task.ContextDigest, want) {
		t.Fatalf("Task input digest = %x; want metadata digest %x", store.submissions[0].Task.ContextDigest, want)
	}
}

func TestTaskServiceRejectsNativeInputMetadataWithoutRootSnapshot(t *testing.T) {
	emptyDigest := sha256.Sum256(nil)
	store := &taskWorkspaceStoreStub{
		taskStoreStub: &taskStoreStub{},
		value:         workspace.Workspace{ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady, Revision: 1},
		files: []workspace.File{{Path: "notes.txt", SHA256: hex.EncodeToString(emptyDigest[:]), Mode: 0o600,
			Chunks: []workspace.Chunk{}, MetadataKnown: true}},
	}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(1)
	command := SubmitTaskCommand{
		HostID: "h1234567", WorkspaceID: store.value.ID, InputRevision: &revision,
		ModelID: "model-a", Objective: "inspect the workspace", IdempotencyKey: "workspace-native-meta-missing-root",
	}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); domain.CodeOf(err) != domain.CodeWorkspaceConflict || len(store.submissions) != 0 {
		t.Fatalf("Submit() error/submissions = %v/%d; want conflict before task creation", err, len(store.submissions))
	}
}

func TestTaskServiceSubmitPinsWorkspaceInputInNewConversation(t *testing.T) {
	emptyDigest := sha256.Sum256(nil)
	files := []workspace.File{{Path: "notes.txt", SHA256: hex.EncodeToString(emptyDigest[:]), Mode: 0644, Chunks: []workspace.Chunk{}}}
	store := &taskWorkspaceStoreStub{
		taskStoreStub: &taskStoreStub{},
		value:         workspace.Workspace{ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady, Revision: 1},
		files:         files,
	}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(1)
	_, err = service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		HostID: "h1234567", WorkspaceID: store.value.ID, InputRevision: &revision,
		ModelID: "model-a", Objective: "use the uploaded notes", IdempotencyKey: "workspace-submit-existing-001",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.submissions) != 1 || store.submissions[0].Conversation == nil ||
		store.submissions[0].Conversation.ID != store.submissions[0].Task.ConversationID ||
		store.submissions[0].Task.WorkspaceID != store.value.ID ||
		store.submissions[0].Task.InputRevision == nil || *store.submissions[0].Task.InputRevision != revision || len(store.submissions[0].Task.ContextDigest) != 32 {
		t.Fatalf("submitted task Workspace input = %#v", store.submissions)
	}
}

func TestTaskServiceSubmitCapturesClientInstallationAuthorization(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	principal.Kind = identity.KindClient
	principal.TokenID = "t7654321"
	principal.ClientInstallationID = "i1234567"
	if _, err := service.Submit(context.Background(), principal, SubmitTaskCommand{
		HostID: "h1234567", ModelID: "model-a", Objective: "review this project", IdempotencyKey: "client-submit-001",
	}); err != nil {
		t.Fatal(err)
	}
	if len(store.submissions) != 1 {
		t.Fatalf("SubmitTask calls = %d, want 1", len(store.submissions))
	}
	authorization := store.submissions[0].Task.Authorization
	if authorization.Kind != string(identity.KindClient) || authorization.TokenID != principal.TokenID || authorization.ClientInstallationID != principal.ClientInstallationID {
		t.Fatalf("client authorization snapshot = %#v", authorization)
	}
}

func TestTaskServiceApplicationTargetIsValidatedAndBoundToTaskHash(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	command := SubmitTaskCommand{HostID: "h1234567", ModelID: "model-a", Objective: "find a message", IdempotencyKey: "app-target-001"}
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	command.ApplicationID = WechatApplicationID
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); err != nil {
		t.Fatal(err)
	}
	if store.submissions[1].Task.ApplicationID != WechatApplicationID ||
		bytes.Equal(store.submissions[0].Idempotency.RequestHash, store.submissions[1].Idempotency.RequestHash) {
		t.Fatalf("application target was not persisted or hashed: %#v", store.submissions)
	}
	command.ApplicationID = "unknown"
	if _, err := service.Submit(context.Background(), taskTestPrincipal(), command); domain.CodeOf(err) != domain.CodeInvalidArgument || len(store.submissions) != 2 {
		t.Fatalf("unknown application error=%v, submissions=%d", err, len(store.submissions))
	}
}

func TestConversationReceiptBindsApplicationAndReferenceTarget(t *testing.T) {
	store := &conversationReceiptStoreStub{taskStoreStub: &taskStoreStub{conversations: map[string]conversation.Conversation{
		"c1234567": {ID: "c1234567", OwnerID: taskTestPrincipal().UserID, HostID: "h1234567"},
	}}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	command := AcceptConversationMessageCommand{ServiceInstanceID: "11111111-1111-4111-8111-111111111111",
		ClientMessageID: "app-message-001", IdempotencyKey: "app-message-001", ReferenceTaskID: "q1234567",
		HostID: "h1234567", ApplicationID: WechatApplicationID, ModelID: "model-a", Content: "continue"}
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", command); err != nil {
		t.Fatal(err)
	}
	if len(store.receipts) != 1 || store.receipts[0].Input.ApplicationID != WechatApplicationID || store.receipts[0].Input.ReferenceTaskID != command.ReferenceTaskID {
		t.Fatalf("message application target = %#v", store.receipts)
	}
	command.ReferenceTaskID = "invalid"
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", command); domain.CodeOf(err) != domain.CodeInvalidArgument || len(store.receipts) != 1 {
		t.Fatalf("invalid reference Task error=%v, receipts=%d", err, len(store.receipts))
	}
	command.ApplicationID = "unknown"
	command.ReferenceTaskID = "q1234567"
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", command); domain.CodeOf(err) != domain.CodeInvalidArgument || len(store.receipts) != 1 {
		t.Fatalf("unknown application error=%v, receipts=%d", err, len(store.receipts))
	}
}

func TestConversationReceiptRoutesAutomaticallyAndBindsReference(t *testing.T) {
	store := &conversationReceiptStoreStub{taskStoreStub: &taskStoreStub{conversations: map[string]conversation.Conversation{
		"c1234567": {ID: "c1234567", OwnerID: taskTestPrincipal().UserID},
	}}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	base := AcceptConversationMessageCommand{ServiceInstanceID: "11111111-1111-4111-8111-111111111111",
		ClientMessageID: "message-auto-route", IdempotencyKey: "message-auto-route", ModelID: "model-a", Content: "work"}
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", base); err != nil {
		t.Fatal(err)
	}
	first := store.receipts[0]
	base.ReferenceTaskID = "q1234567"
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", base); err != nil {
		t.Fatal(err)
	}
	second := store.receipts[1]
	if first.Input.ReferenceTaskID != "" || second.Input.ReferenceTaskID != "q1234567" ||
		bytes.Equal(first.RequestHash, second.RequestHash) {
		t.Fatalf("reference or idempotency fingerprint lost: first=%+v second=%+v", first, second)
	}
}

func TestConversationReceiptValidatesAndHashesAttachmentIDs(t *testing.T) {
	store := &conversationReceiptStoreStub{taskStoreStub: &taskStoreStub{conversations: map[string]conversation.Conversation{
		"c1234567": {ID: "c1234567", OwnerID: taskTestPrincipal().UserID},
	}}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	attachmentID := "attachment-slot-001"
	command := AcceptConversationMessageCommand{ServiceInstanceID: "11111111-1111-4111-8111-111111111111",
		ClientMessageID: "attachment-msg-001", IdempotencyKey: "attachment-msg-001", ModelID: "model-a", Content: "review this", ClientAttachmentIDs: []string{attachmentID}}
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", command); err != nil {
		t.Fatal(err)
	}
	if len(store.receipts) != 1 || len(store.receipts[0].Input.ClientAttachmentIDs) != 1 ||
		store.receipts[0].Input.ClientAttachmentIDs[0] != attachmentID {
		t.Fatalf("attachment slot was not persisted into the receipt: %#v", store.receipts)
	}
	firstHash := append([]byte(nil), store.receipts[0].RequestHash...)
	command.ClientAttachmentIDs = nil
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", command); err != nil {
		t.Fatal(err)
	}
	if len(store.receipts) != 2 || bytes.Equal(firstHash, store.receipts[1].RequestHash) {
		t.Fatal("attachment IDs were not included in the idempotency request hash")
	}

	command.ClientAttachmentIDs = []string{"invalid slot!"}
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", command); domain.CodeOf(err) != domain.CodeInvalidArgument || len(store.receipts) != 2 {
		t.Fatalf("invalid attachment error=%v receipts=%d", err, len(store.receipts))
	}
	command.ClientAttachmentIDs = []string{attachmentID, attachmentID}
	if _, _, err := service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", command); domain.CodeOf(err) != domain.CodeInvalidArgument || len(store.receipts) != 2 {
		t.Fatalf("duplicate attachment error=%v receipts=%d", err, len(store.receipts))
	}
}

func TestTaskServiceRejectsUnconfiguredModelBeforeSubmitting(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		HostID: "h1234567", ModelID: "unknown", Objective: "do work", IdempotencyKey: "retry-key-002",
	})
	if domain.CodeOf(err) != domain.CodeInvalidArgument || len(store.submissions) != 0 {
		t.Fatalf("unconfigured model error=%v submissions=%d", err, len(store.submissions))
	}
}

func TestTaskServiceRejectsUnscopedAPIKeyBeforeStoreWrite(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567",
		HostIDs: []string{"h1234567"}, Scopes: []identity.Scope{identity.ScopeTaskRead},
	}
	_, err = service.Submit(context.Background(), principal, SubmitTaskCommand{
		HostID: "h1234567", ModelID: "model-a", Objective: "do work", IdempotencyKey: "retry-key-003",
	})
	if domain.CodeOf(err) != domain.CodeForbidden || len(store.submissions) != 0 {
		t.Fatalf("unscoped API key error=%v submissions=%d", err, len(store.submissions))
	}
}

func TestConversationReceiptRecordsSelectedHostWithinConversation(t *testing.T) {
	store := &conversationReceiptStoreStub{taskStoreStub: &taskStoreStub{conversations: map[string]conversation.Conversation{
		"c1234567": {ID: "c1234567", OwnerID: "u1234567", HostID: "h7654321"},
	}}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", AcceptConversationMessageCommand{
		ServiceInstanceID: "11111111-1111-4111-8111-111111111111", ClientMessageID: "retry-key-004", IdempotencyKey: "retry-key-004",
		HostID: "h1234567", ModelID: "model-a", Content: "continue",
	})
	if err != nil || len(store.receipts) != 1 || store.receipts[0].Input.HostID != "h1234567" {
		t.Fatalf("selected host was not recorded per message: error=%v receipts=%+v", err, store.receipts)
	}
}

func TestConversationReceiptDefersConversationAndSelectedHostAuthorization(t *testing.T) {
	store := &conversationReceiptStoreStub{taskStoreStub: &taskStoreStub{conversations: map[string]conversation.Conversation{
		"c1234567": {ID: "c1234567", OwnerID: "u1234567", HostID: "h7654321"},
	}}}
	authorizer := &taskAuthorizerStub{hostErrors: map[string]error{
		"h7654321": domain.NewError(domain.CodeNotFound, "host not found"),
		"h1234567": domain.NewError(domain.CodeNotFound, "host not found"),
	}}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = service.AcceptConversationMessage(context.Background(), taskTestPrincipal(), "c1234567", AcceptConversationMessageCommand{
		ServiceInstanceID: "11111111-1111-4111-8111-111111111111", ClientMessageID: "retry-key-012", IdempotencyKey: "retry-key-012",
		HostID: "h1234567", ModelID: "model-a", Content: "continue",
	})
	if err != nil || len(store.receipts) != 1 || authorizer.lastHost != "" {
		t.Fatalf("receipt checked Host availability: error=%v receipts=%d authorized_host=%s", err, len(store.receipts), authorizer.lastHost)
	}
}

func TestTaskServiceListRejectsAPIKeyTaskScope(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567",
		Scopes: []identity.Scope{identity.ScopeTaskRead},
	}
	if _, err := service.List(context.Background(), principal, TaskListRequest{}); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("API key task access should be denied: %v", err)
	}
	if store.listHostIDs != nil {
		t.Fatalf("denied API key reached task storage: %#v", store.listHostIDs)
	}
}

func TestTaskServiceListHidesTasksWithoutHostReadAccess(t *testing.T) {
	store := &taskStoreStub{listTasksPage: TaskPage{Items: []task.Task{
		{ID: "qprivate1", OwnerID: "u1234567", ProjectID: "p1234567", InitiatorID: "u7654321", HostID: "hprivate1", Objective: "private summary"},
		{ID: "qforbidden1", OwnerID: "u1234567", ProjectID: "p1234567", InitiatorID: "u7654321", HostID: "hforbid01", Objective: "forbidden summary"},
		{ID: "qvisible1", OwnerID: "u1234567", ProjectID: "p1234567", InitiatorID: "u1234567", HostID: "hvisible1", Objective: "visible summary"},
	}, NextCursor: "next-page", K2Projections: map[string]TaskK2Projection{
		"qprivate1": {}, "qforbidden1": {}, "qvisible1": {},
	}}}
	authorizer := &taskAuthorizerStub{hostErrors: map[string]error{
		"hprivate1": domain.NewError(domain.CodeNotFound, "host not found"),
		"hforbid01": domain.NewError(domain.CodeForbidden, "host access denied"),
	}}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.List(context.Background(), taskTestPrincipal(), TaskListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, visibleProjection := page.K2Projections["qvisible1"]
	if len(page.Items) != 1 || page.Items[0].ID != "qvisible1" || page.NextCursor != "next-page" || authorizer.calls != 3 ||
		len(page.K2Projections) != 1 || !visibleProjection {
		t.Fatalf("task page exposed an unauthorized project task or lost its cursor: %#v (authorizer calls=%d)", page, authorizer.calls)
	}
}

func TestTaskServicePreservesInitiatorTaskReadAfterHostAccessLoss(t *testing.T) {
	store := &taskStoreStub{
		details: TaskDetails{Task: task.Task{
			ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", HostID: "h1234567",
			ExecutionLocation: "server", ModelID: "model-a",
			Budget: task.Budget{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: 50000},
			Status: task.StatusWaitingUser, Result: "private task output",
		}, Outcome: &TaskOutcome{TaskRevision: 0, Kind: TaskOutcomeKindFinal, MessageID: "m1234567"},
			PendingRequest: &task.PendingRequest{ID: "r1234567", Title: "private approval"},
			Steps:          []task.Step{{ID: "s1234567", Title: "private step"}}, Artifacts: []task.Artifact{{}}},
		events: []task.Event{{TaskID: "q1234567", Sequence: 1, Type: "task.status", Payload: []byte(`{}`), CreatedAt: time.Now()}},
	}
	authorizer := &taskAuthorizerStub{hostErrors: map[string]error{
		"h1234567": domain.NewError(domain.CodeForbidden, "host grant was revoked"),
	}}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := service.Get(context.Background(), taskTestPrincipal(), "q1234567"); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("initiator read a still-active Task after Host access was lost: %v", err)
	}
	store.details.Task.Status = task.StatusCancelling
	if details, err := service.Get(context.Background(), taskTestPrincipal(), "q1234567"); err != nil ||
		!details.ReadRestricted || details.Task.Status != task.StatusCancelling || details.Task.Result != "" || details.Outcome != nil || details.PendingRequest != nil ||
		len(details.Steps) != 0 || len(details.Artifacts) != 0 || details.Task.ExecutionLocation != "server" ||
		details.Task.ModelID != "model-a" || details.Task.Budget != (task.Budget{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: 50000}) {
		t.Fatalf("initiator did not receive a status-only view after Host grant revocation: details=%#v err=%v", details, err)
	}
	if page, err := service.ListEvents(context.Background(), taskTestPrincipal(), "q1234567", 0, 50); err != nil ||
		page.Status != task.StatusCancelling || len(page.Items) != 0 {
		t.Fatalf("revoked Task event read exposed activity instead of status only: page=%#v err=%v", page, err)
	}
	store.details.Task.Status = task.StatusCancelled
	if details, err := service.Get(context.Background(), taskTestPrincipal(), "q1234567"); err != nil || details.Task.Status != task.StatusCancelled {
		t.Fatalf("initiator lost the same Task terminal state after Host grant revocation: details=%#v err=%v", details.Task, err)
	}
	store.details.Task.InitiatorID = "u7654321"
	if _, err := service.Get(context.Background(), taskTestPrincipal(), "q1234567"); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("a non-initiator read another member's revoked Task: %v", err)
	}
	store.details.Task.InitiatorID = "u1234567"
	apiKey := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey,
		TokenID: "t1234567", HostIDs: []string{"h1234567"}, Scopes: []identity.Scope{identity.ScopeTaskRead}}
	store.details.Task.ProjectID = "p1234567"
	if _, err := service.Get(context.Background(), apiKey, "q1234567"); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("API key bypassed current Host authorization for a shared Task: %v", err)
	}
}

func TestTaskServiceTaskListIncludesInitiatorsWhenHostAccessIsUnavailable(t *testing.T) {
	store := &taskStoreStub{listTasksPage: TaskPage{Items: []task.Task{
		{ID: "qsafe001", ProjectID: "p1234567", InitiatorID: "u1234567", HostID: "hrevoke1", Status: task.StatusCancelling, Result: "private result"},
		{ID: "qother01", ProjectID: "p1234567", InitiatorID: "u7654321", HostID: "hrevoke1", Status: task.StatusCancelled},
		{ID: "qprivate1", InitiatorID: "u1234567", HostID: "hrevoke1", Status: task.StatusCancelling},
		{ID: "qallowed1", ProjectID: "p1234567", InitiatorID: "u1234567", HostID: "hallow01", Status: task.StatusRunning},
	}, K2Projections: map[string]TaskK2Projection{
		"qsafe001": {}, "qother01": {}, "qprivate1": {}, "qallowed1": {},
	}}}
	authorizer := &taskAuthorizerStub{hostErrors: map[string]error{
		"hrevoke1": domain.NewError(domain.CodeNotFound, "host grant was revoked"),
	}}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.List(context.Background(), taskTestPrincipal(), TaskListRequest{})
	if err != nil || len(page.Items) != 3 || page.Items[0].ID != "qsafe001" || page.Items[1].ID != "qprivate1" ||
		page.Items[2].ID != "qallowed1" || len(page.K2Projections) != 1 || page.Items[0].Result != "" ||
		page.Items[0].CurrentStep != "" {
		t.Fatalf("Task list hid the initiator's Host-unavailable Task or leaked another user's Task: page=%#v err=%v", page, err)
	}
}

func TestTaskServiceListEventsValidatesEnvelopeAndAllowsUnknownType(t *testing.T) {
	store := &taskStoreStub{
		details: TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567"}},
		events:  []task.Event{{TaskID: "q1234567", Sequence: 4, Type: "task.status", Payload: []byte(`{}`), CreatedAt: time.Now()}},
	}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.ListEvents(context.Background(), taskTestPrincipal(), "q1234567", 0, 50)
	if domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("event sequence gap returned %v", err)
	}
	store.events = []task.Event{{TaskID: "q1234567", Sequence: 1, Type: "task.unknown", Payload: []byte(`{}`), CreatedAt: time.Now()}}
	page, err := service.ListEvents(context.Background(), taskTestPrincipal(), "q1234567", 0, 50)
	if err != nil || len(page.Items) != 1 || page.Items[0].Type != "task.unknown" || page.Items[0].Sequence != 1 {
		t.Fatalf("safe unknown event envelope was rejected or changed: page=%#v err=%v", page, err)
	}
	store.events = []task.Event{{TaskID: "q1234567", Sequence: 1, Type: "task.future\r\nid: 99", Payload: []byte(`{"secret":"hidden"}`), CreatedAt: time.Now()}}
	_, err = service.ListEvents(context.Background(), taskTestPrincipal(), "q1234567", 0, 50)
	if domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("unsafe unknown event type returned %v", err)
	}
}

func TestTaskServiceListEventsPreservesAndAuthorizesExpiredCursorSnapshot(t *testing.T) {
	store := &taskStoreStub{
		details:      TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567"}},
		eventPage:    &TaskEventPage{HostID: "h1234567", Status: task.StatusRunning, CurrentSequence: 9},
		eventPageErr: domain.NewError(domain.CodeEventCursorExpired, "event cursor has expired"),
	}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}

	page, err := service.ListEvents(context.Background(), taskTestPrincipal(), "q1234567", 3, 50)
	if domain.CodeOf(err) != domain.CodeEventCursorExpired || page.HostID != "h1234567" || page.CurrentSequence != 9 ||
		authorizer.calls != 1 || authorizer.lastHost != "h1234567" || authorizer.lastScope != taskReadScope {
		t.Fatalf("page=%#v err=%v auth=%#v", page, err, authorizer)
	}

	authorizer.err = domain.NewError(domain.CodeForbidden, "task scope is required")
	page, err = service.ListEvents(context.Background(), taskTestPrincipal(), "q1234567", 3, 50)
	if domain.CodeOf(err) != domain.CodeNotFound || page.CurrentSequence != 0 || authorizer.calls != 2 {
		t.Fatalf("unauthorized expired cursor page=%#v err=%v auth=%#v", page, err, authorizer)
	}
}

func TestTaskServiceRedactsArtifactsAfterWorkspaceOwnershipTransfer(t *testing.T) {
	tests := []struct {
		name           string
		taskOwnerID    string
		initiatorID    string
		workspaceOwner string
		requesterID    string
		visible        bool
	}{
		{name: "current owner", taskOwnerID: "u1234567", initiatorID: "u1234567", workspaceOwner: "u1234567", requesterID: "u1234567", visible: true},
		{name: "previous owner after transfer", taskOwnerID: "u1234567", initiatorID: "u1234567", workspaceOwner: "u7654321", requesterID: "u1234567"},
		{name: "project initiator owns workspace", taskOwnerID: "u1234567", initiatorID: "u7654321", workspaceOwner: "u7654321", requesterID: "u7654321", visible: true},
		{name: "project member does not own workspace", taskOwnerID: "u1234567", initiatorID: "u7654321", workspaceOwner: "u7654321", requesterID: "u2345678"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &taskWorkspaceStoreStub{
				taskStoreStub: &taskStoreStub{
					details: TaskDetails{
						Task:      task.Task{ID: "q1234567", OwnerID: test.taskOwnerID, InitiatorID: test.initiatorID, HostID: "h1234567", WorkspaceID: "w1234567"},
						Artifacts: []task.Artifact{{ID: "a1234567", TaskID: "q1234567", StepID: "s1234567", Path: "reports/private.txt"}},
					},
					events: []task.Event{{
						TaskID: "q1234567", Sequence: 1, Type: "task.artifact", Payload: []byte(`{"path":"reports/private.txt"}`), CreatedAt: time.Now(),
					}},
				},
				value: workspace.Workspace{ID: "w1234567", OwnerID: test.workspaceOwner, State: workspace.StateReady},
			}
			service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
			if err != nil {
				t.Fatal(err)
			}
			principal := taskTestPrincipal()
			principal.UserID = test.requesterID

			details, err := service.Get(context.Background(), principal, "q1234567")
			if err != nil {
				t.Fatal(err)
			}
			page, err := service.ListEvents(context.Background(), principal, "q1234567", 0, 50)
			if err != nil || len(page.Items) != 1 {
				t.Fatalf("artifact event page = %#v, err=%v", page, err)
			}
			if test.visible {
				if len(details.Artifacts) != 1 || string(page.Items[0].Payload) != `{"path":"reports/private.txt"}` {
					t.Fatalf("Workspace owner lost artifact metadata: details=%#v page=%#v", details.Artifacts, page.Items)
				}
			} else if len(details.Artifacts) != 0 || string(page.Items[0].Payload) != `{"redacted":true}` {
				t.Fatalf("non-owner retained artifact metadata: details=%#v page=%#v", details.Artifacts, page.Items)
			}
		})
	}
}

func TestTaskServiceHidesInternalRouteTaskFromPublicSurfaces(t *testing.T) {
	store := &taskStoreStub{details: TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", Status: task.StatusRunning, InternalTool: true}}}
	authorizer := &taskAuthorizerStub{}
	service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer, actions: store}
	principal := taskTestPrincipal()

	if _, err := service.Get(context.Background(), principal, "q1234567"); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("internal route Task detail error = %v, want not found", err)
	}
	if _, err := service.ListEvents(context.Background(), principal, "q1234567", 0, 10); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("internal route Task events error = %v, want not found", err)
	}
	if _, err := service.RequestAction(context.Background(), principal, "q1234567", task.ActionCancel, task.StatusRunning, "internal-task-cancel-001"); domain.CodeOf(err) != domain.CodeNotFound || store.actionCalls != 0 {
		t.Fatalf("internal route Task action error=%v action_calls=%d, want hidden without mutation", err, store.actionCalls)
	}
}

func TestTaskServiceGetExpiresOnlyTheAuthorizedPendingRequestAndReloads(t *testing.T) {
	expiresAt := time.Now().UTC().Add(-time.Minute)
	respondedAt := time.Now().UTC()
	initial := TaskDetails{
		Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", Status: task.StatusWaitingUser, WaitingReason: "approval_required"},
		PendingRequest: &task.PendingRequest{
			ID: "r1234567", TaskID: "q1234567", Version: 7, Kind: "approval", Title: "Approve write",
			Object: "report.txt", Content: "Create report.txt", Impact: "Writes to the authorized Workspace",
			Status: task.PendingRequestPending, ExpiresAt: &expiresAt,
		},
	}
	resolved := initial
	resolved.Task.Status, resolved.Task.WaitingReason = task.StatusQueued, ""
	resolved.PendingRequest = &task.PendingRequest{
		ID: "r1234567", TaskID: "q1234567", Version: 7, Kind: "approval", Title: "Approve write",
		Object: "report.txt", Content: "Create report.txt", Impact: "Writes to the authorized Workspace",
		Status: task.PendingRequestExpired, Decision: task.PendingDecisionReject,
		ExpiresAt: &expiresAt, RespondedAt: &respondedAt,
	}
	store := &pendingExpiryTaskStoreStub{
		taskStoreStub: &taskStoreStub{}, initialDetails: initial, expiredDetails: resolved, expireChanged: true,
	}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	details, err := service.Get(context.Background(), taskTestPrincipal(), "q1234567")
	if err != nil || details.Task.Status != task.StatusQueued || details.PendingRequest == nil ||
		details.PendingRequest.Status != task.PendingRequestExpired || store.getCalls != 2 || store.expireCalls != 1 ||
		store.expireActorID != "u1234567" || store.expireTaskID != "q1234567" || store.expirePendingID != "r1234567" ||
		store.expireVersion != 7 || authorizer.lastScope != identity.ScopeTaskRead {
		t.Fatalf("Get after approval expiry = %#v err=%v store=%#v auth=%#v", details, err, store, authorizer)
	}
}

func TestTaskValidationReviewSnapshotHidesRevokedWorkspaceEvidence(t *testing.T) {
	const ownerID, actorID, taskID, conversationID, workspaceID = "u7654321", "u1234567", "q1234567", "c1234567", "w1234567"
	const result = "workspace output"
	revision, desiredRevision := int64(3), int64(3)
	digest := sha256.Sum256([]byte(result))
	step := task.Step{ID: "s1234567", TaskID: taskID, Sequence: 2, Kind: "tool", Status: task.StepSucceeded,
		Title: "Read private file", Summary: "PRIVATE WORKSPACE SUMMARY", ToolName: "morde_workspace_read",
		TaskRevision: &revision, DetailState: "available"}
	artifact := task.Artifact{ID: "a1234567", TaskID: taskID, StepID: step.ID, Label: "private.txt", Path: "private.txt"}
	evidence := &TaskValidationEvidenceRecord{TaskRevision: revision, EventSequence: 9, ResultSHA256: hex.EncodeToString(digest[:]),
		Claims: []TaskValidationEvidenceClaimRecord{{ID: "c1", StartByte: 0, EndByte: int32(len(result)), EvidenceRefs: []TaskValidationEvidenceRefRecord{
			{Kind: TaskValidationEvidenceAction, ID: step.ID, TaskRevision: revision, Sequence: step.Sequence},
			{Kind: TaskValidationEvidenceSideEffect, ID: artifact.ID, TaskRevision: revision, Sequence: 4},
		}}}}
	details := TaskDetails{Task: task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: actorID, ConversationID: conversationID,
		WorkspaceID: workspaceID, WorkspaceOwnerID: ownerID, Status: task.StatusCompleted, CurrentRevision: &revision,
		DesiredRevision: &desiredRevision, Objective: "Read a file", Result: result}, Steps: []task.Step{step}, Artifacts: []task.Artifact{artifact},
		ValidationEvidence: evidence}
	store := &taskWorkspaceStoreStub{taskStoreStub: &taskStoreStub{details: details}, value: workspace.Workspace{ID: workspaceID,
		OwnerID: ownerID, State: workspace.StateReady}}
	authorizer := &taskAuthorizerStub{}
	service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer}
	claim := TaskValidationReviewClaim{OwnerID: ownerID, InitiatorID: actorID, ConversationID: conversationID, TaskID: taskID,
		TaskRevision: revision, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1, LeaseOwner: "review-worker"}

	snapshot, err := service.GetTaskValidationReviewSnapshot(context.Background(), claim)
	if err != nil || snapshot.ValidationEvidence != nil || len(snapshot.Artifacts) != 0 || snapshot.Steps[0].DetailState != "restricted" ||
		strings.Contains(snapshot.Steps[0].Summary, "PRIVATE") {
		t.Fatalf("review snapshot exposed revoked Workspace data: %+v, %v", snapshot, err)
	}
}

func TestTaskValidationReviewSnapshotRejectsExpiredClaim(t *testing.T) {
	current := false
	store := &taskStoreStub{validationClaimCurrent: &current}
	service := &TaskService{store: store}
	claim := TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		TaskID: "q1234567", TaskRevision: 1, ResultEventSequence: 2, ResultSHA256: bytes.Repeat([]byte{0x12}, 32),
		ClaimGeneration: 1, LeaseOwner: "review-worker"}
	if _, err := service.GetTaskValidationReviewSnapshot(context.Background(), claim); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("expired validation claim error=%v, want conflict", err)
	}
	if store.details.Task.ID != "" {
		t.Fatal("expired validation claim read Task details before checking its active lease")
	}
}

func TestTaskServiceRetryBatchItemRequiresControlScopeAndUsesStableIdempotency(t *testing.T) {
	store := &taskStoreStub{details: TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567"}}}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	for range 2 {
		if err := service.RetryBatchItem(context.Background(), principal, "q1234567", "b1234567", "retry-key-123"); err != nil {
			t.Fatal(err)
		}
	}
	if store.retryCalls != 2 || store.retryTaskID != "q1234567" || store.retryItemID != "b1234567" ||
		store.retryRecord.OwnerID != principal.UserID || store.retryRecord.Operation != "task.batch_item.retry" ||
		store.retryRecord.ResourceID != "q1234567" || store.retryRecord.RelatedID != "b1234567" ||
		authorizer.lastHost != "h1234567" || authorizer.lastScope != identity.ScopeTaskControl {
		t.Fatalf("retry authorization/record mismatch: calls=%d record=%#v auth=%#v", store.retryCalls, store.retryRecord, authorizer)
	}
	if !bytes.Equal(store.retryRecords[0].RequestHash, store.retryRecords[1].RequestHash) {
		t.Fatal("repeating an identical action changed its request hash")
	}
	if err := service.RetryBatchItem(context.Background(), principal, "q1234567", "b8765432", "retry-key-123"); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(store.retryRecords[0].RequestHash, store.retryRecord.RequestHash) {
		t.Fatal("reusing a key for a different batch item produced the same request hash")
	}
}

func TestTaskServiceRetryBatchItemRejectsUnscopedKeyAndHidesUnauthorizedHost(t *testing.T) {
	store := &taskStoreStub{details: TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567"}}}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567",
		HostIDs: []string{"h1234567"}, Scopes: []identity.Scope{identity.ScopeTaskRead},
	}
	if err := service.RetryBatchItem(context.Background(), principal, "q1234567", "b1234567", "retry-key-124"); domain.CodeOf(err) != domain.CodeNotFound || store.retryCalls != 0 {
		t.Fatalf("unscoped retry err=%v writes=%d", err, store.retryCalls)
	}
	principal = taskTestPrincipal()
	authorizer.hostErrors = map[string]error{"h1234567": domain.NewError(domain.CodeNotFound, "host not found")}
	if err := service.RetryBatchItem(context.Background(), principal, "q1234567", "b1234567", "retry-key-124"); domain.CodeOf(err) != domain.CodeNotFound || store.retryCalls != 0 {
		t.Fatalf("unauthorized retry err=%v writes=%d", err, store.retryCalls)
	}
}

func TestTaskServiceRespondToPendingRequiresControlAndUsesVersionedIdempotency(t *testing.T) {
	store := &taskStoreStub{details: TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567"}}}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	for range 2 {
		if err := service.RespondToPendingRequest(context.Background(), principal, "q1234567", "r1234567", 3, task.PendingDecisionApprove, "approve-key-001"); err != nil {
			t.Fatal(err)
		}
	}
	if store.pendingCalls != 2 || store.pendingTaskID != "q1234567" || store.pendingID != "r1234567" || store.pendingVersion != 3 ||
		store.pendingDecision != task.PendingDecisionApprove || store.pendingRecord.Operation != "task.pending.respond" ||
		store.pendingRecord.OwnerID != principal.UserID || store.pendingRecord.ResourceID != "q1234567" || store.pendingRecord.RelatedID != "r1234567" ||
		authorizer.lastHost != "h1234567" || authorizer.lastScope != identity.ScopeTaskControl {
		t.Fatalf("pending response authorization/record mismatch: calls=%d record=%#v auth=%#v", store.pendingCalls, store.pendingRecord, authorizer)
	}
	principal = identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567", HostIDs: []string{"h1234567"}, Scopes: []identity.Scope{identity.ScopeTaskRead}}
	if err := service.RespondToPendingRequest(context.Background(), principal, "q1234567", "r1234567", 3, task.PendingDecisionApprove, "approve-key-002"); domain.CodeOf(err) != domain.CodeNotFound || store.pendingCalls != 2 {
		t.Fatalf("unscoped response err=%v writes=%d", err, store.pendingCalls)
	}
	if err := service.RespondToPendingRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 0, task.PendingDecisionApprove, "approve-key-003"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.pendingCalls != 2 {
		t.Fatalf("invalid version err=%v writes=%d", err, store.pendingCalls)
	}
}

func TestTaskServiceAnswerClarificationRequiresControlAndBindsAnswerToVersion(t *testing.T) {
	store := &taskStoreStub{details: TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567"}}}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	answer := "Use the staging environment."
	for range 2 {
		if err := service.AnswerClarificationRequest(context.Background(), principal, "q1234567", "r1234567", 4, answer, "", "clarify-key-001"); err != nil {
			t.Fatal(err)
		}
	}
	if store.clarificationCalls != 2 || store.clarificationTaskID != "q1234567" || store.clarificationID != "r1234567" ||
		store.clarificationVersion != 4 || store.clarificationAnswer != answer || store.clarificationRecord.Operation != "task.clarification.answer" ||
		store.clarificationRecord.OwnerID != principal.UserID || store.clarificationRecord.ResourceID != "q1234567" ||
		store.clarificationRecord.RelatedID != "r1234567" || authorizer.lastHost != "h1234567" || authorizer.lastScope != identity.ScopeTaskControl {
		t.Fatalf("clarification answer authorization/record mismatch: calls=%d record=%#v auth=%#v", store.clarificationCalls, store.clarificationRecord, authorizer)
	}
	principal = identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567",
		HostIDs: []string{"h1234567"}, Scopes: []identity.Scope{identity.ScopeTaskRead},
	}
	if err := service.AnswerClarificationRequest(context.Background(), principal, "q1234567", "r1234567", 4, answer, "", "clarify-key-002"); domain.CodeOf(err) != domain.CodeNotFound || store.clarificationCalls != 2 {
		t.Fatalf("unscoped answer err=%v writes=%d", err, store.clarificationCalls)
	}
	if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 0, answer, "", "clarify-key-003"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.clarificationCalls != 2 {
		t.Fatalf("invalid version err=%v writes=%d", err, store.clarificationCalls)
	}
	if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 4, "a\x00b", "", "clarify-key-004"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.clarificationCalls != 2 {
		t.Fatalf("NUL answer err=%v writes=%d", err, store.clarificationCalls)
	}
}

func TestTaskServiceStructuredClarificationBindsAnswersAndRejectsLegacyFallback(t *testing.T) {
	questions := []task.ClarificationQuestion{
		{ID: "environment", Prompt: "Where?", Type: task.ClarificationSingleChoice, Required: true,
			Options: []task.ClarificationQuestionOption{{ID: "staging", Label: "Staging"}, {ID: "prod", Label: "Production"}}},
		{ID: "notes", Prompt: "Notes?", Type: task.ClarificationFreeText, AllowSkip: true, Options: []task.ClarificationQuestionOption{}},
	}
	request := task.ClarificationRequest{ID: "r1234567", TaskID: "q1234567", Version: 4, ModelStepID: "s1234567",
		CallID: "call-ask-user", Question: "Please answer both questions.", Questions: questions, Status: task.ClarificationPending}
	store := &taskStoreStub{details: TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567",
		Status: task.StatusWaitingUser, WaitingReason: "clarification_required"}, ClarificationRequests: []task.ClarificationRequest{request}}}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	answers := []task.ClarificationAnswer{
		{QuestionID: "environment", OptionIDs: []string{"staging"}},
		{QuestionID: "notes", Skipped: true, OptionIDs: []string{}},
	}
	for range 2 {
		if err := service.AnswerStructuredClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 4,
			answers, "structured-answer-001"); err != nil {
			t.Fatal(err)
		}
	}
	if store.answerCalls != 2 || store.answerTaskID != "q1234567" ||
		store.answerID != "r1234567" || store.answerVersion != 4 ||
		store.answerRecord.Operation != "task.clarification.structured_answer" ||
		store.answerRecord.OwnerID != "u1234567" || store.answerRecord.RelatedID != "r1234567" ||
		store.answerRecord.Key != "structured-answer-001" || len(store.answers) != 2 ||
		authorizer.lastHost != "h1234567" || authorizer.lastScope != identity.ScopeTaskControl {
		t.Fatalf("structured clarification authorization/record mismatch: calls=%d record=%#v auth=%#v", store.answerCalls, store.answerRecord, authorizer)
	}
	if err := service.AnswerClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 4,
		"legacy answer", "", "legacy-answer-001"); domain.CodeOf(err) != domain.CodeConflict || store.clarificationCalls != 0 {
		t.Fatalf("legacy free-text fallback for a structured group error=%v writes=%d", err, store.clarificationCalls)
	}
	if err := service.AnswerStructuredClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 3,
		answers, "structured-answer-stale"); domain.CodeOf(err) != domain.CodeConflict || store.answerCalls != 2 {
		t.Fatalf("stale structured clarification error=%v writes=%d", err, store.answerCalls)
	}
	if err := service.AnswerStructuredClarificationRequest(context.Background(), taskTestPrincipal(), "q1234567", "r1234567", 4,
		answers[:1], "structured-answer-incomplete"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.answerCalls != 2 {
		t.Fatalf("incomplete structured answer error=%v writes=%d", err, store.answerCalls)
	}
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey,
		TokenID: "t1234567", HostIDs: []string{"h1234567"}, Scopes: []identity.Scope{identity.ScopeTaskRead}}
	if err := service.AnswerStructuredClarificationRequest(context.Background(), principal, "q1234567", "r1234567", 4,
		answers, "structured-answer-no-control"); domain.CodeOf(err) != domain.CodeNotFound || store.answerCalls != 2 {
		t.Fatalf("unscoped structured answer error=%v writes=%d", err, store.answerCalls)
	}
}

func TestTaskServiceRequestActionRequiresControlAndUsesExpectedStatusInIdempotency(t *testing.T) {
	taskValue := task.Task{ID: "q1234567", OwnerID: "u1234567", HostID: "h1234567", Status: task.StatusRunning}
	store := &taskStoreStub{
		details:      TaskDetails{Task: taskValue},
		actionResult: TaskActionResult{Task: taskValue, Action: task.ActionPause, UnsettledOperationIDs: []string{"o1234567"}},
	}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := taskTestPrincipal()
	for range 2 {
		if _, err := service.RequestAction(context.Background(), principal, taskValue.ID, task.ActionPause, task.StatusRunning, "pause-key-001"); err != nil {
			t.Fatal(err)
		}
	}
	if store.actionCalls != 2 || store.actionTaskID != taskValue.ID || store.action != task.ActionPause ||
		store.actionExpected != task.StatusRunning || store.actionRecord.Operation != "task.action.pause" ||
		store.actionRecord.OwnerID != principal.UserID || store.actionRecord.RelatedID != taskValue.ID ||
		!domain.ValidTaskActionID(store.actionRequestID) || authorizer.lastHost != taskValue.HostID || authorizer.lastScope != identity.ScopeTaskControl {
		t.Fatalf("task action authorization/record mismatch: calls=%d request=%#v auth=%#v", store.actionCalls, store.actionRecord, authorizer)
	}
	firstHash := append([]byte(nil), store.actionRecord.RequestHash...)
	legacyHash, err := hashIdempotencyRequest(struct {
		Action         task.Action `json:"action"`
		TaskID         string      `json:"task_id"`
		ExpectedStatus task.Status `json:"expected_status"`
	}{task.ActionPause, taskValue.ID, task.StatusRunning})
	if err != nil || !bytes.Equal(firstHash, legacyHash) {
		t.Fatalf("omitting revision fence changed legacy idempotency hash: err=%v", err)
	}
	if _, err := service.RequestAction(context.Background(), principal, taskValue.ID, task.ActionPause, task.StatusQueued, "pause-key-001"); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(firstHash, store.actionRecord.RequestHash) {
		t.Fatal("expected_status did not affect the idempotency request hash")
	}
	statusHash := append([]byte(nil), store.actionRecord.RequestHash...)
	fence := &TaskActionRevisionFence{CurrentRevision: 5, DesiredRevision: 7}
	if _, err := service.RequestActionWithRevisionFence(context.Background(), principal, taskValue.ID, task.ActionPause, task.StatusRunning, fence, "pause-revision-key-001"); err != nil {
		t.Fatal(err)
	}
	if store.actionRevisionFence == nil || *store.actionRevisionFence != *fence || bytes.Equal(statusHash, store.actionRecord.RequestHash) {
		t.Fatalf("revision fence was not passed or included in idempotency hash: fence=%#v", store.actionRevisionFence)
	}
	if _, err := service.RequestActionWithRevisionFence(context.Background(), principal, taskValue.ID, task.ActionPause, task.StatusRunning,
		&TaskActionRevisionFence{CurrentRevision: -1, DesiredRevision: 7}, "pause-invalid-fence-key"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.actionCalls != 4 {
		t.Fatalf("negative revision fence err=%v calls=%d", err, store.actionCalls)
	}
	principal = identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567", HostIDs: []string{taskValue.HostID}, Scopes: []identity.Scope{identity.ScopeTaskRead}}
	if _, err := service.RequestAction(context.Background(), principal, taskValue.ID, task.ActionCancel, task.StatusRunning, "cancel-key-001"); domain.CodeOf(err) != domain.CodeNotFound || store.actionCalls != 4 {
		t.Fatalf("unscoped cancel err=%v writes=%d", err, store.actionCalls)
	}
	if _, err := service.RequestAction(context.Background(), taskTestPrincipal(), taskValue.ID, task.ActionResume, task.StatusRunning, "resume-key-001"); domain.CodeOf(err) != domain.CodeInvalidArgument || store.actionCalls != 4 {
		t.Fatalf("invalid expected status err=%v writes=%d", err, store.actionCalls)
	}
}

func TestTaskServiceListFiltersKeyHostsThroughCurrentAuthorization(t *testing.T) {
	store := &taskStoreStub{}
	authorizer := &taskAuthorizerStub{}
	service, err := NewTaskService(store, authorizer, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{
		UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey, TokenID: "t1234567",
		HostIDs: []string{"h7654321", "h1234567", "h1234567"}, Scopes: []identity.Scope{identity.ScopeTaskRead},
	}
	authorizer.err = domain.NewError(domain.CodeNotFound, "host not found")
	if _, err := service.List(context.Background(), principal, TaskListRequest{}); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("API key task access should be denied: %v", err)
	}
	if store.listHostIDs != nil || authorizer.calls != 0 {
		t.Fatalf("denied API key reached task storage/host authorization: hosts=%#v calls=%d", store.listHostIDs, authorizer.calls)
	}
}

func TestTaskServiceRejectsModelCatalogFailure(t *testing.T) {
	store := &taskStoreStub{}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{err: errors.New("catalog unavailable")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Submit(context.Background(), taskTestPrincipal(), SubmitTaskCommand{
		HostID: "h1234567", ModelID: "model-a", Objective: "do work", IdempotencyKey: "retry-key-005",
	})
	if err == nil || len(store.submissions) != 0 {
		t.Fatalf("catalog error=%v submissions=%d", err, len(store.submissions))
	}
}
