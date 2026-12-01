package runtimecore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"morde-runtime/contract"
)

type workspaceExportTestStore struct {
	testTaskWorkspaceViewStore
	block          []byte
	wrongInputHash bool
}

func (s *workspaceExportTestStore) ExportTaskWorkspaceManifestPage(_ context.Context, request contract.TaskWorkspaceManifestRequest) (contract.TaskWorkspaceManifestResponse, error) {
	input := request.InputManifestSHA256
	if s.wrongInputHash {
		input = strings.Repeat("f", 64)
	}
	return contract.TaskWorkspaceManifestResponse{TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
		BindingVersion: request.BindingVersion, InputRevision: request.InputRevision,
		WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision, InputManifestSHA256: input,
		ViewID: request.ViewID, ManifestSHA256: strings.Repeat("a", 64)}, nil
}

func (s *workspaceExportTestStore) ReadTaskWorkspaceBlock(context.Context, string, string, string, string) ([]byte, error) {
	return s.block, nil
}

func TestTaskWorkspaceExportRequiresPinnedManifestAndVerifiedBlock(t *testing.T) {
	manager, fence := openManager(t, 1)
	store := &workspaceExportTestStore{block: []byte("synthetic workspace data")}
	manager.taskWorkspaceViewStore = store
	if _, err := manager.SetControl(contract.SetControlRequest{ProtocolVersion: contract.ProtocolVersion, HostFence: fence, Mode: contract.ModeAI}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.SetWorkspaceBindings(context.Background(), bindingSnapshot(fence, contract.WorkspaceBinding{
		WorkspaceID: "w1234567", BindingVersion: 1, Directory: "w1234567",
	})); err != nil {
		t.Fatal(err)
	}
	registerTestTaskWorkspaceView(t, manager, fence)
	manifestRequest := contract.TaskWorkspaceManifestRequest{ProtocolVersion: contract.ProtocolVersion, HostFence: fence,
		TaskID: testTaskID, WorkspaceID: "w1234567", BindingVersion: 1, InputRevision: 0,
		WorkspaceCheckpointRevision: 0, InputManifestSHA256: strings.Repeat("0", 64),
		ViewID: manager.taskWorkspaceViews[testTaskID].viewID, Limit: 10}
	digest := sha256.Sum256(store.block)
	blockRequest := contract.TaskWorkspaceBlockRequest{ProtocolVersion: contract.ProtocolVersion, HostFence: fence,
		TaskID: testTaskID, WorkspaceID: "w1234567", BindingVersion: 1, InputRevision: 0,
		WorkspaceCheckpointRevision: 0, InputManifestSHA256: manifestRequest.InputManifestSHA256,
		ViewID: manifestRequest.ViewID, ManifestSHA256: strings.Repeat("a", 64), SHA256: hex.EncodeToString(digest[:])}
	if _, err := manager.ReadTaskWorkspaceBlock(context.Background(), testTaskID, blockRequest); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("read without pinned manifest returned %v", err)
	}
	page, err := manager.TaskWorkspaceManifestPage(context.Background(), testTaskID, manifestRequest)
	if err != nil || page.ManifestSHA256 != blockRequest.ManifestSHA256 || page.HostFence != fence {
		t.Fatalf("pin manifest: page=%+v err=%v", page, err)
	}
	block, err := manager.ReadTaskWorkspaceBlock(context.Background(), testTaskID, blockRequest)
	if err != nil || string(block.Data) != string(store.block) || block.SHA256 != blockRequest.SHA256 {
		t.Fatalf("read pinned block: block=%+v err=%v", block, err)
	}
	otherManifest := blockRequest
	otherManifest.ManifestSHA256 = strings.Repeat("b", 64)
	if _, err := manager.ReadTaskWorkspaceBlock(context.Background(), testTaskID, otherManifest); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("read from another manifest returned %v", err)
	}
	stale := blockRequest
	stale.ControlVersion++
	if _, err := manager.ReadTaskWorkspaceBlock(context.Background(), testTaskID, stale); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("read with stale fence returned %v", err)
	}
	store.block = []byte("tampered")
	if _, err := manager.ReadTaskWorkspaceBlock(context.Background(), testTaskID, blockRequest); !errors.Is(err, ErrRuntimeStateUnavailable) {
		t.Fatalf("read of changed block returned %v", err)
	}
	store.wrongInputHash = true
	if _, err := manager.TaskWorkspaceManifestPage(context.Background(), testTaskID, manifestRequest); !errors.Is(err, ErrRuntimeStateUnavailable) {
		t.Fatalf("manifest with a different input identity returned %v", err)
	}
}
