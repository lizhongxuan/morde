package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresWorkspaceRangeRepeatPauseRequiresCurrentCheckpointAndNoUserInput(t *testing.T) {
	for _, tc := range []string{"current", "pending input", "changed checkpoint"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			f := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "repeat-pause-task", false)
			saveS03RootCheckpoint(t, f, 0, 0, nil)
			before, err := f.route.store.GetTask(ctx, f.task.ID, f.task.OwnerID)
			if err != nil || before.Task.CurrentRevision == nil || len(before.Task.CheckpointDigest) != 32 {
				t.Fatalf("read running Task checkpoint: %v", err)
			}
			var newInput app.AgentConversationMessage
			if tc != "current" {
				newInput = acceptS03TaskSteer(t, f.route.store, f.task.OwnerID, f.task.ConversationID, f.task.ID,
					"repeat-pause-steer", "Read a different range from the same file.")
			}
			if tc == "changed checkpoint" {
				saveS03RootCheckpoint(t, f, 1, 2, &newInput)
			}
			stepID := mustID(t, domain.NewStepID)
			payload := json.RawMessage(`{"status":"waiting_user","reason":"workspace_range_repeat"}`)
			event, err := f.route.store.CommitTaskProgress(ctx, app.TaskProgress{
				TaskID: f.task.ID, LeaseOwner: f.task.Lease.Owner, LeaseVersion: f.task.Lease.Version,
				Status: task.StatusWaitingUser, WaitingReason: app.WorkspaceRangeRepeatPauseReason,
				CurrentStep: stepID, Steps: []task.Step{{ID: stepID, TaskID: f.task.ID, Sequence: int64(len(before.Steps) + 1),
					Kind: "verification", Status: task.StepWaitingUser, Title: "Duplicate range", Summary: "Range verified. Additional scope is pending."}},
				Usage: before.Task.Usage, Event: task.Event{TaskID: f.task.ID, Type: "task.waiting_user", Payload: payload},
				WorkspaceRangeRepeatPause: &app.TaskWorkspaceRangeRepeatPause{Fence: f.fence, TaskRevision: *before.Task.CurrentRevision,
					ThroughSequence: before.Task.CheckpointThroughSequence, CheckpointDigest: before.Task.CheckpointDigest},
			})
			status := task.StatusRunning
			switch tc {
			case "current":
				if err != nil || event.Sequence == 0 || event.Type != "task.waiting_user" {
					t.Fatalf("pause was not stored: event=%+v err=%v", event, err)
				}
				status = task.StatusWaitingUser
			case "pending input":
				var pending *app.TaskInputPendingError
				if !errors.As(err, &pending) || len(pending.PendingMessages) != 1 || pending.PendingMessages[0].ID != newInput.ID {
					t.Fatalf("pause swallows accepted user input: pending=%+v err=%v", pending, err)
				}
			case "changed checkpoint":
				if domain.CodeOf(err) != domain.CodeConflict {
					t.Fatalf("pause accepted stale checkpoint: %v", err)
				}
			}
			after, err := f.route.store.GetTask(ctx, f.task.ID, f.task.OwnerID)
			if err != nil || after.Task.Status != status || after.Task.Result != before.Task.Result {
				t.Fatalf("pause changed Task incorrectly: status=%s result=%q err=%v", after.Task.Status, after.Task.Result, err)
			}
			if status == task.StatusWaitingUser && (after.Task.WaitingReason != app.WorkspaceRangeRepeatPauseReason ||
				after.Task.Lease.Owner != "" || after.Task.CurrentStep != stepID) {
				t.Fatalf("pause did not release the lease or persist the reason: reason=%s lease=%s step=%s",
					after.Task.WaitingReason, after.Task.Lease.Owner, after.Task.CurrentStep)
			}
		})
	}
}

