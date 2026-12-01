package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	mordesync "morde-sync"
)

func TestDownloadDirectoryDeletionPreservesUnverifiedLocalChanges(t *testing.T) {
	for _, tc := range []struct {
		name       string
		initial    string
		baseline   []string
		scope      []string
		applied    bool
		wantError  bool
		wantAbsent bool
		wantAck    bool
	}{
		{name: "remove verified empty directory", initial: "empty", baseline: []string{"old"}, wantAbsent: true, wantAck: true},
		{name: "preserve newly added child", initial: "nonempty", baseline: []string{"old"}, wantError: true},
		{name: "preserve unverified directory", initial: "empty", wantError: true},
		{name: "preserve directory outside scope", initial: "empty", baseline: []string{"old"}, scope: []string{"other"}, wantError: true},
		{name: "acknowledged deletion is still absent", baseline: []string{"old"}, applied: true, wantAbsent: true, wantAck: true},
		{name: "preserve recreated directory after acknowledgement", initial: "empty", baseline: []string{"old"}, applied: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			target := filepath.Join(directory, "old")
			if tc.initial != "" {
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.initial == "nonempty" {
				if err := os.WriteFile(filepath.Join(target, "local.txt"), []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var acknowledgements atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/workspaces/"+testWorkspace+"/sync-sessions/"+testSession+"/download-actions/ack" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var action DownloadAction
				if err := json.NewDecoder(r.Body).Decode(&action); err != nil || action.Path != "old" || action.Action != "directory_delete" {
					t.Errorf("unexpected acknowledgement: %+v, %v", action, err)
				}
				acknowledgements.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			client, err := New(server.URL, "test-token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			action := DownloadAction{Path: "old", Action: "directory_delete", Applied: tc.applied}
			session := SyncSession{ID: testSession, WorkspaceID: testWorkspace, Policy: "live", DownloadActions: []DownloadAction{action}}
			options := SyncOptions{WorkspaceID: testWorkspace, Directory: directory, Scope: tc.scope, Baseline: mordesync.Manifest{EmptyDirectories: tc.baseline}}
			_, err = client.downloadMissing(context.Background(), options, session, nil, nil, nil, nil, nil, &progressReporter{})
			if (err != nil) != tc.wantError {
				t.Fatalf("download directory deletion error = %v, wantError %t", err, tc.wantError)
			}
			_, statErr := os.Lstat(target)
			if errors.Is(statErr, os.ErrNotExist) != tc.wantAbsent {
				t.Errorf("directory state: %v, wantAbsent %t", statErr, tc.wantAbsent)
			}
			if tc.initial == "nonempty" {
				data, readErr := os.ReadFile(filepath.Join(target, "local.txt"))
				if readErr != nil || string(data) != "keep" {
					t.Errorf("local child not preserved: %q, %v", data, readErr)
				}
			}
			if (acknowledgements.Load() == 1) != tc.wantAck {
				t.Errorf("acknowledgements = %d, wantAck %t", acknowledgements.Load(), tc.wantAck)
			}
		})
	}
}

func TestDownloadEmptyDirectoryDoesNotReplaceLocalFile(t *testing.T) {
	for _, existingFile := range []bool{false, true} {
		t.Run(map[bool]string{false: "create missing directory", true: "preserve existing file"}[existingFile], func(t *testing.T) {
			directory := t.TempDir()
			target := filepath.Join(directory, "new")
			if existingFile {
				if err := os.WriteFile(target, []byte("local content"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var acknowledgements atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/workspaces/" + testWorkspace + "/manifest":
					_ = json.NewEncoder(w).Encode(workspaceManifest{WorkspaceID: testWorkspace, Revision: 1, Files: []workspaceFile{}, EmptyDirectories: []string{"new"}})
				case "/api/workspaces/" + testWorkspace + "/sync-sessions/" + testSession + "/download-actions/ack":
					acknowledgements.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := New(server.URL, "test-token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			action := DownloadAction{Path: "new", Action: "directory_upsert"}
			session := SyncSession{ID: testSession, WorkspaceID: testWorkspace, Policy: "fill_missing", TargetRevision: 1, DownloadActions: []DownloadAction{action}}
			options := SyncOptions{WorkspaceID: testWorkspace, Directory: directory}
			conflicts, err := client.downloadMissing(context.Background(), options, session, nil, nil, nil, nil, map[string]DownloadAction{"new": action}, &progressReporter{})
			if existingFile {
				data, readErr := os.ReadFile(target)
				if err == nil || len(conflicts) != 1 || readErr != nil || string(data) != "local content" || acknowledgements.Load() != 0 {
					t.Fatalf("existing file changed or acknowledged: conflicts=%v err=%v file=%q read=%v acknowledgements=%d", conflicts, err, data, readErr, acknowledgements.Load())
				}
			} else {
				info, statErr := os.Stat(target)
				if err != nil || len(conflicts) != 0 || statErr != nil || !info.IsDir() || acknowledgements.Load() != 1 {
					t.Fatalf("new directory not applied: conflicts=%v err=%v stat=%v acknowledgements=%d", conflicts, err, statErr, acknowledgements.Load())
				}
			}
		})
	}
}
