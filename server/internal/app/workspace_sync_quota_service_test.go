package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage/workspacecurrent"
	"morde/server/internal/syncnodequota"
)

type quotaServiceNoopCapacity struct{}

func (quotaServiceNoopCapacity) CheckCapacityForWrite(ctx context.Context, _ int64) error {
	return ctx.Err()
}

func TestDescribeWorkspaceReceiveFileBuildsManifest(t *testing.T) {
	for _, content := range [][]byte{[]byte("received Workspace file"), {}} {
		path := filepath.Join(t.TempDir(), "received")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}

		manifest, err := describeWorkspaceReceiveFile(file, WorkspaceSyncReceiveReservation{
			Path: "received", TargetBytes: int64(len(content)),
		})
		closeErr := file.Close()
		if err != nil {
			t.Fatalf("describeWorkspaceReceiveFile() error = %v", err)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}

		digest := sha256.Sum256(content)
		if manifest.Path != "received" || manifest.SizeBytes != int64(len(content)) || manifest.SHA256 != hex.EncodeToString(digest[:]) {
			t.Fatalf("manifest = %+v, want path/size/content digest for %q", manifest, content)
		}
		if len(content) == 0 && len(manifest.Chunks) != 0 {
			t.Fatalf("empty file produced chunks: %+v", manifest.Chunks)
		}
		if len(content) > 0 && (len(manifest.Chunks) != 1 || manifest.Chunks[0].SizeBytes != int64(len(content)) || manifest.Chunks[0].SHA256 != manifest.SHA256) {
			t.Fatalf("manifest chunks = %+v, want one matching content chunk", manifest.Chunks)
		}
	}
}

func TestDescribeWorkspaceReceiveFileRejectsSizeDrift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "received")
	if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Errorf("close received Workspace file: %v", err)
		}
	})

	if _, err := describeWorkspaceReceiveFile(file, WorkspaceSyncReceiveReservation{Path: "received", TargetBytes: 4}); err == nil {
		t.Fatal("describeWorkspaceReceiveFile() accepted a file whose size changed")
	}
}

func TestWorkspaceSyncFileDeleteRequiresMissingPath(t *testing.T) {
	_, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := workspaceSyncFileDeleteError(err); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("delete settlement for an existing directory = %v; want workspace conflict", err)
	}
	if err := workspaceSyncFileDeleteError(os.ErrNotExist); err != nil {
		t.Fatalf("delete settlement for a missing path = %v; want nil", err)
	}
}

