//go:build linux

package workspacecurrent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	mordesync "morde-sync"

	"morde/server/internal/domain/workspace"
)

func TestScanLiveWorkspaceRejectsConcurrentChangesAndRootReplacement(t *testing.T) {
	for _, test := range []struct {
		name      string
		change    func(string) error
		wantError error
	}{
		{name: "file contents", change: func(root string) error {
			return os.WriteFile(filepath.Join(root, "file"), []byte("changed"), 0o600)
		}, wantError: mordesync.ErrRescanRequired},
		{name: "file native metadata", change: func(root string) error {
			return unix.Setxattr(filepath.Join(root, "file"), "user.concurrent", []byte("changed"), 0)
		}, wantError: mordesync.ErrRescanRequired},
		{name: "root replacement", change: func(root string) error {
			if err := os.Rename(root, root+"-old"); err != nil {
				return err
			}
			return os.Mkdir(root, 0o700)
		}, wantError: ErrWriteConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openSymlinkTestStore(t)
			data := []byte("before")
			digest := sha256.Sum256(data)
			sha := hex.EncodeToString(digest[:])
			file := workspace.File{Path: "file", SizeBytes: int64(len(data)), SHA256: sha, Mode: 0o600,
				MetadataKnown: true, Chunks: []workspace.Chunk{{SHA256: sha, SizeBytes: int64(len(data))}}}
			if err := store.Materialize(context.Background(), "u1234567", "w1234567", 1, []workspace.File{file},
				nil, workspaceRootMetadata(), metadataTestBlocks{sha: data}); err != nil {
				t.Fatal(err)
			}
			root, err := store.WorkspacePath("u1234567", "w1234567")
			if err != nil {
				t.Fatal(err)
			}
			changed := false
			var changeErr error
			_, err = store.scanLiveWorkspace(context.Background(), "u1234567", "w1234567", 1<<20, func(progress mordesync.ScanProgress) {
				if progress.Phase == mordesync.PhaseHash && !changed {
					changed = true
					changeErr = test.change(root)
				}
			})
			if !changed || changeErr != nil || !errors.Is(err, test.wantError) {
				t.Fatalf("concurrent change=%t change error=%v scan error=%v; want %v", changed, changeErr, err, test.wantError)
			}
		})
	}
}
