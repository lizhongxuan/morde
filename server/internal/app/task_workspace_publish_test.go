package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/workspace"
)

func taskWorkspacePublishFixture(t *testing.T, store WorkspaceSyncStore, blocks WorkspaceBlockStore) (*WorkspaceSyncService, TaskWorkspacePublishCommand, workspace.File, []byte) {
	t.Helper()
	service, err := NewWorkspaceSyncService(store, blocks, workspace.MaxSyncManifestBytes, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("published output")
	digest := sha256.Sum256(data)
	hexDigest := hex.EncodeToString(digest[:])
	file := workspace.File{
		Path: "reports/result.txt", SizeBytes: int64(len(data)), SHA256: hexDigest, Mode: 0o644,
		Chunks: []workspace.Chunk{{SHA256: hexDigest, SizeBytes: int64(len(data))}},
	}
	command := TaskWorkspacePublishCommand{
		OwnerID: "u1234567", TaskID: "q1234567", WorkspaceID: "w1234567", HostID: "h1234567",
		LeaseOwner: "worker-1", LeaseVersion: 1, BindingVersion: 1, InputRevision: 0, BaseRevision: 0,
		HostFence: AgentHostFence{RuntimeGeneration: 1, RuntimeInstanceID: "runtime-1", AIAllowed: true},
		ViewID:    "v" + strings.Repeat("a", 64), InputManifestSHA256: strings.Repeat("b", 64),
		OperationKey: "task-workspace-publish:s1234567:w1234567", RequestHash: make([]byte, 32),
	}
	return service, command, file, data
}

func TestValidateTaskWorkspacePublishCommandKeepsHostlessAndHostBoundFencesSeparate(t *testing.T) {
	_, hostBound, _, _ := taskWorkspacePublishFixture(t, newSyncServiceStore(), newSyncBlockMemory())
	if err := ValidateTaskWorkspacePublishCommand(hostBound); err != nil {
		t.Fatalf("host-bound publish command was rejected: %v", err)
	}
	directHostBound := hostBound
	directHostBound.DirectDirectorySource = true
	if err := ValidateTaskWorkspacePublishCommand(directHostBound); err != nil {
		t.Fatalf("direct Host-bound publish command was rejected: %v", err)
	}
	hostless := hostBound
	hostless.HostID, hostless.BindingVersion, hostless.HostFence, hostless.ViewID = "", 0, AgentHostFence{}, ""
	if err := ValidateTaskWorkspacePublishCommand(hostless); err != nil {
		t.Fatalf("Hostless publish command was rejected: %v", err)
	}
	for _, mutate := range []func(*TaskWorkspacePublishCommand){
		func(value *TaskWorkspacePublishCommand) { value.BindingVersion = 1 },
		func(value *TaskWorkspacePublishCommand) { value.HostFence.RuntimeGeneration = 1 },
		func(value *TaskWorkspacePublishCommand) { value.ViewID = "v" + strings.Repeat("a", 64) },
	} {
		invalid := hostless
		mutate(&invalid)
		if err := ValidateTaskWorkspacePublishCommand(invalid); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Errorf("Hostless command with Host-only fields error = %v; want invalid argument", err)
		}
	}
	invalidHostBound := hostBound
	invalidHostBound.BindingVersion, invalidHostBound.HostFence, invalidHostBound.ViewID = 0, AgentHostFence{}, ""
	if err := ValidateTaskWorkspacePublishCommand(invalidHostBound); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("host-bound command without its fence error = %v; want invalid argument", err)
	}
}