func TestPostgresWorkspaceRangeRepeatRebindsOnlyExactSettledCalls(t *testing.T) {
	ctx := context.Background()
	f := newAgentLifecycleFixture(t)
	started, _, err := f.service.Start(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	first := started.Fence
	details, err := f.store.GetTask(ctx, first.TaskID, first.OwnerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("read Task revision for range replay: %v", err)
	}
	history := s03AgentTaskFixture{route: routeActionsTestFixture{store: f.store}, task: details.Task, fence: first}
	saveS03RootCheckpoint(t, history, 0, 0, nil)
	fence := &app.ModelTaskFence{TaskID: first.TaskID, OwnerID: first.OwnerID, InitiatorID: first.InitiatorID,
		TaskRevision: *details.Task.CurrentRevision, AgentInstanceID: first.AgentInstanceID, AgentGeneration: first.AgentGeneration,
		AgentSessionID: first.AgentSessionID, AgentRootSessionID: first.AgentSessionID, LeaseOwner: first.LeaseOwner, LeaseVersion: first.LeaseVersion,
		AuthorizationVersion: first.AuthorizationVersion, EngineVersion: first.EngineVersion, ProfileVersion: first.ProfileVersion}
	const name = "morde_workspace_read_range"
	const args = `{"expected_revision":0,"path":"evidence.txt","start_byte":0}`
	for _, tc := range []struct {
		id     string
		status task.StepStatus
		phase  string
	}{
		{id: "range_success", status: task.StepSucceeded, phase: "succeeded"},
		{id: "range_skipped", status: task.StepFailed, phase: app.WorkspaceRangeRepeatPauseReason},
		{id: "range_open", status: task.StepRunning, phase: "prepare"},
	} {
		readClaims := []app.AgentToolResourceClaim{}
		call := app.ModelToolCall{CallID: tc.id, Name: name, Arguments: args, ResourceClaims: &readClaims, TaskFence: fence}
		if admitted, err := f.store.AdmitAgentToolCall(ctx, call, false); err != nil || admitted.Status != app.AgentToolCallAdmitted {
			t.Fatalf("initial admission %s: %+v err=%v", tc.id, admitted, err)
		}
		digest, err := app.AgentToolCallRequestDigest(call)
		if err != nil {
			t.Fatal(err)
		}
		stepID := mustID(t, domain.NewStepID)
		if _, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: first.TaskID, LeaseOwner: first.LeaseOwner, LeaseVersion: first.LeaseVersion,
			Status: task.StatusRunning, CurrentStep: stepID, Usage: details.Task.Usage,
			Steps: []task.Step{{ID: stepID, TaskID: first.TaskID, Sequence: 1, Kind: "tool", Status: tc.status, Title: "Test range"}},
			ToolCall: &app.TaskToolCallProgress{CallKey: tc.id, ToolName: name, RequestDigest: digest[:], DetailState: "not_recorded", Phase: tc.phase,
				TaskRevision: fence.TaskRevision, AgentInstanceID: first.AgentInstanceID, AgentGeneration: first.AgentGeneration,
				AgentSessionID: first.AgentSessionID, AuthorizationVersion: first.AuthorizationVersion},
			Event: task.Event{TaskID: first.TaskID, Type: "task.step", Payload: json.RawMessage("{}")}}); err != nil {
			t.Fatalf("persist %s without any external operation: %v", tc.id, err)
		}
	}

	saveS03RootCheckpoint(t, history, 1, 1, nil)
	receipt := signAgentLifecycleReceipt(t, f.key, first, f.request.SupervisorNonce)
	if _, err := f.service.ConfirmStopped(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	restart := f.request
	restart.Fence.AgentInstanceID = "repeat-restarted"
	restart.SupervisorNonce = make([]byte, 32)
	restart.SupervisorNonce[0] = 2
	second, _, err := f.service.Start(ctx, restart)
	if err != nil || second.Fence.AgentGeneration != first.AgentGeneration+1 {
		t.Fatalf("recover stopped Agent at the new head: %+v err=%v", second, err)
	}
	fence.AgentInstanceID, fence.AgentGeneration, fence.ThroughSequence = second.Fence.AgentInstanceID, second.Fence.AgentGeneration, 1
	for _, tc := range []struct {
		id        string
		arguments string
		want      bool
	}{
		{id: "range_success", arguments: `{"expected_revision":0,"path":"changed.txt","start_byte":0}`},
		{id: "range_open", arguments: args},
		{id: "range_success", arguments: args, want: true},
		{id: "range_skipped", arguments: args, want: true},
	} {
		readClaims := []app.AgentToolResourceClaim{}
		call := app.ModelToolCall{CallID: tc.id, Name: name, Arguments: tc.arguments, ResourceClaims: &readClaims, TaskFence: fence}
		admitted, err := f.store.AdmitAgentToolCall(ctx, call, true)
		if tc.want && (err != nil || admitted.Status != app.AgentToolCallAdmitted) ||
			!tc.want && domain.CodeOf(err) != domain.CodeIdempotencyConflict {
			t.Fatalf("recover %s as settled=%v: admitted=%+v err=%v", tc.id, tc.want, admitted, err)
		}
	}
}
