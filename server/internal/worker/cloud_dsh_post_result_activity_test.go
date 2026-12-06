package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	t15PriorTaskID       = "q1111111"
	t15PriorActivityText = "TestLoginKeepsRefreshTokenAfterRestart passed (0.84s)."
	t15FollowupQuestion  = "For the login repair task, which exact test did you run and what was its result? Use the saved activity."
	t15FollowupAnswer    = "The saved activity says TestLoginKeepsRefreshTokenAfterRestart passed (0.84s)."
)

type t15TaskActivityReader struct {
	details       map[string]app.TaskDetails
	page          app.TaskActivityPage
	activityReads []string
}

func (r *t15TaskActivityReader) Get(_ context.Context, _ identity.Principal, taskID string) (app.TaskDetails, error) {
	details, ok := r.details[taskID]
	if !ok {
		return app.TaskDetails{}, errors.New("test Task is unavailable")
	}
	return details, nil
}

func (*t15TaskActivityReader) ListConversationTasks(context.Context, identity.Principal, string, string,
	app.ConversationTaskView, app.PageRequest) (app.TaskPage, error) {
	return app.TaskPage{}, nil
}

func (r *t15TaskActivityReader) GetTaskActivityPage(_ context.Context, _ identity.Principal, taskID string,
	request app.TaskActivityRequest) (app.TaskActivityPage, error) {
	r.activityReads = append(r.activityReads, taskID)
	page := r.page
	page.TaskID = taskID
	page.Scope = request.Scope
	return page, nil
}

func (*t15TaskActivityReader) GetTaskActivityContentPage(context.Context, identity.Principal, string, string, string) (app.TaskActivityContentPage, error) {
	return app.TaskActivityContentPage{}, nil
}

func TestCloudDSHReadsPriorTaskActivityOnlyAfterFollowupAsksForDetails(t *testing.T) {
	previous := task.Task{ID: t15PriorTaskID, OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		ExecutionLocation: "server", Status: task.StatusCompleted, Objective: "Run unit tests for the login repair",
		CurrentRevision: t15TaskRevision(1), Authorization: t15TaskAuthorization()}

	// The first Task represents the result already delivered to the user. Its
	// model returns a final answer without asking the broker to read any activity.
	firstExecutor, firstModels, firstCheckpoints, firstTask, firstStore, firstTools, firstReader :=
		t15FollowupFixture(t, "Run unit tests for the login repair", previous, nil)
	firstModels.complete = func(_ context.Context, call app.ModelCall) (app.ModelResponse, error) {
		if call.Task == nil || call.Task.TaskID != firstTask.ID {
			return app.ModelResponse{}, errors.New("initial model call lost its Task identity")
		}
		firstStore.bindAgentSession(call.Task.AgentSessionID)
		if !cloudDSHModelRequestIncludesTool(t, call.RawRequest, "morde_task_activity") {
			return app.ModelResponse{}, errors.New("initial Task did not receive the optional activity tool")
		}
		return app.ModelResponse{Text: "The login repair passed its tests.", StopReason: "stop",
			Usage: app.ModelUsage{Known: true, InputTokens: 20, OutputTokens: 8}}, nil
	}
	if err := firstExecutor.ExecuteTask(context.Background(), firstTask); !errors.Is(err, ErrCloudDSHCompletionPending) {
		t.Fatalf("initial result execution = %v", err)
	}
	if len(firstReader.activityReads) != 0 || len(firstTools.executed) != 0 {
		t.Fatalf("ordinary result read Task activity without a follow-up: reads=%v tool_calls=%v",
			firstReader.activityReads, firstTools.executed)
	}
	if visible := t15VisibleOutput(t, firstCheckpoints, firstStore.details.Task.AgentSessionID); !strings.Contains(visible, "The login repair passed its tests.") {
		t.Fatalf("initial result was not checkpointed: %q", visible)
	}

	// A separate Task is the user's follow-up in the same conversation. The
	// scripted model can answer only after the real Worker/Broker loop returns
	// the authorized activity record for the exact prior Task.
	followupExecutor, followupModels, followupCheckpoints, followupTask, followupStore, followupTools, followupReader :=
		t15FollowupFixture(t, t15FollowupQuestion, previous, &app.TaskActivityPage{Items: []app.TaskActivityRecord{{
			ID: t15ActivityRecordID(t, previous.ID, *previous.CurrentRevision), TaskVersion: previous.CurrentRevision, Type: "tool_operation", Title: "Run focused login tests",
			Preview: t15TextPointer(t15PriorActivityText), Status: "completed", ContentState: "available",
		}}})
	followupModels.complete = func(_ context.Context, call app.ModelCall) (app.ModelResponse, error) {
		if call.Task == nil || call.Task.TaskID != followupTask.ID {
			return app.ModelResponse{}, errors.New("follow-up model call lost its own Task identity")
		}
		followupStore.bindAgentSession(call.Task.AgentSessionID)
		switch len(followupModels.calls) {
		case 1:
			if !strings.Contains(string(call.RawRequest), t15FollowupQuestion) ||
				!cloudDSHModelRequestIncludesTool(t, call.RawRequest, "morde_task_activity") {
				return app.ModelResponse{}, errors.New("follow-up request or on-demand activity tool was missing")
			}
			return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: "read_prior_task_activity",
				Name: "morde_task_activity", Arguments: `{"action":"activities","task_id":"q1111111","scope":"unassigned"}`}},
				StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 24, OutputTokens: 10}}, nil
		case 2:
			toolResult, found := f01ToolResult(call.RawRequest, "read_prior_task_activity")
			if !found || !strings.Contains(toolResult, t15PriorActivityText) {
				return app.ModelResponse{}, errors.New("follow-up model did not receive the authorized prior Task activity")
			}
			return app.ModelResponse{Text: t15FollowupAnswer, StopReason: "stop",
				Usage: app.ModelUsage{Known: true, InputTokens: 35, OutputTokens: 14}}, nil
		default:
			return app.ModelResponse{}, errors.New("unexpected extra model request during Task activity follow-up")
		}
	}
	if err := followupExecutor.ExecuteTask(context.Background(), followupTask); !errors.Is(err, ErrCloudDSHCompletionPending) {
		var diagnostic interface {
			ToolExecutionDiagnostic() cloudDSHToolExecutionDiagnostic
		}
		if errors.As(err, &diagnostic) {
			t.Fatalf("follow-up Task execution = %v, diagnostic=%+v, cause=%v, activity_reads=%v",
				err, diagnostic.ToolExecutionDiagnostic(), errors.Unwrap(err), followupReader.activityReads)
		}
		t.Fatalf("follow-up Task execution = %v, activity_reads=%v", err, followupReader.activityReads)
	}
	if len(followupReader.activityReads) != 1 || followupReader.activityReads[0] != previous.ID ||
		len(followupTools.executed) != 1 || followupTools.executed[0].Name != "morde_task_activity" ||
		followupTools.executed[0].CallID != "read_prior_task_activity" {
		t.Fatalf("follow-up did not read exactly the referenced Task activity: reads=%v calls=%+v",
			followupReader.activityReads, followupTools.executed)
	}
	visible := t15VisibleOutput(t, followupCheckpoints, followupStore.details.Task.AgentSessionID)
	if !strings.Contains(visible, t15FollowupAnswer) {
		t.Fatalf("follow-up answer was not checkpointed from the saved activity: %q", visible)
	}
}

