package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage/workspacefs"
	"morde/server/internal/store/postgres/sqlcgen"
)

type todo02CandidateProcessInput struct {
	Database      string            `json:"database"`
	BlockRoot     string            `json:"block_root"`
	OwnerID       string            `json:"owner_id"`
	TaskID        string            `json:"task_id"`
	WorkspaceID   string            `json:"workspace_id"`
	Revision      int64             `json:"revision"`
	ManifestSHA   string            `json:"manifest_sha"`
	ExpectedFiles map[string][]byte `json:"expected_files"`
}

// Two committed Workspace outputs must retain independent receipts and bytes
// even when the first receipt arrives after the second output was committed.
func TestTODO02CandidatePublishLateReceiptAndReconnect(t *testing.T) {
	if raw := os.Getenv("MORDE_TODO02_CANDIDATE_PROCESS"); raw != "" {
		verifyTODO02CandidateInFreshProcess(t, raw)
		return
	}
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 3, 10_000, 20_000)
	workspaceValue, _, err := store.CreateAgentWorkspace(ctx, newAgentWorkspaceCandidate(t, owner.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkAgentWorkspaceDirectoryInitialized(ctx, owner.ID, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	initial, err := store.GetWorkspaceManifestPageForOwner(ctx, owner.ID, workspaceValue.ID, workspaceValue.Revision, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	inputManifest, err := workspace.ManifestTreeWithMetadataSHA256(initial.Files, initial.EmptyDirectories, initial.Directories)
	if err != nil {
		t.Fatal(err)
	}
	inputDigest, err := hex.DecodeString(inputManifest)
	if err != nil {
		t.Fatal(err)
	}
	inputRevision := workspaceValue.Revision
	submission := newTestTaskSubmission(t, owner.ID, "", "todo02-candidate-publish", "update a source file")
	submission.Task.WorkspaceID = workspaceValue.ID
	submission.Task.InputRevision = &inputRevision
	submission.Task.ContextDigest = inputDigest
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "todo02-candidate-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim candidate task: found=%t task=%s err=%v", found, claimed.ID, err)
	}
	blockRoot := filepath.Join(t.TempDir(), "blocks")
	blocks, err := workspacefs.Open(blockRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocks.Close() })
	service, err := app.NewWorkspaceSyncService(store, blocks, workspace.MaxSyncManifestBytes, syncTestOwnerQuotaBytes)
	if err != nil {
		t.Fatal(err)
	}
	firstBody := []byte("candidate A contents")
	secondBody := []byte("candidate B contents")
	stableBody := []byte("unchanged file")
	addedBody := []byte("new file in candidate B")
	firstFile := syncTestFile("src/fix.go", firstBody)
	secondFile := syncTestFile("src/fix.go", secondBody)
	stableFile := syncTestFile("src/stable.go", stableBody)
	addedFile := syncTestFile("notes/result.txt", addedBody)
	emptyDirectories := []string{"docs/empty"}
	firstFiles, firstDirectories, firstManifest := taskWorkspacePublishSnapshot(t, []workspace.File{firstFile, stableFile}, emptyDirectories)
	secondFiles, secondDirectories, secondManifest := taskWorkspacePublishSnapshot(t, []workspace.File{secondFile, stableFile, addedFile}, emptyDirectories)
	contentByDigest := map[string][]byte{firstFile.SHA256: firstBody, secondFile.SHA256: secondBody,
		stableFile.SHA256: stableBody, addedFile.SHA256: addedBody}
	firstHash := sha256.Sum256([]byte("todo02 candidate A"))
	first := app.TaskWorkspacePublishCommand{
		OwnerID: owner.ID, TaskID: claimed.ID, WorkspaceID: workspaceValue.ID,
		LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		InputRevision: inputRevision, BaseRevision: inputRevision, InputManifestSHA256: inputManifest,
		OperationKey: "agent:todo02-candidate-a", RequestHash: firstHash[:],
	}
	publish := func(command app.TaskWorkspacePublishCommand, files []workspace.File, directories []workspace.Directory, manifest string) app.TaskWorkspacePublishReceipt {
		t.Helper()
		if _, err := service.ReserveTaskWorkspacePublish(ctx, command); err != nil {
			t.Fatalf("reserve %s: %v", command.OperationKey, err)
		}
		receipt, err := service.CommitTaskWorkspacePublish(ctx, command, files, emptyDirectories, directories, manifest,
			func(_ context.Context, digest string) ([]byte, error) {
				content, found := contentByDigest[digest]
				if !found {
					t.Fatalf("unexpected block %q for %s", digest, command.OperationKey)
				}
				return append([]byte(nil), content...), nil
			})
		if err != nil || receipt.State != app.TaskWorkspacePublishSucceeded || receipt.ManifestSHA256 != manifest {
			t.Fatalf("commit %s: receipt=%+v err=%v", command.OperationKey, receipt, err)
		}
		return receipt
	}
	firstReceipt := publish(first, firstFiles, firstDirectories, firstManifest)
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	recovered, found, err := store.ClaimNextTask(ctx, "todo02-recovered-worker", time.Minute)
	if err != nil || !found || recovered.ID != claimed.ID || recovered.Lease.Version <= claimed.Lease.Version {
		t.Fatalf("reclaim task for candidate B: found=%t lease=%+v err=%v", found, recovered.Lease, err)
	}
	secondHash := sha256.Sum256([]byte("todo02 candidate B"))
	second := first
	second.BaseRevision = firstReceipt.PublishedRevision
	second.LeaseOwner = recovered.Lease.Owner
	second.LeaseVersion = recovered.Lease.Version
	second.OperationKey = "agent:todo02-candidate-b"
	second.RequestHash = secondHash[:]
	secondReceipt := publish(second, secondFiles, secondDirectories, secondManifest)
	if firstReceipt.PublishedRevision != inputRevision+1 || secondReceipt.PublishedRevision != firstReceipt.PublishedRevision+1 ||
		firstReceipt.ManifestSHA256 == secondReceipt.ManifestSHA256 {
		t.Fatalf("candidate revisions are not distinct: first=%+v second=%+v", firstReceipt, secondReceipt)
	}
	beforeReplay, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || beforeReplay.Task.WorkspaceCheckpointRevision == nil ||
		*beforeReplay.Task.WorkspaceCheckpointRevision != secondReceipt.PublishedRevision {
		t.Fatalf("task did not point to B before late receipt: %+v err=%v", beforeReplay.Task.WorkspaceCheckpointRevision, err)
	}
	lateReceipt, err := service.CommitTaskWorkspacePublish(ctx, first, firstFiles, emptyDirectories, firstDirectories, firstManifest,
		func(context.Context, string) ([]byte, error) {
			t.Fatal("late receipt attempted another output write")
			return nil, nil
		})
	if err != nil || !reflect.DeepEqual(lateReceipt, firstReceipt) {
		t.Fatalf("late candidate A receipt: %+v err=%v", lateReceipt, err)
	}
	oldResultStepID := mustID(t, domain.NewStepID)
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusCompleted, Result: "stale candidate A completion",
		CurrentStep: oldResultStepID, Usage: claimed.Usage,
		Steps: []task.Step{{ID: oldResultStepID, TaskID: claimed.ID, Sequence: 1, Kind: "result",
			Status: task.StepSucceeded, Title: "Complete candidate A"}},
		PublishResultMessage: true,
		Event:                task.Event{Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("old lease completed candidate A after B: %v; want stale lease rejection", err)
	}
	var staleEvents, staleSteps int
	if err := store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='task.result'),
