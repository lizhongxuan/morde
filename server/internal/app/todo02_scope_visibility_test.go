package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestTODO02ScopeSummaryDoesNotTruncatePaths(t *testing.T) {
	if summary := cloudDSHMinimalDiffSummary([]string{"src/changed.go"}); !strings.Contains(summary, "src/changed.go") {
		t.Fatalf("short path missing from scope summary: %q", summary)
	}
	paths := make([]string, 12)
	for i := range paths {
		paths[i] = fmt.Sprintf("%s/file%d.go", strings.Repeat("a", 120), i)
	}
	want := "实际改动超出了计划范围，已暂停交付。"
	if summary := cloudDSHMinimalDiffSummary(paths); summary != want {
		t.Fatalf("long path list was partially displayed: %q", summary)
	}
	if summary := cloudDSHMinimalDiffSummary([]string{"unsafe\nname.txt"}); summary != want {
		t.Fatalf("control characters were displayed as a path: %q", summary)
	}
	if summary := cloudDSHMinimalDiffSummary([]string{"unsafe\u202ename.txt"}); summary != want {
		t.Fatalf("format controls were displayed as a path: %q", summary)
	}
	if summary := cloudDSHMinimalDiffSummary([]string{"ambiguous、name.txt"}); summary != want {
		t.Fatalf("a path containing the list separator was displayed ambiguously: %q", summary)
	}
}

func TestTODO02ScopeVerificationStepDoesNotReuseOldRevision(t *testing.T) {
	oldRevision, currentRevision := int64(2), int64(3)
	current := task.Task{ID: "q1234567", CurrentRevision: &currentRevision}
	old := task.Step{ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "verification", Status: task.StepRunning,
		Title: "Verify cloud task output", TaskRevision: &oldRevision}
	step, err := cloudDSHCompletionVerificationStep(current, []task.Step{old})
	if err != nil || step.ID == old.ID || step.TaskRevision == nil || *step.TaskRevision != currentRevision {
		t.Fatalf("stale verification step was reused or new step was not revision-bound: %+v err=%v", step, err)
	}
	old.TaskRevision = &currentRevision
	step, err = cloudDSHCompletionVerificationStep(current, []task.Step{old})
	if err != nil || step.ID != old.ID || step.TaskRevision == nil || *step.TaskRevision != currentRevision {
		t.Fatalf("same-revision verification step was not reusable: %+v err=%v", step, err)
	}
	old.TaskRevision = nil
	step, err = cloudDSHCompletionVerificationStep(current, []task.Step{old})
	if err != nil || step.ID == old.ID || step.TaskRevision == nil || *step.TaskRevision != currentRevision {
		t.Fatalf("legacy unbound verification step was reused: %+v err=%v", step, err)
	}
}

func TestTODO02ScopeWaitRejectsMissingOrStaleRevision(t *testing.T) {
	for _, test := range []struct {
		name    string
		missing bool
		stale   bool
	}{
		{name: "missing revision", missing: true},
		{name: "stale step revision", stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRuntimeToolExecutorFixture(t, nil)
			store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
			broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			current := store.details.Task
			step := task.Step{ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "verification", Status: task.StepRunning}
			if test.missing {
				current.CurrentRevision = nil
			}
			if test.stale {
				revision := *current.CurrentRevision + 1
				step.TaskRevision = &revision
			}
			if err := broker.pauseCompletion(context.Background(), current, step, "minimal_diff_violation", "example"); err == nil ||
				len(store.committedTaskProgress) != 0 {
				t.Fatalf("scope wait accepted an unbound or stale revision: err=%v progress=%+v", err, store.committedTaskProgress)
			}
		})
	}
}

func TestTODO02UnverifiedHostScopeDoesNotExposePath(t *testing.T) {
	for _, staleCheckpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale_checkpoint_%t", staleCheckpoint), func(t *testing.T) {
			fixture := newRuntimeToolExecutorFixture(t, nil)
			store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
			fixture.executor.store = store
			setCloudDSHCompletionFence(&store.details.Task)
			store.details.Plan = briefPlan(1, true)
			store.details.Plan.FixPlan = fixPlanForTest()
			broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			current := store.details.Task
			completion := cloudDSHCompletionFor(current, "完成。", minimalDiffFileWriteInputs("unverified-file-write", "private/unverified.txt"))
			if staleCheckpoint {
				store.details.Task.CheckpointDigest = bytes.Repeat([]byte{8}, 32)
			}
			if err := broker.Complete(context.Background(), current, completion); err != nil {
				t.Fatal(err)
			}
			for _, step := range store.details.Steps {
				if step.ID == store.details.Task.CurrentStep {
					if step.Summary != "文件操作记录超出了计划范围，已暂停交付。" || step.TaskRevision == nil ||
						*step.TaskRevision != *current.CurrentRevision {
						t.Fatalf("unverified history was presented as an actual path: %+v", step)
					}
					return
				}
			}
			t.Fatal("scope wait step missing")
		})
	}
}