func t15FollowupFixture(t *testing.T, objective string, previous task.Task,
	page *app.TaskActivityPage) (*CloudDSHExecutor, *cloudDSHTestModels, *cloudDSHTestCheckpoints, task.Task,
	*cloudDSHTaskPlanWorkerTestStore, *cloudDSHTaskPlanWorkerBrokerProbe, *t15TaskActivityReader) {
	t.Helper()
	executor, _, _, checkpoints, models, value := cloudDSHFixture(t)
	revision, desiredRevision := int64(1), int64(1)
	value.Objective = objective
	value.CurrentRevision, value.DesiredRevision = &revision, &desiredRevision
	value.Authorization = t15TaskAuthorization()
	value.Budget = task.Budget{ActiveSeconds: 60, ToolCalls: 2, ModelTokens: 4096}
	value.Usage = task.Usage{}
	value.Status = task.StatusRunning

	store := &cloudDSHTaskPlanWorkerTestStore{details: app.TaskDetails{Task: value}}
	broker, err := app.NewCloudDSHToolBroker(store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatalf("create test Cloud DSH Tool Broker: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	reader := &t15TaskActivityReader{details: map[string]app.TaskDetails{
		value.ID:    {Task: value},
		previous.ID: {Task: previous},
	}}
	if page != nil {
		reader.page = *page
	}
	if err := broker.SetTaskActivityReader(reader); err != nil {
		t.Fatal(err)
	}
	tools := &cloudDSHTaskPlanWorkerBrokerProbe{CloudDSHToolBroker: broker}
	executor.options.Tools = tools
	models.complete = func(ctx context.Context, call app.ModelCall) (app.ModelResponse, error) {
		if call.Task == nil {
			return app.ModelResponse{}, errors.New("test model call has no Task identity")
		}
		store.bindAgentSession(call.Task.AgentSessionID)
		if err := ctx.Err(); err != nil {
			return app.ModelResponse{}, err
		}
		return models.response, nil
	}
	return executor, models, checkpoints, value, store, tools, reader
}

func t15TaskAuthorization() task.Authorization {
	return task.Authorization{Kind: string(identity.KindSession), TokenID: "t7654321", Version: 1}
}

func t15TaskRevision(value int64) *int64 { return &value }

func t15TextPointer(value string) *string { return &value }

func t15ActivityRecordID(t *testing.T, taskID string, revision int64) string {
	t.Helper()
	identity := struct {
		Version      int    `json:"v"`
		TaskID       string `json:"task_id"`
		Source       string `json:"source"`
		Sequence     int64  `json:"sequence"`
		Index        int    `json:"index"`
		Type         string `json:"type"`
		TaskRevision int64  `json:"task_revision"`
	}{Version: 1, TaskID: taskID, Source: "task_events", Sequence: 1, Type: "tool_operation", TaskRevision: revision}
	encoded, err := json.Marshal(identity)
	if err != nil {
		t.Fatalf("marshal activity identity: %v", err)
	}
	return "act1_" + base64.RawURLEncoding.EncodeToString(encoded)
}

func t15VisibleOutput(t *testing.T, checkpoints *cloudDSHTestCheckpoints, sessionID string) string {
	t.Helper()
	if sessionID == "" {
		t.Fatal("DSH root Agent session was not recorded on the Task")
	}
	history := newCloudDSHCheckpointHistory(sessionID)
	for _, checkpoint := range checkpoints.commands {
		if checkpoint.Fence.AgentSessionID != sessionID {
			continue
		}
		if err := history.append(checkpoint.Payload, checkpoint.From, checkpoint.Through); err != nil {
			t.Fatalf("append DSH checkpoint: %v", err)
		}
	}
	visible, _, _, err := history.outputAfter(-1, 0, cloudDSHMaxText)
	if err != nil {
		t.Fatalf("read DSH checkpoint output: %v", err)
	}
	return visible
}
