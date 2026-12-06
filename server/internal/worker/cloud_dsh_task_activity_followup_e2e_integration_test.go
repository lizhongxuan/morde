package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	t15FollowupClientMessageID = "t15-followup-message-001"
	t15PriorClientMessageID    = "t15-prior-message-001"
	t15PriorResult             = "The login repair passed its tests."
	t15RoutedFollowupQuestion  = "请具体说明上一项任务做了什么？"
	t15RoutedFollowupAnswer    = "The saved activity record shows a successful public source search."
	t15SearchCallID            = "call_t15_search_001"
	t15ActivityReadCallID      = "call_t15_activity_read_001"
)

// TestT15RoutedFollowupReadsExactPublishedTaskActivity exercises formal
// conversation result publication, real message routing, the real TaskWorker
// and local DSH runtime, and the authorized PostgreSQL activity projection.
// The prior search step is synthetic test data; no public search is executed.
func TestT15RoutedFollowupReadsExactPublishedTaskActivity(t *testing.T) {
	requireT07LocalPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatalf("enable isolated Task execution: %v", err)
	}
	if _, err := store.CreateModelConnection(ctx, app.ModelConnectionRecord{
		ID: "p1234567", OwnerID: owner.ID, Name: "T15 synthetic route model", BaseURL: "https://models.example.invalid/v1",
		ModelName: "t15-synthetic", APIKeyCipher: bytes.Repeat([]byte{0x37}, 32),
	}); err != nil {
		t.Fatalf("create isolated synthetic model connection: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE model_connections SET checked_at=clock_timestamp(),capability_text=true WHERE id=$1`, "p1234567"); err != nil {
		t.Fatalf("mark synthetic text model as available: %v", err)
	}

	audit, err := app.NewAuditService(store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(store, store, store, audit, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 5, LoginWindow: time.Minute,
	}, f01DefaultHosts{})
	if err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, createF01Session(t, ctx, store, owner.ID))
	if err != nil || principal.Kind != identity.KindSession || principal.UserID != owner.ID {
		t.Fatalf("verify isolated session: principal=%+v err=%v", principal, err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	conversations, err := app.NewConversationService(store, credentials)
	if err != nil {
		t.Fatal(err)
	}
	serviceInstanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conversationValue, _, err := conversations.Create(ctx, principal, app.CreateConversationCommand{
		Title: "T15 task activity follow-up", IdempotencyKey: "t15-followup-conversation", ServiceInstanceID: serviceInstanceID,
	})
	if err != nil {
		t.Fatalf("create isolated conversation: %v", err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x6d}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetTaskAgentActivitySealer(sealer); err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}

	routeModel := &t15FollowupRouteModel{}
	routeWorker, err := NewConversationRouteWorker(ConversationRouteWorkerOptions{
		Queue: store, Actions: store, Models: routeModel, WorkerID: "t15-followup-route-worker",
		LeaseDuration: time.Minute, PollInterval: 5 * time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("create real ConversationRouteWorker: %v", err)
	}
	routeDone := t15StartWorker(t, "ConversationRouteWorker", routeWorker.Run)
	resultReviewWorker, err := NewConversationResultReviewWorker(store, 5*time.Millisecond, zap.NewNop())
	if err != nil {
		t.Fatalf("create real ConversationResultReviewWorker: %v", err)
	}
	resultReviewDone := t15StartWorker(t, "ConversationResultReviewWorker", resultReviewWorker.Run)

	priorMessage, replayed, err := tasks.AcceptConversationMessage(ctx, principal, conversationValue.ID,
		app.AcceptConversationMessageCommand{
			ServiceInstanceID: serviceInstanceID, ClientMessageID: t15PriorClientMessageID,
			IdempotencyKey: t15PriorClientMessageID, Content: "Repair the login flow and report the verified result.",
			ModelID: "p1234567", Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 4, ModelTokens: 4000},
		})
	if err != nil || replayed || priorMessage.ID == "" {
		t.Fatalf("accept prior conversation message: replayed=%t err=%v", replayed, err)
	}
	var priorTaskID string
	if err := waitF01(t, ctx, func() (bool, error) {
		message, found, err := store.FindConversationMessageByClientID(ctx, owner.ID, "", conversationValue.ID,
			t15PriorClientMessageID, serviceInstanceID)
		if err != nil || !found {
			return false, err
		}
		if message.RoutingStatus == "failed" {
			return false, errors.New("real ConversationRouteWorker failed to route the prior message")
		}
		if message.RoutingStatus != "routed" || message.TaskID == "" {
			return false, nil
		}
		priorTaskID = message.TaskID
		return true, nil
	}, routeDone, nil); err != nil {
		t.Fatalf("prior message was not routed into a Task: %v", err)
	}
	priorTask, found, err := store.ClaimNextTask(ctx, "t15-prior-result-publisher", time.Minute)
	if err != nil || !found || priorTask.ID != priorTaskID {
		t.Fatalf("claim prior routed Task: found=%t task_matches=%t err=%v", found, priorTask.ID == priorTaskID, err)
	}
	if err := store.MarkTaskActiveAttemptStarted(ctx, priorTask); err != nil {
		t.Fatalf("start prior Task active-time accounting: %v", err)
	}
	if priorTask.CurrentRevision == nil {
		t.Fatal("prior routed Task has no current revision")
	}
	priorAgentID, err := domain.NewCodexSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_agent_sessions(task_id,owner_id,session_id) VALUES ($1,$2,$3)`,
		priorTask.ID, owner.ID, priorAgentID); err != nil {
		t.Fatalf("create synthetic prior root Agent Session: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET agent_session_id=$2 WHERE id=$1`, priorTask.ID, priorAgentID); err != nil {
		t.Fatalf("link prior Task to its synthetic root Agent Session: %v", err)
	}

	// This persisted step is only a synthetic safe activity preview. It does not
	// assert that a real search ran, and its omitted detail remains unavailable.
	priorStepID, err := domain.NewStepID()
	if err != nil {
		t.Fatal(err)
	}
	priorRequestDigest := sha256.Sum256([]byte("synthetic test search request; no network call"))
	priorStep := task.Step{ID: priorStepID, TaskID: priorTask.ID, Sequence: 1, Kind: "tool", Status: task.StepSucceeded,
		Title: "Synthetic public search", Summary: "Synthetic search step for activity projection only.", AgentSessionID: priorAgentID,
		TaskRevision: priorTask.CurrentRevision, ToolCallKey: t15SearchCallID, ToolName: "morde_web_search",
		RequestDigest: priorRequestDigest[:], Phase: "execute", DetailState: "not_recorded"}
	stepEventPayload, err := json.Marshal(map[string]any{
		"step_id": priorStep.ID, "sequence": priorStep.Sequence, "kind": priorStep.Kind, "status": priorStep.Status,
		"detail": map[string]string{"tool": priorStep.ToolName, "call_id": priorStep.ToolCallKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: priorTask.ID, LeaseOwner: priorTask.Lease.Owner, LeaseVersion: priorTask.Lease.Version,
		Status: task.StatusRunning, CurrentStep: priorStep.ID, Usage: priorTask.Usage, Steps: []task.Step{priorStep},
		Event: task.Event{TaskID: priorTask.ID, Type: "task.step", Payload: stepEventPayload},
	}); err != nil {
		t.Fatalf("persist synthetic prior Task activity step: %v", err)
	}
	resultStepID, err := domain.NewStepID()
	if err != nil {
		t.Fatal(err)
	}
	resultStep := task.Step{ID: resultStepID, TaskID: priorTask.ID, Sequence: 2, Kind: "result", Status: task.StepSucceeded,
		Title: "Publish result", Summary: "The synthetic prior Task result was committed."}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: priorTask.ID, LeaseOwner: priorTask.Lease.Owner, LeaseVersion: priorTask.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: resultStep.ID, Result: t15PriorResult, Usage: priorTask.Usage,
		Steps: []task.Step{resultStep}, PublishResultMessage: true,
		Event: task.Event{TaskID: priorTask.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	}); err != nil {
		t.Fatalf("formally commit and enqueue prior Task result: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE conversation_result_batches batch SET deadline=clock_timestamp()-interval '1 second'
WHERE batch.state='pending' AND EXISTS (SELECT 1 FROM conversation_result_sources source
WHERE source.batch_message_id=batch.message_id AND source.task_id=$1)`, priorTask.ID); err != nil {
		t.Fatalf("make prior result batch ready for the real review worker: %v", err)
	}
	if err := waitF01(t, ctx, func() (bool, error) {
		var batchState, routeState, failure string
		err := pool.QueryRow(ctx, `SELECT batch.state,COALESCE(route.state,''),COALESCE(route.failure_reason,'')
FROM conversation_result_batches batch JOIN conversation_result_sources source ON source.batch_message_id=batch.message_id
LEFT JOIN conversation_message_routes route ON route.message_id=batch.trigger_message_id
WHERE source.task_id=$1 ORDER BY source.source_order LIMIT 1`, priorTask.ID).Scan(&batchState, &routeState, &failure)
		if err != nil {
			return false, err
		}
		if batchState == "failed" || batchState == "superseded" || routeState == "failed" {
			return false, fmt.Errorf("formal result publication stopped: batch=%q route=%q failure=%q", batchState, routeState, failure)
		}
		return batchState == "published", nil
	}, routeDone, nil); err != nil {
		t.Fatalf("prior Task result did not pass through formal result review and publication: %v", err)
	}
	routeModel.mu.Lock()
	reviewCount := routeModel.reviews
	routeModel.mu.Unlock()
	if reviewCount != 1 {
		t.Fatalf("formal result review classifier ran %d times; want one", reviewCount)
	}
	var publishedReplyCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE conversation_id=$1 AND role='assistant' AND strpos(content,$2)>0`, conversationValue.ID, t15PriorResult).
		Scan(&publishedReplyCount); err != nil || publishedReplyCount != 1 {
		t.Fatalf("formally published prior result appears %d times, err=%v", publishedReplyCount, err)
	}

	activityReader := &t15ObservedTaskActivityReader{CloudDSHTaskActivityReader: tasks}
	broker, err := app.NewCloudDSHToolBroker(store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	if err := broker.SetTaskActivityReader(activityReader); err != nil {
		t.Fatal(err)
	}
	if reads := activityReader.snapshot(); len(reads) != 0 {
		t.Fatalf("ordinary result delivery read task activity: %v", reads)
	}

	followupMessage, replayed, err := tasks.AcceptConversationMessage(ctx, principal, conversationValue.ID,
		app.AcceptConversationMessageCommand{
			ServiceInstanceID: serviceInstanceID, ClientMessageID: t15FollowupClientMessageID,
			PreviousClientMessageID: t15PriorClientMessageID, ReferenceTaskID: priorTask.ID,
			IdempotencyKey: t15FollowupClientMessageID, Content: t15RoutedFollowupQuestion, ModelID: "p1234567",
			Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 4, ModelTokens: 4000},
		})
	if err != nil || replayed || followupMessage.ID == "" {
		t.Fatalf("accept exact-task follow-up: replayed=%t err=%v", replayed, err)
	}
	var followupTaskID string
	if err := waitF01(t, ctx, func() (bool, error) {
		message, found, err := store.FindConversationMessageByClientID(ctx, owner.ID, "", conversationValue.ID,
			t15FollowupClientMessageID, serviceInstanceID)
		if err != nil || !found {
			return false, err
		}
		if message.RoutingStatus == "failed" {
			return false, errors.New("real ConversationRouteWorker failed to route the follow-up")
		}
		if message.RoutingStatus != "routed" || message.TaskID == "" {
			return false, nil
		}
		followupTaskID = message.TaskID
		if followupTaskID == priorTask.ID {
			return false, fmt.Errorf("follow-up was not assigned its own Task")
		}
		return true, nil
	}, routeDone, nil); err != nil {
		t.Fatalf("follow-up was not formally routed and linked to the referenced Task: %v", err)
	}
	var routedReferenceTaskID string
	if err := pool.QueryRow(ctx, `SELECT reference_task_id FROM conversation_message_routes WHERE message_id=$1`,
		followupMessage.ID).Scan(&routedReferenceTaskID); err != nil || routedReferenceTaskID != priorTask.ID {
		t.Fatalf("persisted follow-up route reference=%q; want %q, err=%v", routedReferenceTaskID, priorTask.ID, err)
	}
	if referenced := routeModel.followupReference(); referenced != priorTask.ID {
		t.Fatalf("route classifier saw reference Task %q; want %q", referenced, priorTask.ID)
	}
	if reads := activityReader.snapshot(); len(reads) != 0 {
		t.Fatalf("ordinary result or route classification read task activity: %v", reads)
	}

	node, dshScript := f01NodeRuntimePaths(t)
	const supervisorID = "t15-followup-supervisor"
	instances, accountRuntimes, _ := newF01ConversationRuntime(t, store, node, dshScript, supervisorID,
		bytes.Repeat([]byte{0x6e}, 32))
	checkpoints, err := app.NewAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	followupModel := &t15FollowupModel{followupTaskID: followupTaskID, priorTaskID: priorTask.ID,
		priorAgentID: priorAgentID, question: t15RoutedFollowupQuestion}
	executor, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{
		SupervisorID: supervisorID, AccountRuntimes: accountRuntimes, Instances: instances,
		Checkpoints: checkpoints, Models: followupModel, Tools: broker, Completion: broker,
	})
	if err != nil {
		t.Fatalf("create real local DSH executor: %v", err)
	}
	taskWorker, err := NewTaskWorker(TaskWorkerOptions{
		Store: store, Executor: executor, WorkerID: "t15-followup-task-worker",
		LeaseDuration: 10 * time.Second, PollInterval: 10 * time.Millisecond, MaxConcurrentTasks: 1,
	})
	if err != nil {
		t.Fatalf("create real TaskWorker: %v", err)
	}
	taskDone := t15StartWorker(t, "TaskWorker", taskWorker.Run)
	if err := waitF01(t, ctx, func() (bool, error) {
		details, err := store.GetTask(ctx, followupTaskID, owner.ID)
		if err != nil {
			return false, err
		}
		switch details.Task.Status {
		case task.StatusFailed, task.StatusCancelled:
			return false, fmt.Errorf("follow-up Task stopped in status %q", details.Task.Status)
		case task.StatusCompleted:
			return details.Task.Result == t15RoutedFollowupAnswer, nil
		default:
			return false, nil
		}
	}, taskDone, nil); err != nil {
		t.Fatalf("real TaskWorker/DSH runtime did not answer from the prior activity: %v", err)
	}
	if err := waitF01(t, ctx, func() (bool, error) {
		var published bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_result_batches batch
JOIN conversation_result_sources source ON source.batch_message_id=batch.message_id
WHERE source.task_id=$1 AND batch.state='published')`, followupTaskID).Scan(&published); err != nil {
			return false, err
		}
		return published, nil
	}, routeDone, nil); err != nil {
		t.Fatalf("DSH follow-up answer was not formally published: %v", err)
	}
	if calls := followupModel.snapshot(); len(calls) != 2 {
		t.Fatalf("follow-up model saw %d calls; want activity request and evidence-backed answer", len(calls))
	}
	if reads := activityReader.snapshot(); len(reads) != 1 || reads[0] != priorTask.ID {
		t.Fatalf("DSH Broker did not read exactly the referenced Task activity: %v", reads)
	}
	messages, err := store.ListMessages(ctx, owner.ID, conversationValue.ID, app.PageRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var followupResultCount int
	for _, message := range messages.Items {
		if message.Role == "assistant" && strings.Contains(message.Content, t15RoutedFollowupAnswer) {
			followupResultCount++
		}
	}
	if followupResultCount != 1 {
		t.Fatalf("conversation contains %d DSH answers for the follow-up Task; want one", followupResultCount)
	}
	select {
	case err := <-resultReviewDone:
		t.Fatalf("ConversationResultReviewWorker exited before cleanup: %v", err)
	default:
	}
}

type t15FollowupRouteModel struct {
	mu        sync.Mutex
	reference string
	reviews   int
}

func (t *t15FollowupRouteModel) ResolveConversationRouteModel(_ context.Context, claim app.ConversationRouteClaim) (string, error) {
	if claim.Input.ModelID != "" {
		return claim.Input.ModelID, nil
	}
	return "p1234567", nil
}

func (*t15FollowupRouteModel) ResolveConversationRouteContextWindow(context.Context, app.ConversationRouteClaim, string) (int, bool, error) {
	return 65_536, true, nil
}

func (model *t15FollowupRouteModel) ClassifyConversationRoute(ctx context.Context, _ app.ConversationRouteClaim,
	value app.ConversationRouteContext) (app.ConversationRouteDecision, error) {
	if err := ctx.Err(); err != nil {
		return app.ConversationRouteDecision{}, err
	}
	if value.ResultReview != nil {
		model.mu.Lock()
		model.reviews++
		model.mu.Unlock()
		if len(value.ResultReview.Sources) == 0 {
			return app.ConversationRouteDecision{}, errors.New("result review had no committed Task sources")
		}
		return app.ConversationRouteDecision{Action: app.ConversationRouteReply,
			Reply: "任务结果：" + value.ResultReview.Sources[len(value.ResultReview.Sources)-1].Content}, nil
	}
	model.mu.Lock()
	model.reference = value.ReferenceTaskID
	model.mu.Unlock()
	return app.ConversationRouteDecision{Action: app.ConversationRouteNew, ExplicitNew: true,
		TaskTitle: "Explain the previous task activity"}, nil
}

func (model *t15FollowupRouteModel) followupReference() string {
	model.mu.Lock()
	defer model.mu.Unlock()
	return model.reference
}

type t15ObservedTaskActivityReader struct {
	app.CloudDSHTaskActivityReader
	mu    sync.Mutex
	reads []string
}

func (reader *t15ObservedTaskActivityReader) GetTaskActivityPage(ctx context.Context, principal identity.Principal,
	taskID string, request app.TaskActivityRequest) (app.TaskActivityPage, error) {
	reader.mu.Lock()
	reader.reads = append(reader.reads, taskID)
	reader.mu.Unlock()
	return reader.CloudDSHTaskActivityReader.GetTaskActivityPage(ctx, principal, taskID, request)
}

func (reader *t15ObservedTaskActivityReader) snapshot() []string {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return append([]string(nil), reader.reads...)
}

type t15FollowupModelCall struct {
	taskID string
	raw    json.RawMessage
}

type t15FollowupModel struct {
	mu             sync.Mutex
	followupTaskID string
	priorTaskID    string
	priorAgentID   string
	question       string
	calls          []t15FollowupModelCall
}

func (model *t15FollowupModel) TaskToolCapability(context.Context, task.Task) (bool, error) {
	return true, nil
}

func (model *t15FollowupModel) Complete(ctx context.Context, call app.ModelCall) (app.ModelResponse, error) {
	if err := ctx.Err(); err != nil {
		return app.ModelResponse{}, err
	}
	if call.Task == nil || call.Task.TaskID != model.followupTaskID {
		return app.ModelResponse{}, errors.New("follow-up model received the wrong Task identity")
	}
	model.mu.Lock()
	model.calls = append(model.calls, t15FollowupModelCall{taskID: call.Task.TaskID, raw: append(json.RawMessage(nil), call.RawRequest...)})
	callNumber := len(model.calls)
	model.mu.Unlock()
	usage := app.ModelUsage{Known: true, InputTokens: 24, OutputTokens: 10}
	switch callNumber {
	case 1:
		if !strings.Contains(string(call.RawRequest), model.question) ||
			!t15ModelRequestIncludesTool(call.RawRequest, "morde_task_activity") {
			return app.ModelResponse{}, errors.New("follow-up request or on-demand activity tool was missing")
		}
		arguments, err := json.Marshal(map[string]string{
			"action": "activities", "task_id": model.priorTaskID, "scope": "agent", "agent_id": model.priorAgentID,
		})
		if err != nil {
			return app.ModelResponse{}, err
		}
		return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: t15ActivityReadCallID,
			Name: "morde_task_activity", Arguments: string(arguments)}}, StopReason: "tool_calls", Usage: usage}, nil
	case 2:
		toolResult, found := f01ToolResult(call.RawRequest, t15ActivityReadCallID)
		if !found {
			return app.ModelResponse{}, errors.New("follow-up model did not receive the activity tool result")
		}
		var evidence struct {
			Status     string                   `json:"status"`
			TaskID     string                   `json:"task_id"`
			Activities []app.TaskActivityRecord `json:"activities"`
		}
		if json.Unmarshal([]byte(toolResult), &evidence) != nil || evidence.Status != "ok" || evidence.TaskID != model.priorTaskID ||
			len(evidence.Activities) != 1 || evidence.Activities[0].AgentID == nil || *evidence.Activities[0].AgentID != model.priorAgentID ||
			evidence.Activities[0].Title != "Search public sources" || evidence.Activities[0].Preview == nil ||
			*evidence.Activities[0].Preview != "Search public sources completed." {
			return app.ModelResponse{}, errors.New("follow-up model did not receive the exact safe activity evidence")
		}
		return app.ModelResponse{Text: t15RoutedFollowupAnswer, StopReason: "stop",
			Usage: app.ModelUsage{Known: true, InputTokens: 32, OutputTokens: 14}}, nil
	default:
		return app.ModelResponse{}, errors.New("unexpected additional follow-up model call")
	}
}

func t15ModelRequestIncludesTool(raw []byte, name string) bool {
	var request struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if json.Unmarshal(raw, &request) != nil {
		return false
	}
	for _, tool := range request.Tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func (model *t15FollowupModel) snapshot() []t15FollowupModelCall {
	model.mu.Lock()
	defer model.mu.Unlock()
	result := append([]t15FollowupModelCall(nil), model.calls...)
	for index := range result {
		result[index].raw = append(json.RawMessage(nil), result[index].raw...)
	}
	return result
}

func t15StartWorker(t *testing.T, name string, run func(context.Context) error) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s stopped with %v; want context cancellation", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s did not stop", name)
		}
	})
	return done
}