func TestTODO02ScopeSummaryRequiresWorkspaceVisibility(t *testing.T) {
	const ownerID, taskID, workspaceID = "u1234567", "q1234567", "w1234567"
	currentRevision, oldRevision := int64(3), int64(2)
	for _, test := range []struct {
		name               string
		workspace          workspace.Workspace
		projectID          string
		missingWorkspaceID bool
		visible            bool
	}{
		{name: "owner with ready workspace", workspace: workspace.Workspace{ID: workspaceID, OwnerID: ownerID, State: workspace.StateReady}, visible: true},
		{name: "workspace unavailable", workspace: workspace.Workspace{ID: workspaceID, OwnerID: ownerID, State: workspace.StateDeleting}},
		{name: "workspace owner changed", workspace: workspace.Workspace{ID: workspaceID, OwnerID: "u7654321", State: workspace.StateReady}},
		{name: "workspace absent", workspace: workspace.Workspace{ID: "w7654321", OwnerID: ownerID, State: workspace.StateReady}},
		{name: "empty workspace ID", missingWorkspaceID: true},
		{name: "project access unavailable", workspace: workspace.Workspace{ID: workspaceID, OwnerID: ownerID, State: workspace.StateReady}, projectID: "j1234567"},
	} {
		t.Run(test.name, func(t *testing.T) {
			steps := []task.Step{
				{ID: "s1234567", TaskID: taskID, Kind: "verification", Status: task.StepUnknown, TaskRevision: &currentRevision,
					Summary: "实际改动超出了计划范围，已暂停交付。涉及文件：private/current.txt"},
				{ID: "s7654321", TaskID: taskID, Kind: "result", Status: task.StepUnknown, TaskRevision: &oldRevision,
					Summary: "The task changed files outside fix_plan.changed_files: private/old.txt"},
				{ID: "s7654abc", TaskID: taskID, Kind: "verification", Status: task.StepUnknown, TaskRevision: &oldRevision,
					Summary: "实际改动超出了计划范围，请核对后继续。涉及文件：private/old-cn.txt"},
				{ID: "s1234abc", TaskID: taskID, Kind: "result", Status: task.StepSucceeded, Summary: "ordinary status"},
			}
			value := task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: ownerID, WorkspaceID: workspaceID,
				WorkspaceOwnerID: ownerID, ProjectID: test.projectID, HostID: "h1234567", Status: task.StatusWaitingUser,
				WaitingReason: "minimal_diff_violation", CurrentStep: steps[0].ID, CurrentRevision: &currentRevision, DesiredRevision: &currentRevision}
			if test.missingWorkspaceID {
				value.WorkspaceID = ""
			}
			store := &taskWorkspaceStoreStub{taskStoreStub: &taskStoreStub{details: TaskDetails{Task: value, Steps: steps}}, value: test.workspace}
			authorizer := &taskAuthorizerStub{}
			service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer}
			details, err := service.Get(context.Background(), taskTestPrincipal(), taskID)
			if err != nil || len(details.Steps) != 4 {
				t.Fatalf("read Task details: %+v err=%v", details, err)
			}
			for index, filePath := range []string{"private/current.txt", "private/old.txt", "private/old-cn.txt"} {
				if got := strings.Contains(details.Steps[index].Summary, filePath); got != test.visible {
					t.Fatalf("step %d path visibility=%t want=%t summary=%q", index, got, test.visible, details.Steps[index].Summary)
				}
			}
			if details.Steps[3].Summary != "ordinary status" {
				t.Fatalf("unrelated step was changed: %q", details.Steps[3].Summary)
			}
		})
	}
}

func TestTODO02ScopeSummaryHiddenFromRevokedReview(t *testing.T) {
	const ownerID, actorID, taskID, conversationID, workspaceID = "u7654321", "u1234567", "q1234567", "c1234567", "w1234567"
	const result = "completed result"
	revision := int64(3)
	digest := sha256.Sum256([]byte(result))
	steps := []task.Step{
		{ID: "s1234567", TaskID: taskID, Kind: "verification", Status: task.StepUnknown, TaskRevision: &revision,
			Summary: "实际改动超出了计划范围，已暂停交付。涉及文件：private/current.txt"},
		{ID: "s7654321", TaskID: taskID, Kind: "result", Status: task.StepUnknown,
			Summary: "The task changed files outside fix_plan.changed_files: private/old.txt"},
	}
	for _, emptyID := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty_workspace_id_%t", emptyID), func(t *testing.T) {
			details := TaskDetails{Task: task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: actorID, ConversationID: conversationID,
				WorkspaceID: workspaceID, WorkspaceOwnerID: ownerID, Status: task.StatusCompleted, CurrentRevision: &revision,
				DesiredRevision: &revision, Result: result, Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567"}}, Steps: steps}
			if emptyID {
				details.Task.WorkspaceID = ""
			}
			store := &taskWorkspaceStoreStub{taskStoreStub: &taskStoreStub{details: details},
				value: workspace.Workspace{ID: workspaceID, OwnerID: ownerID, State: workspace.StateReady}}
			authorizer := &taskAuthorizerStub{}
			service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer}
			claim := TaskValidationReviewClaim{OwnerID: ownerID, InitiatorID: actorID, ConversationID: conversationID, TaskID: taskID,
				TaskRevision: revision, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1, LeaseOwner: "review-worker"}
			snapshot, err := service.GetTaskValidationReviewSnapshot(context.Background(), claim)
			if err != nil || len(snapshot.Steps) != 2 {
				t.Fatalf("read review snapshot: %+v err=%v", snapshot, err)
			}
			for _, step := range snapshot.Steps {
				if strings.Contains(step.Summary, "private/") {
					t.Fatalf("revoked review exposed a Workspace path: %q", step.Summary)
				}
			}
		})
	}
}