func TestTaskWorkspacePublishPersistsOutputAndReplaysReceipt(t *testing.T) {
	store := newSyncServiceStore()
	blocks := newSyncBlockMemory()
	service, command, file, data := taskWorkspacePublishFixture(t, store, blocks)
	if _, err := service.ReserveTaskWorkspacePublish(context.Background(), command); err != nil {
		t.Fatalf("ReserveTaskWorkspacePublish() error = %v", err)
	}
	manifestSHA, err := workspace.ManifestSHA256([]workspace.File{file})
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	receipt, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, nil, manifestSHA, func(_ context.Context, digest string) ([]byte, error) {
		reads++
		if digest != file.SHA256 {
			t.Fatalf("block digest = %q; want %q", digest, file.SHA256)
		}
		return append([]byte(nil), data...), nil
	})
	if err != nil || receipt.State != TaskWorkspacePublishSucceeded || receipt.PublishedRevision != 1 || reads != 1 {
		t.Fatalf("CommitTaskWorkspacePublish() = %#v, reads=%d, err=%v", receipt, reads, err)
	}
	if store.workspace.Revision != 1 || len(store.snapshots[1]) != 1 || store.snapshots[1][0].SHA256 != file.SHA256 {
		t.Fatalf("committed Workspace = %#v, snapshot = %#v", store.workspace, store.snapshots[1])
	}
	proof, err := service.VerifyCommittedArtifact(context.Background(), TaskArtifactProof{
		OwnerID: command.OwnerID, WorkspaceID: command.WorkspaceID, Revision: receipt.PublishedRevision,
		Path: file.Path, SizeBytes: file.SizeBytes, SHA256: file.SHA256,
	})
	if err != nil || proof.Revision != receipt.PublishedRevision {
		t.Fatalf("VerifyCommittedArtifact() = %#v, %v", proof, err)
	}
	replayed, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, nil, manifestSHA, func(context.Context, string) ([]byte, error) {
		t.Fatal("idempotent publish replay fetched Runtime block bytes")
		return nil, nil
	})
	if err != nil || !reflect.DeepEqual(replayed, receipt) || reads != 1 {
		t.Fatalf("idempotent CommitTaskWorkspacePublish() = %#v, reads=%d, err=%v", replayed, reads, err)
	}
}

// taskWorkspacePublishRaceStore models a competing worker settling the
// operation between the application's initial receipt lookup and commit.
type taskWorkspacePublishRaceStore struct {
	*syncServiceStore
	race       bool
	commitSeen bool
}

func (s *taskWorkspacePublishRaceStore) GetTaskWorkspacePublishReceipt(ctx context.Context, command TaskWorkspacePublishCommand) (TaskWorkspacePublishReceipt, error) {
	receipt, err := s.syncServiceStore.GetTaskWorkspacePublishReceipt(ctx, command)
	if err == nil && s.race {
		receipt.State = TaskWorkspacePublishPending
	}
	return receipt, err
}

func (s *taskWorkspacePublishRaceStore) CommitTaskWorkspacePublish(ctx context.Context, command TaskWorkspacePublishCommand, files []workspace.File,
	emptyDirs []string, dirs []workspace.Directory, manifest string) (TaskWorkspacePublishReceipt, error) {
	if s.race {
		s.commitSeen = true
		return s.syncServiceStore.GetTaskWorkspacePublishReceipt(ctx, command)
	}
	return s.syncServiceStore.CommitTaskWorkspacePublish(ctx, command, files, emptyDirs, dirs, manifest)
}

