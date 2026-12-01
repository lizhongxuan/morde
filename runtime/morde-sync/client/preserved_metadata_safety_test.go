package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPreservedMetadataRejectsCorruptionWithoutChangingRecoveryCopy(t *testing.T) {
	for _, scenario := range []string{"wrong id", "wrong workspace", "escaping path", "missing timestamp", "unknown field", "trailing data", "oversized"} {
		t.Run(scenario, func(t *testing.T) {
			parent := t.TempDir()
			directory := filepath.Join(parent, "workspace")
			if err := os.Mkdir(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, directory, "note.txt", "baseline")
			if _, removed, err := removeIfHash(context.Background(), directory, testWorkspace, makeFile("note.txt", []byte("baseline"))); err != nil || !removed {
				t.Fatalf("preserve baseline: removed=%t err=%v", removed, err)
			}
			items, err := ListPreserved(context.Background(), directory, testWorkspace)
			if err != nil || len(items) != 1 {
				t.Fatalf("list baseline: items=%v err=%v", items, err)
			}
			entry := filepath.Join(parent, preservedDirectory, testWorkspace, items[0].ID)
			metadata := preservedFileMetadata{ID: items[0].ID, WorkspaceID: testWorkspace, Path: "note.txt", CreatedAt: time.Now().UTC()}
			switch scenario {
			case "wrong id":
				metadata.ID = "different"
			case "wrong workspace":
				metadata.WorkspaceID = "w7654321"
			case "escaping path":
				metadata.Path = "../outside.txt"
			case "missing timestamp":
				metadata.CreatedAt = time.Time{}
			}
			encoded, err := json.Marshal(metadata)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "unknown field":
				encoded = append(encoded[:len(encoded)-1], []byte(`,"extra":"unexpected"}`)...)
			case "trailing data":
				encoded = append(encoded, []byte(` {}`)...)
			case "oversized":
				encoded = []byte(strings.Repeat("x", 16<<10+1))
			}
			if err := os.WriteFile(filepath.Join(entry, "metadata.json"), encoded, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := ListPreserved(context.Background(), directory, testWorkspace); err == nil {
				t.Fatal("corrupt metadata was listed as a valid recovery copy")
			}
			if err := RestorePreserved(context.Background(), directory, testWorkspace, items[0].ID); err == nil {
				t.Fatal("corrupt metadata was restored")
			}
			if err := DeletePreserved(context.Background(), directory, testWorkspace, items[0].ID); err == nil {
				t.Fatal("corrupt metadata was deleted")
			}
			if content, err := os.ReadFile(filepath.Join(entry, "content")); err != nil || string(content) != "baseline" {
				t.Fatalf("recovery copy was changed: %q err=%v", content, err)
			}
			if _, err := os.Lstat(filepath.Join(directory, "note.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("corrupt recovery copy created a destination: %v", err)
			}
		})
	}
}

func TestDeletePreservedRejectsUnexpectedFiles(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "workspace")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, directory, "note.txt", "baseline")
	if _, removed, err := removeIfHash(context.Background(), directory, testWorkspace, makeFile("note.txt", []byte("baseline"))); err != nil || !removed {
		t.Fatalf("preserve baseline: removed=%t err=%v", removed, err)
	}
	items, err := ListPreserved(context.Background(), directory, testWorkspace)
	if err != nil || len(items) != 1 {
		t.Fatalf("list baseline: items=%v err=%v", items, err)
	}
	entry := filepath.Join(parent, preservedDirectory, testWorkspace, items[0].ID)
	if err := os.WriteFile(filepath.Join(entry, "unrecognized.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := DeletePreserved(context.Background(), directory, testWorkspace, items[0].ID); err == nil {
		t.Fatal("recovery directory with unrecognized files was deleted")
	}
	for name, want := range map[string]string{"content": "baseline", "unrecognized.txt": "keep"} {
		if data, err := os.ReadFile(filepath.Join(entry, name)); err != nil || string(data) != want {
			t.Fatalf("%s changed: %q err=%v", name, data, err)
		}
	}
}

func TestPreservedMetadataRejectsSymlinkEvenWhenTargetLooksValid(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "workspace")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	entry := filepath.Join(parent, preservedDirectory, testWorkspace, id)
	if err := os.MkdirAll(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	content, err := json.Marshal(preservedFileMetadata{ID: id, WorkspaceID: testWorkspace, Path: "note.txt", CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	contentPath := filepath.Join(entry, "content")
	if err := os.WriteFile(contentPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("content", filepath.Join(entry, "metadata.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := ListPreserved(context.Background(), directory, testWorkspace); err == nil {
		t.Fatal("metadata symlink was listed as a valid recovery copy")
	}
	if err := RestorePreserved(context.Background(), directory, testWorkspace, id); err == nil {
		t.Fatal("metadata symlink was restored")
	}
	if err := DeletePreserved(context.Background(), directory, testWorkspace, id); err == nil {
		t.Fatal("metadata symlink was deleted")
	}
	if got, err := os.ReadFile(contentPath); err != nil || string(got) != string(content) {
		t.Fatalf("recovery content changed: %q, %v", got, err)
	}
}
