package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage/workspacefs"
)

func TestPostgresCrossTaskOverwriteRequiresReVerificationBeforeDelivery(t *testing.T) {
	ctx := context.Background()
	route := newRouteActionsTestFixture(t)
	store := route.store
	fixtureA := createS03RunningAgentTask(t, route, "cross-overwrite-task-a", true)
	enableTaskPlanAttemptContract(t, fixtureA)
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=100 WHERE id=$1`, fixtureA.task.ID); err != nil {
		t.Fatal(err)
	}

	var workspaceID string
	if err := store.pool.QueryRow(ctx, `SELECT workspace_id FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixtureA.host.ID, fixtureA.task.OwnerID).Scan(&workspaceID); err != nil {
		t.Fatalf("read Host Workspace binding: %v", err)
	}
	workspaceValue, err := store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatalf("read Workspace: %v", err)
	}
	binding, err := store.GetWorkspaceBinding(ctx, fixtureA.host.ID, workspaceID)
	if err != nil {
		t.Fatalf("read Workspace binding: %v", err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = store.TransitionWorkspaceBinding(ctx, fixtureA.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatalf("activate Workspace binding: %v", err)
		}
	}
	syncHostBinding := func(revision int64) {
		t.Helper()
		if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET desired_revision=$3, applied_revision=$3,
sync_state='healthy', sync_conflicts=ARRAY[]::text[], updated_at=clock_timestamp()
WHERE host_id=$1 AND workspace_id=$2`, fixtureA.host.ID, workspaceID, revision); err != nil {
			t.Fatalf("sync Host Workspace binding to rev %d: %v", revision, err)
		}
		if _, err := store.pool.Exec(ctx, `INSERT INTO host_runtime_heartbeats(host_id,runtime_generation,last_seen_at)
SELECT id,runtime_generation,clock_timestamp() FROM hosts WHERE id=$1
ON CONFLICT (host_id) DO UPDATE SET runtime_generation=EXCLUDED.runtime_generation,last_seen_at=EXCLUDED.last_seen_at`,
			fixtureA.host.ID); err != nil {
			t.Fatalf("refresh Host runtime heartbeat: %v", err)
		}
	}
	syncHostBinding(workspaceValue.Revision)

	initialPage, err := store.GetWorkspaceManifestPageForOwner(ctx, fixtureA.task.OwnerID, workspaceID, workspaceValue.Revision, "", "", 100)
	if err != nil {
		t.Fatalf("read initial Workspace manifest: %v", err)
	}
	initialManifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(initialPage.Files, initialPage.EmptyDirectories, initialPage.Directories)
	if err != nil {
		t.Fatal(err)
	}
	initialDigest, err := hex.DecodeString(initialManifestSHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,
input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`,
		fixtureA.task.ID, workspaceID, fixtureA.task.OwnerID, workspaceValue.Revision, initialDigest); err != nil {
		t.Fatalf("bind Task A Workspace checkpoint: %v", err)
	}
	taskA := refreshPlanAttemptTask(t, fixtureA, fixtureA.task)

	// Independent Task B starts from the same initial rev 0 on the same Workspace.
	submissionB := newTestTaskSubmission(t, fixtureA.task.OwnerID, "", "cross-overwrite-task-b", "overwrite app.txt independently")
	inputRev0 := workspaceValue.Revision
	submissionB.Task.ExecutionLocation = "server"
	submissionB.Task.WorkspaceID = workspaceID
	submissionB.Task.InputRevision = &inputRev0
	submissionB.Task.ContextDigest = append([]byte(nil), initialDigest...)
	createdB, err := store.SubmitTask(ctx, submissionB)
	if err != nil {
		t.Fatalf("submit independent Task B: %v", err)
	}
	taskB, found, err := store.ClaimNextTask(ctx, "cross-overwrite-worker-b", time.Minute)
	if err != nil || !found || taskB.ID != createdB.Task.ID {
		t.Fatalf("claim independent Task B: task=%+v found=%t err=%v", taskB, found, err)
	}

	blocks, err := workspacefs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocks.Close() })
	syncService, err := app.NewWorkspaceSyncService(store, blocks, workspace.MaxSyncManifestBytes, syncTestOwnerQuotaBytes)
	if err != nil {
		t.Fatal(err)
	}

	// Verify OM02 intra-Task resource queuing remains enforced inside Task A while
	// independent Task B is NOT blocked by Task A's resource claim.
	sharedClaim := []app.AgentToolResourceClaim{{Kind: "workspace_file", ResourceID: workspaceID + ":app.txt"}}
	callA1 := fixtureA.call("om02-a-1", "file_write", `{"path":"app.txt","content":"v1"}`)
	callA1.ResourceClaims = &sharedClaim
	if admission, err := store.AdmitAgentToolCall(ctx, callA1, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("first intra-task resource claim: status=%q err=%v", admission.Status, err)
	}
	callA2 := fixtureA.call("om02-a-2", "file_write", `{"path":"app.txt","content":"v1-concurrent"}`)
	callA2.ResourceClaims = &sharedClaim
	if admission, err := store.AdmitAgentToolCall(ctx, callA2, false); err != nil || admission.Status != app.AgentToolCallQueued {
		t.Fatalf("second intra-task overlapping claim must queue under OM02: status=%q err=%v", admission.Status, err)
	}
	if err := store.RecordAgentToolCallUsage(ctx, callA1, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceResult); err != nil {
		t.Fatalf("settle first intra-task claim: %v", err)
	}
	if err := store.RecordAgentToolCallUsage(ctx, callA2, app.AgentToolCallUsageNotDispatched, app.AgentToolUsageEvidenceAdmissionRejected); err != nil {
		t.Fatalf("release queued intra-task claim: %v", err)
	}

	// Step 1: Task A publishes rev 1 (app.txt = "version-1-from-task-a") and verifies rev 1.
	rev1Content := []byte("version-1-from-task-a\n")
	rev1Digest := sha256.Sum256(rev1Content)
	rev1SHA := hex.EncodeToString(rev1Digest[:])
	rev1Files, rev1Dirs, rev1Manifest := taskWorkspacePublishSnapshot(t, []workspace.File{{
		Kind: workspace.FileKindRegular, Path: "app.txt", SizeBytes: int64(len(rev1Content)),
		SHA256: rev1SHA, Mode: 0o644, MetadataKnown: true,
		Chunks: []workspace.Chunk{{SHA256: rev1SHA, SizeBytes: int64(len(rev1Content))}},
	}}, initialPage.EmptyDirectories)
	reqHashA := sha256.Sum256([]byte("task-a-write-rev1"))
	cmdA := app.TaskWorkspacePublishCommand{
		OwnerID: taskA.OwnerID, TaskID: taskA.ID, WorkspaceID: workspaceID,
		HostID: fixtureA.host.ID, BindingVersion: binding.BindingVersion,
		HostFence: app.AgentHostFence{
			RuntimeGeneration: fixtureA.host.RuntimeGeneration,
			RuntimeInstanceID: fixtureA.host.RuntimeInstanceID,
			ControlVersion:    fixtureA.host.ControlVersion,
		},
		LeaseOwner: taskA.Lease.Owner, LeaseVersion: taskA.Lease.Version,
		InputRevision: inputRev0, BaseRevision: inputRev0, InputManifestSHA256: initialManifestSHA,
		OperationKey: "agent:task-a-rev1", RequestHash: reqHashA[:],
	}
	if _, err := syncService.ReserveTaskWorkspacePublish(ctx, cmdA); err != nil {
		t.Fatalf("reserve Task A rev 1 publish: %v", err)
	}
	receiptA1, err := syncService.CommitTaskWorkspacePublish(ctx, cmdA, rev1Files, initialPage.EmptyDirectories, rev1Dirs, rev1Manifest,
		func(_ context.Context, digest string) ([]byte, error) {
			if digest == rev1SHA {
				return append([]byte(nil), rev1Content...), nil
			}
			return nil, domain.NewError(domain.CodeNotFound, "missing rev1 block")
		})
	if err != nil || receiptA1.State != app.TaskWorkspacePublishSucceeded || receiptA1.PublishedRevision != inputRev0+1 {
		t.Fatalf("commit Task A rev 1: receipt=%+v err=%v", receiptA1, err)
	}
	rev1 := receiptA1.PublishedRevision
	syncHostBinding(rev1)
	taskA = refreshPlanAttemptTask(t, fixtureA, taskA)

	check := task.PlanVerificationCheck{
		Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"."},
	}
	planV1 := task.Plan{
		TaskRevision: *taskA.CurrentRevision, Revision: 1, Goal: "Verify app.txt",
		Scope: "Authorized workspace", VerificationMethod: "Run unit tests", CostEstimateState: "unknown",
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{}},
		Steps: []task.PlanStep{{
			ID: "verify", Title: "Verify workspace revision", Status: task.PlanStepPending,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check,
		}},
	}
	planV1.RequirementManifest.Digest, err = planV1.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	taskA = commitTaskPlanForStepBinding(t, fixtureA, planV1, "cross-overwrite-plan-v1")

	children, err := app.NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	runChildVerification := func(plan task.Plan, spawnKey, callID string, targetRevision int64, snapshotSHA string) task.Operation {
		t.Helper()
		child, _, err := children.Create(ctx, app.AgentChildSessionCommand{
			Fence: fixtureA.fence, ParentSessionID: fixtureA.fence.AgentSessionID,
			SpawnKey: spawnKey, PlanStepID: "verify", PlanRevision: plan.Revision,
			RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, store, taskA.ID, taskA.OwnerID, fixtureA.fence.AgentSessionID),
			Arguments:                     []byte(`{"objective":"verify workspace"}`), Title: "Verify " + spawnKey,
			AllowedTools: []string{"shell_exec"},
		})
		if err != nil {
			t.Fatalf("create child for %s: %v", spawnKey, err)
		}
		childDigest := saveStep5AgentChildCheckpoint(t, ctx, checkpoints, fixtureA, child)
		args := fmt.Sprintf(`{"command":"go test ./...","morde_plan_step_id":"verify","morde_plan_revision":%d}`, plan.Revision)
		call := fixtureA.call(callID, "shell_exec", args)
		call.TaskFence.AgentSessionID = child.SessionID
		call.TaskFence.AgentRootSessionID = fixtureA.fence.AgentSessionID
		call.TaskFence.TaskRevision = *taskA.CurrentRevision
		admission, err := store.AdmitAgentToolCall(ctx, call, false)
		if err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("admit child verify call %s: status=%q err=%v", callID, admission.Status, err)
		}
		digest, err := app.AgentToolCallRequestDigest(call)
		if err != nil {
			t.Fatal(err)
		}
		toolCall, op := taskPlanStepOperationFixture(t, fixtureA, taskA, callID, "shell_exec", digest[:])
		toolCall.AgentSessionID = child.SessionID
		op.WorkspaceID, op.BindingVersion = workspaceID, binding.BindingVersion
		op.InputRevision, op.WorkspaceCheckpointRevision = taskA.InputRevision, taskA.WorkspaceCheckpointRevision
		createdOp, _, err := store.CreateOperation(ctx, op, taskA.Lease.Owner)
		if err != nil {
			t.Fatalf("create child verify op %s: %v", callID, err)
		}
		stepID := commitToolCallStepForPlanBindingWithStatus(t, fixtureA, taskA, toolCall, "start-"+callID, task.StepRunning, "")
		if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(taskA, fixtureA.host, createdOp, plan.Revision, "verify", task.OperationDispatched)); err != nil {
			t.Fatalf("dispatch child verify op %s: %v", callID, err)
		}
		if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(taskA, fixtureA.host, createdOp, 0, "", task.OperationSucceeded)); err != nil {
			t.Fatalf("succeed child verify op %s: %v", callID, err)
		}
		commitToolCallStepForPlanBindingWithStatus(t, fixtureA, taskA, toolCall, "end-"+callID, task.StepSucceeded, stepID)
		if err := store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceResult); err != nil {
			t.Fatalf("settle child verify usage %s: %v", callID, err)
		}
		viewID := "v" + strings.Repeat("1", 64)
		runnerResult := taskValidationPlanRunnerResult(t, check, plan, taskA, createdOp.ID, digest[:], viewID,
			binding.BindingVersion, targetRevision, snapshotSHA, 0, "")
		if err := storeTaskValidationReplayTestHostResult(ctx, store, createdOp.ID, string(runnerResult)); err != nil {
			t.Fatalf("store child verify runner result %s: %v", callID, err)
		}
		if _, _, err := children.Settle(ctx, app.AgentChildSessionSettleCommand{
			Fence: fixtureA.fence, ParentSessionID: fixtureA.fence.AgentSessionID, SessionID: child.SessionID,
			Status: task.StepSucceeded, Summary: "verified", ThroughSequence: 0, Digest: childDigest,
		}); err != nil {
			t.Fatalf("settle child %s: %v", spawnKey, err)
		}
		return createdOp
	}

	rev1Snapshot := taskValidationWorkspaceSnapshotDigest(t, ctx, store.pool, workspaceID, rev1)
	runChildVerification(planV1, "child-verify-rev1", "call-verify-rev1", rev1, rev1Snapshot)
	settledRev1, err := store.SettleTaskPlanNode(ctx, app.TaskPlanNodeSettlement{
		Task: taskA, PlanRevision: 1, PlanStepID: "verify",
		ReceiptID: "settle-verify-rev1", ReceiptDigest: taskPlanStepTestDigest("settle rev1"),
	})
	if err != nil || settledRev1.State != "succeeded" {
		t.Fatalf("settle Task A verify at rev 1: result=%+v err=%v", settledRev1, err)
	}

	// Step 2: Independent Task B refreshes from rev 0 -> rev 1 and overwrites app.txt to rev 2 (MUST SUCCEED!).
	refreshedB, wasRefreshedB, err := store.RefreshTaskWorkspaceCheckpoint(ctx, taskB.OwnerID, taskB.ID, taskB.Lease.Owner, taskB.Lease.Version)
	if err != nil || !wasRefreshedB || refreshedB != rev1 {
		t.Fatalf("refresh independent Task B checkpoint: rev=%d refreshed=%t err=%v; want %d, true", refreshedB, wasRefreshedB, err, rev1)
	}
	rev2Content := []byte("version-2-overwritten-by-task-b\n")
	rev2Digest := sha256.Sum256(rev2Content)
	rev2SHA := hex.EncodeToString(rev2Digest[:])
	rev2Files, rev2Dirs, rev2Manifest := taskWorkspacePublishSnapshot(t, []workspace.File{{
		Kind: workspace.FileKindRegular, Path: "app.txt", SizeBytes: int64(len(rev2Content)),
		SHA256: rev2SHA, Mode: 0o644, MetadataKnown: true,
		Chunks: []workspace.Chunk{{SHA256: rev2SHA, SizeBytes: int64(len(rev2Content))}},
	}}, initialPage.EmptyDirectories)
	reqHashB := sha256.Sum256([]byte("task-b-overwrite-rev2"))
	cmdB := app.TaskWorkspacePublishCommand{
		OwnerID: taskB.OwnerID, TaskID: taskB.ID, WorkspaceID: workspaceID,
		LeaseOwner: taskB.Lease.Owner, LeaseVersion: taskB.Lease.Version,
		InputRevision: inputRev0, BaseRevision: rev1, InputManifestSHA256: initialManifestSHA,
		OperationKey: "agent:task-b-overwrite-rev2", RequestHash: reqHashB[:],
	}
	if _, err := syncService.ReserveTaskWorkspacePublish(ctx, cmdB); err != nil {
		t.Fatalf("reserve independent Task B rev 2 overwrite: %v", err)
	}
	receiptB2, err := syncService.CommitTaskWorkspacePublish(ctx, cmdB, rev2Files, initialPage.EmptyDirectories, rev2Dirs, rev2Manifest,
		func(_ context.Context, digest string) ([]byte, error) {
			if digest == rev2SHA {
				return append([]byte(nil), rev2Content...), nil
			}
			return nil, domain.NewError(domain.CodeNotFound, "missing rev2 block")
		})
	if err != nil || receiptB2.State != app.TaskWorkspacePublishSucceeded || receiptB2.PublishedRevision != rev1+1 {
		t.Fatalf("independent Task B overwrite to rev 2 failed: receipt=%+v err=%v", receiptB2, err)
	}
	rev2 := receiptB2.PublishedRevision
	syncHostBinding(rev2)

	// Step 3: Task A CANNOT deliver using rev 1 verification (neither before nor after checkpoint refresh).
	saveS03RootCheckpoint(t, fixtureA, 0, 0, nil)
	taskA = refreshPlanAttemptTask(t, fixtureA, taskA)
	tryCompleteTaskA := func(label string) error {
		stepID := mustID(t, domain.NewStepID)
		var seq int64
		if err := store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, taskA.ID).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(map[string]string{"status": "completed", "source": label})
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.CommitTaskProgress(ctx, app.TaskProgress{
			TaskID: taskA.ID, LeaseOwner: taskA.Lease.Owner, LeaseVersion: taskA.Lease.Version,
			Status: task.StatusCompleted, CurrentStep: stepID, Result: "Delivered verified app.txt.",
			Usage: taskA.Usage, PublishResultMessage: true,
			Steps: []task.Step{{
				ID: stepID, TaskID: taskA.ID, Sequence: seq, Kind: "result", Status: task.StepSucceeded,
				Title: "Complete Task", Summary: "Delivered verified result.",
			}},
			AgentCompletionFence: &app.TaskAgentCompletionFence{
				AgentSessionID: fixtureA.fence.AgentSessionID, AgentInstanceID: fixtureA.fence.AgentInstanceID,
				AgentGeneration: fixtureA.fence.AgentGeneration, AuthorizationVersion: fixtureA.fence.AuthorizationVersion,
				CheckpointThroughSequence: taskA.CheckpointThroughSequence, CheckpointDigest: taskA.CheckpointDigest,
			},
			Event: task.Event{TaskID: taskA.ID, Type: "task.result", Payload: payload},
		})
		return err
	}
	if err := tryCompleteTaskA("stale-before-refresh"); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("Task A delivery before checkpoint refresh error = %v; want workspace_conflict", err)
	}

	// Refresh Task A checkpoint to rev 2; old rev 1 verification MUST STILL block delivery!
	refreshedA, wasRefreshedA, err := store.RefreshTaskWorkspaceCheckpoint(ctx, taskA.OwnerID, taskA.ID, taskA.Lease.Owner, taskA.Lease.Version)
	if err != nil || !wasRefreshedA || refreshedA != rev2 {
		t.Fatalf("refresh Task A checkpoint to rev 2: rev=%d refreshed=%t err=%v", refreshedA, wasRefreshedA, err)
	}
	taskA = refreshPlanAttemptTask(t, fixtureA, taskA)
	if err := tryCompleteTaskA("stale-rev1-verification-after-refresh"); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("Task A delivery with stale rev 1 verification error = %v; want conflict (verification_stale)", err)
	}

	// Step 4: Task A updates plan to revision 2 to re-verify rev 2.
	// First verify stale rev 1 snapshot hash cannot settle plan revision 2, then verify rev 2 snapshot settles and unlocks delivery.
	planV2 := planV1
	planV2.Revision = 2
	taskA = commitTaskPlanForStepBinding(t, fixtureA, planV2, "cross-overwrite-plan-v2")
	runChildVerification(planV2, "child-verify-stale-snap", "call-verify-stale-snap", rev2, rev1Snapshot)
	rejectedStale, err := store.SettleTaskPlanNode(ctx, app.TaskPlanNodeSettlement{
		Task: taskA, PlanRevision: 2, PlanStepID: "verify",
		ReceiptID: "settle-verify-rev2-stale-snap", ReceiptDigest: taskPlanStepTestDigest("settle rev2 stale"),
	})
	if err != nil || rejectedStale.State != "rejected" {
		t.Fatalf("settling rev 2 with stale rev 1 snapshot = %+v, err=%v; want rejected", rejectedStale, err)
	}

	// Now re-verify against the actual overwritten rev 2 snapshot -> settles & completes cleanly!
	rev2Snapshot := taskValidationWorkspaceSnapshotDigest(t, ctx, store.pool, workspaceID, rev2)
	runChildVerification(planV2, "child-verify-rev2-fresh", "call-verify-rev2-fresh", rev2, rev2Snapshot)
	settledRev2, err := store.SettleTaskPlanNode(ctx, app.TaskPlanNodeSettlement{
		Task: taskA, PlanRevision: 2, PlanStepID: "verify",
		ReceiptID: "settle-verify-rev2-fresh", ReceiptDigest: taskPlanStepTestDigest("settle rev2 fresh"),
	})
	if err != nil || settledRev2.State != "succeeded" {
		t.Fatalf("settling rev 2 with fresh verification = %+v, err=%v; want succeeded", settledRev2, err)
	}
	if err := tryCompleteTaskA("reverified-rev2"); err != nil {
		t.Fatalf("Task A delivery after re-verifying rev 2 failed: %v", err)
	}
	finalA, err := store.GetTask(ctx, taskA.ID, taskA.OwnerID)
	if err != nil || finalA.Task.Status != task.StatusCompleted || finalA.Task.WorkspaceCheckpointRevision == nil ||
		*finalA.Task.WorkspaceCheckpointRevision != rev2 {
		t.Fatalf("final Task A = status:%s checkpoint:%v err:%v; want completed at rev %d",
			finalA.Task.Status, finalA.Task.WorkspaceCheckpointRevision, err, rev2)
	}
}

