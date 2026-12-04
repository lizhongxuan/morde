package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mordesync "morde-sync"
)

type liveSnapshotUnknownScanner struct{ cloudDSHLiveWorkspaceDirectory }

func (liveSnapshotUnknownScanner) ScanLiveWorkspace(context.Context, string, string, int64) (mordesync.Manifest, error) {
	return mordesync.Manifest{Files: []mordesync.File{}, EmptyDirectories: []string{},
		Directories: []mordesync.Directory{{Path: ".", ModeKnown: true, ModTimeKnown: true}}}, nil
}

func TestWorkspaceLiveSnapshotRejectsIncompleteScannerMetadata(t *testing.T) {
	directory := liveSnapshotUnknownScanner{cloudDSHLiveWorkspaceDirectory{root: t.TempDir()}}
	if _, err := readWorkspaceLiveSnapshot(context.Background(), directory, "u1234567", "w1234567", 1<<20); err == nil {
		t.Fatal("snapshot accepted unknown root metadata from the scanner")
	}
}

func TestWorkspaceLiveSnapshotFallbackDoesNotClaimUnobservedMetadata(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "directory"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "directory", "file"), []byte("contents"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("directory/file", filepath.Join(root, "link")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	directory := cloudDSHLiveWorkspaceDirectory{root: root}
	snapshot, err := readWorkspaceLiveSnapshot(context.Background(), directory, "u1234567", "w1234567", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.files) != 2 || len(snapshot.directories) != 2 || len(snapshot.blockedPaths) != 0 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	for _, file := range snapshot.files {
		if file.MetadataKnown {
			t.Fatalf("unobserved native metadata marked known for %q", file.Path)
		}
		if file.Path == "link" && (file.Mode != 0 || file.SymlinkTarget != "directory/file") {
			t.Fatalf("invalid symlink snapshot: %+v", file)
		}
	}
	for _, value := range snapshot.directories {
		if value.MetadataKnown {
			t.Fatalf("unobserved native metadata marked known for %q", value.Path)
		}
	}
}