func TestTaskWorkspacePublishReplayCannotSubstituteAnotherOutputManifest(t *testing.T) {
	ctx := context.Background()
	store := &taskWorkspacePublishRaceStore{syncServiceStore: newSyncServiceStore()}
	service, command, file, data := taskWorkspacePublishFixture(t, store, newSyncBlockMemory())
	manifestFor := func(file workspace.File) string {
		t.Helper()
		digest, err := workspace.ManifestSHA256([]workspace.File{file})
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	if _, err := service.ReserveTaskWorkspacePublish(ctx, command); err != nil {
		t.Fatal(err)
	}
	originalManifest := manifestFor(file)
	committed, err := service.CommitTaskWorkspacePublish(ctx, command, []workspace.File{file}, nil, nil, originalManifest,
		func(context.Context, string) ([]byte, error) { return data, nil })
	if err != nil || committed.ManifestSHA256 != originalManifest || committed.PublishedRevision != 1 {
		t.Fatalf("commit intended candidate: receipt=%+v err=%v", committed, err)
	}

	otherFile := file
	otherFile.Path = "reports/replacement.txt"
	otherManifest := manifestFor(otherFile)
	if otherManifest == originalManifest {
		t.Fatal("test setup: same manifest despite changed path")
	}
	read := func(context.Context, string) ([]byte, error) {
		t.Fatal("terminal receipt replay must not fetch candidate blocks")
		return nil, nil
	}
	for _, tc := range []struct {
		name            string
		competingCommit bool
	}{{"terminal replay", false}, {"settled during commit", true}} {
		t.Run(tc.name, func(t *testing.T) {
			store.race = tc.competingCommit
			store.commitSeen = false
			got, err := service.CommitTaskWorkspacePublish(ctx, command, []workspace.File{otherFile}, nil, nil, otherManifest,
				func(context.Context, string) ([]byte, error) {
					t.Fatal("candidate reused an existing block and must not fetch it")
					return nil, nil
				})
			if domain.CodeOf(err) != domain.CodeIdempotencyConflict || got.State == TaskWorkspacePublishSucceeded ||
				store.commitSeen != tc.competingCommit {
				t.Fatalf("operation key authenticated a different candidate: receipt=%+v err=%v commit=%t", got, err, store.commitSeen)
			}
		})
	}
	store.race = false
	replayed, err := service.CommitTaskWorkspacePublish(ctx, command, []workspace.File{file}, nil, nil, originalManifest, read)
	if err != nil || !reflect.DeepEqual(replayed, committed) {
		t.Fatalf("exact retry did not recover original candidate: receipt=%+v err=%v", replayed, err)
	}
	if store.workspace.Revision != 1 || len(store.snapshots[1]) != 1 || store.snapshots[1][0].Path != file.Path {
		t.Fatalf("replay changed the persisted candidate: revision=%d files=%+v", store.workspace.Revision, store.snapshots[1])
	}
}

func TestRevisionTaskWorkspacePublishIsRejectedWhenLiveDirectoryIsAuthoritative(t *testing.T) {
	store := newSyncServiceStore()
	blocks := newSyncBlockMemory()
	service, command, file, data := taskWorkspacePublishFixture(t, store, blocks)
	service.liveDirectorySource = true
	service.currentDirectory = cloudDSHLiveWorkspaceDirectory{root: t.TempDir()}
	manifestSHA, err := workspace.ManifestSHA256([]workspace.File{file})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, nil, manifestSHA,
		func(context.Context, string) ([]byte, error) { return data, nil })
	if domain.CodeOf(err) != domain.CodeWorkspaceUnavailable || store.workspace.Revision != 0 || len(store.taskWorkspacePublishReceipts) != 0 || len(blocks.data) != 0 {
		t.Fatalf("revision publish = %v, revision=%d receipts=%d blocks=%d; want fail before writing", err,
			store.workspace.Revision, len(store.taskWorkspacePublishReceipts), len(blocks.data))
	}
}

func TestTaskWorkspacePublishPersistsNativeFileAndDirectoryMetadata(t *testing.T) {
	store := newSyncServiceStore()
	blocks := newSyncBlockMemory()
	service, command, file, data := taskWorkspacePublishFixture(t, store, blocks)
	file.MetadataKnown = true
	file.Xattrs = []workspace.ExtendedAttribute{{Name: "user.note", Value: []byte("file-value")}}
	file.ACL = &workspace.NativeACL{Platform: "linux", Format: "linux-posix-acl-v1", Data: []byte{1, 2}}
	rootMode, rootTime := uint32(0o750), int64(10)
	reportsMode, reportsTime := uint32(0o750), int64(20)
	directories := []workspace.Directory{
		{Path: ".", Mode: &rootMode, ModTimeNS: &rootTime, MetadataKnown: true,
			Xattrs: []workspace.ExtendedAttribute{{Name: "user.note", Value: []byte("root-value")}}},
		{Path: "reports", Mode: &reportsMode, ModTimeNS: &reportsTime, MetadataKnown: true,
			ACL: &workspace.NativeACL{Platform: "linux", Format: "linux-posix-acl-v1", Data: []byte{3}}},
	}
	manifestSHA, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{file}, nil, directories)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReserveTaskWorkspacePublish(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	reads := 0
	receipt, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, directories, manifestSHA,
		func(_ context.Context, digest string) ([]byte, error) {
			reads++
			if digest != file.SHA256 {
				t.Fatalf("block digest = %q; want %q", digest, file.SHA256)
			}
			return append([]byte(nil), data...), nil
		})
	if err != nil || receipt.State != TaskWorkspacePublishSucceeded {
		t.Fatalf("CommitTaskWorkspacePublish() = %#v, %v", receipt, err)
	}
	if reads != 1 || len(store.snapshots[1]) != 1 || !store.snapshots[1][0].MetadataKnown ||
		string(store.snapshots[1][0].Xattrs[0].Value) != "file-value" || store.snapshots[1][0].ACL == nil ||
		len(store.directorySnapshots[1]) != 2 || store.directorySnapshots[1][0].Path != "." ||
		string(store.directorySnapshots[1][0].Xattrs[0].Value) != "root-value" || store.directorySnapshots[1][1].ACL == nil {
		t.Fatalf("published metadata = files=%+v directories=%+v reads=%d", store.snapshots[1], store.directorySnapshots[1], reads)
	}
}

