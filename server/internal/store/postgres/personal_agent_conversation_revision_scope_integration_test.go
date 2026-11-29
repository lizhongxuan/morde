package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/task"
	"morde/server/internal/worker"
)

const (
	revisionScopeOriginal = "检查整个发布项目，包括 Harness 和模型预算。"
	revisionScopeChange   = "只看 Harness、跳过模型预算、再给一张图。"
	revisionScopeStale    = "STALE ORIGINAL RESULT: whole project and model budget"
	revisionScopeCurrent  = "Harness 审查：输入 → Harness → 原会话。"
)

type revisionScopeModel struct {
	initialStarted chan app.ModelCall
	revisedCalls   []app.ModelCall // Written only by the revised call, read after execution returns.
}

func (*revisionScopeModel) TaskToolCapability(context.Context, task.Task) (bool, error) {
	return false, nil
}

func (m *revisionScopeModel) Complete(ctx context.Context, call app.ModelCall) (app.ModelResponse, error) {
	response := app.ModelResponse{
		Text: revisionScopeCurrent, StopReason: "stop",
		Usage: app.ModelUsage{Known: true, InputTokens: 2, OutputTokens: 1},
	}
	if m.initialStarted != nil {
		started := m.initialStarted
		started <- call
		<-ctx.Done()
		response.Text = revisionScopeStale
		return response, nil
	}
	m.revisedCalls = append(m.revisedCalls, call)
	return response, nil
}

// This runs the local DSH process against real PostgreSQL with a synthetic
// model. It tests delivery of the changed instructions, not the model's ability
// to infer the route, review a repository, or produce an actual image.
func TestPersonalAgentConversationRevisionScopeKeepsIndependentTaskLive(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	service, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ctx := app.WithModelTaskLifecycle(service, service)
	f.authorization.Scopes = []string{string(identity.ScopeTaskRead), string(identity.ScopeTaskSubmit), string(identity.ScopeTaskControl)}
	personalData, err := app.NewPersonalMutationService(f.store)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: f.authorization.TokenID}
	if _, err := personalData.ApplyPersonalMutation(ctx, principal, app.PersonalMutationCommand{
		MutationID: "revision-scope-memory", ObjectType: personal.ObjectTypeSkillSetting,
		ObjectID: "builtin_memory", Body: json.RawMessage(`{"enabled":true}`),
	}); err != nil {
		t.Fatal(err)
	}
	apply := func(claim app.ConversationRouteClaim, output string) app.ConversationRouteDecision {
		t.Helper()
		snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Context.ModelID = "p1234567"
		decision := app.ParseConversationRouteDecisionForContext(output, snapshot.Context)
		if decision.InvalidOutput {
			t.Fatalf("invalid route decision: %+v", decision)
		}
		if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
			t.Fatal(err)
		}
		return decision
	}
	claimTask := func(worker string, id string) task.Task {
		t.Helper()
		current, found, err := f.store.ClaimNextTask(ctx, worker, 5*time.Minute)
		if err != nil || !found || (id != "" && current.ID != id) {
			t.Fatalf("claim Task %q: got=%q found=%t err=%v", id, current.ID, found, err)
		}
		return current
	}

	initial := f.receive(t, "revision-scope-initial", revisionScopeOriginal, app.ConversationRoutingInput{})
	apply(initial, `{"action":"new"}`)
	original := claimTask("revision-scope-original-worker", "")
	siblingID := createConversationRouteActionTask(t, f, "revision-scope-sibling", "整理一篇独立的周报。")
	sibling := claimTask("revision-scope-sibling-worker", siblingID)

	started := make(chan app.ModelCall, 1)
	model := &revisionScopeModel{initialStarted: started}
	broker := revisionPersonalBroker(t, f.store)
	executor := revisionTestExecutorWithOptions(t, f.store, model, nil, func(options *worker.CloudDSHExecutorOptions) {
		options.Completion = broker
	}, broker)
	done := make(chan error, 1)
	go func() { done <- executor.ExecuteTask(ctx, original) }()
	var firstCall app.ModelCall
	select {
	case firstCall = <-started:
	case err := <-done:
		t.Fatalf("initial Task stopped before model dispatch: %v", err)
	case <-service.Done():
		t.Fatal("initial Task did not reach the model")
	}
	// The initial instructions use the task objective; the follow-up has its
	// own persisted conversation message ID in the revised request.
	assertRevisionScopeModelMessage(t, firstCall.RawRequest, "", revisionScopeOriginal)
	var firstMessageTaskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages
