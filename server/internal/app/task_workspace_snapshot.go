package app

import (
	"context"
	"errors"
	"io"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage/workspacecurrent"
)

var _ TaskWorkspaceAccess = (*WorkspaceSyncService)(nil)

// ReadTaskWorkspaceOutput checks every runtime manifest page against the same
// fenced task, view and input revision before returning its candidate snapshot.
func (s *WorkspaceSyncService) ReadTaskWorkspaceOutput(ctx context.Context, source TaskWorkspaceRuntimeSource, current task.Task, bindingVersion int64, viewID string) (TaskWorkspaceSnapshot, error) {
	if s == nil || source == nil || current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil {
		return TaskWorkspaceSnapshot{}, domain.InvalidArgument("task_workspace_manifest", "Task Workspace output identity is invalid")
	}
	group := runtimeFileEvidenceGroup{workspaceID: current.WorkspaceID, bindingVersion: bindingVersion, viewID: viewID}
	files, emptyDirectories, directories, manifestSHA, err := taskWorkspaceOutputManifest(ctx, source, current, group)
	if err != nil {
		return TaskWorkspaceSnapshot{}, err
	}
	return TaskWorkspaceSnapshot{Files: files, EmptyDirectories: emptyDirectories, Directories: directories, ManifestSHA256: manifestSHA}, nil
}

// ReadTaskWorkspaceRevision reads a single fixed revision under the current
// project access guard, including its digest and directory metadata.
func (s *WorkspaceSyncService) ReadTaskWorkspaceRevision(ctx context.Context, current task.Task, revision int64) (TaskWorkspaceSnapshot, error) {
	if s == nil || s.store == nil || revision < 0 || !domain.ValidWorkspaceID(current.WorkspaceID) {
		return TaskWorkspaceSnapshot{}, domain.InvalidArgument("task_workspace_manifest", "Task Workspace revision is invalid")
	}
	var snapshot TaskWorkspaceSnapshot
	read := func(readCtx context.Context) error {
		var err error
		snapshot.Files, snapshot.EmptyDirectories, snapshot.Directories, err =
			s.readManifest(readCtx, taskWorkspaceOwner(current), current.WorkspaceID, revision, nil)
		return err
	}
	if err := s.withTaskWorkspaceAccess(ctx, current, false, read); err != nil {
		return TaskWorkspaceSnapshot{}, err
	}
	manifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(snapshot.Files, snapshot.EmptyDirectories, snapshot.Directories)
	if err != nil {
		return TaskWorkspaceSnapshot{}, err
	}
	snapshot.ManifestSHA256 = manifestSHA
	return snapshot, nil
}

// ReadLiveTaskWorkspace binds the block reader to the exact bounded scan. The
// publish path verifies each returned block against that scan before commit.
func (s *WorkspaceSyncService) ReadLiveTaskWorkspace(ctx context.Context, current task.Task) (TaskWorkspaceSnapshot, TaskWorkspaceBlockReader, error) {
	if s == nil || s.store == nil {
		return TaskWorkspaceSnapshot{}, nil, domain.NewError(domain.CodeWorkspaceUnavailable, "live Workspace service is unavailable")
	}
	var live workspaceLiveSnapshot
	read := func(readCtx context.Context) error {
		var err error
		live, err = readWorkspaceLiveSnapshot(readCtx, s.currentDirectory, taskWorkspaceOwner(current), current.WorkspaceID, s.maxOwnerBytes)
		return err
	}
	if err := s.withTaskWorkspaceAccess(ctx, current, false, read); err != nil {
		return TaskWorkspaceSnapshot{}, nil, err
	}
	snapshot := TaskWorkspaceSnapshot{
		Files: live.files, EmptyDirectories: live.emptyDirectories, Directories: live.directories, ManifestSHA256: live.manifestSHA256,
	}
	readBlock := func(readCtx context.Context, digest string) ([]byte, error) {
		if err := readCtx.Err(); err != nil {
			return nil, err
		}
		return live.readBlock(s.currentDirectory, taskWorkspaceOwner(current), current.WorkspaceID, digest)
	}
	return snapshot, readBlock, nil
}

func (s *WorkspaceSyncService) withTaskWorkspaceAccess(ctx context.Context, current task.Task, write bool, action func(context.Context) error) error {
	if current.ProjectID == "" {
		return action(ctx)
	}
	guard, ok := s.store.(projectTaskWorkspaceGuard)
	if !ok {
		return domain.NewError(domain.CodeForbidden, "project Workspace manifest authorization is unavailable")
	}
	return guard.WithProjectTaskWorkspaceAccess(ctx, current, write, action)
}

// WriteLiveTaskWorkspaceFile is used only after the caller reserves the
// approval-bound publish operation. The directory enforces create-only writes.
func (s *WorkspaceSyncService) WriteLiveTaskWorkspaceFile(ctx context.Context, current task.Task, filePath string, content io.Reader, size int64, digest string, mode uint32) error {
	if s == nil || s.store == nil || s.currentDirectory == nil {
		return domain.NewError(domain.CodeWorkspaceUnavailable, "live Workspace directory is unavailable")
	}
	write := func(writeCtx context.Context) error {
		err := s.currentDirectory.WriteRegularFileFrom(writeCtx, taskWorkspaceOwner(current), current.WorkspaceID,
			filePath, content, size, digest, mode, "")
		if errors.Is(err, workspacecurrent.ErrWriteConflict) {
			return domain.NewError(domain.CodeWorkspaceConflict, "generated media path changed before write")
		}
		if err != nil {
			return domain.NewError(domain.CodeWorkspaceUnavailable, "generated media could not be written to the live Workspace")
		}
		return nil
	}
	return s.withTaskWorkspaceAccess(ctx, current, true, write)
}

// ValidateTaskWorkspaceArtifactBytes applies the same owner quota used when
// accepting a candidate before it is submitted for durable publication.
func (s *WorkspaceSyncService) ValidateTaskWorkspaceArtifactBytes(totalBytes, fileBytes int64) error {
	if s == nil || fileBytes < 0 || totalBytes < 0 || fileBytes > workspace.MaxSyncFileBytes ||
		s.maxOwnerBytes <= 0 || totalBytes > s.maxOwnerBytes-fileBytes {
		return domain.NewError(domain.CodeRequestTooLarge, "Task Workspace deliverable exceeds artifact limits")
	}
	return nil
}
