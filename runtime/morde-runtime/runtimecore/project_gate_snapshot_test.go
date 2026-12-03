package runtimecore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"morde-runtime/contract"
)

type projectGateSnapshotTestStore struct {
	testTaskWorkspaceViewStore
	manifestCalls atomic.Int32
	blockCalls    atomic.Int32
	started       chan struct{}
	release       chan struct{}
	startOnce     sync.Once
}

func bindProjectGatePreflight(t *testing.T, request *contract.ExecuteRequest, cwd string) {
	t.Helper()
	parentID := request.OperationID
	snapshot := strings.Repeat("b", 64)
	request.OperationID = contract.ProjectGatePreflightOperationID(request.TaskID, parentID, "build", snapshot)
	request.ProjectGateCheck = &contract.ProjectGateCheck{Version: 2, Kind: "build", Phase: "preflight",
		ParentOperationID: parentID, WorkingDirectory: cwd, WorkspaceSnapshotSHA256: snapshot}
}

func (s *projectGateSnapshotTestStore) ExportTaskWorkspaceManifestPage(ctx context.Context, request contract.TaskWorkspaceManifestRequest) (contract.TaskWorkspaceManifestResponse, error) {
	s.manifestCalls.Add(1)
	if request.GateSnapshotOnly && s.started != nil {
		s.startOnce.Do(func() { close(s.started) })
		select {
		case <-s.release:
		case <-ctx.Done():
			return contract.TaskWorkspaceManifestResponse{}, ctx.Err()
		}
	}
	return contract.TaskWorkspaceManifestResponse{TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
		BindingVersion: request.BindingVersion, InputRevision: request.InputRevision,
		WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision, InputManifestSHA256: request.InputManifestSHA256,
		ViewID: request.ViewID, ManifestSHA256: strings.Repeat("a", 64), WorkspaceSnapshotSHA256: strings.Repeat("b", 64)}, nil
}

func (s *projectGateSnapshotTestStore) ReadTaskWorkspaceBlock(context.Context, string, string, string, string) ([]byte, error) {
	s.blockCalls.Add(1)
	return []byte("publisher's block"), nil
}

func projectGateSnapshotFixture(t *testing.T, store *projectGateSnapshotTestStore, handlers ...ActionHandler) (*Manager, contract.HostFence, contract.SetTaskWorkspaceViewRequest, contract.TaskWorkspaceManifestRequest) {
	t.Helper()
	manager, fence := openManager(t, 1, handlers...)
	manager.taskWorkspaceViewStore = store
	if _, err := manager.SetControl(contract.SetControlRequest{ProtocolVersion: contract.ProtocolVersion, HostFence: fence, Mode: contract.ModeAI}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.SetWorkspaceBindings(context.Background(), bindingSnapshot(fence, contract.WorkspaceBinding{
		WorkspaceID: "w1234567", BindingVersion: 1, Directory: "w1234567",
	})); err != nil {
		t.Fatal(err)
	}
	viewReq := contract.SetTaskWorkspaceViewRequest{ProtocolVersion: contract.ProtocolVersion, HostFence: fence,
		TaskID: testTaskID, WorkspaceID: "w1234567", BindingVersion: 1, InputRevision: 0,
		WorkspaceCheckpointRevision: 0, ManifestSHA256: strings.Repeat("0", 64)}
	view, err := manager.SetTaskWorkspaceView(context.Background(), testTaskID, viewReq)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.SetTaskLease(testTaskID, testLease(fence, 1, time.Now().UTC().Add(20*time.Second))); err != nil {
		t.Fatal(err)
	}
	manifest := contract.TaskWorkspaceManifestRequest{ProtocolVersion: contract.ProtocolVersion, HostFence: fence,
		TaskID: testTaskID, WorkspaceID: "w1234567", BindingVersion: 1, InputRevision: 0,
		WorkspaceCheckpointRevision: 0, InputManifestSHA256: strings.Repeat("0", 64), ViewID: view.ViewID, Limit: 1}
	return manager, fence, viewReq, manifest
}

func TestProjectGatePreservesExistingPublicationAndBlocksSnapshot(t *testing.T) {
	store := &projectGateSnapshotTestStore{}
	manager, fence, view, manifest := projectGateSnapshotFixture(t, store, capabilityHandler{capability: "file.read", action: "read"})
	published, err := manager.TaskWorkspaceManifestPage(context.Background(), testTaskID, manifest)
	if err != nil {
		t.Fatalf("start original publication: %v", err)
	}
	original := manager.taskWorkspacePublishing[testTaskID]
	if original.manifestSHA != published.ManifestSHA256 || store.manifestCalls.Load() != 1 {
		t.Fatal("original publication not pinned")
	}

	view.PreservePublication = true
	if _, err := manager.SetTaskWorkspaceView(context.Background(), testTaskID, view); !errors.Is(err, ErrOperationsPending) {
		t.Fatalf("gate preparation against active publication = %v, want pending", err)
	}
	gateManifest := manifest
	gateManifest.GateSnapshotOnly = true
	if _, err := manager.TaskWorkspaceManifestPage(context.Background(), testTaskID, gateManifest); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("gate snapshot against active publication = %v, want fenced", err)
	}
	if manager.taskWorkspacePublishing[testTaskID] != original || store.manifestCalls.Load() != 1 || store.blockCalls.Load() != 0 {
		t.Fatal("gate disturbed the existing publication or touched its manifest/block")
	}
	blockBytes := []byte("publisher's block")
	blockSum := sha256.Sum256(blockBytes)
	block := contract.TaskWorkspaceBlockRequest{ProtocolVersion: contract.ProtocolVersion, HostFence: fence,
		TaskID: testTaskID, WorkspaceID: manifest.WorkspaceID, BindingVersion: manifest.BindingVersion,
		InputRevision: manifest.InputRevision, WorkspaceCheckpointRevision: manifest.WorkspaceCheckpointRevision,
		InputManifestSHA256: manifest.InputManifestSHA256, ViewID: manifest.ViewID, ManifestSHA256: published.ManifestSHA256,
		SHA256: hex.EncodeToString(blockSum[:])}
	got, err := manager.ReadTaskWorkspaceBlock(context.Background(), testTaskID, block)
	if err != nil || string(got.Data) != string(blockBytes) || store.blockCalls.Load() != 1 {
		t.Fatalf("original publication block no longer available: result=%+v error=%v", got, err)
	}
	if _, err := manager.Submit(context.Background(), workspaceReadRequest(fence, "oreadg01")); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("publication did not retain its operation fence: %v", err)
	}
}