func TestWorkspaceSyncReceiveStaysDisabledWhenLiveDirectoryIsAuthoritative(t *testing.T) {
	base := newSyncServiceStore()
	store := &quotaReceiveTestStore{syncServiceStore: base}
	service, err := NewWorkspaceSyncService(store, newSyncBlockMemory(), workspace.MaxSyncManifestBytes, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	service.liveDirectorySource = true
	service.currentDirectory = cloudDSHLiveWorkspaceDirectory{root: t.TempDir()}
	request := WorkspaceSyncReceiveRequest{OwnerID: base.workspace.OwnerID, WorkspaceID: base.workspace.ID,
		FolderID: "morde-" + strings.Repeat("a", 32), OperationID: strings.Repeat("a", 64), Path: "file.txt",
		Operation: WorkspaceSyncReceiveUpsert, TargetBytes: 1}
	if _, err := service.ReserveWorkspaceSyncReceive(context.Background(), request); domain.CodeOf(err) != domain.CodeWorkspaceUnavailable || store.reserveCalls != 0 {
		t.Fatalf("revision receive reservation in live mode = %v, Store calls=%d; want unavailable before persistence", err, store.reserveCalls)
	}
	if _, err := service.CommitWorkspaceSyncReceive(context.Background(), base.workspace.OwnerID, base.workspace.ID, "r1234567", nil, nil); domain.CodeOf(err) != domain.CodeWorkspaceUnavailable || store.commitCalls != 0 {
		t.Fatalf("revision receive commit in live mode = %v, Store calls=%d; want unavailable before persistence", err, store.commitCalls)
	}
}

type quotaReceiveTestStore struct {
	*syncServiceStore
	reservation       WorkspaceSyncReceiveReservation
	activeReceives    []WorkspaceSyncReceiveReservation
	reserveCalls      int
	commitCalls       int
	beginAbortCalls   int
	completeCalls     int
	beginAbortErr     error
	lockReleaseErr    error
	lockAttempts      int
	quotaPauseReason  workspace.SyncQuotaPauseReason
	quotaPauseAtState string
	blockReserveErr   error
}

func (s *quotaReceiveTestStore) ReserveWorkspaceSyncReceive(context.Context, WorkspaceSyncReceiveRequest, string, []byte) (WorkspaceSyncReceiveReservation, error) {
	s.reserveCalls++
	return WorkspaceSyncReceiveReservation{}, errors.New("unused")
}

func (s *quotaReceiveTestStore) ReserveWorkspaceSyncReceiveBlockUsage(context.Context, string, string, string, []WorkspaceBlockReservation, int64) error {
	if s.blockReserveErr != nil {
		return s.blockReserveErr
	}
	return errors.New("unused")
}

func (s *quotaReceiveTestStore) GetWorkspaceSyncReceiveReservation(context.Context, string, string) (WorkspaceSyncReceiveReservation, error) {
	return s.reservation, nil
}

func (s *quotaReceiveTestStore) RecordWorkspaceSyncReceiveQuotaRejection(_ context.Context, ownerID, reservationID string, reason workspace.SyncQuotaPauseReason) error {
	if ownerID != s.reservation.OwnerID || reservationID != s.reservation.ID {
		return domain.NewError(domain.CodeNotFound, "Workspace receive reservation not found")
	}
	s.quotaPauseReason = reason
	s.quotaPauseAtState = s.reservation.State
	return nil
}

func (s *quotaReceiveTestStore) CommitWorkspaceSyncReceive(context.Context, string, string, string, *workspace.File, *string) (WorkspaceSyncReceiveReceipt, error) {
	s.commitCalls++
	return WorkspaceSyncReceiveReceipt{}, errors.New("unused")
}

func (s *quotaReceiveTestStore) ListActiveWorkspaceSyncReceiveReservations(context.Context) ([]WorkspaceSyncReceiveReservation, error) {
	return s.activeReceives, nil
}

func (s *quotaReceiveTestStore) ListActiveWorkspaceSyncReceiveOwners(context.Context) ([]string, error) {
	return nil, errors.New("unused")
}

func (*quotaReceiveTestStore) ListWorkspaceCurrentMaterializations(context.Context, string, int32) ([]WorkspaceCurrentMaterialization, error) {
	return nil, nil
}

func (*quotaReceiveTestStore) MarkWorkspaceCurrentMaterialized(context.Context, string, int64) error {
	return nil
}

func (*quotaReceiveTestStore) BeginWorkspaceCurrentMaterialization(context.Context, string, int64, string) error {
	return nil
}

func (*quotaReceiveTestStore) MarkWorkspaceCurrentMaterializedForReceive(context.Context, string, int64, string) error {
	return nil
}

func (s *quotaReceiveTestStore) BeginAbortWorkspaceSyncReceive(context.Context, string, string, string) (WorkspaceSyncReceiveReservation, error) {
	s.beginAbortCalls++
	if s.beginAbortErr != nil {
		return WorkspaceSyncReceiveReservation{}, s.beginAbortErr
	}
	s.reservation.State = "aborting"
	return s.reservation, nil
}

func (s *quotaReceiveTestStore) CompleteAbortWorkspaceSyncReceive(context.Context, string, string, string) error {
	s.completeCalls++
	s.reservation.State = "aborted"
	return nil
}

func (s *quotaReceiveTestStore) TryWorkspaceBlockStoreLock(ctx context.Context, _ string) (LeaderLock, bool, error) {
	s.lockAttempts++
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.blockLockBusy {
		return nil, false, nil
	}
	return quotaReceiveTestLock{err: s.lockReleaseErr}, true, nil
}

type quotaReceiveTestLock struct{ err error }

func (l quotaReceiveTestLock) Release(context.Context) error { return l.err }

type quotaReceiveTestBlocks struct{}

func (quotaReceiveTestBlocks) Open(string, string) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}

func (quotaReceiveTestBlocks) PutBlock(string, string, io.Reader) (int64, error) {
	return 0, errors.New("unused")
}

func (quotaReceiveTestBlocks) ReservationBytes(size int64) (int64, error) { return size, nil }

func (quotaReceiveTestBlocks) BlockAllocatedBytes(string, string) (int64, error) {
	return 0, errors.New("unused")
}

