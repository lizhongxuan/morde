package runtimefiles

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"morde-runtime/contract"
	mordesync "morde-sync"
)

const (
	maxTaskViewFiles                    = 100_000
	maxTaskViewBytes              int64 = 5 << 30
	maxTaskViewManifestBytes            = 16 << 20
	taskWorkspaceContentDirectory       = "workspace"
)

var ErrTaskWorkspaceView = errors.New("Task Workspace view unavailable")

type taskManifestChunk struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

type taskManifestFile struct {
	Path          string                        `json:"path"`
	Kind          string                        `json:"kind,omitempty"`
	SymlinkTarget string                        `json:"symlink_target,omitempty"`
	HardlinkTo    string                        `json:"hardlink_to,omitempty"`
	SizeBytes     int64                         `json:"size_bytes"`
	SHA256        string                        `json:"sha256"`
	Mode          uint32                        `json:"mode"`
	ModTimeNS     *int64                        `json:"mod_time_ns,omitempty"`
	MetadataKnown bool                          `json:"metadata_known,omitempty"`
	Xattrs        []mordesync.ExtendedAttribute `json:"xattrs,omitempty"`
	ACL           *mordesync.NativeACL          `json:"acl,omitempty"`
	Chunks        []taskManifestChunk           `json:"chunks"`
}

type taskManifestDirectory struct {
	Path          string                        `json:"path"`
	Mode          *uint32                       `json:"mode,omitempty"`
	ModTimeNS     *int64                        `json:"mod_time_ns,omitempty"`
	MetadataKnown bool                          `json:"metadata_known,omitempty"`
	Xattrs        []mordesync.ExtendedAttribute `json:"xattrs,omitempty"`
	ACL           *mordesync.NativeACL          `json:"acl,omitempty"`
}

type taskManifestFileV1 struct {
	Path      string              `json:"path"`
	SizeBytes int64               `json:"size_bytes"`
	SHA256    string              `json:"sha256"`
	Mode      uint32              `json:"mode"`
	Chunks    []taskManifestChunk `json:"chunks"`
}

type taskManifestFileV2 struct {
	Path          string              `json:"path"`
	Kind          string              `json:"kind,omitempty"`
	SymlinkTarget string              `json:"symlink_target,omitempty"`
	SizeBytes     int64               `json:"size_bytes"`
	SHA256        string              `json:"sha256"`
	Mode          uint32              `json:"mode"`
	Chunks        []taskManifestChunk `json:"chunks"`
}

type taskManifestFileV3 struct {
	Path          string              `json:"path"`
	Kind          string              `json:"kind"`
	SymlinkTarget string              `json:"symlink_target,omitempty"`
	HardlinkTo    string              `json:"hardlink_to,omitempty"`
	SizeBytes     int64               `json:"size_bytes"`
	SHA256        string              `json:"sha256"`
	Mode          uint32              `json:"mode"`
	ModTimeNS     *int64              `json:"mod_time_ns,omitempty"`
	Chunks        []taskManifestChunk `json:"chunks"`
}

type taskManifestFileV4 struct {
	Path          string                        `json:"path"`
	Kind          string                        `json:"kind,omitempty"`
	SymlinkTarget string                        `json:"symlink_target,omitempty"`
	HardlinkTo    string                        `json:"hardlink_to,omitempty"`
	SizeBytes     int64                         `json:"size_bytes"`
	SHA256        string                        `json:"sha256"`
	Mode          uint32                        `json:"mode"`
	ModTimeNS     *int64                        `json:"mod_time_ns,omitempty"`
	MetadataKnown bool                          `json:"metadata_known,omitempty"`
	Xattrs        []mordesync.ExtendedAttribute `json:"xattrs,omitempty"`
	ACL           *mordesync.NativeACL          `json:"acl,omitempty"`
	Chunks        []taskManifestChunk           `json:"chunks"`
}

type persistedTaskView struct {
	HostID                      string `json:"host_id"`
	TaskID                      string `json:"task_id"`
	WorkspaceID                 string `json:"workspace_id"`
	BindingVersion              int64  `json:"binding_version"`
	InputRevision               int64  `json:"input_revision"`
	WorkspaceCheckpointRevision int64  `json:"workspace_checkpoint_revision"`
	ManifestSHA256              string `json:"manifest_sha256"`
	ViewID                      string `json:"view_id"`
	Role                        string `json:"role,omitempty"`
	SourceViewID                string `json:"source_view_id,omitempty"`
	SourceSnapshotSHA256        string `json:"source_snapshot_sha256,omitempty"`
	PairingReceiptSHA256        string `json:"pairing_receipt_sha256,omitempty"`
	BaselineSnapshotSHA256      string `json:"baseline_snapshot_sha256,omitempty"`
}

func ensurePrivateDirectory(directory string) error {
	parent := filepath.Dir(directory)
	parentInfo, err := os.Lstat(parent)
	parentMode := os.FileMode(0)
	if err == nil {
		parentMode = parentInfo.Mode()
	}
	// The Host Workspace mount is group-writable for gem; sticky prevents gem from replacing this root-owned child.
	groupWritableWithoutSticky := parentMode.Perm()&0o020 != 0 && parentMode&os.ModeSticky == 0
	if err != nil || !parentInfo.IsDir() || parentMode&os.ModeSymlink != 0 || parentMode.Perm()&0o002 != 0 || groupWritableWithoutSticky {
		return ErrInvalidWorkspace
	}
	if stat, ok := parentInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Geteuid()) {
		return ErrInvalidWorkspace
	}
	if err := os.Mkdir(directory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return ErrInvalidWorkspace
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return ErrInvalidWorkspace
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Geteuid()) {
		return ErrInvalidWorkspace
	}
	return nil
}

