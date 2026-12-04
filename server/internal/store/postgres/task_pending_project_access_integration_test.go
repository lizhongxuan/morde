package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func createSharedProjectStepApproval(t *testing.T) (sharedProjectMCPFixture, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	f := newSharedProjectMCPFixtureWithCatalog(t, false)
	current := f.current
	if current.CurrentRevision == nil || current.InitiatorID == current.WorkspaceOwnerID {
		t.Fatal("expected a running task using another project member's Workspace")
	}
	stepID := mustID(t, domain.NewStepID)
	requestID := mustID(t, domain.NewPendingRequestID)
	const callID, toolName = "revoked-approval-call", "shell.exec"
	digest := hashBytes("synthetic exact approval")
	revision := *current.CurrentRevision
	request := &task.PendingRequest{ID: requestID, TaskID: current.ID, Version: 1, WaitScope: task.WaitScopeStep,
		BlockedStepID: stepID, OperationKey: app.AgentOperationKey(callID), TaskRevision: &revision, Kind: "approval",
		Title: "Approve synthetic action", Object: "synthetic", Content: "Approve the synthetic action",
		Impact: "No external system is called.", CallID: callID, ToolName: toolName, RequestHash: digest,
		RuntimeGeneration: 1, RuntimeInstanceID: "synthetic-runtime", Status: task.PendingRequestPending}
	step := task.Step{ID: stepID, TaskID: current.ID, Sequence: 1, Kind: "tool", Status: task.StepWaitingUser,
		Title: "Approve synthetic action", Summary: request.Content, TaskRevision: &revision}
	payload, err := json.Marshal(map[string]any{"step_id": step.ID, "sequence": step.Sequence, "kind": step.Kind,
		"status": step.Status, "title": step.Title, "summary": step.Summary, "usage_tool_calls": current.Usage.ToolCalls,
		"usage_active_seconds": current.Usage.ActiveSeconds, "usage_model_tokens_known": false,
		"detail": map[string]any{"pending_id": request.ID, "pending_version": request.Version, "call_id": callID}})
	if err != nil {
		t.Fatal(err)
	}
	progress := app.TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusRunning, CurrentStep: stepID, Usage: current.Usage, Steps: []task.Step{step},
		Event: task.Event{TaskID: current.ID, Type: "task.step", Payload: payload}, PendingRequest: request,
		ToolCall: &app.TaskToolCallProgress{AgentSessionID: current.AgentSessionID, AgentInstanceID: current.AgentInstanceID,
			AgentGeneration: current.AgentGeneration, AuthorizationVersion: current.Authorization.Version,
			TaskRevision: revision, CallKey: callID, ToolName: toolName, RequestDigest: digest,
			Phase: "prepare", DetailState: "not_recorded"}}
	if _, err := f.project.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("create approval gate: %v", err)
	}
	return f, requestID
}

func TestSharedProjectApprovalRejectsRevokedMembership(t *testing.T) {
	ctx := context.Background()
	f, requestID := createSharedProjectStepApproval(t)
	current := f.current
	if _, err := f.project.store.pool.Exec(ctx, `DELETE FROM project_members WHERE project_id=$1 AND user_id=$2`, current.ProjectID, current.InitiatorID); err != nil {
		t.Fatal(err)
	}
	response := testIdempotency(current.InitiatorID, "task.pending.respond", "revoked-shared-approval")
	response.ResourceID, response.RelatedID = current.ID, requestID
	if err := f.project.store.RespondToPendingRequest(ctx, response, current.ID, requestID, 1, task.PendingDecisionApprove); err == nil {
		t.Fatal("approval succeeded after project membership was revoked")
	}
	var status string
	if err := f.project.store.pool.QueryRow(ctx, `SELECT status FROM task_pending_requests WHERE id=$1`, requestID).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("revoked approval changed status: %q, %v", status, err)
	}
}

func TestSharedProjectApprovalExpiry(t *testing.T) {
	for _, worker := range []bool{false, true} {
		name := "explicit"
		if worker {
			name = "background worker"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f, requestID := createSharedProjectStepApproval(t)
			makeApprovalExpired(t, f.project.store, requestID)
			var changed bool
			var err error
			if worker {
				changed, err = f.project.store.ExpireNextPendingRequest(ctx)
			} else {
				changed, err = f.project.store.ExpirePendingRequest(ctx, f.current.InitiatorID, f.current.ID, requestID, 1)
			}
			if err != nil || !changed {
				t.Fatalf("expire shared project approval: changed=%t err=%v", changed, err)
			}
			var status, decision string
			if err := f.project.store.pool.QueryRow(ctx, `SELECT status,decision FROM task_pending_requests WHERE id=$1`, requestID).
				Scan(&status, &decision); err != nil || status != "expired" || decision != "reject" {
				t.Fatalf("expired approval state: status=%q decision=%q err=%v", status, decision, err)
			}
		})
	}
}

func TestSharedProjectRevokedApprovalDoesNotBlockOtherExpiry(t *testing.T) {
	ctx := context.Background()
	f, requestID := createSharedProjectStepApproval(t)
	if _, err := f.project.store.pool.Exec(ctx, `DELETE FROM project_members WHERE project_id=$1 AND user_id=$2`,
		f.current.ProjectID, f.current.InitiatorID); err != nil {
		t.Fatal(err)
	}
	makeApprovalExpired(t, f.project.store, requestID)
	if changed, err := f.project.store.ExpirePendingRequest(ctx, f.current.InitiatorID, f.current.ID, requestID, 1); err == nil || changed {
		t.Fatalf("revoked actor expired project approval: changed=%t err=%v", changed, err)
	}
	future := time.Now().UTC().Add(time.Hour)
	otherTaskID, otherRequestID := createApprovalExpiryTask(t, f.project.store, f.project.owner.UserID, f.host.ID, "other-expiry", &future)
	makeApprovalExpired(t, f.project.store, otherRequestID)
	changed, err := f.project.store.ExpireNextPendingRequest(ctx)
	if err != nil || !changed {
		t.Fatalf("revoked project blocked another approval: changed=%t err=%v", changed, err)
	}
	var revokedStatus, otherStatus string
	if err := f.project.store.pool.QueryRow(ctx, `SELECT status FROM task_pending_requests WHERE id=$1`, requestID).Scan(&revokedStatus); err != nil {
		t.Fatal(err)
	}
	if err := f.project.store.pool.QueryRow(ctx, `SELECT status FROM task_pending_requests WHERE task_id=$1 AND id=$2`, otherTaskID, otherRequestID).
		Scan(&otherStatus); err != nil || revokedStatus != "pending" || otherStatus != "expired" {
		t.Fatalf("unexpected expiry states: revoked=%q other=%q err=%v", revokedStatus, otherStatus, err)
	}
}