func TestPostgresTaskCandidateObservationAcceptsDelegatedChildVerificationStep(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "candidate-observation-child-step", true)
	enableTaskPlanAttemptContract(t, fixture)
	store := fixture.route.store
	var workspaceID string
	if err := store.pool.QueryRow(ctx, `SELECT workspace_id FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).Scan(&workspaceID); err != nil {
		t.Fatalf("read Host Workspace: %v", err)
	}
	workspaceValue, err := store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET applied_revision=desired_revision,
sync_state='healthy',sync_conflicts=ARRAY[]::text[] WHERE host_id=$1 AND workspace_id=$2`, fixture.host.ID, workspaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,
input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`,
		fixture.task.ID, workspaceID, fixture.task.OwnerID, workspaceValue.Revision, testCandidateObservationHash("child obs input")); err != nil {
		t.Fatal(err)
	}
	current := refreshPlanAttemptTask(t, fixture, fixture.task)
	var messageID, messageContent string
	if err := store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, current.ID).Scan(&messageID, &messageContent); err != nil {
		t.Fatal(err)
	}
	plan, requirementID := taskCandidateObservationPlan(t, current, messageID, messageContent)
	current = commitTaskPlanForStepBinding(t, fixture, plan, "child-obs-plan")

	children, err := app.NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := children.Create(ctx, app.AgentChildSessionCommand{
		Fence: fixture.fence, ParentSessionID: fixture.fence.AgentSessionID,
		SpawnKey: "child-obs-verify", PlanStepID: "verify", PlanRevision: plan.Revision,
		RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, store, current.ID, current.OwnerID, fixture.fence.AgentSessionID),
		Arguments:                     []byte(`{"objective":"run verification check"}`), Title: "Run verify check",
		AllowedTools: []string{"shell_exec"},
	})
	if err != nil {
		t.Fatalf("create delegated verification child: %v", err)
	}
	saveStep5AgentChildCheckpoint(t, ctx, checkpoints, fixture, child)

	callID := "child-obs-shell-check"
	call := fixture.call(callID, "shell_exec", fmt.Sprintf(`{"command":"go test ./...","morde_plan_step_id":"verify","morde_plan_revision":%d}`, plan.Revision))
	call.TaskFence.AgentSessionID = child.SessionID
	call.TaskFence.AgentRootSessionID = fixture.fence.AgentSessionID
	call.TaskFence.TaskRevision = *current.CurrentRevision
	admission, err := store.AdmitAgentToolCall(ctx, call, false)
	if err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit child verify tool call: status=%q err=%v", admission.Status, err)
	}
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	toolCall, op := taskPlanStepOperationFixture(t, fixture, current, callID, "shell_exec", digest[:])
	toolCall.AgentSessionID = child.SessionID
	op.WorkspaceID, op.BindingVersion = workspaceID, binding.BindingVersion
	op.InputRevision, op.WorkspaceCheckpointRevision = current.InputRevision, current.WorkspaceCheckpointRevision
	createdOp, _, err := store.CreateOperation(ctx, op, current.Lease.Owner)
	if err != nil {
		t.Fatal(err)
	}
	childStepID := commitToolCallStepForPlanBindingWithStatus(t, fixture, current, toolCall, "child-obs-check-start", task.StepRunning, "")
	if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, createdOp, plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("dispatch child verify op: %v", err)
	}
	if _, err := store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, createdOp, 0, "", task.OperationSucceeded)); err != nil {
		t.Fatalf("succeed child verify op: %v", err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current, toolCall, "child-obs-check-end", task.StepSucceeded, childStepID)
	if err := store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceResult); err != nil {
		t.Fatal(err)
	}

	installationID, tokenID := createTaskCandidateObservationInstallation(t, store, current.OwnerID, "child-obs-pc")
	obs, created, err := store.RecordCandidateObservation(ctx, app.TaskCandidateObservationCommand{
		Request: app.TaskCandidateObservationRequest{
			TaskID: current.ID, TaskRevision: *current.CurrentRevision, PlanRevision: plan.Revision,
			RequirementID: requirementID, ClientEventID: "child-obs-event-1",
			ClientBuildIdentity: "commit:0123456789abcdef0123456789abcdef01234567",
			Surface:             "morde-pc/task-outcome", InputAction: "Verify child test evidence",
			ExpectedPostcondition: "Delegated child check passed",
			ObservedResult:        app.TaskCandidateObservationPass,
			EvidenceRef:           app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceStep, ID: childStepID},
		},
		ObserverID: current.OwnerID, ClientInstallationID: installationID, SessionTokenID: tokenID,
	})
	if err != nil || !created || obs.EvidenceRef.ID != childStepID {
		t.Fatalf("RecordCandidateObservation for delegated child step = %+v created=%t err=%v", obs, created, err)
	}
}

func TestPostgresPartialOrFailedOutcomePublishesIndependentlyWhenDAGBlocked(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "partial-outcome-dag-blocked", false)
	store := fixture.route.store
	enableTaskPlanAttemptContract(t, fixture)

	plan := task.Plan{
		TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Two-stage workflow",
		Scope: "Authorized task", VerificationMethod: "Check each stage", CostEstimateState: "unknown",
		Steps: []task.PlanStep{
			{ID: "alpha", Title: "First stage", Status: task.PlanStepPending, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "beta", Title: "Blocked downstream stage", Status: task.PlanStepPending, DependsOn: []string{"alpha"}, VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
		},
	}
	current := commitTaskPlanForStepBinding(t, fixture, plan, "partial-outcome-plan")
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	current = refreshPlanAttemptTask(t, fixture, current)

	stepID := mustID(t, domain.NewStepID)
	var seq int64
	if err := store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, current.ID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"status": "failed",
		"detail": map[string]any{
			"source":             "cloud_dsh",
			"outcome_kind":       "partial",
			"failure_reason":     "downstream beta failed unrecoverably",
			"completed_step_ids": []string{"alpha"},
			"blocked_step_ids":   []string{"beta"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fence := &app.TaskAgentCompletionFence{
		AgentSessionID: fixture.fence.AgentSessionID, AgentInstanceID: fixture.fence.AgentInstanceID,
		AgentGeneration: fixture.fence.AgentGeneration, AuthorizationVersion: fixture.fence.AuthorizationVersion,
		CheckpointThroughSequence: current.CheckpointThroughSequence, CheckpointDigest: current.CheckpointDigest,
	}

	// StatusCompleted MUST be rejected because downstream beta is not settled.
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: stepID, Result: "Cannot claim completed",
		Usage: current.Usage, PublishResultMessage: true,
		Steps: []task.Step{{ID: stepID, TaskID: current.ID, Sequence: seq, Kind: "result", Status: task.StepSucceeded,
			Title: "Complete task", Summary: "Attempted completion"}},
		AgentCompletionFence: fence,
		Event:                task.Event{TaskID: current.ID, Type: "task.result", Payload: payload},
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("StatusCompleted with blocked DAG node error = %v; want conflict", err)
	}

	// StatusFailed + PublishResultMessage MUST publish the partial outcome independently via task_outcome_publication_slots!
	_, err = store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusFailed, CurrentStep: stepID,
		Result: "Step alpha succeeded, but downstream step beta failed unrecoverably.",
		Usage:  current.Usage, PublishResultMessage: true,
		Steps: []task.Step{{ID: stepID, TaskID: current.ID, Sequence: seq, Kind: "result", Status: task.StepFailed,
			Title: "Publish partial task outcome", Summary: "downstream beta failed unrecoverably"}},
		AgentCompletionFence: fence,
		Event:                task.Event{TaskID: current.ID, Type: "task.result", Payload: payload},
	})
	if err != nil {
		t.Fatalf("CommitTaskProgress(StatusFailed partial publication) error = %v", err)
	}

	after, err := store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || after.Task.Status != task.StatusFailed {
		t.Fatalf("after partial outcome: status=%s err=%v; want failed", after.Task.Status, err)
	}
	var pubKind, sourceType, publishedMessageID string
	if err := store.pool.QueryRow(ctx, `SELECT publication_kind,source_type,message_id
FROM task_outcome_publication_slots WHERE task_id=$1 AND task_revision=$2`, current.ID, *current.CurrentRevision).
		Scan(&pubKind, &sourceType, &publishedMessageID); err != nil {
		t.Fatalf("read task_outcome_publication_slots for partial outcome: %v", err)
	}
	if pubKind != "final" || sourceType != "task_result_event" || !domain.ValidMessageID(publishedMessageID) {
		t.Fatalf("publication slot = kind:%q source:%q msg:%q", pubKind, sourceType, publishedMessageID)
	}
	var outboxCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_terminal_delivery_outbox WHERE task_id=$1`, current.ID).Scan(&outboxCount); err != nil || outboxCount != 0 {
		t.Fatalf("expected no duplicate terminal delivery outbox rows when directly published, got %d err=%v", outboxCount, err)
	}
}