func TestTaskWorkspacePublishRejectsChangedOrIncompleteNativeMetadataBeforeReadingBlocks(t *testing.T) {
	store := newSyncServiceStore()
	service, command, file, data := taskWorkspacePublishFixture(t, store, newSyncBlockMemory())
	file.MetadataKnown = true
	file.Xattrs = []workspace.ExtendedAttribute{{Name: "user.note", Value: []byte("file-value")}}
	rootMode, rootTime := uint32(0o750), int64(10)
	reportsMode, reportsTime := uint32(0o750), int64(20)
	directories := []workspace.Directory{
		{Path: ".", Mode: &rootMode, ModTimeNS: &rootTime, MetadataKnown: true},
		{Path: "reports", Mode: &reportsMode, ModTimeNS: &reportsTime, MetadataKnown: true},
	}
	manifestSHA, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{file}, nil, directories)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReserveTaskWorkspacePublish(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	changed := append([]workspace.Directory(nil), directories...)
	changed[0].Xattrs = []workspace.ExtendedAttribute{{Name: "user.note", Value: []byte("changed")}}
	reads := 0
	if _, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, changed, manifestSHA,
		func(context.Context, string) ([]byte, error) {
			reads++
			return append([]byte(nil), data...), nil
		}); domain.CodeOf(err) != domain.CodeWorkspaceConflict || reads != 0 {
		t.Fatalf("changed metadata commit error/reads = %v/%d; want conflict before block reads", err, reads)
	}
	if _, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, nil, manifestSHA,
		func(context.Context, string) ([]byte, error) {
			reads++
			return append([]byte(nil), data...), nil
		}); domain.CodeOf(err) != domain.CodeWorkspaceConflict || reads != 0 {
		t.Fatalf("missing root metadata commit error/reads = %v/%d; want conflict before block reads", err, reads)
	}
}

func TestTaskWorkspacePublishPreservesSymlinkWithoutBlockReads(t *testing.T) {
	store := newSyncServiceStore()
	blocks := newSyncBlockMemory()
	service, command, _, _ := taskWorkspacePublishFixture(t, store, blocks)
	if _, err := service.ReserveTaskWorkspacePublish(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	target := "../README.md"
	digest := sha256.Sum256([]byte(target))
	file := workspace.File{Path: "docs/current", Kind: "symlink", SymlinkTarget: target, SizeBytes: int64(len(target)),
		SHA256: hex.EncodeToString(digest[:]), Mode: 0, Chunks: []workspace.Chunk{}}
	manifestSHA, err := workspace.ManifestSHA256([]workspace.File{file})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, nil, manifestSHA,
		func(context.Context, string) ([]byte, error) {
			t.Fatal("symlink publication requested a file content block")
			return nil, nil
		})
	if err != nil || receipt.State != TaskWorkspacePublishSucceeded || store.workspace.Revision != 1 || len(store.snapshots[1]) != 1 ||
		store.snapshots[1][0].Kind != "symlink" || store.snapshots[1][0].SymlinkTarget != target {
		t.Fatalf("symlink publish = %#v, snapshot=%#v, err=%v", receipt, store.snapshots[1], err)
	}
}

