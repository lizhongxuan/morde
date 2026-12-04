package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	mordesync "morde-sync"
)

func TestPreservedRollbackDoesNotOverwriteConcurrentLocalFile(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "workspace")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, directory, "file.txt", "original")
	if _, removed, err := removeIfHash(context.Background(), directory, testWorkspace, makeFile("file.txt", []byte("original"))); err != nil || !removed {
		t.Fatalf("preserve original file: removed=%t err=%v", removed, err)
	}
	items, err := ListPreserved(context.Background(), directory, testWorkspace)
	if err != nil || len(items) != 1 {
		t.Fatalf("recovery copies = %v, %v", items, err)
	}
	archive := filepath.Join(preservedDirectory, testWorkspace, items[0].ID, "content")
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	writeTestFile(t, directory, "file.txt", "concurrent edit")
	if err := restorePreservedLink(root, directory, testWorkspace, archive, "file.txt"); err == nil {
		t.Fatal("rollback replaced a concurrent local edit")
	}
	assertLocalFile(t, directory, "file.txt", "concurrent edit")
	if err := os.Remove(filepath.Join(directory, "file.txt")); err != nil {
		t.Fatal(err)
	}
	if err := restorePreservedLink(root, directory, testWorkspace, archive, "file.txt"); err != nil {
		t.Fatalf("restore preserved original: %v", err)
	}
	assertLocalFile(t, directory, "file.txt", "original")
	if data, err := os.ReadFile(filepath.Join(parent, archive)); err != nil || string(data) != "original" {
		t.Fatalf("rollback removed the recovery copy: %q, %v", data, err)
	}
	if err := restorePreservedLink(root, directory, testWorkspace, archive, "../outside"); err == nil {
		t.Fatal("rollback accepted an unsafe destination")
	}
}

func TestPreservedRollbackRejectsEscapingSymlink(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "workspace")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, directory, "target.txt", "untouched")
	linkPath := filepath.Join(directory, "link")
	if err := os.Symlink("target.txt", linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	expected := mordesync.File{Path: "link", Kind: mordesync.FileKindSymlink, SymlinkTarget: "target.txt",
		Size: int64(len("target.txt")), SHA256: sumSHA256([]byte("target.txt")), ModTimeNS: info.ModTime().UnixNano(), ModTimeKnown: true}
	if _, removed, err := removeIfHash(context.Background(), directory, testWorkspace, expected); err != nil || !removed {
		t.Fatalf("preserve original symlink: removed=%t err=%v", removed, err)
	}
	items, err := ListPreserved(context.Background(), directory, testWorkspace)
	if err != nil || len(items) != 1 {
		t.Fatalf("recovery copies = %v, %v", items, err)
	}
	archive := filepath.Join(preservedDirectory, testWorkspace, items[0].ID, "content")
	archivePath := filepath.Join(parent, archive)
	if err := os.Remove(archivePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside", archivePath); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := restorePreservedLink(root, directory, testWorkspace, archive, "link"); err == nil {
		t.Fatal("rollback accepted an escaping archived symlink")
	}
	if _, err := os.Lstat(linkPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe symlink was restored: %v", err)
	}
	assertLocalFile(t, directory, "target.txt", "untouched")
}
