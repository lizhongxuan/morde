package postgres

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestPostgresTaskArtifactsKeepRevisionHistoryAndValidateCurrentRevision(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	hostValue := createRunningControlHostWithoutWorkspace(t, ctx, store, owner.ID, "ai", 0)
	workspaceValue := createTestWorkspace(t, ctx, store, owner.ID, "revision artifact history")
	binding, err := store.CreateWorkspaceBinding(ctx, workspace.Binding{
		OwnerID: owner.ID, HostID: hostValue.ID, Workspace: workspaceValue, Directory: workspaceValue.ID,
		State: workspace.BindingPreparing, BindingVersion: 1, DesiredRevision: workspaceValue.Revision,
		SyncState: workspace.BindingSyncHealthy, SyncConflicts: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionWorkspaceBinding(ctx, hostValue.ID, workspaceValue.ID, binding.BindingVersion,
		workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0); err != nil {
		t.Fatal(err)
	}
	firstProof := seedTaskArtifactManifest(t, store, workspaceValue.ID, 0, map[string][]byte{"output/report.txt": []byte("first")})
	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "artifact-revision-history", "save a report")
	revision := int64(0)
	submission.Task.WorkspaceID = workspaceValue.ID
	submission.Task.InputRevision = &revision
	submission.Task.ContextDigest = hashBytes("artifact revision history input")
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "worker-artifact-revisions", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim task: found=%t task=%s err=%v", found, claimed.ID, err)
	}

	firstStepID := mustID(t, domain.NewStepID)
	firstStep := task.Step{ID: firstStepID, TaskID: created.Task.ID, Sequence: 1, Kind: "tool", Status: task.StepSucceeded, Title: "Save first report"}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: created.Task.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusRunning, CurrentStep: firstStepID, Steps: []task.Step{firstStep},
		Event: task.Event{Type: "task.step", Payload: []byte(`{"step_id":"` + firstStepID + `"}`)},
	}); err != nil {
		t.Fatalf("persist first source step: %v", err)
	}
	firstArtifact := addArtifactProof(task.Artifact{
		ID: mustID(t, domain.NewArtifactID), TaskID: created.Task.ID, StepID: firstStepID,
		Label: "Report", Path: "output/report.txt", MediaType: "text/plain",
	}, firstProof["output/report.txt"])
	if got, err := store.RecordValidatedArtifact(ctx, owner.ID, firstArtifact, claimed.Lease.Owner, claimed.Lease.Version); err != nil || got.TaskRevision != 0 {
		t.Fatalf("record first revision artifact = %#v, err=%v", got, err)
	}

	if _, err := store.pool.Exec(ctx, `INSERT INTO workspace_revisions (workspace_id, revision, file_count, total_bytes) VALUES ($1,1,0,0)`, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_revision_files SET valid_to_revision=1 WHERE workspace_id=$1 AND file_path='output/report.txt'`, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	secondProof := seedTaskArtifactManifest(t, store, workspaceValue.ID, 1, map[string][]byte{"output/report.txt": []byte("second")})
	if _, err := store.pool.Exec(ctx, `UPDATE workspaces SET revision=1 WHERE id=$1`, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1, desired_revision=1, workspace_checkpoint_revision=1 WHERE id=$1`, created.Task.ID); err != nil {
		t.Fatal(err)
	}

	secondStepID := mustID(t, domain.NewStepID)
	secondStep := task.Step{ID: secondStepID, TaskID: created.Task.ID, Sequence: 2, Kind: "tool", Status: task.StepSucceeded, Title: "Save revised report"}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: created.Task.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusRunning, CurrentStep: secondStepID, Steps: []task.Step{secondStep},
		Event: task.Event{Type: "task.step", Payload: []byte(`{"step_id":"` + secondStepID + `"}`)},
	}); err != nil {
		t.Fatalf("persist second source step: %v", err)
	}
	secondArtifact := addArtifactProof(task.Artifact{
		ID: mustID(t, domain.NewArtifactID), TaskID: created.Task.ID, StepID: secondStepID,
		Label: "Report", Path: "output/report.txt", MediaType: "text/plain",
	}, secondProof["output/report.txt"])
	if got, err := store.RecordValidatedArtifact(ctx, owner.ID, secondArtifact, claimed.Lease.Owner, claimed.Lease.Version); err != nil || got.TaskRevision != 1 {
		t.Fatalf("record second revision artifact = %#v, err=%v", got, err)
	}

	if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET desired_revision=1,applied_revision=1 WHERE host_id=$1 AND workspace_id=$2`, hostValue.ID, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHostReplicaHeartbeat(ctx, hostValue.ID, hostValue.RuntimeGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: created.Task.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: secondStepID, Result: "revised report saved", Steps: []task.Step{secondStep},
		Artifacts: []task.Artifact{secondArtifact},
		Event:     task.Event{Type: "task.result", Payload: []byte(`{"result":"revised report saved"}`)},
	}); err != nil {
		t.Fatalf("complete with current revision artifact while retaining history: %v", err)
	}

	details, err := store.GetTask(ctx, created.Task.ID, owner.ID)
	if err != nil || details.Task.Status != task.StatusCompleted || len(details.Artifacts) != 2 {
		t.Fatalf("completed Task artifact history = status:%q artifacts:%#v err=%v", details.Task.Status, details.Artifacts, err)
	}
	seen := map[int64]string{}
	for _, artifact := range details.Artifacts {
		seen[artifact.TaskRevision] = artifact.ID
	}
	if seen[0] != firstArtifact.ID || seen[1] != secondArtifact.ID {
		t.Fatalf("Task artifact revisions = %#v, want both historical and current artifacts", details.Artifacts)
	}
}
