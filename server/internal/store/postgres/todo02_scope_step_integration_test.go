package postgres

import (
	"bytes"
	"context"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestTODO02PostgresScopeWaitUsesSeparateRevisionBoundVerification(t *testing.T) {
	for _, existingResult := range []bool{false, true} {
		name := "stream_snapshot_only"
		if existingResult {
			name = "existing_stream_result_step"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fixture := newCloudDSHStreamFixture(t)
			store := fixture.route.store
			initial, err := store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
			if err != nil || initial.Task.CurrentRevision == nil {
				t.Fatalf("load running Task: %+v err=%v", initial.Task, err)
			}
			fence := app.AgentInstanceFence{TaskID: fixture.task.ID, OwnerID: fixture.task.OwnerID,
				InitiatorID: fixture.task.InitiatorID, AgentInstanceID: fixture.delta.Fence.AgentInstanceID,
				AgentGeneration: fixture.delta.Fence.AgentGeneration, AgentSessionID: fixture.delta.Fence.AgentSessionID,
				LeaseOwner: fixture.task.Lease.Owner, LeaseVersion: fixture.task.Lease.Version,
				AuthorizationVersion: fixture.delta.Fence.AuthorizationVersion}
			plan := task.Plan{TaskRevision: *initial.Task.CurrentRevision, Revision: 1, Goal: "Fix the issue",
				CostEstimateState: "unknown", FixPlan: &task.FixPlan{ChangedFiles: []string{"allowed.txt"}},
				Steps: []task.PlanStep{{ID: "repair", Title: "Repair", Status: task.PlanStepPending}}}
			planStepID := mustID(t, domain.NewStepID)
			if _, err := store.CommitTaskProgress(ctx, postgresCloudDSHTaskPlanProgress(t, initial.Task, fence,
				plan, "scope-plan", planStepID, 1)); err != nil {
				t.Fatalf("persist Task plan: %v", err)
			}
			if existingResult {
				step := task.Step{ID: fixture.delta.TurnID, TaskID: fixture.task.ID, Sequence: 2, Kind: "result",
					Status: task.StepRunning, Title: "Existing streamed result", Summary: "Original result step"}
				if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: fixture.task.ID,
					LeaseOwner: fixture.task.Lease.Owner, LeaseVersion: fixture.task.Lease.Version,
					Status: task.StatusRunning, CurrentStep: step.ID, Steps: []task.Step{step},
					Event: task.Event{TaskID: fixture.task.ID, Type: "task.step", Payload: []byte(`{"source":"test"}`)}}); err != nil {
					t.Fatalf("persist existing result step: %v", err)
				}
			}
			if appended, err := store.AppendCloudDSHTextDelta(ctx, fixture.delta); err != nil || !appended {
				t.Fatalf("create stream snapshot: appended=%t err=%v", appended, err)
			}
			current, err := store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
			if err != nil || current.Plan == nil || current.AssistantMessage == nil {
				t.Fatalf("load Task with plan and stream: plan=%+v stream=%+v err=%v", current.Plan, current.AssistantMessage, err)
			}
			broker, err := app.NewCloudDSHToolBroker(store, &app.RuntimeToolExecutor{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			completion := app.CloudDSHTaskCompletion{AgentInstanceID: current.Task.AgentInstanceID,
				AgentGeneration: current.Task.AgentGeneration, AuthorizationVersion: current.Task.Authorization.Version,
				AgentSessionID: current.Task.AgentSessionID, CheckpointThroughSequence: current.Task.CheckpointThroughSequence,
				CheckpointDigest: bytes.Repeat([]byte{8}, 32), Result: fixture.delta.Text + "candidate",
				StreamMessageID: fixture.delta.MessageID, StreamTurnID: fixture.delta.TurnID,
				Inputs: []app.ModelInput{
					{Type: "function_call", CallID: "file-write", Name: "file_write",
						Arguments: `{"workspace_id":"w1234567","path":"outside.txt","content":"x"}`},
					{Type: "function_call_output", CallID: "file-write", Output: `{"path":"outside.txt","bytes_written":1}`},
				}}
			if err := broker.Complete(ctx, current.Task, completion); err != nil {
				t.Fatalf("persist revision-bound scope wait: %v", err)
			}
			paused, err := store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
			if err != nil || paused.Task.Status != task.StatusWaitingUser || paused.Task.WaitingReason != "minimal_diff_violation" ||
				paused.Task.Result != "" || paused.Task.CurrentRevision == nil || paused.Task.CurrentStep == fixture.delta.TurnID {
				t.Fatalf("unexpected scope wait: task=%+v err=%v", paused.Task, err)
			}
			var found, resultPreserved bool
			for _, step := range paused.Steps {
				if step.ID == paused.Task.CurrentStep {
					found = step.Kind == "verification" && step.Status == task.StepUnknown && step.TaskRevision != nil &&
						*step.TaskRevision == *paused.Task.CurrentRevision
				}
				if step.ID == fixture.delta.TurnID {
					resultPreserved = step.Kind == "result" && step.Status == task.StepRunning && step.Summary == "Original result step"
				}
			}
			if !found || resultPreserved != existingResult {
				t.Fatalf("scope step or existing result identity changed: %+v", paused.Steps)
			}
			var resultEvents int
			if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='task.result'`, fixture.task.ID).
				Scan(&resultEvents); err != nil || resultEvents != 0 {
				t.Fatalf("scope wait emitted a result: count=%d err=%v", resultEvents, err)
			}
			var messageID, turnID, status, content string
			if err := store.pool.QueryRow(ctx, `SELECT message_id,turn_id,status,content FROM task_assistant_message_snapshots WHERE task_id=$1`, fixture.task.ID).
				Scan(&messageID, &turnID, &status, &content); err != nil || messageID != fixture.delta.MessageID ||
				turnID != fixture.delta.TurnID || status != "interrupted" || content != fixture.delta.Text {
				t.Fatalf("stream snapshot changed: id=%s turn=%s status=%s content=%q err=%v", messageID, turnID, status, content, err)
			}
		})
	}
}

func TestTODO02PostgresLegacyVerificationBindsInitialRevisionWithoutLosingReceipt(t *testing.T) {
	ctx := context.Background()
	store, _ := newTemporaryStore(t)
	_, workspaceValue, _, claimed, command := newTaskWorkspacePublishTask(t, ctx, store, "legacy-scope-recovery")
	step := task.Step{ID: "s1234567", TaskID: claimed.ID, Sequence: 1, Kind: "verification", Status: task.StepRunning,
		Title: "Verify cloud task output", Summary: "Checking output"}
	progress := app.TaskProgress{TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusRunning, CurrentStep: step.ID, Steps: []task.Step{step},
		Event: task.Event{TaskID: claimed.ID, Type: "task.step", Payload: []byte(`{"phase":"verify"}`)}}
	if _, err := store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("persist unbound legacy step: %v", err)
	}
	service, _ := taskWorkspacePublishTestService(t, store)
	if _, err := service.ReserveTaskWorkspacePublish(ctx, command); err != nil {
		t.Fatalf("reserve original publication: %v", err)
	}
	content := []byte("saved output")
	file := syncTestFile("output.txt", content)
	files, directories, manifest := taskWorkspacePublishSnapshot(t, []workspace.File{file}, nil)
	receipt, err := service.CommitTaskWorkspacePublish(ctx, command, files, nil, directories, manifest,
		func(_ context.Context, digest string) ([]byte, error) { return append([]byte(nil), content...), nil })
	if err != nil || receipt.State != app.TaskWorkspacePublishSucceeded {
		t.Fatalf("commit original publication: %+v err=%v", receipt, err)
	}
	details, err := store.GetTask(ctx, claimed.ID, claimed.OwnerID)
	if err != nil || details.Task.CurrentRevision == nil || *details.Task.CurrentRevision != 0 ||
		details.Task.WorkspaceCheckpointRevision == nil || *details.Task.WorkspaceCheckpointRevision != receipt.PublishedRevision {
		t.Fatalf("load original publication checkpoint: task=%+v err=%v", details.Task, err)
	}
	step.TaskRevision = details.Task.CurrentRevision
	progress.Steps = []task.Step{step}
	if _, err := store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("bind original step to initial revision: %v", err)
	}
	reloaded, err := store.GetTask(ctx, claimed.ID, claimed.OwnerID)
	if err != nil || len(reloaded.Steps) != 1 || reloaded.Steps[0].ID != step.ID || reloaded.Steps[0].TaskRevision == nil ||
		*reloaded.Steps[0].TaskRevision != 0 {
		t.Fatalf("reloaded legacy step identity: steps=%+v err=%v", reloaded.Steps, err)
	}
	still, err := service.FindTaskWorkspacePublishReceipt(ctx, claimed.OwnerID, claimed.ID, workspaceValue.ID, command.OperationKey)
	if err != nil || still.State != app.TaskWorkspacePublishSucceeded || still.PublishedRevision != receipt.PublishedRevision ||
		still.ManifestSHA256 != receipt.ManifestSHA256 {
		t.Fatalf("binding the step changed its successful receipt: %+v err=%v", still, err)
	}
}
