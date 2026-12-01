package runtimefiles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareTaskWorkspaceRejectsDifferentOrStaleIdentity(t *testing.T) {
	for _, scenario := range []string{"host", "workspace", "binding", "input revision", "checkpoint regression", "manifest"} {
		t.Run(scenario, func(t *testing.T) {
			workspace, taskID, viewID, digest, viewPath := openTaskExportWorkspace(t, map[string]string{"note.txt": "original"})
			privatePath := filepath.Join(viewPath, "note.txt")
			if err := os.WriteFile(privatePath, []byte("private result"), 0o600); err != nil {
				t.Fatal(err)
			}
			metadataPath := filepath.Join(workspace.taskRootPath, taskID, viewID+".json")
			before, err := os.ReadFile(metadataPath)
			if err != nil {
				t.Fatal(err)
			}
			host, directory, binding, input, checkpoint, manifest := "habc1234", "wabc1234", int64(3), int64(4), int64(9), digest
			switch scenario {
			case "host":
				host = "h7654321"
			case "workspace":
				directory = "w7654321"
			case "binding":
				binding++
			case "input revision":
				input++
			case "checkpoint regression":
				checkpoint--
			case "manifest":
				manifest = strings.Repeat("0", 64)
			}
			if err := workspace.PrepareTaskWorkspaceView(context.Background(), host, taskID, directory, viewID, binding, input, checkpoint, manifest); !errors.Is(err, ErrTaskWorkspaceView) {
				t.Fatalf("prepare with different or stale identity = %v", err)
			}
			if got, err := os.ReadFile(privatePath); err != nil || string(got) != "private result" {
				t.Fatalf("private file changed: %q, %v", got, err)
			}
			if got, err := os.ReadFile(metadataPath); err != nil || string(got) != string(before) {
				t.Fatalf("identity record changed: %q, %v", got, err)
			}
		})
	}
}

func TestPrepareTaskWorkspaceRecoversOnlyAnUnmodifiedViewWithoutSidecar(t *testing.T) {
	for _, modified := range []bool{false, true} {
		name := "unchanged"
		if modified {
			name = "modified"
		}
		t.Run(name, func(t *testing.T) {
			workspace, taskID, viewID, digest, viewPath := openTaskExportWorkspace(t, map[string]string{"note.txt": "original"})
			metadataPath := filepath.Join(workspace.taskRootPath, taskID, viewID+".json")
			if err := os.Remove(metadataPath); err != nil {
				t.Fatal(err)
			}
			want := "original"
			if modified {
				want = "private result"
				if err := os.WriteFile(filepath.Join(viewPath, "note.txt"), []byte(want), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := workspace.PrepareTaskWorkspaceView(context.Background(), "habc1234", taskID, "wabc1234", viewID, 3, 4, 9, digest)
			if modified && !errors.Is(err, ErrTaskWorkspaceView) || !modified && err != nil {
				t.Fatalf("prepare after sidecar loss = %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(viewPath, "note.txt")); err != nil || string(got) != want {
				t.Fatalf("view content changed: %q, %v", got, err)
			}
			_, statErr := os.Lstat(metadataPath)
			if modified && !errors.Is(statErr, os.ErrNotExist) || !modified && statErr != nil {
				t.Fatalf("identity record state after recovery = %v", statErr)
			}
		})
	}
}

func TestPrepareTaskWorkspaceRejectsUnsafeSidecar(t *testing.T) {
	for _, scenario := range []string{"malformed", "unknown field", "trailing data", "wrong permissions", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			workspace, taskID, viewID, digest, viewPath := openTaskExportWorkspace(t, map[string]string{"note.txt": "original"})
			metadataPath := filepath.Join(workspace.taskRootPath, taskID, viewID+".json")
			original, err := os.ReadFile(metadataPath)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "malformed":
				err = os.WriteFile(metadataPath, []byte("{"), 0o600)
			case "unknown field":
				data := append(append([]byte(nil), original[:len(original)-1]...), []byte(`,"unexpected":true}`)...)
				err = os.WriteFile(metadataPath, data, 0o600)
			case "trailing data":
				err = os.WriteFile(metadataPath, append(original, []byte(` {}`)...), 0o600)
			case "wrong permissions":
				err = os.Chmod(metadataPath, 0o644)
			case "symlink":
				if err = os.Remove(metadataPath); err == nil {
					err = os.Symlink(filepath.Join(viewPath, "note.txt"), metadataPath)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := workspace.PrepareTaskWorkspaceView(context.Background(), "habc1234", taskID, "wabc1234", viewID, 3, 4, 10, digest); !errors.Is(err, ErrTaskWorkspaceView) {
				t.Fatalf("unsafe sidecar accepted: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(viewPath, "note.txt")); err != nil || string(got) != "original" {
				t.Fatalf("view content changed: %q, %v", got, err)
			}
		})
	}
}