(SELECT count(*) FROM task_steps WHERE task_id=$1 AND id=$2)`, claimed.ID, oldResultStepID).Scan(&staleEvents, &staleSteps); err != nil || staleEvents != 0 || staleSteps != 0 {
		t.Fatalf("old completion left result events=%d steps=%d err=%v", staleEvents, staleSteps, err)
	}
	if _, err := service.CommitTaskWorkspacePublish(ctx, first, secondFiles, emptyDirectories, secondDirectories, secondManifest,
		func(context.Context, string) ([]byte, error) {
			t.Fatal("mismatched replay attempted a write")
			return nil, nil
		}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("candidate B manifest replayed under A key: %v; want idempotency conflict", err)
	}
	stale := first
	stale.LeaseOwner = recovered.Lease.Owner
	stale.LeaseVersion = recovered.Lease.Version
	stale.OperationKey = "agent:todo02-stale-candidate"
	staleHash := sha256.Sum256([]byte("todo02 stale candidate"))
	stale.RequestHash = staleHash[:]
	if _, err := service.ReserveTaskWorkspacePublish(ctx, stale); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("reserve stale checkpoint: %v; want workspace conflict", err)
	}
	afterReplay, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || afterReplay.Task.WorkspaceCheckpointRevision == nil ||
		*afterReplay.Task.WorkspaceCheckpointRevision != secondReceipt.PublishedRevision ||
		afterReplay.Task.Status != task.StatusRunning || afterReplay.Task.Result != "" ||
		afterReplay.Task.Lease.Owner != recovered.Lease.Owner || afterReplay.Task.Lease.Version != recovered.Lease.Version {
		t.Fatalf("late receipt moved task away from B: %+v err=%v", afterReplay.Task.WorkspaceCheckpointRevision, err)
	}
	if afterReplay.Task.CurrentRevision == nil {
		t.Fatal("candidate Task revision is unavailable")
	}
	legacyCandidate := taskCompletionWorkspaceCandidate{
		TaskRevision: *afterReplay.Task.CurrentRevision, AgentGeneration: afterReplay.Task.AgentGeneration,
		WorkspaceID: workspaceValue.ID, InputRevision: inputRevision, InputManifestSHA256: inputManifest,
		BaseRevision: secondReceipt.BaseRevision, WorkspaceRevision: secondReceipt.PublishedRevision,
		ManifestSHA256: secondReceipt.ManifestSHA256,
	}
	verifyHostless := func() error {
		return store.WithTx(ctx, func(tx pgx.Tx) error {
			current := sqlcgen.Task{ID: claimed.ID}
			if err := tx.QueryRow(ctx, `SELECT owner_id,agent_generation,workspace_id,input_revision,workspace_checkpoint_revision,host_id