func newQuotaReceiveTestService(t *testing.T, store *quotaReceiveTestStore) *WorkspaceSyncService {
	t.Helper()
	service, err := NewWorkspaceSyncService(store, quotaReceiveTestBlocks{}, 1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func newQuotaReceiveTestStore(t *testing.T) *quotaReceiveTestStore {
	t.Helper()
	reservationID, err := domain.NewPendingRequestID()
	if err != nil {
		t.Fatal(err)
	}
	return &quotaReceiveTestStore{
		syncServiceStore: newSyncServiceStore(),
		reservation: WorkspaceSyncReceiveReservation{
			ID: reservationID, OwnerID: "u1234567", WorkspaceID: "w1234567", State: "reserved",
		},
	}
}

type quotaReceiveCapacityProbe struct {
	checks []int64
	err    error
}

func (p *quotaReceiveCapacityProbe) CheckCapacityForWrite(_ context.Context, size int64) error {
	p.checks = append(p.checks, size)
	return p.err
}

type quotaReceiveSettlementStore struct {
	*quotaReceiveTestStore
	request      WorkspaceSyncReceiveRequest
	requestHash  []byte
	recordID     string
	commitFile   *workspace.File
	commitDir    *string
	reservations []WorkspaceBlockReservation
}

func (s *quotaReceiveSettlementStore) ReserveWorkspaceSyncReceive(_ context.Context, request WorkspaceSyncReceiveRequest, recordID string, hash []byte) (WorkspaceSyncReceiveReservation, error) {
	s.reserveCalls++
	s.request, s.recordID, s.requestHash = request, recordID, bytes.Clone(hash)
	return s.reservation, nil
}

func (s *quotaReceiveSettlementStore) ReserveWorkspaceSyncReceiveBlockUsage(_ context.Context, ownerID, workspaceID, id string, blocks []WorkspaceBlockReservation, maxOwnerBytes int64) error {
	if ownerID != s.reservation.OwnerID || workspaceID != s.reservation.WorkspaceID || id != s.reservation.ID || maxOwnerBytes != 1<<30 {
		return errors.New("unexpected workspace receive block scope")
	}
	s.reservations = append(s.reservations, blocks...)
	return nil
}

func (s *quotaReceiveSettlementStore) CommitWorkspaceSyncReceive(_ context.Context, ownerID, workspaceID, id string, file *workspace.File, directory *string) (WorkspaceSyncReceiveReceipt, error) {
	s.commitCalls++
	s.commitFile, s.commitDir = file, directory
	if ownerID != s.reservation.OwnerID || workspaceID != s.reservation.WorkspaceID || id != s.reservation.ID {
		return WorkspaceSyncReceiveReceipt{}, errors.New("unexpected workspace receive settlement scope")
	}
	revision := s.reservation.BaseRevision + 1
	s.reservation.State, s.reservation.ResultRevision = "settled", &revision
	return WorkspaceSyncReceiveReceipt{ReservationID: id, WorkspaceID: workspaceID, State: "settled", Revision: revision}, nil
}

func openQuotaReceiveCurrentStore(t *testing.T) (*workspacecurrent.Store, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	current, err := workspacecurrent.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := current.Close(); err != nil {
			t.Errorf("close workspace current store: %v", err)
		}
	})
	return current, root
}

