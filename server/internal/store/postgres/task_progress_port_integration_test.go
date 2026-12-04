package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestTaskProgressPortRollsBackStepApprovalAndEventTogether(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	created, err := store.SubmitTask(ctx, newTestTaskSubmission(t, owner.ID, hostValue.ID, "port-rollback", "request approval"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "port-rollback-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim = %v, %t, %v", claimed.ID, found, err)
	}
	var beforeSeq int64
	if err := pool.QueryRow(ctx, `SELECT event_seq FROM tasks WHERE id=$1`, claimed.ID).Scan(&beforeSeq); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE FUNCTION fail_task_progress_event_for_port_test() RETURNS trigger AS $$
BEGIN RAISE EXCEPTION 'injected progress event failure'; END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER fail_task_progress_event_for_port_test BEFORE INSERT ON task_events
FOR EACH ROW EXECUTE FUNCTION fail_task_progress_event_for_port_test()`); err != nil {
		t.Fatal(err)
	}
	stepID := mustID(t, domain.NewStepID)
	pendingID := mustID(t, domain.NewPendingRequestID)
	request := &task.PendingRequest{
		ID: pendingID, TaskID: claimed.ID, Version: 1, Kind: "approval", Title: "Approve export",
		Object: "report.txt", Content: "Export this file?", Impact: "The file will leave this Host.",
		CallID: "call-export", ToolName: "file_export", RequestHash: hashBytes("exact-export-call"),
		RuntimeGeneration: 2, RuntimeInstanceID: "runtime-instance-2", ControlVersion: 3, Status: task.PendingRequestPending,
	}
	_, err = store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusWaitingUser, CurrentStep: stepID, WaitingReason: "approval_required",
		Usage: task.Usage{ActiveSeconds: 3, ToolCalls: 1},
		Steps: []task.Step{{ID: stepID, TaskID: claimed.ID, Sequence: 1, Kind: "tool", Status: task.StepWaitingUser,
			Title: request.Title, Summary: request.Content}},
		Event:          task.Event{TaskID: claimed.ID, Type: "task.waiting_user", Payload: []byte(`{"reason":"approval_required"}`)},
		PendingRequest: request,
	})
	if err == nil || !strings.Contains(err.Error(), "injected progress event failure") {
		t.Fatalf("expected failure after inserting the step and approval: %v", err)
	}
	var afterSeq int64
	var status string
	var stepCount, pendingCount, eventCount int
	if err := pool.QueryRow(ctx, `SELECT status,event_seq FROM tasks WHERE id=$1`, claimed.ID).Scan(&status, &afterSeq); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM task_steps WHERE id=$2),
		(SELECT count(*) FROM task_pending_requests WHERE id=$3),
		(SELECT count(*) FROM task_events WHERE task_id=$1 AND sequence>$4)`,
		claimed.ID, stepID, pendingID, beforeSeq).Scan(&stepCount, &pendingCount, &eventCount); err != nil {
		t.Fatal(err)
	}
	if status != string(task.StatusRunning) || afterSeq != beforeSeq || stepCount != 0 || pendingCount != 0 || eventCount != 0 {
		t.Fatalf("partial progress survived: status=%s sequence=%d/%d steps=%d approvals=%d events=%d",
			status, afterSeq, beforeSeq, stepCount, pendingCount, eventCount)
	}
}