func validTaskViewID(value string) bool {
	if len(value) != 65 || value[0] != 'v' {
		return false
	}
	for _, char := range value[1:] {
		if !(char >= '0' && char <= '9') && !(char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func validTaskWorkspaceDirectory(taskID, viewID string) bool {
	return len(taskID) == 8 && taskID[0] == 'q' && validIdentifierTail(taskID[1:]) && validTaskViewID(viewID)
}

func validIdentifierTail(value string) bool {
	for _, char := range value {
		if !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') {
			return false
		}
	}
	return true
}

// PrepareTaskWorkspaceView copies only a server-identified Host Workspace
// snapshot into the Runtime's private persistent view root.
func (w *Workspace) PrepareTaskWorkspaceView(ctx context.Context, hostID, taskID, workspaceDirectory, viewID string, bindingVersion, inputRevision, checkpointRevision int64, manifestSHA256 string) error {
	if ctx == nil || !validTaskWorkspaceDirectory(taskID, viewID) || !validWorkspaceDirectory(workspaceDirectory) || !validHostDirectory(hostID) || bindingVersion < 1 || inputRevision < 0 || checkpointRevision < inputRevision || !isLowerSHA256(manifestSHA256) || w.taskRoot == nil {
		return ErrTaskWorkspaceView
	}
	w.taskViewMu.Lock()
	defer w.taskViewMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := w.taskRoot.Lstat(taskWorkspaceDeletionTombstoneName(taskID)); err == nil || !errors.Is(err, os.ErrNotExist) {
		return ErrTaskWorkspaceView
	}

	taskInfo, err := w.taskRoot.Lstat(taskID)
	if errors.Is(err, os.ErrNotExist) {
		if err := w.taskRoot.Mkdir(taskID, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return ErrTaskWorkspaceView
		}
		taskInfo, err = w.taskRoot.Lstat(taskID)
	}
	if err != nil || !taskInfo.IsDir() || taskInfo.Mode()&os.ModeSymlink != 0 || taskInfo.Mode().Perm() != 0o700 {
		return ErrTaskWorkspaceView
	}
	taskRoot, err := openWorkspaceRoot(w.taskRoot, taskID, taskInfo)
	if err != nil {
		return ErrTaskWorkspaceView
	}
	defer taskRoot.Close()

	persisted := persistedTaskView{
		HostID: hostID, TaskID: taskID, WorkspaceID: workspaceDirectory, BindingVersion: bindingVersion,
		InputRevision: inputRevision, WorkspaceCheckpointRevision: checkpointRevision,
		ManifestSHA256: manifestSHA256, ViewID: viewID,
	}
	metadata, hasMetadata, err := readTaskViewMetadata(taskRoot, viewID)
	if err != nil || hasMetadata && (metadata.HostID != persisted.HostID || metadata.TaskID != persisted.TaskID ||
		metadata.WorkspaceID != persisted.WorkspaceID || metadata.BindingVersion != persisted.BindingVersion ||
		metadata.InputRevision != persisted.InputRevision || metadata.ManifestSHA256 != persisted.ManifestSHA256 ||
		metadata.ViewID != persisted.ViewID || metadata.Role != "" || metadata.WorkspaceCheckpointRevision > persisted.WorkspaceCheckpointRevision) {
		return ErrTaskWorkspaceView
	}
	viewInfo, err := taskRoot.Lstat(viewID)
	if err == nil {
		if !viewInfo.IsDir() || viewInfo.Mode()&os.ModeSymlink != 0 {
			return ErrTaskWorkspaceView
		}
		if hasMetadata && viewInfo.Mode().Perm() == 0o770 && ownedBy(viewInfo, w.taskViewUID) {
			if metadata.WorkspaceCheckpointRevision < persisted.WorkspaceCheckpointRevision {
				return writeTaskViewMetadata(taskRoot, persisted)
			}
			return nil
		}
		// A crash before writing the sidecar leaves only an initial, unexposed
		// tree. Revalidate it before installing the durable identity record.
		if hasMetadata {
			return ErrTaskWorkspaceView
		}
		_, existingDigest, scanErr := scanTaskWorkspace(ctx, filepath.Join(w.taskRootPath, taskID, viewID, taskWorkspaceContentDirectory))
		if scanErr != nil || existingDigest != manifestSHA256 || viewInfo.Mode().Perm() != 0o770 || !ownedBy(viewInfo, w.taskViewUID) {
			return ErrTaskWorkspaceView
		}
		return writeTaskViewMetadata(taskRoot, persisted)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return ErrTaskWorkspaceView
	}
	entries, err := taskRoot.Open(".")
	if err != nil {
		return ErrTaskWorkspaceView
	}
	otherEntries, readErr := entries.ReadDir(-1)
	_ = entries.Close()
	if readErr != nil {
		return ErrTaskWorkspaceView
	}
	for _, entry := range otherEntries {
		if entry.IsDir() && entry.Name() != ".stage-"+viewID && entry.Name() != viewID {
			if !validTaskViewID(entry.Name()) || !w.validatePersistedBaseline(ctx, taskRoot, taskID, entry.Name(), workspaceDirectory, hostID, bindingVersion, inputRevision, manifestSHA256) {
				return ErrTaskWorkspaceView
			}
		}
		if strings.HasSuffix(entry.Name(), ".json") && entry.Name() != viewID+".json" {
			baselineID := strings.TrimSuffix(entry.Name(), ".json")
			if !validTaskViewID(baselineID) || !w.validatePersistedBaseline(ctx, taskRoot, taskID, baselineID, workspaceDirectory, hostID, bindingVersion, inputRevision, manifestSHA256) {
				return ErrTaskWorkspaceView
			}
		}
	}

	sourcePath := filepath.Join(w.rootPath, workspaceDirectory)
	sourceInfo, err := w.root.Lstat(workspaceDirectory)
	if err != nil || !sourceInfo.IsDir() || sourceInfo.Mode()&os.ModeSymlink != 0 {
		return ErrTaskWorkspaceView
	}
	sourceRoot, err := openWorkspaceRoot(w.root, workspaceDirectory, sourceInfo)
	if err != nil {
		return ErrTaskWorkspaceView
	}
	defer sourceRoot.Close()
	manifest, sourceDigest, err := scanTaskWorkspace(ctx, sourcePath)
	if err != nil || !taskManifestMatchesInputSnapshot(manifest, sourceDigest, manifestSHA256) {
		return ErrTaskWorkspaceView
	}

	stageName := ".stage-" + viewID
	_ = taskRoot.RemoveAll(stageName)
	if err := taskRoot.Mkdir(stageName, 0o700); err != nil {
		return ErrTaskWorkspaceView
	}
	stageInfo, err := taskRoot.Lstat(stageName)
	if err != nil || !stageInfo.IsDir() || stageInfo.Mode()&os.ModeSymlink != 0 {
		_ = taskRoot.RemoveAll(stageName)
		return ErrTaskWorkspaceView
	}
	stageRoot, err := openWorkspaceRoot(taskRoot, stageName, stageInfo)
	if err != nil {
		_ = taskRoot.RemoveAll(stageName)
		return ErrTaskWorkspaceView
	}
	if err := stageRoot.Mkdir(taskWorkspaceContentDirectory, 0o700); err != nil {
		_ = stageRoot.Close()
		_ = taskRoot.RemoveAll(stageName)
		return ErrTaskWorkspaceView
	}
	contentInfo, err := stageRoot.Lstat(taskWorkspaceContentDirectory)
	if err != nil || !contentInfo.IsDir() || contentInfo.Mode()&os.ModeSymlink != 0 {
		_ = stageRoot.Close()
		_ = taskRoot.RemoveAll(stageName)
		return ErrTaskWorkspaceView
	}
	contentRoot, err := openWorkspaceRoot(stageRoot, taskWorkspaceContentDirectory, contentInfo)
	if err != nil {
		_ = stageRoot.Close()
		_ = taskRoot.RemoveAll(stageName)
		return ErrTaskWorkspaceView
	}
	stagePath := filepath.Join(w.taskRootPath, taskID, stageName)
	contentPath := filepath.Join(stagePath, taskWorkspaceContentDirectory)
	copyErr := copyTaskManifest(ctx, sourceRoot, contentRoot, contentPath, manifest, w.taskViewUID, w.taskViewGID)
	if copyErr == nil {
		_, copiedDigest, scanErr := scanTaskWorkspace(ctx, contentPath)
		if scanErr != nil || copiedDigest != sourceDigest {
			copyErr = ErrTaskWorkspaceView
		}
	}
	if copyErr == nil {
		copyErr = stageRoot.Chown(".", int(w.taskViewUID), int(w.taskViewGID))
	}
	if copyErr == nil {
		copyErr = stageRoot.Chmod(".", 0o770|os.ModeSetgid)
	}
	if copyErr == nil {
		_, currentSourceDigest, err := scanTaskWorkspace(ctx, sourcePath)
		if err != nil || currentSourceDigest != sourceDigest {
			copyErr = ErrTaskWorkspaceView
		}
	}
	closeErr := errors.Join(contentRoot.Close(), stageRoot.Close())
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = taskRoot.RemoveAll(stageName)
		return ErrTaskWorkspaceView
	}
	if err := taskRoot.Rename(stageName, viewID); err != nil {
		_ = taskRoot.RemoveAll(stageName)
		return ErrTaskWorkspaceView
	}
	return writeTaskViewMetadata(taskRoot, persisted)
}

// PinTaskWorkspaceBaselineView makes one durable, immutable copy of the
// currently registered candidate view. The source snapshot check happens
// before and after copying; the baseline is separately sealed for the Runtime
// Trusted Go runner.
func (w *Workspace) PinTaskWorkspaceBaselineView(ctx context.Context, request contract.PinTaskWorkspaceBaselineViewRequest) (contract.PinTaskWorkspaceBaselineViewResponse, error) {
	if ctx == nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	if !contract.ValidPinTaskWorkspaceBaselineViewRequest(request, request.TaskID) || w.taskRoot == nil || os.Geteuid() != 0 {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	baselineID, err := taskWorkspaceBaselineViewID(request)
	if err != nil || baselineID == request.SourceViewID {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	w.taskViewMu.Lock()
	defer w.taskViewMu.Unlock()
	if err := ctx.Err(); err != nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, err
	}
	if _, err := w.taskRoot.Lstat(taskWorkspaceDeletionTombstoneName(request.TaskID)); err == nil || !errors.Is(err, os.ErrNotExist) {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	taskInfo, err := w.taskRoot.Lstat(request.TaskID)
	if err != nil || !taskInfo.IsDir() || taskInfo.Mode()&os.ModeSymlink != 0 || taskInfo.Mode().Perm() != 0o700 || !ownedBy(taskInfo, 0) {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	taskRoot, err := openWorkspaceRoot(w.taskRoot, request.TaskID, taskInfo)
	if err != nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	defer taskRoot.Close()

	sourceMetadata, hasSourceMetadata, err := readTaskViewMetadata(taskRoot, request.SourceViewID)
	if err != nil || !hasSourceMetadata || sourceMetadata.Role != "" || sourceMetadata.HostID != request.HostID ||
		sourceMetadata.TaskID != request.TaskID || sourceMetadata.WorkspaceID != request.WorkspaceID ||
		sourceMetadata.BindingVersion != request.BindingVersion || sourceMetadata.InputRevision != request.InputRevision ||
		sourceMetadata.WorkspaceCheckpointRevision < request.WorkspaceCheckpointRevision ||
		sourceMetadata.ManifestSHA256 != request.InputManifestSHA256 || sourceMetadata.ViewID != request.SourceViewID {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	sourceInfo, err := taskRoot.Lstat(request.SourceViewID)
	if err != nil || !sourceInfo.IsDir() || sourceInfo.Mode()&os.ModeSymlink != 0 ||
		sourceInfo.Mode().Perm() != 0o770 || !ownedBy(sourceInfo, w.taskViewUID) {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	sourceRoot, err := openWorkspaceRoot(taskRoot, request.SourceViewID, sourceInfo)
	if err != nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	defer sourceRoot.Close()
	if err := w.rejectOtherBaselineViews(ctx, taskRoot, request.TaskID, baselineID, request); err != nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, err
	}
	persisted := persistedTaskView{
		HostID: request.HostID, TaskID: request.TaskID, WorkspaceID: request.WorkspaceID,
		BindingVersion: request.BindingVersion, InputRevision: request.InputRevision,
		WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision, ManifestSHA256: request.InputManifestSHA256,
		ViewID: baselineID, Role: "baseline", SourceViewID: request.SourceViewID,
		SourceSnapshotSHA256: request.SourceSnapshotSHA256, PairingReceiptSHA256: request.PairingReceiptSHA256,
	}
	if existing, exists, readErr := readTaskViewMetadata(taskRoot, baselineID); readErr != nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	} else if exists {
		if !sameBaselineIdentity(existing, persisted) || !w.validateSealedBaseline(ctx, taskRoot, existing) {
			return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
		}
		return baselineViewResponse(request, existing.BaselineSnapshotSHA256, baselineID, true), nil
	}
	if sourceMetadata.WorkspaceCheckpointRevision != request.WorkspaceCheckpointRevision {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	sourceManifest, sourceSnapshot, err := scanWorkspaceSnapshot(ctx, sourceRoot)
	if err != nil || sourceSnapshot != request.SourceSnapshotSHA256 {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	if _, err := taskRoot.Lstat(baselineID); err == nil || !errors.Is(err, os.ErrNotExist) {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}

	stageName := ".stage-" + baselineID
	if err := taskRoot.Mkdir(stageName, 0o700); err != nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	stageInfo, err := taskRoot.Lstat(stageName)
	if err != nil || !stageInfo.IsDir() || stageInfo.Mode()&os.ModeSymlink != 0 || stageInfo.Mode().Perm() != 0o700 {
		_ = taskRoot.RemoveAll(stageName)
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	stageRoot, err := openWorkspaceRoot(taskRoot, stageName, stageInfo)
	if err != nil {
		_ = taskRoot.RemoveAll(stageName)
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	copyErr := copyTaskManifest(ctx, sourceRoot, stageRoot, filepath.Join(w.taskRootPath, request.TaskID, stageName), sourceManifest, 0, w.taskViewGID)
	if copyErr == nil {
		copyErr = sealTaskWorkspaceTree(stageRoot, w.taskViewGID)
	}
	baselineSnapshot := ""
	if copyErr == nil {
		_, baselineSnapshot, copyErr = scanWorkspaceSnapshot(ctx, stageRoot)
	}
	if copyErr == nil {
		var currentSourceSnapshot string
		_, currentSourceSnapshot, copyErr = scanWorkspaceSnapshot(ctx, sourceRoot)
		if copyErr == nil && currentSourceSnapshot != request.SourceSnapshotSHA256 {
			copyErr = ErrTaskWorkspaceView
		}
	}
	closeErr := stageRoot.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil || !isLowerSHA256(baselineSnapshot) {
		_ = taskRoot.RemoveAll(stageName)
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	persisted.BaselineSnapshotSHA256 = baselineSnapshot
	if err := taskRoot.Rename(stageName, baselineID); err != nil {
		_ = taskRoot.RemoveAll(stageName)
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	if err := writeTaskViewMetadata(taskRoot, persisted); err != nil {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	if !w.validateSealedBaseline(ctx, taskRoot, persisted) {
		return contract.PinTaskWorkspaceBaselineViewResponse{}, ErrTaskWorkspaceView
	}
	return baselineViewResponse(request, baselineSnapshot, baselineID, false), nil
}

// RestoreTaskWorkspaceBaselineView revalidates persisted baseline metadata and
// the sealed tree when Runtime re-registers a candidate after restart.
func (w *Workspace) RestoreTaskWorkspaceBaselineView(ctx context.Context, request contract.SetTaskWorkspaceViewRequest, sourceViewID string) (contract.TaskWorkspaceBaselineViewIdentity, bool, error) {
	if ctx == nil || w.taskRoot == nil || !validTaskWorkspaceDirectory(request.TaskID, sourceViewID) {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
	}
	if os.Geteuid() != 0 {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, nil
	}
	w.taskViewMu.Lock()
	defer w.taskViewMu.Unlock()
	if err := ctx.Err(); err != nil {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, err
	}
	taskInfo, err := w.taskRoot.Lstat(request.TaskID)
	if err != nil || !taskInfo.IsDir() || taskInfo.Mode()&os.ModeSymlink != 0 || taskInfo.Mode().Perm() != 0o700 || !ownedBy(taskInfo, 0) {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
	}
	taskRoot, err := openWorkspaceRoot(w.taskRoot, request.TaskID, taskInfo)
	if err != nil {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
	}
	defer taskRoot.Close()

	candidate, exists, err := readTaskViewMetadata(taskRoot, sourceViewID)
	if err != nil || !exists || candidate.Role != "" || candidate.HostID != request.HostID || candidate.TaskID != request.TaskID ||
		candidate.WorkspaceID != request.WorkspaceID || candidate.BindingVersion != request.BindingVersion ||
		candidate.InputRevision != request.InputRevision || candidate.WorkspaceCheckpointRevision != request.WorkspaceCheckpointRevision ||
		candidate.ManifestSHA256 != request.ManifestSHA256 || candidate.ViewID != sourceViewID {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
	}
	entries, err := readTaskRootDir(taskRoot, ".")
	if err != nil {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
	}
	var baseline *persistedTaskView
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		viewID := strings.TrimSuffix(name, ".json")
		if !validTaskViewID(viewID) {
			return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
		}
		metadata, found, readErr := readTaskViewMetadata(taskRoot, viewID)
		if readErr != nil {
			return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
		}
		if !found || viewID == sourceViewID {
			continue
		}
		if metadata.Role != "baseline" || baseline != nil {
			return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
		}
		baseline = &metadata
	}
	if baseline == nil {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, nil
	}
	if baseline.HostID != request.HostID || baseline.TaskID != request.TaskID || baseline.WorkspaceID != request.WorkspaceID ||
		baseline.BindingVersion != request.BindingVersion || baseline.InputRevision != request.InputRevision ||
		baseline.WorkspaceCheckpointRevision > request.WorkspaceCheckpointRevision || baseline.ManifestSHA256 != request.ManifestSHA256 ||
		baseline.SourceViewID != sourceViewID || !w.validateSealedBaseline(ctx, taskRoot, *baseline) {
		return contract.TaskWorkspaceBaselineViewIdentity{}, false, ErrTaskWorkspaceView
	}
	return contract.TaskWorkspaceBaselineViewIdentity{
		TaskID: baseline.TaskID, WorkspaceID: baseline.WorkspaceID, BindingVersion: baseline.BindingVersion,
		InputRevision: baseline.InputRevision, WorkspaceCheckpointRevision: baseline.WorkspaceCheckpointRevision,
		InputManifestSHA256: baseline.ManifestSHA256, SourceViewID: baseline.SourceViewID,
		SourceSnapshotSHA256: baseline.SourceSnapshotSHA256, PairingReceiptSHA256: baseline.PairingReceiptSHA256,
		BaselineViewID: baseline.ViewID, BaselineSnapshotSHA256: baseline.BaselineSnapshotSHA256, ReadOnly: true,
	}, true, nil
}

func taskWorkspaceBaselineViewID(request contract.PinTaskWorkspaceBaselineViewRequest) (string, error) {
	identity := struct {
		Version              string `json:"version"`
		HostID               string `json:"host_id"`
		TaskID               string `json:"task_id"`
		WorkspaceID          string `json:"workspace_id"`
		BindingVersion       int64  `json:"binding_version"`
		InputRevision        int64  `json:"input_revision"`
		CheckpointRevision   int64  `json:"workspace_checkpoint_revision"`
		InputManifestSHA256  string `json:"input_manifest_sha256"`
		SourceViewID         string `json:"source_view_id"`
		SourceSnapshotSHA256 string `json:"source_snapshot_sha256"`
		PairingReceiptSHA256 string `json:"pairing_receipt_sha256"`
	}{"morde-task-workspace-baseline-view/v1", request.HostID, request.TaskID, request.WorkspaceID,
		request.BindingVersion, request.InputRevision, request.WorkspaceCheckpointRevision, request.InputManifestSHA256,
		request.SourceViewID, request.SourceSnapshotSHA256, request.PairingReceiptSHA256}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return "v" + hex.EncodeToString(digest[:]), nil
}

func scanWorkspaceSnapshot(ctx context.Context, root *os.Root) (mordesync.Manifest, string, error) {
	manifest, _, err := scanTaskWorkspaceRoot(ctx, root)
	if err != nil {
		return mordesync.Manifest{}, "", ErrTaskWorkspaceView
	}
	digest, err := mordesync.TaskWorkspaceSnapshotSHA256(manifest)
	if err != nil {
		return mordesync.Manifest{}, "", ErrTaskWorkspaceView
	}
	return manifest, digest, nil
}

func sealTaskWorkspaceTree(root *os.Root, group uint32) error {
	if root == nil {
		return ErrTaskWorkspaceView
	}
	if err := sealTaskWorkspaceDirectory(root, ".", group); err != nil {
		return err
	}
	return nil
}

func sealTaskWorkspaceDirectory(root *os.Root, directory string, group uint32) error {
	entries, err := readTaskRootDir(root, directory)
	if err != nil {
		return ErrTaskWorkspaceView
	}
	for _, entry := range entries {
		name := filepath.Join(directory, entry.Name())
		info, err := root.Lstat(name)
		if err != nil {
			return ErrTaskWorkspaceView
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if err := root.Lchown(name, 0, int(group)); err != nil {
				return ErrTaskWorkspaceView
			}
		case info.IsDir():
			child, err := root.OpenRoot(name)
			if err != nil {
				return ErrTaskWorkspaceView
			}
			childErr := sealTaskWorkspaceDirectory(child, ".", group)
			closeErr := child.Close()
			if childErr != nil || closeErr != nil || root.Chown(name, 0, int(group)) != nil || root.Chmod(name, sealedTaskDirectoryMode(info.Mode())) != nil {
				return ErrTaskWorkspaceView
			}
		case info.Mode().IsRegular():
			if root.Chown(name, 0, int(group)) != nil || root.Chmod(name, sealedTaskFileMode(info.Mode())) != nil {
				return ErrTaskWorkspaceView
			}
		default:
			return ErrTaskWorkspaceView
		}
	}
	info, err := root.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || root.Chown(directory, 0, int(group)) != nil || root.Chmod(directory, sealedTaskDirectoryMode(info.Mode())) != nil {
		return ErrTaskWorkspaceView
	}
	return nil
}

func sealedTaskDirectoryMode(mode os.FileMode) os.FileMode {
	return mode.Perm()&0o555 | 0o550
}

func sealedTaskFileMode(mode os.FileMode) os.FileMode {
	return mode.Perm()&0o555 | 0o440
}

func (w *Workspace) validateSealedBaseline(ctx context.Context, taskRoot *os.Root, metadata persistedTaskView) bool {
	if metadata.Role != "baseline" || !validTaskWorkspaceDirectory(metadata.TaskID, metadata.ViewID) ||
		!validHostDirectory(metadata.HostID) || !validWorkspaceDirectory(metadata.WorkspaceID) ||
		metadata.BindingVersion < 1 || metadata.InputRevision < 0 || metadata.WorkspaceCheckpointRevision < metadata.InputRevision ||
		!isLowerSHA256(metadata.ManifestSHA256) || !validTaskViewID(metadata.SourceViewID) ||
		!isLowerSHA256(metadata.SourceSnapshotSHA256) ||
		!isLowerSHA256(metadata.PairingReceiptSHA256) || !isLowerSHA256(metadata.BaselineSnapshotSHA256) {
		return false
	}
	info, err := taskRoot.Lstat(metadata.ViewID)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !ownedBy(info, 0) {
		return false
	}
	root, err := openWorkspaceRoot(taskRoot, metadata.ViewID, info)
	if err != nil {
		return false
	}
	defer root.Close()
	if !validateSealedTaskWorkspaceTree(root, w.taskViewGID) {
		return false
	}
	_, digest, err := scanWorkspaceSnapshot(ctx, root)
	return err == nil && digest == metadata.BaselineSnapshotSHA256
}

func validateSealedTaskWorkspaceTree(root *os.Root, group uint32) bool {
	info, err := root.Stat(".")
	if err != nil || !isSealedTaskDir(info, group) {
		return false
	}
	return validateSealedTaskDirectory(root, ".", group)
}

func validateSealedTaskDirectory(root *os.Root, directory string, group uint32) bool {
	entries, err := readTaskRootDir(root, directory)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := filepath.Join(directory, entry.Name())
		info, err := root.Lstat(name)
		if err != nil {
			return false
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if !ownedBy(info, 0) {
				return false
			}
		case info.IsDir():
			if !isSealedTaskDir(info, group) {
				return false
			}
			child, err := root.OpenRoot(name)
			if err != nil {
				return false
			}
			valid := validateSealedTaskDirectory(child, ".", group)
			_ = child.Close()
			if !valid {
				return false
			}
		case info.Mode().IsRegular():
			if !isSealedTaskFile(info, group) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isSealedTaskDir(info os.FileInfo, group uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode()&os.ModeSymlink == 0 && stat.Uid == 0 && stat.Gid == group &&
		info.Mode().Perm()&0o222 == 0 && info.Mode().Perm()&0o050 == 0o050
}

func isSealedTaskFile(info os.FileInfo, group uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 && stat.Uid == 0 && stat.Gid == group &&
		info.Mode().Perm()&0o222 == 0 && info.Mode().Perm()&0o040 != 0
}

func (w *Workspace) rejectOtherBaselineViews(ctx context.Context, taskRoot *os.Root, taskID, baselineID string, request contract.PinTaskWorkspaceBaselineViewRequest) error {
	entries, err := readTaskRootDir(taskRoot, ".")
	if err != nil {
		return ErrTaskWorkspaceView
	}
	for _, entry := range entries {
		name := entry.Name()
		viewID := name
		if strings.HasSuffix(name, ".json") {
			viewID = strings.TrimSuffix(name, ".json")
		}
		if !validTaskViewID(viewID) || viewID == request.SourceViewID {
			continue
		}
		if viewID != baselineID {
			return ErrTaskWorkspaceView
		}
		metadata, exists, err := readTaskViewMetadata(taskRoot, baselineID)
		if err != nil || !exists || !w.validateSealedBaseline(ctx, taskRoot, metadata) {
			return ErrTaskWorkspaceView
		}
	}
	return nil
}

func readTaskRootDir(root *os.Root, directory string) ([]os.DirEntry, error) {
	if root == nil {
		return nil, ErrTaskWorkspaceView
	}
	file, err := root.Open(directory)
	if err != nil {
		return nil, err
	}
	entries, readErr := file.ReadDir(-1)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	return entries, nil
}

func (w *Workspace) validatePersistedBaseline(ctx context.Context, taskRoot *os.Root, taskID, baselineID, workspaceDirectory, hostID string, bindingVersion, inputRevision int64, manifestSHA256 string) bool {
	metadata, exists, err := readTaskViewMetadata(taskRoot, baselineID)
	return err == nil && exists && metadata.TaskID == taskID && metadata.WorkspaceID == workspaceDirectory &&
		metadata.HostID == hostID && metadata.BindingVersion == bindingVersion && metadata.InputRevision == inputRevision &&
		metadata.ManifestSHA256 == manifestSHA256 && metadata.Role == "baseline" && w.validateSealedBaseline(ctx, taskRoot, metadata)
}

func sameBaselineIdentity(existing, expected persistedTaskView) bool {
	return existing.HostID == expected.HostID && existing.TaskID == expected.TaskID &&
		existing.WorkspaceID == expected.WorkspaceID && existing.BindingVersion == expected.BindingVersion &&
		existing.InputRevision == expected.InputRevision &&
		existing.WorkspaceCheckpointRevision == expected.WorkspaceCheckpointRevision &&
		existing.ManifestSHA256 == expected.ManifestSHA256 && existing.ViewID == expected.ViewID &&
		existing.Role == expected.Role && existing.SourceViewID == expected.SourceViewID &&
		existing.SourceSnapshotSHA256 == expected.SourceSnapshotSHA256 &&
		existing.PairingReceiptSHA256 == expected.PairingReceiptSHA256
}

func baselineViewResponse(request contract.PinTaskWorkspaceBaselineViewRequest, baselineSnapshot, baselineID string, replayed bool) contract.PinTaskWorkspaceBaselineViewResponse {
	return contract.PinTaskWorkspaceBaselineViewResponse{
		ProtocolVersion: request.ProtocolVersion, HostFence: request.HostFence, TaskID: request.TaskID,
		WorkspaceID: request.WorkspaceID, BindingVersion: request.BindingVersion, InputRevision: request.InputRevision,
		WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision, InputManifestSHA256: request.InputManifestSHA256,
		SourceViewID: request.SourceViewID, SourceSnapshotSHA256: request.SourceSnapshotSHA256,
		PairingReceiptSHA256: request.PairingReceiptSHA256, BaselineViewID: baselineID,
		BaselineSnapshotSHA256: baselineSnapshot, ReadOnly: true, Replayed: replayed,
	}
}

func validHostDirectory(value string) bool {
	return len(value) == 8 && value[0] == 'h' && validIdentifierTail(value[1:])
}

func ownedBy(info os.FileInfo, uid uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uid
}

func readTaskViewMetadata(root *os.Root, viewID string) (persistedTaskView, bool, error) {
	name := viewID + ".json"
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return persistedTaskView{}, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || !ownedBy(info, uint32(os.Geteuid())) {
		return persistedTaskView{}, false, ErrTaskWorkspaceView
	}
	file, err := root.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return persistedTaskView{}, false, ErrTaskWorkspaceView
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(bufio.NewReader(file), 4097))
	decoder.DisallowUnknownFields()
	var metadata persistedTaskView
	if err := decoder.Decode(&metadata); err != nil || ensureMetadataEOF(decoder) != nil || metadata.ViewID != viewID {
		return persistedTaskView{}, false, ErrTaskWorkspaceView
	}
	return metadata, true, nil
}

func ensureMetadataEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return ErrTaskWorkspaceView
	}
	return nil
}

func writeTaskViewMetadata(root *os.Root, metadata persistedTaskView) error {
	encoded, err := json.Marshal(metadata)
	if err != nil || len(encoded) > 4096 {
		return ErrTaskWorkspaceView
	}
	temporary := "." + metadata.ViewID + ".json.tmp"
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		_ = root.Remove(temporary)
		file, err = root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		return ErrTaskWorkspaceView
	}
	_, writeErr := file.Write(encoded)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = root.Remove(temporary)
		return ErrTaskWorkspaceView
	}
	if err := root.Rename(temporary, metadata.ViewID+".json"); err != nil {
		_ = root.Remove(temporary)
		return ErrTaskWorkspaceView
	}
	directory, err := root.Open(".")
	if err != nil {
		return ErrTaskWorkspaceView
	}
	err = directory.Sync()
	_ = directory.Close()
	if err != nil {
		return ErrTaskWorkspaceView
	}
	return nil
}

func scanTaskWorkspace(ctx context.Context, directory string) (mordesync.Manifest, string, error) {
	scanContext, cancel := context.WithCancel(ctx)
	defer cancel()
	tooLarge := false
	manifest, err := mordesync.Scan(scanContext, directory, func(progress mordesync.ScanProgress) {
		if progress.FilesFound > maxTaskViewFiles || progress.BytesFound > maxTaskViewBytes {
			tooLarge = true
			cancel()
		}
	})
	if err != nil {
		if tooLarge {
			return mordesync.Manifest{}, "", ErrTaskWorkspaceView
		}
		return mordesync.Manifest{}, "", err
	}
	if manifest.FileCount > maxTaskViewFiles || int64(max(len(manifest.EmptyDirectories), len(manifest.Directories))) > maxTaskViewFiles-manifest.FileCount || manifest.TotalBytes > maxTaskViewBytes {
		return mordesync.Manifest{}, "", ErrTaskWorkspaceView
	}
	digest, err := taskManifestSHA256(manifest)
	return manifest, digest, err
}

func scanTaskWorkspaceRoot(ctx context.Context, root *os.Root) (mordesync.Manifest, string, error) {
	if ctx == nil || root == nil {
		return mordesync.Manifest{}, "", errors.New("context and opened Task Workspace root are required")
	}
	scanContext, cancel := context.WithCancel(ctx)
	defer cancel()
	tooLarge := false
	manifest, err := mordesync.ScanOpenedRoot(scanContext, root, func(progress mordesync.ScanProgress) {
		if progress.FilesFound > maxTaskViewFiles || progress.BytesFound > maxTaskViewBytes {
			tooLarge = true
			cancel()
		}
	})
	if err != nil {
		if tooLarge {
			return mordesync.Manifest{}, "", ErrTaskWorkspaceView
		}
		return mordesync.Manifest{}, "", err
	}
	if manifest.FileCount > maxTaskViewFiles || int64(max(len(manifest.EmptyDirectories), len(manifest.Directories))) > maxTaskViewFiles-manifest.FileCount || manifest.TotalBytes > maxTaskViewBytes {
		return mordesync.Manifest{}, "", ErrTaskWorkspaceView
	}
	digest, err := taskManifestSHA256(manifest)
	return manifest, digest, err
}

func taskManifestSHA256(manifest mordesync.Manifest) (string, error) {
	if err := mordesync.ValidateManifest(manifest); err != nil || manifest.FileCount != int64(len(manifest.Files)) || manifest.TotalBytes > maxTaskViewBytes ||
		manifest.FileCount > maxTaskViewFiles || int64(max(len(manifest.EmptyDirectories), len(manifest.Directories))) > maxTaskViewFiles-manifest.FileCount {
		return "", ErrTaskWorkspaceView
	}
	if taskManifestHasNativeMetadata(manifest) {
		return taskManifestNativeMetadataSHA256(manifest)
	}
	if taskManifestHasHardlinks(manifest.Files) && len(manifest.EmptyDirectories) == 0 {
		return taskManifestFilesHardlinksSHA256(manifest)
	}
	if len(manifest.EmptyDirectories) > 0 || taskManifestHasSymlinks(manifest.Files) || taskManifestHasHardlinks(manifest.Files) {
		return taskManifestTreeSHA256(manifest)
	}
	return taskManifestFilesSHA256(manifest)
}

func taskManifestMatchesInputSnapshot(manifest mordesync.Manifest, sourceDigest, inputDigest string) bool {
	// Legacy Workspace digests omit native root metadata that the Host scan still observes.
	if sourceDigest == inputDigest {
		return true
	}
	// An empty initial revision has a known root with unspecified mode and time.
	if len(manifest.Files) == 0 && len(manifest.EmptyDirectories) == 0 && len(manifest.Directories) == 1 && manifest.Directories[0].Path == "." {
		initial := manifest
		initial.Directories = append([]mordesync.Directory(nil), manifest.Directories...)
		initial.Directories[0].Mode, initial.Directories[0].ModeKnown = 0, false
		initial.Directories[0].ModTimeNS, initial.Directories[0].ModTimeKnown = 0, false
		if digest, err := taskManifestSHA256(initial); err == nil && digest == inputDigest {
			return true
		}
	}
	contentDigest, err := taskManifestContentSHA256(manifest)
	return err == nil && contentDigest == inputDigest
}

func taskManifestContentSHA256(manifest mordesync.Manifest) (string, error) {
	files := append([]mordesync.File(nil), manifest.Files...)
	for index := range files {
		files[index].MetadataKnown = false
		files[index].Xattrs, files[index].ACL = nil, nil
	}
	directories := append([]mordesync.Directory(nil), manifest.Directories...)
	for index := range directories {
		directories[index].MetadataKnown = false
		directories[index].Xattrs, directories[index].ACL = nil, nil
	}
	contentDigest, err := taskManifestSHA256(mordesync.Manifest{
		FileCount: manifest.FileCount, TotalBytes: manifest.TotalBytes,
		Files: files, EmptyDirectories: manifest.EmptyDirectories, Directories: directories,
	})
	return contentDigest, err
}

func taskManifestHasNativeMetadata(manifest mordesync.Manifest) bool {
	for _, file := range manifest.Files {
		if file.MetadataKnown || len(file.Xattrs) != 0 || file.ACL != nil {
			return true
		}
	}
	for _, directory := range manifest.Directories {
		if directory.MetadataKnown || len(directory.Xattrs) != 0 || directory.ACL != nil {
			return true
		}
	}
	return false
}

func taskManifestNativeMetadataSHA256(manifest mordesync.Manifest) (string, error) {
	rootDirectory := false
	for _, directory := range manifest.Directories {
		if directory.Path == "." {
			rootDirectory = true
			break
		}
	}
	if !rootDirectory {
		return "", ErrTaskWorkspaceView
	}
	hasFileMetadata := false
	for _, file := range manifest.Files {
		if file.MetadataKnown || len(file.Xattrs) != 0 || file.ACL != nil {
			hasFileMetadata = true
			break
		}
	}
	var digest string
	var err error
	if hasFileMetadata {
		if len(manifest.EmptyDirectories) == 0 && !taskManifestHasSymlinks(manifest.Files) && !taskManifestHasHardlinks(manifest.Files) {
			digest, err = taskManifestFilesNativeMetadataSHA256(manifest)
		} else {
			digest, err = taskManifestTreeNativeMetadataSHA256(manifest)
		}
	} else if taskManifestHasHardlinks(manifest.Files) && len(manifest.EmptyDirectories) == 0 {
		digest, err = taskManifestFilesHardlinksSHA256(manifest)
	} else if len(manifest.EmptyDirectories) > 0 || taskManifestHasSymlinks(manifest.Files) || taskManifestHasHardlinks(manifest.Files) {
		digest, err = taskManifestTreeSHA256(manifest)
	} else {
		digest, err = taskManifestFilesSHA256(manifest)
	}
	if err != nil {
		return "", err
	}
	hasDirectoryMetadata := false
	directories := make([]taskManifestDirectory, len(manifest.Directories))
	for index, directory := range manifest.Directories {
		var mode *uint32
		if directory.ModeKnown {
			value := directory.Mode
			mode = &value
		}
		var modified *int64
		if directory.ModTimeKnown {
			value := directory.ModTimeNS
			modified = &value
		}
		directories[index] = taskManifestDirectory{
			Path: directory.Path, Mode: mode, ModTimeNS: modified, MetadataKnown: directory.MetadataKnown,
			Xattrs: directory.Xattrs, ACL: directory.ACL,
		}
		if directory.MetadataKnown || len(directory.Xattrs) != 0 || directory.ACL != nil {
			hasDirectoryMetadata = true
		}
	}
	if !hasDirectoryMetadata {
		return digest, nil
	}
	sort.Slice(directories, func(i, j int) bool { return directories[i].Path < directories[j].Path })
	encoded, err := json.Marshal(directories)
	if err != nil || len(encoded)+len(digest) > maxTaskViewManifestBytes {
		return "", ErrTaskWorkspaceView
	}
	hasher := sha256.New()
	_, _ = hasher.Write([]byte("morde-workspace-manifest/v4\n"))
	_, _ = hasher.Write([]byte(digest))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write(encoded)
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func taskManifestFilesNativeMetadataSHA256(manifest mordesync.Manifest) (string, error) {
	files := taskManifestFiles(manifest)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	hasher := sha256.New()
	_, _ = hasher.Write([]byte("morde-workspace-manifest/v4\n["))
	encodedBytes := 2
	if err := taskManifestWriteNativeFiles(hasher, &encodedBytes, files); err != nil {
		return "", err
	}
	_, _ = hasher.Write([]byte("]"))
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func taskManifestTreeNativeMetadataSHA256(manifest mordesync.Manifest) (string, error) {
	files := taskManifestFiles(manifest)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	directories := append([]string(nil), manifest.EmptyDirectories...)
	sort.Strings(directories)
	hasher := sha256.New()
	_, _ = hasher.Write([]byte("morde-workspace-manifest/v4\n"))
	encodedBytes := len(`{"empty_directories":[],"files":[]}`)
	write := func(value []byte) bool {
		if len(value) > maxTaskViewManifestBytes-encodedBytes {
			return false
		}
		encodedBytes += len(value)
		_, _ = hasher.Write(value)
		return true
	}
	if !write([]byte(`{"empty_directories":[`)) {
		return "", ErrTaskWorkspaceView
	}
	for index, directory := range directories {
		encoded, err := json.Marshal(directory)
		if err != nil {
			return "", ErrTaskWorkspaceView
		}
		if index > 0 && !write([]byte(",")) || !write(encoded) {
			return "", ErrTaskWorkspaceView
		}
	}
	if !write([]byte(`],"files":[`)) {
		return "", ErrTaskWorkspaceView
	}
	if err := taskManifestWriteNativeFiles(hasher, &encodedBytes, files); err != nil {
		return "", err
	}
	if !write([]byte("]}")) {
		return "", ErrTaskWorkspaceView
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func taskManifestWriteNativeFiles(hasher io.Writer, encodedBytes *int, files []taskManifestFile) error {
	for index, file := range files {
		if index > 0 {
			*encodedBytes++
			if _, err := hasher.Write([]byte(",")); err != nil {
				return ErrTaskWorkspaceView
			}
		}
		kind := file.Kind
		if kind == "" {
			kind = "file"
		}
		chunks := file.Chunks
		if chunks == nil {
			chunks = []taskManifestChunk{}
		}
		encoded, err := json.Marshal(taskManifestFileV4{
			Path: file.Path, Kind: kind, SymlinkTarget: file.SymlinkTarget, HardlinkTo: file.HardlinkTo,
			SizeBytes: file.SizeBytes, SHA256: file.SHA256, Mode: file.Mode, ModTimeNS: file.ModTimeNS,
			MetadataKnown: file.MetadataKnown, Xattrs: file.Xattrs, ACL: file.ACL, Chunks: chunks,
		})
		if err != nil || len(encoded) > maxTaskViewManifestBytes-*encodedBytes {
			return ErrTaskWorkspaceView
		}
		*encodedBytes += len(encoded)
		if _, err := hasher.Write(encoded); err != nil {
			return ErrTaskWorkspaceView
		}
	}
	return nil
}

func taskManifestFilesSHA256(manifest mordesync.Manifest) (string, error) {
	hasher := sha256.New()
	_, _ = hasher.Write([]byte("morde-workspace-manifest/v1\n"))
	_, _ = hasher.Write([]byte("["))
	encodedBytes := 2
	previousPath := ""
	for index, file := range manifest.Files {
		if index > 0 && file.Path <= previousPath {
			return "", ErrTaskWorkspaceView
		}
		if file.Kind == "symlink" || file.HardlinkTo != "" {
			return "", ErrTaskWorkspaceView
		}
		chunks := make([]taskManifestChunk, 0, len(file.Blocks))
		for _, block := range file.Blocks {
			chunks = append(chunks, taskManifestChunk{SHA256: block.SHA256, SizeBytes: block.Size})
		}
		encoded, err := json.Marshal(taskManifestFileV1{
			Path: file.Path, SizeBytes: file.Size, SHA256: file.SHA256, Mode: file.Mode, Chunks: chunks,
		})
		if err != nil {
			return "", ErrTaskWorkspaceView
		}
		if index > 0 {
			encodedBytes++
		}
		encodedBytes += len(encoded)
		if encodedBytes > maxTaskViewManifestBytes {
			return "", ErrTaskWorkspaceView
		}
		if index > 0 {
			_, _ = hasher.Write([]byte(","))
		}
		_, _ = hasher.Write(encoded)
		previousPath = file.Path
	}
	_, _ = hasher.Write([]byte("]"))
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func taskManifestTreeSHA256(manifest mordesync.Manifest) (string, error) {
	files := taskManifestFiles(manifest)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	directories := append([]string(nil), manifest.EmptyDirectories...)
	sort.Strings(directories)

	hasher := sha256.New()
	hardlinks := taskManifestHasHardlinks(manifest.Files)
	version := "morde-workspace-manifest/v2\n"
	if hardlinks {
		version = "morde-workspace-manifest/v3\n"
	}
	_, _ = hasher.Write([]byte(version))
	encodedBytes := 0
	write := func(value []byte) bool {
		if len(value) > maxTaskViewManifestBytes-encodedBytes {
			return false
		}
		encodedBytes += len(value)
		_, _ = hasher.Write(value)
		return true
	}
	if !write([]byte("{\"empty_directories\":[")) {
		return "", ErrTaskWorkspaceView
	}
	for index, directory := range directories {
		if index > 0 && !write([]byte(",")) {
			return "", ErrTaskWorkspaceView
		}
		encoded, err := json.Marshal(directory)
		if err != nil || !write(encoded) {
			return "", ErrTaskWorkspaceView
		}
	}
	if !write([]byte("],\"files\":[")) {
		return "", ErrTaskWorkspaceView
	}
	for index, file := range files {
		if index > 0 && !write([]byte(",")) {
			return "", ErrTaskWorkspaceView
		}
		var encoded []byte
		var err error
		if hardlinks {
			encoded, err = marshalTaskManifestFileV3(file)
		} else {
			encoded, err = json.Marshal(taskManifestFileV2{
				Path: file.Path, Kind: file.Kind, SymlinkTarget: file.SymlinkTarget,
				SizeBytes: file.SizeBytes, SHA256: file.SHA256, Mode: file.Mode, Chunks: file.Chunks,
			})
		}
		if err != nil || !write(encoded) {
			return "", ErrTaskWorkspaceView
		}
	}
	if !write([]byte("]}")) {
		return "", ErrTaskWorkspaceView
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func taskManifestFilesHardlinksSHA256(manifest mordesync.Manifest) (string, error) {
	hasher := sha256.New()
	_, _ = hasher.Write([]byte("morde-workspace-manifest/v3\n["))
	encodedBytes := 2
	for index, file := range manifest.Files {
		if index > 0 && file.Path <= manifest.Files[index-1].Path {
			return "", ErrTaskWorkspaceView
		}
		encoded, err := marshalTaskManifestFileV3(taskManifestFile{
			Path: file.Path, Kind: file.Kind, SymlinkTarget: file.SymlinkTarget, HardlinkTo: file.HardlinkTo,
			SizeBytes: file.Size, SHA256: file.SHA256, Mode: file.Mode, Chunks: taskManifestChunks(file.Blocks),
			ModTimeNS: taskManifestModTime(file),
		})
		if err != nil {
			return "", ErrTaskWorkspaceView
		}
		if index > 0 {
			encodedBytes++
		}
		encodedBytes += len(encoded)
		if encodedBytes > maxTaskViewManifestBytes {
			return "", ErrTaskWorkspaceView
		}
		if index > 0 {
			_, _ = hasher.Write([]byte(","))
		}
		_, _ = hasher.Write(encoded)
	}
	_, _ = hasher.Write([]byte("]"))
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func marshalTaskManifestFileV3(file taskManifestFile) ([]byte, error) {
	kind := file.Kind
	if kind == "" {
		kind = "file"
	}
	return json.Marshal(taskManifestFileV3{
		Path: file.Path, Kind: kind, SymlinkTarget: file.SymlinkTarget, HardlinkTo: file.HardlinkTo,
		SizeBytes: file.SizeBytes, SHA256: file.SHA256, Mode: file.Mode, ModTimeNS: file.ModTimeNS, Chunks: file.Chunks,
	})
}

func taskManifestChunks(blocks []mordesync.Block) []taskManifestChunk {
	chunks := make([]taskManifestChunk, len(blocks))
	for index, block := range blocks {
		chunks[index] = taskManifestChunk{SHA256: block.SHA256, SizeBytes: block.Size}
	}
	return chunks
}

func taskManifestModTime(file mordesync.File) *int64 {
	if !file.ModTimeKnown {
		return nil
	}
	value := file.ModTimeNS
	return &value
}

func taskManifestHasSymlinks(files []mordesync.File) bool {
	for _, file := range files {
		if file.Kind == "symlink" {
			return true
		}
	}
	return false
}

func taskManifestHasHardlinks(files []mordesync.File) bool {
	for _, file := range files {
		if file.HardlinkTo != "" {
			return true
		}
	}
	return false
}

func copyTaskManifest(ctx context.Context, sourceRoot, stageRoot *os.Root, stagePath string, manifest mordesync.Manifest, uid, gid uint32) error {
	if err := stageRoot.Chown(".", int(uid), int(gid)); err != nil {
		return err
	}
	for _, file := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ensureTaskViewParents(stageRoot, filepath.ToSlash(filepath.Dir(file.Path)), uid, gid); err != nil {
			return err
		}
		var source *os.File
		if file.Kind == "symlink" {
			info, err := sourceRoot.Lstat(file.Path)
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				return ErrTaskWorkspaceView
			}
			target, err := sourceRoot.Readlink(file.Path)
			if err != nil || target != file.SymlinkTarget {
				return ErrTaskWorkspaceView
			}
			currentInfo, err := sourceRoot.Lstat(file.Path)
			if err != nil || !os.SameFile(info, currentInfo) {
				return ErrTaskWorkspaceView
			}
		} else if file.HardlinkTo == "" {
			info, err := sourceRoot.Lstat(file.Path)
			if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				return ErrTaskWorkspaceView
			}
			source, err = sourceRoot.OpenFile(file.Path, os.O_RDONLY, 0)
			if err != nil {
				return err
			}
			openedInfo, statErr := source.Stat()
			if statErr != nil || !os.SameFile(info, openedInfo) || !openedInfo.Mode().IsRegular() {
				_ = source.Close()
				return ErrTaskWorkspaceView
			}
		}
		result, applyErr := mordesync.ApplyMissing(ctx, stagePath, file, source)
		var closeErr error
		if source != nil {
			closeErr = source.Close()
		}
		if applyErr != nil || closeErr != nil || result.Status != mordesync.ApplyWritten {
			return errors.Join(ErrTaskWorkspaceView, applyErr, closeErr)
		}
		if file.Kind == "symlink" {
			if err := os.Lchown(filepath.Join(stagePath, filepath.FromSlash(file.Path)), int(uid), int(gid)); err != nil {
				return err
			}
			continue
		}
		targetInfo, err := stageRoot.Lstat(file.Path)
		if err != nil || !targetInfo.Mode().IsRegular() || targetInfo.Mode()&os.ModeSymlink != 0 {
			return ErrTaskWorkspaceView
		}
		target, err := stageRoot.OpenFile(file.Path, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		openedInfo, statErr := target.Stat()
		if statErr != nil || !os.SameFile(targetInfo, openedInfo) || !openedInfo.Mode().IsRegular() {
			_ = target.Close()
			return ErrTaskWorkspaceView
		}
		chownErr := target.Chown(int(uid), int(gid))
		closeErr = target.Close()
		if chownErr != nil || closeErr != nil {
			return errors.Join(chownErr, closeErr)
		}
	}
	for _, directory := range manifest.EmptyDirectories {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ensureTaskViewParents(stageRoot, directory, uid, gid); err != nil {
			return err
		}
	}
	directories := append([]mordesync.Directory(nil), manifest.Directories...)
	sort.Slice(directories, func(i, j int) bool {
		leftDepth, rightDepth := strings.Count(directories[i].Path, "/"), strings.Count(directories[j].Path, "/")
		if directories[i].Path == "." {
			leftDepth = -1
		}
		if directories[j].Path == "." {
			rightDepth = -1
		}
		if leftDepth != rightDepth {
			return leftDepth > rightDepth
		}
		return directories[i].Path < directories[j].Path
	})
	for _, directory := range directories {
		if err := ctx.Err(); err != nil {
			return err
		}
		if directory.ModeKnown && directory.Mode&0o300 != 0o300 {
			return ErrTaskWorkspaceView
		}
		result, err := mordesync.ApplyDirectoryMetadata(ctx, stagePath, nil, directory, true)
		if err != nil || result.Status != mordesync.ApplyWritten && result.Status != mordesync.ApplyPresent {
			return errors.Join(ErrTaskWorkspaceView, err)
		}
	}
	return ctx.Err()
}

func ensureTaskViewParents(root *os.Root, directory string, uid, gid uint32) error {
	if directory == "." || directory == "" {
		return nil
	}
	current := root
	var opened []*os.Root
	defer func() {
		for index := len(opened) - 1; index >= 0; index-- {
			_ = opened[index].Close()
		}
	}()
	for _, part := range strings.Split(directory, "/") {
		if part == "" || part == "." || part == ".." {
			return ErrTaskWorkspaceView
		}
		if err := current.Mkdir(part, 0o770); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := current.Lstat(part)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return ErrTaskWorkspaceView
		}
		child, err := openWorkspaceRoot(current, part, info)
		if err != nil {
			return ErrTaskWorkspaceView
		}
		opened = append(opened, child)
		if err := child.Chown(".", int(uid), int(gid)); err != nil {
			return err
		}
		if err := child.Chmod(".", 0o770|os.ModeSetgid); err != nil {
			return err
		}
		current = child
	}
	return nil
}
