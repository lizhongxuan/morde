package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/workspace"
)

// Two committed Workspace outputs must retain independent receipts and bytes
// even when the first receipt arrives after the second output was committed.
func TestTODO02CandidatePublishLateReceiptAndReconnect(t *testing.T) {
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
	service, blocks := taskWorkspacePublishTestService(t, store)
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
	secondHash := sha256.Sum256([]byte("todo02 candidate B"))
	second := first
	second.BaseRevision = firstReceipt.PublishedRevision
	second.OperationKey = "agent:todo02-candidate-b"
	second.RequestHash = secondHash[:]
	secondReceipt := publish(second, secondFiles, secondDirectories, secondManifest)
	if firstReceipt.PublishedRevision != inputRevision+1 || secondReceipt.PublishedRevision != firstReceipt.PublishedRevision+1 ||
		firstReceipt.ManifestSHA256 == secondReceipt.ManifestSHA256 {
		t.Fatalf("candidate revisions are not distinct: first=%+v second=%+v", firstReceipt, secondReceipt)
	}
	lateReceipt, err := service.CommitTaskWorkspacePublish(ctx, first, firstFiles, emptyDirectories, firstDirectories, firstManifest,
		func(context.Context, string) ([]byte, error) {
			t.Fatal("late receipt attempted another output write")
			return nil, nil
		})
	if err != nil || !reflect.DeepEqual(lateReceipt, firstReceipt) {
		t.Fatalf("late candidate A receipt: %+v err=%v", lateReceipt, err)
	}
	if _, err := service.CommitTaskWorkspacePublish(ctx, first, secondFiles, emptyDirectories, secondDirectories, secondManifest,
		func(context.Context, string) ([]byte, error) { t.Fatal("mismatched replay attempted a write"); return nil, nil }); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("candidate B manifest replayed under A key: %v; want idempotency conflict", err)
	}
	stale := first
	stale.OperationKey = "agent:todo02-stale-candidate"
	staleHash := sha256.Sum256([]byte("todo02 stale candidate"))
	stale.RequestHash = staleHash[:]
	if _, err := service.ReserveTaskWorkspacePublish(ctx, stale); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("reserve stale checkpoint: %v; want workspace conflict", err)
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
		details.Task.WorkspaceCheckpointRevision == nil || *details.Task.WorkspaceCheckpointRevision != secondReceipt.PublishedRevision {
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
	t.Logf("task=%s input=%d A=%d:%s B=%d:%s; replayed A, reopened B and independently read both contents",
		claimed.ID, inputRevision, firstReceipt.PublishedRevision, firstManifest, secondReceipt.PublishedRevision, secondManifest)
}
