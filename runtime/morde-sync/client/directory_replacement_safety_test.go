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

func TestLiveDownloadReplacesFileWithDirectoryOnlyAfterPreservingBaseline(t *testing.T) {
	for _, scenario := range []string{"matching file", "changed file", "missing file", "previously preserved"} {
		t.Run(scenario, func(t *testing.T) {
			parent := t.TempDir()
			directory := filepath.Join(parent, "workspace")
			if err := os.Mkdir(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			baseline := makeFile("target", []byte("baseline"))
			switch scenario {
			case "matching file", "previously preserved":
				writeTestFile(t, directory, "target", "baseline")
			case "changed file":
				writeTestFile(t, directory, "target", "local change")
			}
			if scenario == "previously preserved" {
				if _, removed, err := removeIfHash(context.Background(), directory, testWorkspace, baseline); err != nil || !removed {
					t.Fatalf("preserve baseline before retry: removed=%t err=%v", removed, err)
				}
			}
			var acknowledgements atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/workspaces/" + testWorkspace + "/manifest":
					_ = json.NewEncoder(w).Encode(workspaceManifest{WorkspaceID: testWorkspace, Revision: 1, Files: []workspaceFile{}, EmptyDirectories: []string{"target"}})
				case "/api/workspaces/" + testWorkspace + "/sync-sessions/" + testSession + "/download-actions/ack":
					acknowledgements.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := New(server.URL, "test-token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			action := DownloadAction{Path: "target", Action: "directory_upsert"}
			session := SyncSession{ID: testSession, WorkspaceID: testWorkspace, Policy: "live", TargetRevision: 1, DownloadActions: []DownloadAction{action}}
			options := SyncOptions{WorkspaceID: testWorkspace, Directory: directory, Baseline: mordesync.Manifest{Files: []mordesync.File{baseline}}}
			conflicts, err := client.downloadMissing(context.Background(), options, session, map[string]mordesync.File{"target": baseline}, nil, nil, nil,
				map[string]DownloadAction{"target": action}, &progressReporter{})
			if scenario == "matching file" || scenario == "previously preserved" {
				info, statErr := os.Stat(filepath.Join(directory, "target"))
				copies, listErr := ListPreserved(context.Background(), directory, testWorkspace)
				if err != nil || len(conflicts) != 0 || statErr != nil || !info.IsDir() || acknowledgements.Load() != 1 || listErr != nil || len(copies) != 1 {
					t.Fatalf("replacement failed: conflicts=%v err=%v stat=%v acknowledgements=%d copies=%v listErr=%v", conflicts, err, statErr, acknowledgements.Load(), copies, listErr)
				}
				return
			}
			if err == nil || acknowledgements.Load() != 0 {
				t.Fatalf("unsafe replacement was acknowledged: conflicts=%v err=%v acknowledgements=%d", conflicts, err, acknowledgements.Load())
			}
			if scenario == "changed file" {
				assertLocalFile(t, directory, "target", "local change")
			} else if _, statErr := os.Lstat(filepath.Join(directory, "target")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("missing file was replaced without a recovery copy: %v", statErr)
			}
		})
	}
}

func TestLiveDownloadReplacesOnlyVerifiedEmptyDirectoryWithFile(t *testing.T) {
	for _, scenario := range []string{"matching directory", "nonempty directory", "unverified directory", "already acknowledged"} {
		t.Run(scenario, func(t *testing.T) {
			directory := t.TempDir()
			if err := os.Mkdir(filepath.Join(directory, "target"), 0o700); err != nil {
				t.Fatal(err)
			}
			if scenario == "nonempty directory" {
				writeTestFile(t, directory, "target/local.txt", "keep")
			}
			remote := makeFile("target", nil)
			var acknowledgements atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/workspaces/" + testWorkspace + "/manifest":
					_ = json.NewEncoder(w).Encode(workspaceManifest{WorkspaceID: testWorkspace, Revision: 1, Files: []workspaceFile{toWorkspaceFile(remote)}})
				case "/api/workspaces/" + testWorkspace + "/sync-sessions/" + testSession + "/download-actions/ack":
					acknowledgements.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := New(server.URL, "test-token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			action := upsertAction(remote)
			action.Applied = scenario == "already acknowledged"
			session := SyncSession{ID: testSession, WorkspaceID: testWorkspace, Policy: "live", TargetRevision: 1, DownloadActions: []DownloadAction{action}}
			options := SyncOptions{WorkspaceID: testWorkspace, Directory: directory, Baseline: mordesync.Manifest{EmptyDirectories: []string{"target"}}}
			initialDirectories := []string{"target"}
			if scenario == "unverified directory" {
				initialDirectories = nil
			}
			conflicts, err := client.downloadMissing(context.Background(), options, session, nil, nil, initialDirectories, nil,
				map[string]DownloadAction{"target": action}, &progressReporter{})
			if scenario == "matching directory" {
				data, readErr := os.ReadFile(filepath.Join(directory, "target"))
				if err != nil || len(conflicts) != 0 || readErr != nil || len(data) != 0 || acknowledgements.Load() != 1 {
					t.Fatalf("replacement failed: conflicts=%v err=%v data=%q readErr=%v acknowledgements=%d", conflicts, err, data, readErr, acknowledgements.Load())
				}
				return
			}
			info, statErr := os.Stat(filepath.Join(directory, "target"))
			if err == nil || len(conflicts) != 1 || statErr != nil || !info.IsDir() || acknowledgements.Load() != 0 {
				t.Fatalf("unsafe directory replacement: conflicts=%v err=%v stat=%v acknowledgements=%d", conflicts, err, statErr, acknowledgements.Load())
			}
			if scenario == "nonempty directory" {
				assertLocalFile(t, directory, "target/local.txt", "keep")
			}
		})
	}
}