WHERE id=$1 AND conversation_id=$2 AND role='user'`, initial.Message.ID, original.ConversationID).
		Scan(&firstMessageTaskID); err != nil || firstMessageTaskID != original.ID {
		t.Fatalf("original message bound to task %q, want %q: %v", firstMessageTaskID, original.ID, err)
	}

	change := f.receive(t, "revision-scope-change", revisionScopeChange,
		app.ConversationRoutingInput{ReferenceTaskID: original.ID, PreviousClientMessageID: initial.Message.ClientMessageID})
	decision := apply(change, fmt.Sprintf(`{"action":"update","task_id":%q}`, original.ID))
	if decision.Action != app.ConversationRouteUpdate || decision.TaskID != original.ID || decision.ExpectedRevision != 0 {
		t.Fatalf("scope change did not resolve to original task/revision: %+v", decision)
	}
	assertConversationRouteActionTaskState(t, f, original.ID, task.StatusPausing, 0, 1)

	select {
	case err := <-done:
		if !errors.Is(err, app.ErrTaskRevisionInterrupted) {
			t.Fatalf("original Task did not stop for revision: %v", err)
		}
	case <-service.Done():
		t.Fatal("original Task never stopped")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_stop_requests SET safe_after=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND status='pending'`, original.ID); err != nil {
		t.Fatal(err)
	}
	stop, found, err := f.store.ClaimNextTaskStop(ctx, "revision-scope-stop-worker", time.Minute)
	if err != nil || !found || stop.Task.ID != original.ID {
		t.Fatalf("claim revision stop: got=%q found=%t err=%v", stop.Task.ID, found, err)
	}
	if _, err := f.store.CompleteTaskStop(ctx, original.ID, stop.Request.ID, stop.Request.LeaseOwner, stop.Request.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.ApplyNextConversationTaskRevision(ctx); err != nil || !ok {
		t.Fatalf("apply stopped revision: applied=%t err=%v", ok, err)
	}

	revised := claimTask("revision-scope-revised-worker", original.ID)
	assertConversationRouteActionTaskState(t, f, revised.ID, task.StatusRunning, 1, 1)
	if revised.ConversationID != initial.Message.ConversationID || revised.Objective != original.Objective ||
		revised.Lease.Version <= original.Lease.Version || revised.Budget != original.Budget {
		t.Fatalf("scope change replaced the origin, budget, or lease fence: before=%+v after=%+v", original, revised)
	}
	staleStep := mustID(t, domain.NewStepID)
	staleCompletion := app.TaskProgress{
		TaskID: original.ID, LeaseOwner: original.Lease.Owner, LeaseVersion: original.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: staleStep, Result: revisionScopeStale, PublishResultMessage: true,
		Steps: []task.Step{{ID: staleStep, TaskID: original.ID, Sequence: 1, Kind: "result", Status: task.StepSucceeded}},
		Event: task.Event{Type: "task.result", Payload: []byte(`{}`)},
	}
	assertStaleRejected := func() {
		t.Helper()
		_, err := f.store.CommitTaskProgress(ctx, staleCompletion)
		var state *domain.Error
		if !errors.As(err, &state) || state.Code != domain.CodeInvalidState || state.Details["reason"] != "lease_lost" {
			t.Fatalf("obsolete executor completion was not rejected by the lease fence: %v", err)
		}
	}
	assertStaleRejected()

	model.initialStarted = nil
	if err := executor.ExecuteTask(ctx, revised); err != nil {
		t.Fatalf("execute revised Task: %v", err)
	}
	if len(model.revisedCalls) != 1 {
		t.Fatalf("got %d model calls under revised task, want 1", len(model.revisedCalls))
	}
	assertRevisionScopeModelMessage(t, model.revisedCalls[0].RawRequest, change.Message.ID, revisionScopeChange)
	if strings.Contains(string(model.revisedCalls[0].RawRequest), sibling.Objective) {
		t.Fatal("independent running Task was passed to revised model as work to perform")
	}
	assertStaleRejected()
	details, err := f.store.GetTask(ctx, revised.ID, f.ownerID)
	if err != nil || details.Task.Status != task.StatusCompleted || details.Task.Result != revisionScopeCurrent {
		t.Fatalf("revised result = %q status=%s err=%v", details.Task.Result, details.Task.Status, err)
	}

	// Same-chat running tasks intentionally defer the result review until the
	// batch deadline. Advance that deadline without stopping the other task.
	if _, err := f.store.pool.Exec(ctx, `WITH clock AS (SELECT clock_timestamp() AS now)
UPDATE conversation_result_batches b SET created_at=clock.now-interval '3 seconds',deadline=clock.now-interval '1 second'
FROM clock WHERE b.conversation_id=$1 AND b.state='pending'`, f.conversation.ID); err != nil {
		t.Fatal(err)
	}
	if count, err := f.store.QueueReadyConversationResultReviews(ctx, 10); err != nil || count != 1 {
		t.Fatalf("queue revised result review: count=%d err=%v", count, err)
	}
	fixture := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	review := fixture.runNextReview(t)
	if len(review.sources) != 1 || review.sources[0].TaskID != original.ID ||
		review.sources[0].TaskRevision != 1 || review.sources[0].Content != revisionScopeCurrent {
		t.Fatalf("review read anything besides revision 1 of the original task: %+v", review.sources)
	}
	page, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var visibleResults int
	for _, message := range page.Items {
		if strings.Contains(message.Content, revisionScopeStale) {
			t.Fatal("stale terminal result entered original chat")
		}
		for _, source := range message.Sources {
			if source.TaskID != original.ID || source.TaskRevision != 1 || source.Content != revisionScopeCurrent {
				t.Fatalf("unexpected source in original chat: %+v", source)
			}
			visibleResults++
		}
	}
	if visibleResults != 1 {
		t.Fatalf("original chat has %d revised result sources, want one", visibleResults)
	}

	assertConversationRouteActionTaskState(t, f, siblingID, task.StatusRunning, 0, 0)
	if _, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: siblingID, LeaseOwner: sibling.Lease.Owner, LeaseVersion: sibling.Lease.Version,
		Status: task.StatusRunning, Event: task.Event{Type: "task.step", Payload: []byte(`{}`)},
	}); err != nil {
		t.Fatalf("independent Task's original worker could not continue: %v", err)
	}
}

func assertRevisionScopeModelMessage(t *testing.T, raw []byte, messageID, content string) {
	t.Helper()
	var request struct {
		Messages []struct {
			ID      string `json:"id"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	var matches int
	for _, message := range request.Messages {
		for _, block := range message.Content {
			if strings.Contains(block.Text, revisionScopeStale) {
				t.Fatal("stale model result reached the revised execution")
			}
			if (messageID == "" || message.ID == messageID) && strings.Contains(block.Text, content) {
				matches++
			}
		}
	}
	if matches != 1 {
		t.Fatalf("model request included message %s with the exact content %d times, want one", messageID, matches)
	}
}
