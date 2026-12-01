package workspacecurrent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	mordesync "morde-sync"

	"morde/server/internal/domain"
	"morde/server/internal/domain/workspace"
)

// ScanLiveWorkspace scans the authorized, currently published tree under the
// same lock as materialization. A pinned root prevents path replacement from
// redirecting the scanner to a different Workspace.
func (s *Store) ScanLiveWorkspace(ctx context.Context, ownerID, workspaceID string, maxBytes int64) (mordesync.Manifest, error) {
	return s.scanLiveWorkspace(ctx, ownerID, workspaceID, maxBytes, nil)
}

func (s *Store) scanLiveWorkspace(ctx context.Context, ownerID, workspaceID string, maxBytes int64,
	report func(mordesync.ScanProgress)) (manifest mordesync.Manifest, retErr error) {
	if s == nil || s.dead.Load() {
		return manifest, ErrClosed
	}
	if ctx == nil || !domain.ValidUserID(ownerID) || !domain.ValidWorkspaceID(workspaceID) || maxBytes <= 0 {
		return manifest, errors.New("invalid live Workspace snapshot request")
	}
	ownerDigest := sha256.Sum256([]byte(ownerID))
	ownerHash := hex.EncodeToString(ownerDigest[:])
	lock, err := acquireLock(ctx, filepath.Join(s.rootPath, ".morde-locks", ownerHash+"-"+workspaceID+".lock"))
	if err != nil {
		return manifest, fmt.Errorf("lock live Workspace snapshot: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, releaseLock(lock)) }()
	if err := s.ensureWorkspaceUpdateResolved(ownerHash, workspaceID); err != nil {
		return manifest, err
	}

	relative := filepath.Join(ownerHash, workspaceID)
	expected, err := openWorkspaceCurrentDirectory(s.rootPath, relative)
	if err != nil {
		return manifest, fmt.Errorf("open live Workspace directory: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, expected.Close()) }()
	expectedInfo, err := expected.Stat()
	if err != nil || !expectedInfo.IsDir() {
		return manifest, errors.Join(ErrUnsafePath, err)
	}
	storeRoot, err := os.OpenRoot(s.rootPath)
	if err != nil {
		return manifest, fmt.Errorf("open Workspace current root: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, storeRoot.Close()) }()
	root, err := storeRoot.OpenRoot(relative)
	if err != nil {
		return manifest, fmt.Errorf("open live Workspace root: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	openedInfo, err := root.Stat(".")
	if err != nil || !openedInfo.IsDir() || !os.SameFile(expectedInfo, openedInfo) {
		return manifest, errors.Join(ErrUnsafePath, err)
	}
	if err := inspectLiveWorkspacePaths(ctx, root, maxBytes); err != nil {
		return manifest, err
	}
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	exceedsLimit := false
	manifest, err = mordesync.ScanOpenedRoot(scanCtx, root, func(progress mordesync.ScanProgress) {
		if progress.BytesFound > maxBytes {
			exceedsLimit = true
			cancel()
		}
		if report != nil {
			report(progress)
		}
	})
	if exceedsLimit {
		return mordesync.Manifest{}, domain.NewError(domain.CodeRequestTooLarge, "live Workspace exceeds the snapshot size limit")
	}
	if err != nil {
		return mordesync.Manifest{}, fmt.Errorf("scan live Workspace: %w", err)
	}
	if err := inspectLiveWorkspacePaths(ctx, root, maxBytes); err != nil {
		return mordesync.Manifest{}, err
	}
	current, err := openWorkspaceCurrentDirectory(s.rootPath, relative)
	if err != nil {
		return mordesync.Manifest{}, fmt.Errorf("reopen live Workspace directory: %w", err)
	}
	currentInfo, statErr := current.Stat()
	closeErr := current.Close()
	if statErr != nil || closeErr != nil || !currentInfo.IsDir() || !os.SameFile(expectedInfo, currentInfo) {
		return mordesync.Manifest{}, errors.Join(ErrWriteConflict, statErr, closeErr)
	}
	return manifest, nil
}

// morde-sync deliberately omits its private recovery and staging entries;
// a Workspace snapshot must reject those paths rather than silently omit them.
func inspectLiveWorkspacePaths(ctx context.Context, root *os.Root, maxBytes int64) error {
	rootInfo, err := root.Stat(".")
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return errors.Join(ErrUnsafePath, err)
	}
	var items int
	var bytes int64
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if workspace.ValidateRelativePath(name) != nil || entry.Name() == ".morde-preserved" ||
			strings.HasPrefix(entry.Name(), ".morde-sync-tmp-") {
			return ErrUnsafePath
		}
		items++
		if items > workspace.MaxSyncFiles {
			return domain.NewError(domain.CodeRequestTooLarge, "live Workspace contains too many entries for a snapshot")
		}
		info, err := root.Lstat(name)
		if err != nil {
			return fmt.Errorf("inspect live Workspace path: %w", err)
		}
		if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return ErrUnsafePath
		}
		if info.IsDir() {
			return nil
		}
		if info.Size() < 0 || info.Size() > workspace.MaxSyncFileBytes || info.Size() > maxBytes-bytes {
			return domain.NewError(domain.CodeRequestTooLarge, "live Workspace exceeds the snapshot size limit")
		}
		bytes += info.Size()
		return nil
	})
}
