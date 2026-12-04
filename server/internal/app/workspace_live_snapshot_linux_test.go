//go:build linux

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"morde/server/internal/domain"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage/workspacecurrent"
)

type liveSnapshotTestBlocks map[string][]byte

func (blocks liveSnapshotTestBlocks) Open(_, digest string) (io.ReadCloser, error) {
	value, ok := blocks[digest]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(value)), nil
}

func liveSnapshotTestStore(t *testing.T) (*workspacecurrent.Store, string) {
	t.Helper()
	store, err := workspacecurrent.Open(filepath.Join(t.TempDir(), "current"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	data := []byte("live Workspace contents")
	fileHash := sha256.Sum256(data)
	fileDigest := hex.EncodeToString(fileHash[:])
	target := "src/data.txt"
	linkHash := sha256.Sum256([]byte(target))
	files := []workspace.File{
		{Kind: workspace.FileKindRegular, Path: "src/data.txt", Mode: 0o640, SizeBytes: int64(len(data)),
			SHA256: fileDigest, MetadataKnown: true, Chunks: []workspace.Chunk{{SHA256: fileDigest, SizeBytes: int64(len(data))}}},
		{Kind: workspace.FileKindSymlink, Path: "link", SymlinkTarget: target, SizeBytes: int64(len(target)),
			SHA256: hex.EncodeToString(linkHash[:]), MetadataKnown: true, Chunks: []workspace.Chunk{}},
	}
	directories := []workspace.Directory{
		{Path: ".", MetadataKnown: true},
		{Path: "src", MetadataKnown: true},
		{Path: "src/empty", MetadataKnown: true},
	}
	if err := store.Materialize(context.Background(), "u1234567", "w1234567", 1, files, []string{"src/empty"}, directories,
		liveSnapshotTestBlocks{fileDigest: data}); err != nil {
		t.Fatal(err)
	}
	root, err := store.WorkspacePath("u1234567", "w1234567")
	if err != nil {
		t.Fatal(err)
	}
	return store, root
}

func setLiveSnapshotPOSIXACL(t *testing.T, path string) {
	t.Helper()
	// Linux POSIX ACL xattr: user, named user, group, mask, other.
	entries := []struct {
		tag  uint16
		perm uint16
		id   uint32
	}{{1, 7, ^uint32(0)}, {2, 4, 65534}, {4, 5, ^uint32(0)}, {16, 5, ^uint32(0)}, {32, 0, ^uint32(0)}}
	value := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(value, 2)
	for index, entry := range entries {
		offset := 4 + 8*index
		binary.LittleEndian.PutUint16(value[offset:], entry.tag)
		binary.LittleEndian.PutUint16(value[offset+2:], entry.perm)
		binary.LittleEndian.PutUint32(value[offset+4:], entry.id)
	}
	if err := unix.Setxattr(path, "system.posix_acl_access", value, 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			t.Skipf("filesystem has no POSIX ACL support: %v", err)
		}
		t.Fatal(err)
	}
}

func TestWorkspaceLiveSnapshotPreservesRealMetadataAndVerifiesChanges(t *testing.T) {
	store, root := liveSnapshotTestStore(t)
	for _, relative := range []string{".", "src", "src/data.txt"} {
		path := filepath.Join(root, relative)
		if err := unix.Setxattr(path, "user.morde-snapshot", []byte(relative), 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
				t.Skipf("filesystem has no extended attribute support: %v", err)
			}
			t.Fatal(err)
		}
		setLiveSnapshotPOSIXACL(t, path)
	}
	snapshot, err := readWorkspaceLiveSnapshot(context.Background(), store, "u1234567", "w1234567", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	metadataByPath := make(map[string]struct {
		xattrs []workspace.ExtendedAttribute
		acl    *workspace.NativeACL
	})
	for _, directory := range snapshot.directories {
		if !directory.MetadataKnown || directory.Mode == nil || directory.ModTimeNS == nil {
			t.Fatalf("directory metadata incomplete: %+v", directory)
		}
		metadataByPath[directory.Path] = struct {
			xattrs []workspace.ExtendedAttribute
			acl    *workspace.NativeACL
		}{directory.Xattrs, directory.ACL}
	}
	for _, file := range snapshot.files {
		if !file.MetadataKnown || file.ModTimeNS == nil {
			t.Fatalf("file metadata incomplete: %+v", file)
		}
		if file.Kind == workspace.FileKindSymlink && (file.Path != "link" || file.Mode != 0 || file.SymlinkTarget != "src/data.txt") {
			t.Fatalf("invalid symlink snapshot: %+v", file)
		}
		metadataByPath[file.Path] = struct {
			xattrs []workspace.ExtendedAttribute
			acl    *workspace.NativeACL
		}{file.Xattrs, file.ACL}
	}
	for _, relative := range []string{".", "src", "src/data.txt"} {
		value, ok := metadataByPath[relative]
		if !ok || len(value.xattrs) != 1 || value.xattrs[0].Name != "user.morde-snapshot" ||
			string(value.xattrs[0].Value) != relative || value.acl == nil || value.acl.Platform != "linux" ||
			value.acl.Format != "linux-posix-acl-v1" {
			t.Fatalf("native metadata for %q = %+v", relative, value)
		}
	}
	if _, ok := metadataByPath["link"]; !ok {
		t.Fatal("symlink metadata was omitted")
	}
	matches, err := store.MatchesManifest(context.Background(), "u1234567", "w1234567",
		snapshot.files, snapshot.emptyDirectories, snapshot.directories)
	if err != nil || !matches {
		t.Fatalf("real Workspace verifier rejected snapshot: matches=%t err=%v", matches, err)
	}
	for _, relative := range []string{".", "src", "src/data.txt"} {
		path := filepath.Join(root, relative)
		if err := unix.Setxattr(path, "user.morde-snapshot", []byte("changed"), 0); err != nil {
			t.Fatal(err)
		}
		matches, err = store.MatchesManifest(context.Background(), "u1234567", "w1234567",
			snapshot.files, snapshot.emptyDirectories, snapshot.directories)
		if err != nil || matches {
			t.Fatalf("real Workspace verifier accepted changed %q xattr: matches=%t err=%v", relative, matches, err)
		}
		if relative != "src/data.txt" {
			if err := unix.Setxattr(path, "user.morde-snapshot", []byte(relative), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	changed, err := readWorkspaceLiveSnapshot(context.Background(), store, "u1234567", "w1234567", 1<<20)
	if err != nil || changed.manifestSHA256 == snapshot.manifestSHA256 {
		t.Fatalf("changed metadata did not change snapshot identity: err=%v", err)
	}
}

func TestWorkspaceLiveSnapshotRejectsUnsupportedOrChangedTree(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(string) error
	}{
		{name: "reserved staging", prepare: func(root string) error {
			return os.WriteFile(filepath.Join(root, ".morde-sync-tmp-hidden"), []byte("hidden"), 0o600)
		}},
		{name: "reserved recovery", prepare: func(root string) error { return os.Mkdir(filepath.Join(root, ".morde-preserved"), 0o700) }},
		{name: "escaping symlink", prepare: func(root string) error { return os.Symlink("/etc/passwd", filepath.Join(root, "outside")) }},
		{name: "special file", prepare: func(root string) error { return unix.Mkfifo(filepath.Join(root, "pipe"), 0o600) }},
		{name: "setuid file", prepare: func(root string) error { return unix.Chmod(filepath.Join(root, "src", "data.txt"), 0o4755) }},
		{name: "sticky root", prepare: func(root string) error { return unix.Chmod(root, 0o1755) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, root := liveSnapshotTestStore(t)
			if err := test.prepare(root); err != nil {
				t.Fatal(err)
			}
			if _, err := readWorkspaceLiveSnapshot(context.Background(), store, "u1234567", "w1234567", 1<<20); err == nil {
				t.Fatal("snapshot accepted an unsupported or omitted entry")
			}
		})
	}
	t.Run("quota and block change", func(t *testing.T) {
		store, root := liveSnapshotTestStore(t)
		if _, err := readWorkspaceLiveSnapshot(context.Background(), store, "u7654321", "w1234567", 1<<20); err == nil {
			t.Fatal("snapshot read another user's Workspace")
		}
		if _, err := readWorkspaceLiveSnapshot(context.Background(), store, "u1234567", "w1234567", 1); domain.CodeOf(err) != domain.CodeRequestTooLarge {
			t.Fatalf("snapshot did not enforce byte limit: %v", err)
		}
		snapshot, err := readWorkspaceLiveSnapshot(context.Background(), store, "u1234567", "w1234567", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		var digest string
		for _, file := range snapshot.files {
			if file.Path == "src/data.txt" {
				digest = file.Chunks[0].SHA256
			}
		}
		if digest == "" {
			t.Fatal("file block missing")
		}
		if err := os.WriteFile(filepath.Join(root, "src", "data.txt"), []byte("different contents"), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshot.readBlock(store, "u1234567", "w1234567", digest); err == nil {
			t.Fatal("snapshot accepted changed content while reading a block")
		}
	})
}

func TestWorkspaceLiveSnapshotPreservesHardlinkTopology(t *testing.T) {
	store, root := liveSnapshotTestStore(t)
	anchor := filepath.Join(root, "src", "data.txt")
	linked := filepath.Join(root, "src", "hardlink.txt")
	if err := os.Link(anchor, linked); err != nil {
		t.Fatal(err)
	}
	snapshot, err := readWorkspaceLiveSnapshot(context.Background(), store, "u1234567", "w1234567", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, file := range snapshot.files {
		if file.Path == "src/hardlink.txt" {
			found = file.HardlinkTo == "src/data.txt"
		}
	}
	if !found {
		t.Fatal("snapshot omitted the hardlink anchor")
	}
	matches, err := store.MatchesManifest(context.Background(), "u1234567", "w1234567",
		snapshot.files, snapshot.emptyDirectories, snapshot.directories)
	if err != nil || !matches {
		t.Fatalf("real verifier rejected hardlink snapshot: matches=%t err=%v", matches, err)
	}
	data, err := os.ReadFile(linked)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(linked); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(linked, data, 0o640); err != nil {
		t.Fatal(err)
	}
	matches, err = store.MatchesManifest(context.Background(), "u1234567", "w1234567",
		snapshot.files, snapshot.emptyDirectories, snapshot.directories)
	if err != nil || matches {
		t.Fatalf("real verifier accepted detached hardlink: matches=%t err=%v", matches, err)
	}
}