func TestProjectGateSnapshotScanFencesOperationsAndReleases(t *testing.T) {
	store := &projectGateSnapshotTestStore{started: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	manager, fence, _, manifest := projectGateSnapshotFixture(t, store, capabilityHandler{capability: "file.read", action: "read"})
	t.Cleanup(func() { release.Do(func() { close(store.release) }) })
	manifest.GateSnapshotOnly = true
	finished := make(chan error, 1)
	go func() {
		page, err := manager.TaskWorkspaceManifestPage(context.Background(), testTaskID, manifest)
		if err == nil && page.WorkspaceSnapshotSHA256 != strings.Repeat("b", 64) {
			err = errors.New("snapshot digest mismatch")
		}
		finished <- err
	}()
	select {
	case <-store.started:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot scan did not start")
	}
	if _, err := manager.Submit(context.Background(), workspaceReadRequest(fence, "oreadg02")); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("operation during gate scan = %v, want fenced", err)
	}
	release.Do(func() { close(store.release) })
	if err := <-finished; err != nil {
		t.Fatalf("gate scan failed: %v", err)
	}
	manager.mu.Lock()
	_, publishing := manager.taskWorkspacePublishing[testTaskID]
	advancing := manager.taskWorkspaceAdvancing[testTaskID]
	manager.mu.Unlock()
	if publishing || advancing {
		t.Fatal("successful gate snapshot left a publication or scan fence")
	}
	if _, err := manager.Submit(context.Background(), workspaceReadRequest(fence, "oreadg03")); err != nil {
		t.Fatalf("ordinary operation remained blocked after gate scan: %v", err)
	}
}

type projectGateBlockingHandler struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
}