func TestWorkspaceReceiveQuotaReserveChecksCapacityOnlyForWrites(t *testing.T) {
	store := &quotaReceiveSettlementStore{quotaReceiveTestStore: newQuotaReceiveTestStore(t)}
	current, _ := openQuotaReceiveCurrentStore(t)
	capacityErr := domain.NewError(domain.CodeWorkspaceBusy, "shared storage reserve exhausted")
	capacity := &quotaReceiveCapacityProbe{err: capacityErr}
	syncService, err := NewWorkspaceSyncService(store, quotaReceiveTestBlocks{}, 1024, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewWorkspaceSyncQuotaService(syncService, current, capacity)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	owner, id := store.reservation.OwnerID, store.reservation.WorkspaceID
	request := syncnodequota.ReserveRequest{WorkspaceID: id, FolderID: "morde-" + strings.Repeat("a", 32),
		OperationID: strings.Repeat("b", 64), Path: "docs/notes.txt", Operation: syncnodequota.OperationUpsert, SizeBytes: 16}
	if _, err := service.Reserve(ctx, owner, request); !errors.Is(err, capacityErr) || store.reserveCalls != 0 {
		t.Fatalf("capacity failure = %v, reservations=%d", err, store.reserveCalls)
	}
	capacity.err = nil
	receipt, err := service.Reserve(ctx, owner, request)
	want := WorkspaceSyncReceiveRequest{OwnerID: owner, WorkspaceID: id, FolderID: request.FolderID,
		OperationID: request.OperationID, Path: "docs/notes.txt", Operation: WorkspaceSyncReceiveUpsert, TargetBytes: 16}
	if err != nil || store.request != want || !domain.ValidPendingRequestID(store.recordID) || len(store.requestHash) != sha256.Size ||
		receipt.ReservationID != store.reservation.ID || receipt.State != "reserved" || receipt.ResultRevision != nil {
		t.Fatalf("reserve = %+v, store request=%+v, err=%v", receipt, store.request, err)
	}
	firstHash := bytes.Clone(store.requestHash)
	if replay, err := service.Reserve(ctx, owner, request); err != nil || replay != receipt || !bytes.Equal(firstHash, store.requestHash) {
		t.Fatalf("retry changed reservation identity or fingerprint: %+v, %v", replay, err)
	}
	request.Operation, request.SizeBytes = syncnodequota.OperationDirectoryUpsert, 0
	request.Path = "docs/empty"
	if _, err := service.Reserve(ctx, owner, request); err != nil || store.request.Operation != WorkspaceSyncReceiveDirectoryUpsert {
		t.Fatalf("reserve directory upsert = %v, store request=%+v", err, store.request)
	}
	capacity.err = capacityErr
	for _, operation := range []syncnodequota.Operation{syncnodequota.OperationDelete, syncnodequota.OperationDirectoryDelete} {
		request.Operation = operation
		if _, err := service.Reserve(ctx, owner, request); err != nil || string(store.request.Operation) != string(operation) {
			t.Fatalf("reserve %s under storage pressure = %v, store request=%+v", operation, err, store.request)
		}
	}
	if !reflect.DeepEqual(capacity.checks, []int64{16, 16, 16, 0}) || store.reserveCalls != 5 {
		t.Fatalf("capacity checks=%v, durable reservations=%d", capacity.checks, store.reserveCalls)
	}
}

func TestWorkspaceReceiveQuotaTerminalReceiptsAreSideEffectFree(t *testing.T) {
	ctx := context.Background()
	current, _ := openQuotaReceiveCurrentStore(t)
	for _, state := range []string{"aborted", "settled", "aborting", "unknown"} {
		t.Run(state, func(t *testing.T) {
			store := newQuotaReceiveTestStore(t)
			store.reservation.State = state
			store.reservation.BaseRevision = 7
			if state == "settled" {
				revision := int64(8)
				store.reservation.ResultRevision = &revision
			}
			service, err := NewWorkspaceSyncQuotaService(newQuotaReceiveTestService(t, store), current, quotaServiceNoopCapacity{})
			if err != nil {
				t.Fatal(err)
			}
			ownerID, receiptID := store.reservation.OwnerID, store.reservation.ID
			receipt, err := service.Settle(ctx, ownerID, receiptID)
			switch state {
			case "aborted", "settled":
				want := syncnodequota.Receipt{ReservationID: receiptID, State: state, BaseRevision: 7, ResultRevision: store.reservation.ResultRevision}
				if err != nil || !reflect.DeepEqual(receipt, want) {
					t.Fatalf("terminal settle = %+v, %v; want %+v", receipt, err, want)
				}
				if abort, err := service.Abort(ctx, ownerID, receiptID); err != nil || !reflect.DeepEqual(abort, want) {
					t.Fatalf("terminal abort = %+v, %v; want %+v", abort, err, want)
				}
			case "aborting":
				if domain.CodeOf(err) != domain.CodeWorkspaceBusy {
					t.Fatalf("settle during recovery = %v; want workspace busy", err)
				}
			default:
				if domain.CodeOf(err) != domain.CodeInvalidState {
					t.Fatalf("invalid reservation state = %v; want invalid state", err)
				}
			}
			if store.commitCalls != 0 || store.beginAbortCalls != 0 || store.lockAttempts != 0 {
				t.Fatalf("settlement mutated storage: commits=%d aborts=%d locks=%d", store.commitCalls, store.beginAbortCalls, store.lockAttempts)
			}
		})
	}
}

func TestWorkspaceReceiveQuotaSettlesVerifiedFileAndAccountsForItsBlocks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("safe Workspace current file access requires Linux openat2")
	}
	ctx := context.Background()
	for _, reused := range []bool{false, true} {
		name := "new block"
		if reused {
			name = "existing block"
		}
		t.Run(name, func(t *testing.T) {
			store := &quotaReceiveSettlementStore{quotaReceiveTestStore: newQuotaReceiveTestStore(t)}
			current, root := openQuotaReceiveCurrentStore(t)
			blocks := newSyncBlockMemory()
			contents := []byte("verified upload")
			digest := sha256.Sum256(contents)
			digestHex := hex.EncodeToString(digest[:])
			if reused {
				blocks.data[digestHex] = bytes.Clone(contents)
			}
			writes := 0
			blocks.onPut = func() { writes++ }
			store.reservation.Path = "upload.txt"
			store.reservation.Operation = WorkspaceSyncReceiveUpsert
			store.reservation.TargetBytes = int64(len(contents))
			owner, id := store.reservation.OwnerID, store.reservation.WorkspaceID
			ownerDigest := sha256.Sum256([]byte(owner))
			path := filepath.Join(root, hex.EncodeToString(ownerDigest[:]), id, store.reservation.Path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			syncService, err := NewWorkspaceSyncService(store, blocks, 1024, 1<<30)
			if err != nil {
				t.Fatal(err)
			}
			service, err := NewWorkspaceSyncQuotaService(syncService, current, quotaServiceNoopCapacity{})
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := service.Settle(ctx, owner, store.reservation.ID)
			if err != nil || receipt.State != "settled" || receipt.ReservationID != store.reservation.ID || receipt.ResultRevision == nil || *receipt.ResultRevision != 1 {
				t.Fatalf("file settlement = %+v, %v", receipt, err)
			}
			manifest := store.commitFile
			want := []WorkspaceBlockReservation{{WorkspaceID: id, Digest: digestHex, ReservedBytes: int64(len(contents)), SizeBytes: int64(len(contents))}}
			if manifest == nil || manifest.Path != "upload.txt" || manifest.Mode != 0o600 || manifest.SHA256 != digestHex ||
				!reflect.DeepEqual(store.reservations, want) || !bytes.Equal(blocks.data[digestHex], contents) || store.usageFinalizeCalls != 1 ||
				store.commitCalls != 1 || store.commitDir != nil || (writes == 0) != reused {
				t.Fatalf("file manifest=%+v reservations=%+v finalize=%d writes=%d commits=%d", manifest, store.reservations, store.usageFinalizeCalls, writes, store.commitCalls)
			}
			if replay, err := service.Settle(ctx, owner, store.reservation.ID); err != nil || !reflect.DeepEqual(receipt, replay) || store.commitCalls != 1 || store.usageFinalizeCalls != 1 {
				t.Fatalf("settled replay = %+v, commits=%d finalize=%d err=%v", replay, store.commitCalls, store.usageFinalizeCalls, err)
			}
		})
	}
}