func TestVerifyCommittedArtifactRejectsSymlinkWithoutReadingTargetBlocks(t *testing.T) {
	store := newSyncServiceStore()
	store.workspace.Revision = 0
	target := "private.txt"
	digest := sha256.Sum256([]byte(target))
	file := workspace.File{Path: "current", Kind: "symlink", SymlinkTarget: target, SizeBytes: int64(len(target)),
		SHA256: hex.EncodeToString(digest[:]), Mode: 0, Chunks: []workspace.Chunk{}}
	store.snapshots[0] = []workspace.File{file}
	service, _, _, _ := taskWorkspacePublishFixture(t, store, newSyncBlockMemory())
	_, err := service.VerifyCommittedArtifact(context.Background(), TaskArtifactProof{
		OwnerID: store.workspace.OwnerID, WorkspaceID: store.workspace.ID, Revision: 0,
		Path: file.Path, SizeBytes: file.SizeBytes, SHA256: file.SHA256,
	})
	if domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("VerifyCommittedArtifact() error = %v; want symbolic link rejection", err)
	}
}

func TestTaskWorkspacePublishPersistsCASConflict(t *testing.T) {
	store := newSyncServiceStore()
	blocks := newSyncBlockMemory()
	service, command, file, data := taskWorkspacePublishFixture(t, store, blocks)
	if _, err := service.ReserveTaskWorkspacePublish(context.Background(), command); err != nil {
		t.Fatalf("ReserveTaskWorkspacePublish() error = %v", err)
	}
	store.workspace.Revision = 1
	manifestSHA, _ := workspace.ManifestSHA256([]workspace.File{file})
	receipt, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, nil, manifestSHA, func(context.Context, string) ([]byte, error) {
		return append([]byte(nil), data...), nil
	})
	if domain.CodeOf(err) != domain.CodeWorkspaceConflict || receipt.State != TaskWorkspacePublishConflict || len(store.snapshots[2]) != 0 {
		t.Fatalf("CAS conflict = %#v, err=%v, revisions=%#v", receipt, err, store.snapshots)
	}
	stored, err := service.FindTaskWorkspacePublishReceipt(context.Background(), command.OwnerID, command.TaskID, command.WorkspaceID, command.OperationKey)
	if err != nil || stored.State != TaskWorkspacePublishConflict {
		t.Fatalf("FindTaskWorkspacePublishReceipt() = %#v, %v", stored, err)
	}
}

type taskWorkspaceQuotaStore struct {
	*syncServiceStore
}

func (s *taskWorkspaceQuotaStore) ReserveTaskWorkspaceBlockUsage(context.Context, string, []WorkspaceBlockReservation, int64) error {
	return domain.NewError(domain.CodeQuotaExceeded, "physical Workspace quota exceeded")
}

func TestTaskWorkspacePublishQuotaRejectsPendingReceipt(t *testing.T) {
	base := newSyncServiceStore()
	store := &taskWorkspaceQuotaStore{syncServiceStore: base}
	service, command, file, data := taskWorkspacePublishFixture(t, store, newSyncBlockMemory())
	if _, err := service.ReserveTaskWorkspacePublish(context.Background(), command); err != nil {
		t.Fatalf("ReserveTaskWorkspacePublish() error = %v", err)
	}
	manifestSHA, _ := workspace.ManifestSHA256([]workspace.File{file})
	_, err := service.CommitTaskWorkspacePublish(context.Background(), command, []workspace.File{file}, nil, nil, manifestSHA, func(context.Context, string) ([]byte, error) {
		return append([]byte(nil), data...), nil
	})
	if domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("CommitTaskWorkspacePublish() error = %v; want physical quota rejection", err)
	}
	receipt, err := service.FindTaskWorkspacePublishReceipt(context.Background(), command.OwnerID, command.TaskID, command.WorkspaceID, command.OperationKey)
	if err != nil || receipt.State != TaskWorkspacePublishQuotaRejected {
		t.Fatalf("quota receipt = %#v, %v; want quota_rejected", receipt, err)
	}
}
