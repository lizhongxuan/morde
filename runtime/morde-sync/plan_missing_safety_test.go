package mordesync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPlanMissingDirectoriesPreservesExistingAndOutsideContent(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	for _, name := range []string{"empty", "nonempty"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "nonempty", "keep.txt"), []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	manifest := Manifest{Files: []File{}, EmptyDirectories: []string{"empty", "nonempty", "file", "link", "missing/child"}}
	plan, err := PlanMissing(context.Background(), root, manifest)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]ApplyStatus)
	for _, entry := range plan.DirectoryEntries {
		got[entry.Path] = entry.Status
	}
	want := map[string]ApplyStatus{
		"empty": ApplyPresent, "nonempty": ApplyConflict, "file": ApplyConflict,
		"link": ApplyConflict, "missing/child": ApplyMissingStatus,
	}
	if len(got) != len(want) {
		t.Fatalf("directory plan = %#v, want %#v", got, want)
	}
	for path, status := range want {
		if got[path] != status {
			t.Errorf("directory %q status = %q, want %q", path, got[path], status)
		}
	}
	if content, err := os.ReadFile(filepath.Join(root, "nonempty", "keep.txt")); err != nil || string(content) != "local" {
		t.Fatalf("local content changed: %q, %v", content, err)
	}
	if content, err := os.ReadFile(filepath.Join(outside, "keep.txt")); err != nil || string(content) != "outside" {
		t.Fatalf("outside content changed: %q, %v", content, err)
	}
}

func TestPlanMissingRejectsCancellationAndUnsafeManifests(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PlanMissing(ctx, root, Manifest{EmptyDirectories: []string{"new"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled plan error = %v", err)
	}
	if _, err := PlanMissing(context.Background(), root, Manifest{EmptyDirectories: []string{"../outside"}}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("unsafe directory plan error = %v", err)
	}
	if _, err := PlanMissing(nil, root, Manifest{}); err == nil {
		t.Fatal("plan accepted a nil context")
	}
}