func TestWorkspaceReceiveQuotaSettlesOnlyObservedDirectoryAndDeleteChanges(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("safe Workspace current file access requires Linux openat2")
	}
	for _, tc := range []struct {
		name, onDisk string
		operation    WorkspaceSyncReceiveOperation
		wantError    domain.ErrorCode
		wantAbort    bool
	}{
		{name: "file not yet installed", operation: WorkspaceSyncReceiveUpsert, wantError: domain.CodeWorkspaceBusy},
		{name: "file removed", operation: WorkspaceSyncReceiveDelete},
		{name: "file still present", onDisk: "file", operation: WorkspaceSyncReceiveDelete, wantError: domain.CodeWorkspaceConflict, wantAbort: true},
		{name: "directory not yet installed", operation: WorkspaceSyncReceiveDirectoryUpsert, wantError: domain.CodeWorkspaceBusy},
		{name: "empty directory installed", onDisk: "empty directory", operation: WorkspaceSyncReceiveDirectoryUpsert},
		{name: "directory is occupied", onDisk: "nonempty directory", operation: WorkspaceSyncReceiveDirectoryUpsert, wantError: domain.CodeWorkspaceConflict, wantAbort: true},
		{name: "directory replaced with file", onDisk: "file", operation: WorkspaceSyncReceiveDirectoryUpsert, wantError: domain.CodeWorkspaceConflict, wantAbort: true},
		{name: "directory removed", operation: WorkspaceSyncReceiveDirectoryDelete},
		{name: "directory still present", onDisk: "empty directory", operation: WorkspaceSyncReceiveDirectoryDelete, wantError: domain.CodeWorkspaceConflict, wantAbort: true},
		{name: "unknown operation", operation: "unexpected", wantError: domain.CodeInvalidState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &quotaReceiveSettlementStore{quotaReceiveTestStore: newQuotaReceiveTestStore(t)}
			current, root := openQuotaReceiveCurrentStore(t)
			store.reservation.Path = "target"
			store.reservation.Operation = tc.operation
			owner, id := store.reservation.OwnerID, store.reservation.WorkspaceID
			ownerDigest := sha256.Sum256([]byte(owner))
			path := filepath.Join(root, hex.EncodeToString(ownerDigest[:]), id, "target")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			switch tc.onDisk {
			case "file":
				if err := os.WriteFile(path, []byte("still here"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "empty directory", "nonempty directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				if tc.onDisk == "nonempty directory" {
					if err := os.WriteFile(filepath.Join(path, "child"), []byte("still here"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			syncService, err := NewWorkspaceSyncService(store, quotaReceiveTestBlocks{}, 1024, 1<<30)
			if err != nil {
				t.Fatal(err)
			}
			if err := syncService.SetWorkspaceCurrentMaterializer(func(context.Context, string, string, int64, []workspace.File, []string, []workspace.Directory) error {
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			service, err := NewWorkspaceSyncQuotaService(syncService, current, quotaServiceNoopCapacity{})
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := service.Settle(ctx, owner, store.reservation.ID)
			if tc.wantError != "" {
				if domain.CodeOf(err) != tc.wantError || store.commitCalls != 0 || receipt != (syncnodequota.Receipt{}) {
					t.Fatalf("settlement=%+v, commits=%d, err=%v, want %q", receipt, store.commitCalls, err, tc.wantError)
				}
				if tc.wantAbort && (store.reservation.State != "aborted" || store.beginAbortCalls != 1 || store.completeCalls != 1) ||
					!tc.wantAbort && (store.reservation.State != "reserved" || store.beginAbortCalls != 0) {
					t.Fatalf("state=%q, aborts=%d/%d, want abort=%t", store.reservation.State, store.beginAbortCalls, store.completeCalls, tc.wantAbort)
				}
				return
			}
			if err != nil || receipt.State != "settled" || store.commitCalls != 1 || store.commitFile != nil || store.beginAbortCalls != 0 {
				t.Fatalf("settlement=%+v, commits=%d, file=%+v, aborts=%d, err=%v", receipt, store.commitCalls, store.commitFile, store.beginAbortCalls, err)
			}
			if tc.operation == WorkspaceSyncReceiveDelete && store.commitDir != nil ||
				tc.operation != WorkspaceSyncReceiveDelete && (store.commitDir == nil || *store.commitDir != "target") {
				t.Fatalf("commit directory for %q = %v", tc.operation, store.commitDir)
			}
		})
	}
}

func TestQuotaSettlePersistsOwnerStoragePauseBeforeAborting(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("safe Workspace current file access requires Linux openat2")
	}
	ctx := context.Background()
	store := newQuotaReceiveTestStore(t)
	content := []byte("quota-blocked")
	operation := sha256.Sum256([]byte("owner-storage-quota-operation"))
	requestHash := sha256.Sum256([]byte("owner-storage-quota-request"))
	store.reservation = WorkspaceSyncReceiveReservation{
		ID: store.reservation.ID, OwnerID: store.workspace.OwnerID, WorkspaceID: store.workspace.ID,
		OperationID: hex.EncodeToString(operation[:]), Path: "upload.bin", Operation: WorkspaceSyncReceiveUpsert,
		TargetBytes: int64(len(content)), BaseRevision: 0, State: "reserved", RequestHash: requestHash[:],
	}
	store.blockReserveErr = domain.NewError(domain.CodeQuotaExceeded, "workspace owner physical storage quota would be exceeded")
	currentRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	current, err := workspacecurrent.Open(currentRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := current.Close(); err != nil {
			t.Errorf("close Workspace current store: %v", err)
		}
	})
	ownerDigest := sha256.Sum256([]byte(store.reservation.OwnerID))
	filePath := filepath.Join(currentRoot, hex.EncodeToString(ownerDigest[:]), store.reservation.WorkspaceID, store.reservation.Path)
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	syncService := newQuotaReceiveTestService(t, store)
	if err := syncService.SetWorkspaceCurrentMaterializer(func(context.Context, string, string, int64, []workspace.File, []string, []workspace.Directory) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	quotaService, err := NewWorkspaceSyncQuotaService(syncService, current, quotaServiceNoopCapacity{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := quotaService.Settle(ctx, store.reservation.OwnerID, store.reservation.ID); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("settle over owner storage quota = %v; want quota exceeded", err)
	}
	if store.quotaPauseReason != workspace.SyncQuotaPauseOwnerStorage || store.quotaPauseAtState != "reserved" || store.reservation.State != "aborted" ||
		store.beginAbortCalls != 1 || store.completeCalls != 1 {
		t.Fatalf("quota pause and abort = reason:%q recorded_at:%q final_state:%q begin:%d complete:%d", store.quotaPauseReason, store.quotaPauseAtState, store.reservation.State, store.beginAbortCalls, store.completeCalls)
	}
}

type recoveryQuotaReceiveStore struct {
	*quotaReceiveTestStore
	materializationMarks int
}

func (s *recoveryQuotaReceiveStore) ListWorkspaceCurrentMaterializations(context.Context, string, int32) ([]WorkspaceCurrentMaterialization, error) {
	return nil, nil
}

func (s *recoveryQuotaReceiveStore) MarkWorkspaceCurrentMaterialized(context.Context, string, int64) error {
	s.materializationMarks++
	return nil
}

func (*recoveryQuotaReceiveStore) BeginWorkspaceCurrentMaterialization(context.Context, string, int64, string) error {
	return nil
}

func (s *recoveryQuotaReceiveStore) MarkWorkspaceCurrentMaterializedForReceive(context.Context, string, int64, string) error {
	s.materializationMarks++
	return nil
}

func TestReconcileRecoversActiveReceiveWithoutPendingMaterialization(t *testing.T) {
	store := &recoveryQuotaReceiveStore{quotaReceiveTestStore: newQuotaReceiveTestStore(t)}
	store.activeReceives = []WorkspaceSyncReceiveReservation{store.reservation}
	service, err := NewWorkspaceSyncService(store, quotaReceiveTestBlocks{}, 1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	materialized := false
	if err := service.SetWorkspaceCurrentMaterializer(func(context.Context, string, string, int64, []workspace.File, []string, []workspace.Directory) error {
		materialized = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.SetWorkspaceCurrentRevisionReader(func(string, string) (int64, bool, error) {
		return 0, true, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := service.ReconcilePendingWorkspaceCurrentMaterializations(context.Background()); err != nil {
		t.Fatalf("reconcile active receive without a pending row: %v", err)
	}
	if store.beginAbortCalls != 1 || store.completeCalls != 1 || store.reservation.State != "aborted" {
		t.Fatalf("receive recovery = begin %d, complete %d, state %q; want 1, 1, aborted", store.beginAbortCalls, store.completeCalls, store.reservation.State)
	}
	if !materialized || store.materializationMarks != 1 {
		t.Fatalf("receive recovery materialized=%t marks=%d; want true and 1", materialized, store.materializationMarks)
	}
}

type startupMaterializationTestStore struct {
	*quotaReceiveTestStore
	rows                 []WorkspaceCurrentMaterialization
	materializationMarks int
}

func (s *startupMaterializationTestStore) ListWorkspaceCurrentMaterializations(_ context.Context, after string, _ int32) ([]WorkspaceCurrentMaterialization, error) {
	if after != "" || len(s.rows) == 0 {
		return nil, nil
	}
	return s.rows, nil
}

func (s *startupMaterializationTestStore) MarkWorkspaceCurrentMaterialized(context.Context, string, int64) error {
	s.materializationMarks++
	return nil
}

func (*startupMaterializationTestStore) BeginWorkspaceCurrentMaterialization(context.Context, string, int64, string) error {
	return nil
}

func (*startupMaterializationTestStore) MarkWorkspaceCurrentMaterializedForReceive(context.Context, string, int64, string) error {
	return nil
}

func TestStartupReconcileRejectsDriftBeforeMaterialization(t *testing.T) {
	content := []byte("durable")
	digest := sha256.Sum256(content)
	file := workspace.File{Path: "result.txt", SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(digest[:]), Mode: 0640,
		Chunks: []workspace.Chunk{{SHA256: hex.EncodeToString(digest[:]), SizeBytes: int64(len(content))}}}
	for _, matches := range []bool{true, false} {
		t.Run(map[bool]string{true: "matches", false: "drifted"}[matches], func(t *testing.T) {
			base := newQuotaReceiveTestStore(t)
			base.workspace.Revision = 1
			base.workspace.UsedBytes = int64(len(content))
			base.snapshots[1] = []workspace.File{file}
			store := &startupMaterializationTestStore{
				quotaReceiveTestStore: base,
				rows:                  []WorkspaceCurrentMaterialization{{WorkspaceID: base.workspace.ID, OwnerID: base.workspace.OwnerID, DesiredRevision: 1, AppliedRevision: -1}},
			}
			service, err := NewWorkspaceSyncService(store, quotaReceiveTestBlocks{}, 1024, 1024)
			if err != nil {
				t.Fatal(err)
			}
			materializations := 0
			if err := service.SetWorkspaceCurrentMaterializer(func(_ context.Context, _ string, _ string, revision int64, files []workspace.File, _ []string, _ []workspace.Directory) error {
				materializations++
				if revision != 1 || len(files) != 1 || files[0].Path != file.Path {
					t.Fatalf("materialization revision/files = %d/%+v", revision, files)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := service.SetWorkspaceCurrentRevisionReader(func(string, string) (int64, bool, error) { return 1, true, nil }); err != nil {
				t.Fatal(err)
			}
			verifications := 0
			if err := service.SetWorkspaceCurrentManifestVerifier(func(_ context.Context, ownerID, workspaceID string, files []workspace.File, _ []string, _ []workspace.Directory) (bool, error) {
				verifications++
				if ownerID != base.workspace.OwnerID || workspaceID != base.workspace.ID || len(files) != 1 || files[0].SHA256 != file.SHA256 {
					t.Fatalf("verified Workspace manifest = %s/%s/%+v", ownerID, workspaceID, files)
				}
				return matches, nil
			}); err != nil {
				t.Fatal(err)
			}

			err = service.ReconcilePendingWorkspaceCurrentMaterializations(context.Background())
			if matches && err != nil {
				t.Fatalf("startup reconciliation: %v", err)
			}
			if !matches && domain.CodeOf(err) != domain.CodeWorkspaceConflict {
				t.Fatalf("startup reconciliation with directory drift = %v; want workspace conflict", err)
			}
			wantMarks := 0
			if matches {
				wantMarks = 1
			}
			if verifications != 1 || materializations != 0 || store.materializationMarks != wantMarks {
				t.Fatalf("verifications=%d materializations=%d marks=%d; want 1/0/%d", verifications, materializations, store.materializationMarks, wantMarks)
			}
		})
	}
}

func TestInitialCurrentMaterializationCreatesMissingWorkspaceDirectory(t *testing.T) {
	store := &startupMaterializationTestStore{quotaReceiveTestStore: newQuotaReceiveTestStore(t)}
	service, err := NewWorkspaceSyncService(store, quotaReceiveTestBlocks{}, 1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	materializations, verifications := 0, 0
	if err := service.SetWorkspaceCurrentMaterializer(func(_ context.Context, ownerID, workspaceID string, revision int64,
		files []workspace.File, emptyDirectories []string, directories []workspace.Directory) error {
		materializations++
		if ownerID != store.workspace.OwnerID || workspaceID != store.workspace.ID || revision != 0 || len(files)+len(emptyDirectories)+len(directories) != 0 {
			t.Fatalf("initial Workspace materialization = %s/%s rev %d, files %d, empty directories %d, directories %d",
				ownerID, workspaceID, revision, len(files), len(emptyDirectories), len(directories))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.SetWorkspaceCurrentRevisionReader(func(string, string) (int64, bool, error) { return 0, false, nil }); err != nil {
		t.Fatal(err)
	}
	if err := service.SetWorkspaceCurrentManifestVerifier(func(context.Context, string, string, []workspace.File, []string, []workspace.Directory) (bool, error) {
		verifications++
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.InitializeWorkspaceCurrent(context.Background(), store.workspace.ID); err != nil {
		t.Fatalf("InitializeWorkspaceCurrent() for an absent revision-zero directory: %v", err)
	}
	if materializations != 1 || verifications != 0 || store.materializationMarks != 1 {
		t.Fatalf("initial materialization counts = materialized %d, verified %d, marked %d; want 1/0/1",
			materializations, verifications, store.materializationMarks)
	}
}

func TestMaterializationChecksAppliedRevisionBeforeAdvancing(t *testing.T) {
	oldContent, nextContent := []byte("old"), []byte("next")
	oldDigest, nextDigest := sha256.Sum256(oldContent), sha256.Sum256(nextContent)
	oldFile := workspace.File{Path: "result.txt", SizeBytes: int64(len(oldContent)), SHA256: hex.EncodeToString(oldDigest[:]), Mode: 0640,
		Chunks: []workspace.Chunk{{SHA256: hex.EncodeToString(oldDigest[:]), SizeBytes: int64(len(oldContent))}}}
	nextFile := workspace.File{Path: "result.txt", SizeBytes: int64(len(nextContent)), SHA256: hex.EncodeToString(nextDigest[:]), Mode: 0640,
		Chunks: []workspace.Chunk{{SHA256: hex.EncodeToString(nextDigest[:]), SizeBytes: int64(len(nextContent))}}}
	for _, matches := range []bool{true, false} {
		t.Run(map[bool]string{true: "clean-base", false: "drifted-base"}[matches], func(t *testing.T) {
			base := newQuotaReceiveTestStore(t)
			base.workspace.Revision = 2
			base.workspace.UsedBytes = nextFile.SizeBytes
			base.snapshots[1], base.snapshots[2] = []workspace.File{oldFile}, []workspace.File{nextFile}
			store := &startupMaterializationTestStore{quotaReceiveTestStore: base,
				rows: []WorkspaceCurrentMaterialization{{WorkspaceID: base.workspace.ID, OwnerID: base.workspace.OwnerID, DesiredRevision: 2, AppliedRevision: 1}}}
			service, err := NewWorkspaceSyncService(store, quotaReceiveTestBlocks{}, 1024, 1024)
			if err != nil {
				t.Fatal(err)
			}
			materializations := 0
			if err := service.SetWorkspaceCurrentMaterializer(func(_ context.Context, _ string, _ string, revision int64, files []workspace.File, _ []string, _ []workspace.Directory) error {
				materializations++
				if revision != 2 || len(files) != 1 || files[0].SHA256 != nextFile.SHA256 {
					t.Fatalf("materialization revision/files = %d/%+v", revision, files)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := service.SetWorkspaceCurrentRevisionReader(func(string, string) (int64, bool, error) { return 1, true, nil }); err != nil {
				t.Fatal(err)
			}
			verifications := 0
			if err := service.SetWorkspaceCurrentManifestVerifier(func(_ context.Context, _, _ string, files []workspace.File, _ []string, _ []workspace.Directory) (bool, error) {
				verifications++
				if len(files) != 1 || files[0].SHA256 != oldFile.SHA256 {
					t.Fatalf("verified base files = %+v; want applied revision", files)
				}
				return matches, nil
			}); err != nil {
				t.Fatal(err)
			}
			err = service.ReconcilePendingWorkspaceCurrentMaterializations(context.Background())
			if matches && err != nil {
				t.Fatalf("reconcile from clean base: %v", err)
			}
			if !matches && domain.CodeOf(err) != domain.CodeWorkspaceConflict {
				t.Fatalf("reconcile from drifted base = %v; want workspace conflict", err)
			}
			wantMaterializations, wantMarks := 0, 0
			if matches {
				wantMaterializations, wantMarks = 1, 1
			}
			if verifications != 1 || materializations != wantMaterializations || store.materializationMarks != wantMarks {
				t.Fatalf("verifications=%d materializations=%d marks=%d; want 1/%d/%d", verifications, materializations, store.materializationMarks, wantMaterializations, wantMarks)
			}
		})
	}
}

func TestAbortWorkspaceSyncReceiveDoesNotAdvanceWhenBlockStoreLockIsBusy(t *testing.T) {
	store := newQuotaReceiveTestStore(t)
	store.blockLockBusy = true
	service := newQuotaReceiveTestService(t, store)

	err := service.AbortWorkspaceSyncReceive(context.Background(), store.reservation.OwnerID, store.reservation.ID)
	if domain.CodeOf(err) != domain.CodeWorkspaceBusy {
		t.Fatalf("abort without block-store lock = %v; want workspace busy", err)
	}
	if store.beginAbortCalls != 0 || store.reservation.State != "reserved" {
		t.Fatalf("abort advanced without block-store lock: calls=%d state=%q", store.beginAbortCalls, store.reservation.State)
	}
}

func TestAbortWorkspaceSyncReceiveReturnsBlockStoreLockReleaseError(t *testing.T) {
	store := newQuotaReceiveTestStore(t)
	beginErr := errors.New("begin abort failed")
	releaseErr := errors.New("release lock failed")
	store.beginAbortErr = beginErr
	store.lockReleaseErr = releaseErr
	service := newQuotaReceiveTestService(t, store)

	err := service.AbortWorkspaceSyncReceive(context.Background(), store.reservation.OwnerID, store.reservation.ID)
	if !errors.Is(err, beginErr) || !errors.Is(err, releaseErr) {
		t.Fatalf("abort error = %v; want both begin and lock-release errors", err)
	}
}
