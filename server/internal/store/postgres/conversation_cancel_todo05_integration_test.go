package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// A conversation stop must fence both an old approval card and old worker
// output, without preventing a different Task in the same chat from advancing.
// The route decision and actions are synthetic: no deployment is called.
func TestPersonalAgentConversationStopFencesStaleApprovalAndWorker(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	waitingApproval := func(label, objective string) (task.Task, task.PendingRequest, string) {
		t.Helper()
		id := createConversationRouteActionTask(t, f, label, objective)
		value, found, err := f.store.ClaimNextTask(ctx, label+"-worker", time.Minute)
		if err != nil || !found || value.ID != id || value.CurrentRevision == nil {
			t.Fatalf("claim task %q: id=%q found=%t revision=%v err=%v", id, value.ID, found, value.CurrentRevision, err)
		}
		stepID := mustID(t, domain.NewStepID)
		expires := time.Now().UTC().Add(time.Hour)
		approval := task.PendingRequest{
			ID: mustID(t, domain.NewPendingRequestID), TaskID: id, Version: 1,
			Kind: "approval", Title: "Approve exact action", Object: "synthetic-target",
			Content: "Approve this exact isolated action?", Impact: "No real side effect in this test.",
			CallID: label + "-call", ToolName: "synthetic_tool", RequestHash: hashBytes(label),
			RuntimeGeneration: 1, RuntimeInstanceID: "synthetic-runtime", ControlVersion: 1,
			TaskRevision: value.CurrentRevision, Status: task.PendingRequestPending, ExpiresAt: &expires,
		}
		if _, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{
			TaskID: id, LeaseOwner: value.Lease.Owner, LeaseVersion: value.Lease.Version,
			Status: task.StatusWaitingUser, CurrentStep: stepID, WaitingReason: "approval_required",
			Usage: task.Usage{ActiveSeconds: 1, ToolCalls: 1},
			Steps: []task.Step{{ID: stepID, TaskID: id, Sequence: 1, Kind: "tool", Status: task.StepWaitingUser,
				Title: approval.Title, Summary: approval.Content}},
			Event:          task.Event{TaskID: id, Type: "task.waiting_user", Payload: []byte(`{"reason":"approval_required"}`)},
			PendingRequest: &approval,
		}); err != nil {
			t.Fatalf("persist approval for %q: %v", id, err)
		}
		return value, approval, stepID
	}
	target, targetApproval, targetStep := waitingApproval("stop-approval-deploy", "Prepare a release deployment, destination not yet authorized")
	sibling, siblingApproval, _ := waitingApproval("stop-approval-sibling", "Prepare a separate report export")
	makeApprovalExpired(t, f.store, targetApproval.ID)

	stop := f.receive(t, "stop-approval-request", "只停止部署，报表继续。", app.ConversationRoutingInput{ReferenceTaskID: target.ID})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, stop)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = stop.Input.ModelID
	decision := app.ParseConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"stop","task_id":%q}`, target.ID), snapshot.Context)
	if decision.InvalidOutput || decision.Action != app.ConversationRouteStop || decision.TaskID != target.ID {
		t.Fatalf("expected exact stop decision: %+v", decision)
	}
	if err := f.store.ApplyConversationRoute(ctx, stop, snapshot, decision); err != nil {
		t.Fatalf("stop via original conversation: %v", err)
	}
	assertConversationRouteActionTaskState(t, f, target.ID, task.StatusCancelling, 0, 0)
	assertConversationRouteActionTaskState(t, f, sibling.ID, task.StatusWaitingUser, 0, 0)

	approve := func(label string, request task.PendingRequest) error {
		record := testIdempotency(f.ownerID, "task.pending.respond", label)
		record.ResourceID, record.RelatedID = request.TaskID, request.ID
		return f.store.RespondToPendingRequest(ctx, record, request.TaskID, request.ID, request.Version, task.PendingDecisionApprove)
	}
	if err := approve("expired-deployment-after-stop", targetApproval); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale target approval was not rejected: %v", err)
	}
	if _, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: target.ID, LeaseOwner: target.Lease.Owner, LeaseVersion: target.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: targetStep, Result: "stale result must not be published", PublishResultMessage: true,
		Event: task.Event{TaskID: target.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("late pre-stop worker result was not fenced: %v", err)
	}

	targetDetails, err := f.store.GetTask(ctx, target.ID, f.ownerID)
	if err != nil || targetDetails.Task.Result != "" || targetDetails.PendingRequest == nil ||
		targetDetails.PendingRequest.Status != task.PendingRequestCancelled {
		t.Fatalf("target changed after the stale calls: status=%s result=%q approval=%+v err=%v",
			targetDetails.Task.Status, targetDetails.Task.Result, targetDetails.PendingRequest, err)
	}
	var operations, resultSources, siblingStops int
	if err := f.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM task_operations WHERE task_id=$1),
(SELECT count(*) FROM conversation_result_sources WHERE task_id=$1),
(SELECT count(*) FROM task_stop_requests WHERE task_id=$2)`, target.ID, sibling.ID).
		Scan(&operations, &resultSources, &siblingStops); err != nil || operations != 0 || resultSources != 0 || siblingStops != 0 {
		t.Fatalf("unexpected effects: target operations=%d, target result sources=%d, sibling stop records=%d, err=%v",
			operations, resultSources, siblingStops, err)
	}
	if err := approve("valid-approval-for-sibling", siblingApproval); err != nil {
		t.Fatalf("sibling approval was affected by target cancellation: %v", err)
	}
	next, found, err := f.store.ClaimNextTask(ctx, "sibling-continuation-worker", time.Minute)
	if err != nil || !found || next.ID != sibling.ID || next.Status != task.StatusRunning {
		t.Fatalf("sibling did not continue: task=%q state=%s found=%t err=%v", next.ID, next.Status, found, err)
	}
}