func TestTODO02ScopeSummaryVisibleInAuthorizedReview(t *testing.T) {
	const ownerID, taskID, conversationID, workspaceID = "u1234567", "q1234567", "c1234567", "w1234567"
	const result = "completed result"
	revision := int64(3)
	digest := sha256.Sum256([]byte(result))
	details := TaskDetails{Task: task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: ownerID, ConversationID: conversationID,
		WorkspaceID: workspaceID, WorkspaceOwnerID: ownerID, Status: task.StatusCompleted, CurrentRevision: &revision,
		DesiredRevision: &revision, Result: result, Authorization: task.Authorization{Kind: string(identity.KindSession)}},
		Steps: []task.Step{{ID: "s1234567", TaskID: taskID, Kind: "verification", Status: task.StepUnknown,
			Summary: "实际改动超出了计划范围，已暂停交付。涉及文件：private/current.txt"}}}
	store := &taskWorkspaceStoreStub{taskStoreStub: &taskStoreStub{details: details},
		value: workspace.Workspace{ID: workspaceID, OwnerID: ownerID, State: workspace.StateReady}}
	authorizer := &taskAuthorizerStub{}
	service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer}
	claim := TaskValidationReviewClaim{OwnerID: ownerID, InitiatorID: ownerID, ConversationID: conversationID, TaskID: taskID,
		TaskRevision: revision, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1, LeaseOwner: "review-worker"}
	snapshot, err := service.GetTaskValidationReviewSnapshot(context.Background(), claim)
	if err != nil || len(snapshot.Steps) != 1 || !strings.Contains(snapshot.Steps[0].Summary, "private/current.txt") {
		t.Fatalf("authorized review hid the affected path: %+v err=%v", snapshot, err)
	}
}

func TestTODO02ScopeEventRequiresWorkspaceVisibility(t *testing.T) {
	const ownerID, taskID, workspaceID = "u1234567", "q1234567", "w1234567"
	for _, test := range []struct {
		name               string
		state              workspace.State
		missingWorkspaceID bool
		visible            bool
	}{
		{name: "ready", state: workspace.StateReady, visible: true},
		{name: "unavailable", state: workspace.StateDeleting},
		{name: "empty workspace ID", missingWorkspaceID: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: ownerID, WorkspaceID: workspaceID,
				WorkspaceOwnerID: ownerID, HostID: "h1234567", Status: task.StatusWaitingUser,
				WaitingReason: "minimal_diff_violation", CurrentStep: "s1234567"}
			if test.missingWorkspaceID {
				value.WorkspaceID = ""
			}
			events := []task.Event{
				{TaskID: taskID, Sequence: 1, Type: "task.waiting_user", CreatedAt: time.Now(),
					Payload: []byte(`{"step_id":"s1234567","summary":"实际改动超出了计划范围，已暂停交付。涉及文件：private/current.txt"}`)},
				{TaskID: taskID, Sequence: 2, Type: "task.waiting_user", CreatedAt: time.Now(),
					Payload: []byte(`{"step_id":"s7654321","summary":"The task changed files outside fix_plan.changed_files: private/old.txt"}`)},
				{TaskID: taskID, Sequence: 3, Type: "task.waiting_user", CreatedAt: time.Now(),
					Payload: []byte(`{"step_id":"s7654abc","summary":"实际改动超出了计划范围，请核对后继续。涉及文件：private/old-cn.txt"}`)},
			}
			store := &taskWorkspaceStoreStub{taskStoreStub: &taskStoreStub{details: TaskDetails{Task: value}, events: events},
				value: workspace.Workspace{ID: workspaceID, OwnerID: ownerID, State: test.state}}
			authorizer := &taskAuthorizerStub{}
			service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer}
			page, err := service.ListEvents(context.Background(), taskTestPrincipal(), taskID, 0, 20)
			if err != nil || len(page.Items) != 3 {
				t.Fatalf("read Task events: %+v err=%v", page, err)
			}
			for index, filePath := range []string{"private/current.txt", "private/old.txt", "private/old-cn.txt"} {
				if got := strings.Contains(string(page.Items[index].Payload), filePath); got != test.visible {
					t.Fatalf("event %d path visibility=%t want=%t payload=%s", index, got, test.visible, page.Items[index].Payload)
				}
			}
		})
	}
}