FROM tasks WHERE id=$1 FOR UPDATE`, claimed.ID).Scan(&current.OwnerID, &current.AgentGeneration, &current.WorkspaceID,
				&current.InputRevision, &current.WorkspaceCheckpointRevision, &current.HostID); err != nil {
				return err
			}
			var workspaceID string
			if err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR SHARE`, workspaceValue.ID).Scan(&workspaceID); err != nil {
				return err
			}
			return verifyTaskCompletionWorkspaceCandidate(ctx, tx, current, legacyCandidate.TaskRevision, "s1234567", legacyCandidate)
		})
	}
	if err := verifyHostless(); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("Hostless receipt without Task revision marked fixed: %v; want workspace conflict", err)
	}
	approved := bindTaskWorkspacePublishApproval(t, ctx, store, second)
	if _, err := store.pool.Exec(ctx, `UPDATE task_workspace_publish_receipts SET task_revision=$3,call_id=$4,tool_name=$5,
approval_id=$6,approval_version=$7,approval_request_hash=$8 WHERE task_id=$1 AND operation_key=$2`, claimed.ID,
		second.OperationKey, approved.TaskRevision, approved.CallID, approved.ToolName, approved.ApprovalID,
		approved.ApprovalVersion, approved.ApprovalRequestHash); err != nil {
		t.Fatal(err)
	}
	if err := verifyHostless(); err != nil {
		t.Fatalf("Hostless receipt bound to current approved Task revision was rejected: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_workspace_publish_receipts SET task_revision=NULL,call_id=NULL,tool_name=NULL,
approval_id=NULL,approval_version=NULL,approval_request_hash=NULL WHERE task_id=$1 AND operation_key=$2`, claimed.ID, second.OperationKey); err != nil {
		t.Fatal(err)
	}

	config := pool.Config().Copy()
	pool.Close()
	reopenedPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopenedPool.Close)
	reopenedStore := New(reopenedPool)
	reopenedService, err := app.NewWorkspaceSyncService(reopenedStore, blocks, workspace.MaxSyncManifestBytes, syncTestOwnerQuotaBytes)
	if err != nil {
		t.Fatal(err)
	}
	details, err := reopenedStore.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || details.Task.InputRevision == nil || *details.Task.InputRevision != inputRevision ||
		details.Task.WorkspaceCheckpointRevision == nil || *details.Task.WorkspaceCheckpointRevision != secondReceipt.PublishedRevision ||
		details.Task.Status != task.StatusRunning || details.Task.Result != "" {
		t.Fatalf("reopened task does not point to B: input=%v checkpoint=%v err=%v", details.Task.InputRevision, details.Task.WorkspaceCheckpointRevision, err)
	}
	principal := identity.Principal{UserID: owner.ID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: testSessionTokenID(owner.ID)}
	for _, candidate := range []struct {
		command app.TaskWorkspacePublishCommand
		receipt app.TaskWorkspacePublishReceipt
		bodies  map[string][]byte
	}{
		{command: first, receipt: firstReceipt, bodies: map[string][]byte{"src/fix.go": firstBody, "src/stable.go": stableBody}},
		{command: second, receipt: secondReceipt, bodies: map[string][]byte{"src/fix.go": secondBody, "src/stable.go": stableBody, "notes/result.txt": addedBody}},
	} {
		receipt, err := reopenedService.GetTaskWorkspacePublishReceipt(ctx, candidate.command)
		if err != nil || !reflect.DeepEqual(receipt, candidate.receipt) {
			t.Fatalf("reopened receipt %s: %+v err=%v", candidate.command.OperationKey, receipt, err)
		}
		page, err := reopenedService.GetManifest(ctx, principal, workspaceValue.ID, receipt.PublishedRevision, "", "", 100)
		if err != nil || len(page.Files) != len(candidate.bodies) || !reflect.DeepEqual(page.EmptyDirectories, emptyDirectories) {
			t.Fatalf("reopen candidate %s manifest: %+v err=%v", candidate.command.OperationKey, page, err)
		}
		manifest, err := workspace.ManifestTreeWithMetadataSHA256(page.Files, page.EmptyDirectories, page.Directories)
		if err != nil || manifest != receipt.ManifestSHA256 {
			t.Fatalf("reopened candidate %s manifest digest: %q err=%v", candidate.command.OperationKey, manifest, err)
		}
		for _, file := range page.Files {
			body, found := candidate.bodies[file.Path]
			if !found {
				t.Fatalf("candidate %s contains unexpected path %q", candidate.command.OperationKey, file.Path)
			}
			reader, err := blocks.Open(workspaceValue.ID, file.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			content, readErr := io.ReadAll(reader)
			closeErr := reader.Close()
			if readErr != nil || closeErr != nil || !bytes.Equal(content, body) {
				t.Fatalf("reopened candidate %s content %q mismatch: read=%v close=%v", candidate.command.OperationKey, file.Path, readErr, closeErr)
			}
		}
	}
	if _, err := reopenedService.GetManifest(ctx, principal, workspaceValue.ID, secondReceipt.PublishedRevision+1, "", "", 100); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("missing future revision: %v; want workspace conflict", err)
	}
	if err := blocks.Close(); err != nil {
		t.Fatal(err)
	}
	processInput, err := json.Marshal(todo02CandidateProcessInput{
		Database: reopenedPool.Config().ConnConfig.Database, BlockRoot: blockRoot, OwnerID: owner.ID, TaskID: claimed.ID,
		WorkspaceID: workspaceValue.ID, Revision: secondReceipt.PublishedRevision, ManifestSHA: secondReceipt.ManifestSHA256,
		ExpectedFiles: map[string][]byte{"src/fix.go": secondBody, "src/stable.go": stableBody, "notes/result.txt": addedBody},
	})
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	child := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestTODO02CandidatePublishLateReceiptAndReconnect$", "-test.v")
	child.Env = append(os.Environ(), "MORDE_TODO02_CANDIDATE_PROCESS="+string(processInput))
	output, err := child.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "fresh process restored candidate B") {
		t.Fatalf("independent process did not restore candidate B: %s err=%v", output, err)
	}
	t.Log("independent process opened PostgreSQL and block storage and restored candidate B")
	t.Logf("task=%s input=%d A=%d:%s lease=%d B=%d:%s lease=%d; rejected A completion, reopened B and read both contents",
		claimed.ID, inputRevision, firstReceipt.PublishedRevision, firstManifest, claimed.Lease.Version,
		secondReceipt.PublishedRevision, secondManifest, recovered.Lease.Version)
}

func verifyTODO02CandidateInFreshProcess(t *testing.T, raw string) {
	t.Helper()
	var input todo02CandidateProcessInput
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(os.Getenv("CH_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Database = input.Database
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	blocks, err := workspacefs.Open(input.BlockRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocks.Close() }()
	store := New(pool)
	service, err := app.NewWorkspaceSyncService(store, blocks, workspace.MaxSyncManifestBytes, syncTestOwnerQuotaBytes)
	if err != nil {
		t.Fatal(err)
	}
	details, err := store.GetTask(ctx, input.TaskID, input.OwnerID)
	if err != nil || details.Task.WorkspaceID != input.WorkspaceID || details.Task.WorkspaceCheckpointRevision == nil ||
		*details.Task.WorkspaceCheckpointRevision != input.Revision {
		t.Fatalf("fresh process Task candidate mismatch: %v", err)
	}
	principal := identity.Principal{UserID: input.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: testSessionTokenID(input.OwnerID)}
	page, err := service.GetManifest(ctx, principal, input.WorkspaceID, input.Revision, "", "", 100)
	if err != nil || page.NextCursor != nil || len(page.Files) != len(input.ExpectedFiles) {
		t.Fatalf("fresh process candidate manifest mismatch: %v", err)
	}
	manifest, err := workspace.ManifestTreeWithMetadataSHA256(page.Files, page.EmptyDirectories, page.Directories)
	if err != nil || manifest != input.ManifestSHA {
		t.Fatalf("fresh process candidate manifest digest mismatch: %v", err)
	}
	for _, file := range page.Files {
		expected, found := input.ExpectedFiles[file.Path]
		if !found {
			t.Fatalf("fresh process candidate path is unexpected: %q", file.Path)
		}
		reader, err := blocks.Open(input.WorkspaceID, file.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		content, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil || !bytes.Equal(content, expected) {
			t.Fatalf("fresh process candidate content mismatch for %q: %v %v", file.Path, readErr, closeErr)
		}
	}
	t.Log("fresh process restored candidate B")
}

func TestTODO02CompletionCandidateRecheckedInTransaction(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	hostValue, workspaceValue, binding, claimed, command := newTaskWorkspacePublishTask(t, ctx, store, "todo02-completion-candidate")
	secret := bytes.Repeat([]byte{0x41}, 32)
	authenticator, err := app.NewAgentStopAuthenticator("todo02-supervisor", secret)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	lease, replayed, err := instances.Start(ctx, app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		AgentInstanceID: "todo02-agent", AgentSessionID: "todo02-session", SupervisorID: "todo02-supervisor",
		LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version, AuthorizationVersion: claimed.Authorization.Version,
		EngineVersion: "0.2.0-rc.2", ProfileVersion: "v1",
	}, SupervisorNonce: bytes.Repeat([]byte{0x42}, 32), LeaseDuration: app.MaxAgentLease})
	if err != nil || replayed {
		t.Fatalf("start candidate Agent: replayed=%t err=%v", replayed, err)
	}
	saveS03RootCheckpoint(t, s03AgentTaskFixture{route: routeActionsTestFixture{store: store}, task: claimed, fence: lease.Fence}, 0, 0, nil)
	var checkpointSequence int64
	var checkpointDigest []byte
	if err := store.pool.QueryRow(ctx, `SELECT checkpoint_through_seq,checkpoint_digest FROM tasks WHERE id=$1`, claimed.ID).
		Scan(&checkpointSequence, &checkpointDigest); err != nil {
		t.Fatal(err)
	}
	completionFence := &app.TaskAgentCompletionFence{
		AgentSessionID: lease.Fence.AgentSessionID, AgentInstanceID: lease.Fence.AgentInstanceID,
		AgentGeneration: lease.Fence.AgentGeneration, AuthorizationVersion: lease.Fence.AuthorizationVersion,
		CheckpointThroughSequence: checkpointSequence, CheckpointDigest: checkpointDigest,
	}
	firstStepID, stepID := mustID(t, domain.NewStepID), mustID(t, domain.NewStepID)
	command.OperationKey = "task-workspace-publish:" + firstStepID + ":" + workspaceValue.ID
	service, _ := taskWorkspacePublishTestService(t, store)
	publish := func(cmd app.TaskWorkspacePublishCommand, content []byte) app.TaskWorkspacePublishReceipt {
		t.Helper()
		file := syncTestFile("src/fix.go", content)
		files, directories, manifest := taskWorkspacePublishSnapshot(t, []workspace.File{file}, nil)
		if _, err := service.ReserveTaskWorkspacePublish(ctx, cmd); err != nil {
			t.Fatalf("reserve %s: %v", cmd.OperationKey, err)
		}
		receipt, err := service.CommitTaskWorkspacePublish(ctx, cmd, files, nil, directories, manifest,
			func(_ context.Context, digest string) ([]byte, error) {
				if digest != file.SHA256 {
					t.Fatal("unexpected candidate content block")
				}
				return content, nil
			})
		if err != nil || receipt.State != app.TaskWorkspacePublishSucceeded {
			t.Fatalf("publish %s: %+v err=%v", cmd.OperationKey, receipt, err)
		}
		if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET applied_revision=$3
WHERE host_id=$1 AND workspace_id=$2 AND desired_revision=$3`, hostValue.ID, workspaceValue.ID, receipt.PublishedRevision); err != nil {
			t.Fatalf("simulate Host applying published revision: %v", err)
		}
		return receipt
	}
	first := publish(command, []byte("candidate A"))
	secondCommand := command
	secondCommand.BaseRevision = first.PublishedRevision
	secondCommand.OperationKey = "task-workspace-publish:" + stepID + ":" + workspaceValue.ID
	secondCommand.RequestHash = hashBytes("todo02-completion-b")
	second := publish(secondCommand, []byte("candidate B"))
	if _, err := store.pool.Exec(ctx, `INSERT INTO host_runtime_heartbeats(host_id,runtime_generation,last_seen_at)
VALUES ($1,$2,clock_timestamp()) ON CONFLICT (host_id) DO UPDATE SET runtime_generation=EXCLUDED.runtime_generation,last_seen_at=EXCLUDED.last_seen_at`,
		hostValue.ID, hostValue.RuntimeGeneration); err != nil {
		t.Fatal(err)
	}
	if binding.BindingVersion != command.BindingVersion || claimed.CurrentRevision == nil || claimed.InputRevision == nil {
		t.Fatal("candidate fixture lacks the original Task or Workspace identity")
	}
	candidate := func(receipt app.TaskWorkspacePublishReceipt) map[string]any {
		return map[string]any{
			"task_revision": *claimed.CurrentRevision, "agent_generation": lease.Fence.AgentGeneration,
			"workspace_id": workspaceValue.ID, "input_revision": *claimed.InputRevision,
			"input_manifest_sha256": hex.EncodeToString(claimed.ContextDigest), "base_revision": receipt.BaseRevision,
			"workspace_revision": receipt.PublishedRevision, "manifest_sha256": receipt.ManifestSHA256,
		}
	}
	completionStepID := stepID
	var stepSequence int64
	if err := store.pool.QueryRow(ctx, `SELECT COALESCE(max(sequence),0)+1 FROM task_steps WHERE task_id=$1`, claimed.ID).Scan(&stepSequence); err != nil {
		t.Fatal(err)
	}
	complete := func(detail map[string]any, fences ...*app.TaskAgentCompletionFence) (task.Event, error) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"status": "completed", "detail": detail})
		if err != nil {
			t.Fatal(err)
		}
		fence := completionFence
		if len(fences) > 0 {
			fence = fences[0]
		}
		return store.CommitTaskProgress(ctx, app.TaskProgress{
			TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
			Status: task.StatusCompleted, Result: "candidate result", CurrentStep: completionStepID, Usage: claimed.Usage,
			Steps: []task.Step{{ID: completionStepID, TaskID: claimed.ID, Sequence: stepSequence, Kind: "result", Status: task.StepSucceeded,
				Title: "Complete candidate"}},
			AgentCompletionFence: fence,
			Event:                task.Event{Type: "task.result", Payload: payload},
		})
	}
	if _, err := complete(map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": candidate(first)}); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("late A candidate accepted after B: %v; want workspace conflict", err)
	}
	if _, err := complete(map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": candidate(second)}, nil); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("fixed candidate without Agent completion fence: %v; want invalid argument", err)
	}
	completionStepID = firstStepID
	if _, err := complete(map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": candidate(second)}); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("candidate B with different Host publish step: %v; want workspace conflict", err)
	}
	completionStepID = stepID
	if _, err := store.pool.Exec(ctx, `UPDATE task_workspace_publish_receipts SET task_revision=$3 WHERE task_id=$1 AND operation_key=$2`,
		claimed.ID, secondCommand.OperationKey, *claimed.CurrentRevision+1); err != nil {
		t.Fatal(err)
	}
	if _, err := complete(map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": candidate(second)}); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("candidate B with receipt from another Task revision: %v; want workspace conflict", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_workspace_publish_receipts SET task_revision=NULL WHERE task_id=$1 AND operation_key=$2`,
		claimed.ID, secondCommand.OperationKey); err != nil {
		t.Fatal(err)
	}
	invalid := []struct {
		name   string
		detail map[string]any
	}{
		{name: "missing candidate", detail: map[string]any{"workspace_candidate_state": "fixed"}},
		{name: "missing field", detail: map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": map[string]any{"workspace_id": workspaceValue.ID}}},
		{name: "unfixed with candidate", detail: map[string]any{"workspace_candidate_state": "unfixed", "workspace_candidate": candidate(second)}},
	}
	badDigest := candidate(second)
	badDigest["manifest_sha256"] = hex.EncodeToString(hashBytes("different manifest"))
	invalid = append(invalid, struct {
		name   string
		detail map[string]any
	}{name: "different manifest", detail: map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": badDigest}})
	missingReceipt := candidate(second)
	missingReceipt["base_revision"] = command.BaseRevision
	invalid = append(invalid, struct {
		name   string
		detail map[string]any
	}{name: "no matching receipt", detail: map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": missingReceipt}})
	badRevision := candidate(second)
	badRevision["task_revision"] = *claimed.CurrentRevision + 1
	invalid = append(invalid, struct {
		name   string
		detail map[string]any
	}{name: "different Task revision", detail: map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": badRevision}})
	badGeneration := candidate(second)
	badGeneration["agent_generation"] = lease.Fence.AgentGeneration + 1
	invalid = append(invalid, struct {
		name   string
		detail map[string]any
	}{name: "different Agent generation", detail: map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": badGeneration}})
	badInput := candidate(second)
	badInput["input_manifest_sha256"] = hex.EncodeToString(hashBytes("different input"))
	invalid = append(invalid, struct {
		name   string
		detail map[string]any
	}{name: "different input digest", detail: map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": badInput}})
	for _, item := range invalid {
		t.Run(item.name, func(t *testing.T) {
			if _, err := complete(item.detail); err == nil {
				t.Fatal("invalid candidate completion succeeded")
			}
		})
	}
	var events int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='task.result'`, claimed.ID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("rejected candidates wrote %d result events: %v", events, err)
	}
	event, err := complete(map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": candidate(second)})
	if err != nil || event.Type != "task.result" {
		t.Fatalf("current candidate B could not complete: event=%+v err=%v", event, err)
	}
	details, err := store.GetTask(ctx, claimed.ID, claimed.OwnerID)
	if err != nil || details.Task.Status != task.StatusCompleted || details.Task.WorkspaceCheckpointRevision == nil ||
		*details.Task.WorkspaceCheckpointRevision != second.PublishedRevision {
		t.Fatalf("completed Task did not retain candidate B: %+v err=%v", details.Task, err)
	}
}

func TestTODO02LegacyCompletionWithoutCandidate(t *testing.T) {
	for _, payload := range []string{
		`{"status":"completed","detail":{"source":"cloud_dsh"}}`,
		`{"status":"completed","detail":{"workspace_candidate_state":"unfixed"}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			store, _ := newTemporaryStore(t)
			ctx := context.Background()
			owner := createPreRetirementTestUser(t, store, 3, 10_000, 20_000)
			submission := newTestTaskSubmission(t, owner.ID, "", "todo02-legacy-completion", "reply to a question")
			created, err := store.SubmitTask(ctx, submission)
			if err != nil {
				t.Fatal(err)
			}
			claimed, found, err := store.ClaimNextTask(ctx, "todo02-legacy-worker", time.Minute)
			if err != nil || !found || claimed.ID != created.Task.ID {
				t.Fatalf("claim legacy Task: found=%t err=%v", found, err)
			}
			stepID := mustID(t, domain.NewStepID)
			event, err := store.CommitTaskProgress(ctx, app.TaskProgress{
				TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
				Status: task.StatusCompleted, Result: "completed", CurrentStep: stepID, Usage: claimed.Usage,
				Steps: []task.Step{{ID: stepID, TaskID: claimed.ID, Sequence: 1, Kind: "result", Status: task.StepSucceeded,
					Title: "Complete legacy Task"}},
				Event: task.Event{Type: "task.result", Payload: []byte(payload)},
			})
			if err != nil || event.Type != "task.result" {
				t.Fatalf("complete legacy Task: event=%+v err=%v", event, err)
			}
		})
	}
}

func TestTODO02HostlessWorkspaceDeletionCompletes(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 3, 10_000, 20_000)
	workspaceValue, _, err := store.CreateAgentWorkspace(ctx, newAgentWorkspaceCandidate(t, owner.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkAgentWorkspaceDirectoryInitialized(ctx, owner.ID, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	initial, err := store.GetWorkspaceManifestPageForOwner(ctx, owner.ID, workspaceValue.ID, workspaceValue.Revision, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	inputManifest, err := workspace.ManifestTreeWithMetadataSHA256(initial.Files, initial.EmptyDirectories, initial.Directories)
	if err != nil {
		t.Fatal(err)
	}
	inputDigest, err := hex.DecodeString(inputManifest)
	if err != nil {
		t.Fatal(err)
	}
	inputRevision := workspaceValue.Revision
	submission := newTestTaskSubmission(t, owner.ID, "", "todo02-hostless-deletion", "delete the old file")
	submission.Task.WorkspaceID, submission.Task.InputRevision, submission.Task.ContextDigest = workspaceValue.ID, &inputRevision, inputDigest
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "todo02-hostless-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim Hostless Task: found=%t err=%v", found, err)
	}
	authenticator, err := app.NewAgentStopAuthenticator("todo02-hostless-supervisor", bytes.Repeat([]byte{0x51}, 32))
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: claimed.ID, OwnerID: owner.ID, InitiatorID: claimed.InitiatorID, AgentInstanceID: "todo02-hostless-agent",
		AgentSessionID: "todo02-hostless-session", SupervisorID: "todo02-hostless-supervisor", LeaseOwner: claimed.Lease.Owner,
		LeaseVersion: claimed.Lease.Version, AuthorizationVersion: claimed.Authorization.Version,
		EngineVersion: "0.2.0-rc.2", ProfileVersion: "v1",
	}, SupervisorNonce: bytes.Repeat([]byte{0x52}, 32), LeaseDuration: app.MaxAgentLease})
	if err != nil {
		t.Fatal(err)
	}
	saveS03RootCheckpoint(t, s03AgentTaskFixture{route: routeActionsTestFixture{store: store}, task: claimed, fence: lease.Fence}, 0, 0, nil)
	var checkpointSequence, stepSequence int64
	var checkpointDigest []byte
	if err := store.pool.QueryRow(ctx, `SELECT checkpoint_through_seq,checkpoint_digest,
(SELECT COALESCE(max(sequence),0)+1 FROM task_steps WHERE task_id=$1) FROM tasks WHERE id=$1`, claimed.ID).
		Scan(&checkpointSequence, &checkpointDigest, &stepSequence); err != nil {
		t.Fatal(err)
	}
	service, _ := taskWorkspacePublishTestService(t, store)
	content := []byte("old file")
	file := syncTestFile("old.txt", content)
	files, directories, firstManifest := taskWorkspacePublishSnapshot(t, []workspace.File{file}, nil)
	first := app.TaskWorkspacePublishCommand{OwnerID: owner.ID, TaskID: claimed.ID, WorkspaceID: workspaceValue.ID,
		LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version, InputRevision: inputRevision,
		BaseRevision: inputRevision, InputManifestSHA256: inputManifest, OperationKey: "agent:todo02-delete-seed",
		RequestHash: hashBytes("todo02-delete-seed")}
	if _, err := service.ReserveTaskWorkspacePublish(ctx, first); err != nil {
		t.Fatal(err)
	}
	firstReceipt, err := service.CommitTaskWorkspacePublish(ctx, first, files, nil, directories, firstManifest,
		func(_ context.Context, digest string) ([]byte, error) {
			if digest != file.SHA256 {
				t.Fatal("unexpected seed block")
			}
			return content, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	deletion := bindTaskWorkspacePublishApprovalForTool(t, ctx, store, first, app.CloudDSHWorkspaceWriteToolName)
	deletion.BaseRevision = firstReceipt.PublishedRevision
	deletion.OperationKey = app.AgentOperationKey(deletion.CallID)
	deletion.RequestHash = hashBytes("todo02-delete-approved")
	deletedFiles, deletedDirectories, deletedManifest := taskWorkspacePublishSnapshot(t, []workspace.File{}, nil)
	if _, err := service.ReserveTaskWorkspacePublish(ctx, deletion); err != nil {
		t.Fatal(err)
	}
	deleted, err := service.CommitTaskWorkspacePublish(ctx, deletion, deletedFiles, nil, deletedDirectories, deletedManifest,
		func(context.Context, string) ([]byte, error) {
			t.Fatal("empty snapshot requested a block")
			return nil, nil
		})
	if err != nil || deleted.State != app.TaskWorkspacePublishSucceeded || deleted.PublishedRevision != firstReceipt.PublishedRevision+1 {
		t.Fatalf("commit deletion snapshot: %+v err=%v", deleted, err)
	}
	page, err := store.GetWorkspaceManifestPageForOwner(ctx, owner.ID, workspaceValue.ID, deleted.PublishedRevision, "", "", 100)
	if err != nil || len(page.Files) != 0 {
		t.Fatalf("deleted file remains in published manifest: %+v err=%v", page, err)
	}
	if claimed.CurrentRevision == nil {
		t.Fatal("Task revision is missing")
	}
	payload, err := json.Marshal(map[string]any{"status": "completed", "detail": map[string]any{
		"workspace_candidate_state": "fixed", "workspace_candidate": map[string]any{
			"task_revision": *claimed.CurrentRevision, "agent_generation": lease.Fence.AgentGeneration,
			"workspace_id": workspaceValue.ID, "input_revision": inputRevision, "input_manifest_sha256": inputManifest,
			"base_revision": deleted.BaseRevision, "workspace_revision": deleted.PublishedRevision, "manifest_sha256": deleted.ManifestSHA256,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	stepID := mustID(t, domain.NewStepID)
	progress := app.TaskProgress{TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusCompleted, Result: "The requested file was deleted.", CurrentStep: stepID, Usage: claimed.Usage,
		Steps: []task.Step{{ID: stepID, TaskID: claimed.ID, Sequence: stepSequence, Kind: "result", Status: task.StepSucceeded,
			Title: "Complete deletion"}},
		AgentCompletionFence: &app.TaskAgentCompletionFence{AgentSessionID: lease.Fence.AgentSessionID,
			AgentInstanceID: lease.Fence.AgentInstanceID, AgentGeneration: lease.Fence.AgentGeneration,
			AuthorizationVersion: lease.Fence.AuthorizationVersion, CheckpointThroughSequence: checkpointSequence, CheckpointDigest: checkpointDigest},
		Event: task.Event{Type: "task.result", Payload: payload}}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1`, claimed.ID, firstReceipt.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, progress); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("complete Hostless Task with stale Workspace checkpoint: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2,context_digest=NULL WHERE id=$1`, claimed.ID, deleted.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, progress); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("complete Hostless Task without bound input digest: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET context_digest=$2 WHERE id=$1`, claimed.ID, inputDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspaces SET state='deleting' WHERE id=$1`, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, progress); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("complete Hostless Task with unavailable Workspace: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE workspaces SET state='ready' WHERE id=$1`, workspaceValue.ID); err != nil {
		t.Fatal(err)
	}
	otherOwner := createPreRetirementTestUser(t, store, 3, 10_000, 20_000)
	otherWorkspace := createTestWorkspace(t, ctx, store, otherOwner.ID, "todo02-foreign-workspace")
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,workspace_checkpoint_revision=0 WHERE id=$1`,
		claimed.ID, otherWorkspace.ID, otherOwner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, progress); domain.CodeOf(err) != domain.CodeWorkspaceBusy {
		t.Fatalf("complete Hostless Task against another owner's Workspace: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2,workspace_owner_id=$3,workspace_checkpoint_revision=$4 WHERE id=$1`,
		claimed.ID, workspaceValue.ID, owner.ID, deleted.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetTask(ctx, claimed.ID, otherOwner.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("another owner read Hostless Task: %v", err)
	}
	var resultEvents int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='task.result'`, claimed.ID).Scan(&resultEvents); err != nil || resultEvents != 0 {
		t.Fatalf("rejected Hostless completions left %d result events: %v", resultEvents, err)
	}
	event, err := store.CommitTaskProgress(ctx, progress)
	if err != nil || event.Type != "task.result" {
		t.Fatalf("complete personal Hostless deletion after durable publish: event=%+v err=%v", event, err)
	}
	details, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || details.Task.Status != task.StatusCompleted || details.Task.WorkspaceCheckpointRevision == nil ||
		*details.Task.WorkspaceCheckpointRevision != deleted.PublishedRevision {
		t.Fatalf("completed Hostless deletion lost its published revision: %+v err=%v", details.Task, err)
	}
}