func (*projectGateBlockingHandler) Capability() string { return "shell.exec" }
func (*projectGateBlockingHandler) Action() string     { return "run" }
func (h *projectGateBlockingHandler) Execute(ctx context.Context, _ contract.ExecuteRequest) (json.RawMessage, error) {
	h.startOnce.Do(func() { close(h.started) })
	select {
	case <-h.release:
		return json.RawMessage(`{"exit_code":0}`), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (*projectGateBlockingHandler) Stop(context.Context, contract.Operation) (StopResult, error) {
	return StopResult{VerifiedStopped: true}, nil
}

func TestProjectGateExecutionFencesOtherOperationsAndPreservesReplay(t *testing.T) {
	handler := &projectGateBlockingHandler{started: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	manager, fence, _, manifest := projectGateSnapshotFixture(t, &projectGateSnapshotTestStore{}, handler,
		capabilityHandler{capability: "file.read", action: "read"})
	t.Cleanup(func() { release.Do(func() { close(handler.release) }) })
	gate := workspaceReadRequest(fence, "ogateg01")
	gate.Capability, gate.Action = "shell.exec", "run"
	gate.Arguments = json.RawMessage(`{"workspace_id":"w1234567","command":"go build ./..."}`)
	bindProjectGatePreflight(t, &gate, ".")
	gate.WorkspaceViewID = manifest.ViewID
	first, err := manager.Submit(context.Background(), gate)
	if err != nil {
		t.Fatalf("submit gate: %v", err)
	}
	select {
	case <-handler.started:
	case <-time.After(5 * time.Second):
		t.Fatal("gate did not start")
	}
	if _, err := manager.Submit(context.Background(), workspaceReadRequest(fence, "oreadg04")); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("operation during gate = %v, want fenced", err)
	}
	replay, err := manager.Submit(context.Background(), gate)
	if err != nil || replay.OperationID != first.OperationID || replay.Status != first.Status {
		t.Fatalf("original gate replay = %+v, %v, initial %+v", replay, err, first)
	}
	changed := gate
	changed.Arguments = json.RawMessage(`{"workspace_id":"w1234567","command":"different"}`)
	if _, err := manager.Submit(context.Background(), changed); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("changed replay = %v, want operation conflict", err)
	}
	release.Do(func() { close(handler.release) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		op, err := manager.QueryOperation(contract.ProtocolVersion, gate.OperationID, contract.OperationQuery{HostFence: fence, TaskID: testTaskID, LeaseVersion: 1})
		if err != nil {
			t.Fatal(err)
		}
		if !isPending(op.Status) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gate did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := manager.Submit(context.Background(), workspaceReadRequest(fence, "oreadg05")); err != nil {
		t.Fatalf("ordinary operation remained fenced after gate completed: %v", err)
	}
}

type projectGateBlockingReadHandler struct{ *projectGateBlockingHandler }

func (*projectGateBlockingReadHandler) Capability() string { return "file.read" }
func (*projectGateBlockingReadHandler) Action() string     { return "read" }

func TestProjectGateWaitsForExistingOperationWithoutBreakingReplay(t *testing.T) {
	reader := &projectGateBlockingReadHandler{&projectGateBlockingHandler{started: make(chan struct{}), release: make(chan struct{})}}
	var release sync.Once
	store := &projectGateSnapshotTestStore{}
	manager, fence, _, manifest := projectGateSnapshotFixture(t, store, reader,
		capabilityHandler{capability: "shell.exec", action: "run"})
	t.Cleanup(func() { release.Do(func() { close(reader.release) }) })
	original := workspaceReadRequest(fence, "oreadg06")
	initial, err := manager.Submit(context.Background(), original)
	if err != nil {
		t.Fatalf("submit original operation: %v", err)
	}
	select {
	case <-reader.started:
	case <-time.After(5 * time.Second):
		t.Fatal("original operation did not start")
	}
	manifest.GateSnapshotOnly = true
	if _, err := manager.TaskWorkspaceManifestPage(context.Background(), testTaskID, manifest); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("snapshot while operation is active = %v, want fenced", err)
	}
	if store.manifestCalls.Load() != 0 {
		t.Fatal("snapshot scanned while existing operation was active")
	}
	gate := workspaceReadRequest(fence, "ogateg02")
	gate.Capability, gate.Action = "shell.exec", "run"
	gate.Arguments = json.RawMessage(`{"workspace_id":"w1234567","command":"go build ./..."}`)
	bindProjectGatePreflight(t, &gate, ".")
	if _, err := manager.Submit(context.Background(), gate); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("gate while operation is active = %v, want fenced", err)
	}
	replayed, err := manager.Submit(context.Background(), original)
	if err != nil || replayed.OperationID != initial.OperationID || replayed.Status != initial.Status {
		t.Fatalf("original operation replay = %+v, %v, initial %+v", replayed, err, initial)
	}
	release.Do(func() { close(reader.release) })
}

func TestProjectGateSnapshotCancellationReleasesScanFence(t *testing.T) {
	store := &projectGateSnapshotTestStore{started: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	manager, fence, _, manifest := projectGateSnapshotFixture(t, store, capabilityHandler{capability: "file.read", action: "read"})
	t.Cleanup(func() { release.Do(func() { close(store.release) }) })
	manifest.GateSnapshotOnly = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, err := manager.TaskWorkspaceManifestPage(ctx, testTaskID, manifest); finished <- err }()
	select {
	case <-store.started:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot scan did not start")
	}
	cancel()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("cancelled snapshot was accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled snapshot did not return")
	}
	manager.mu.Lock()
	_, publishing := manager.taskWorkspacePublishing[testTaskID]
	advancing := manager.taskWorkspaceAdvancing[testTaskID]
	manager.mu.Unlock()
	if publishing || advancing {
		t.Fatal("cancelled snapshot left a fence")
	}
	if _, err := manager.Submit(context.Background(), workspaceReadRequest(fence, "oreadg07")); err != nil {
		t.Fatalf("ordinary operation remained blocked after snapshot cancellation: %v", err)
	}
}
