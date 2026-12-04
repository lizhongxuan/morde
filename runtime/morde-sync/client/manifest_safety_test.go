package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mordesync "morde-sync"
)

func TestManifestRejectsInconsistentServerPages(t *testing.T) {
	cursor := "next-page"
	goodMode, changedMode := uint32(0o755), uint32(0o700)
	tests := []struct {
		name  string
		pages []workspaceManifest
		want  string
	}{
		{
			name:  "wrong workspace",
			pages: []workspaceManifest{{WorkspaceID: "another-workspace", Revision: 7}},
			want:  "invalid manifest page",
		},
		{
			name: "revision changes between pages",
			pages: []workspaceManifest{
				{WorkspaceID: testWorkspace, Revision: 7, NextCursor: &cursor},
				{WorkspaceID: testWorkspace, Revision: 8},
			},
			want: "changed revision",
		},
		{
			name: "repeated cursor",
			pages: []workspaceManifest{
				{WorkspaceID: testWorkspace, Revision: 7, NextCursor: &cursor},
				{WorkspaceID: testWorkspace, Revision: 7, NextCursor: &cursor},
			},
			want: "cursor repeated",
		},
		{
			name: "conflicting directory metadata",
			pages: []workspaceManifest{
				{WorkspaceID: testWorkspace, Revision: 7, Directories: []workspaceDirectory{{Path: "docs", Mode: &goodMode}}, NextCursor: &cursor},
				{WorkspaceID: testWorkspace, Revision: 7, Directories: []workspaceDirectory{{Path: "docs", Mode: &changedMode}}},
			},
			want: "conflicting directory metadata",
		},
		{
			name:  "unsafe directory",
			pages: []workspaceManifest{{WorkspaceID: testWorkspace, Revision: 7, Directories: []workspaceDirectory{{Path: "../outside"}}}},
			want:  "invalid directory path",
		},
		{
			name:  "invalid directory permissions",
			pages: []workspaceManifest{{WorkspaceID: testWorkspace, Revision: 7, Directories: []workspaceDirectory{{Path: "docs", Mode: ptrUint32(0o1000)}}}},
			want:  "invalid directory permissions",
		},
		{
			name:  "invalid chunk digest",
			pages: []workspaceManifest{{WorkspaceID: testWorkspace, Revision: 7, Files: []workspaceFile{{Path: "file", Chunks: []workspaceChunk{{SHA256: "bad", SizeBytes: 1}}}}}},
			want:  "invalid chunk",
		},
		{
			name: "case-insensitive duplicate files",
			pages: []workspaceManifest{{WorkspaceID: testWorkspace, Revision: 7, Files: []workspaceFile{
				toWorkspaceFile(makeFile("A.txt", []byte("one"))), toWorkspaceFile(makeFile("a.txt", []byte("two"))),
			}}},
			want: "validate server workspace manifest",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/manifest") || requests >= len(test.pages) {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
					http.Error(w, "unexpected", http.StatusBadRequest)
					return
				}
				page := test.pages[requests]
				requests++
				if err := json.NewEncoder(w).Encode(page); err != nil {
					t.Errorf("encode manifest page: %v", err)
				}
			}))
			defer server.Close()
			client, err := New(server.URL, "test-token", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.manifest(context.Background(), testWorkspace, 7)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("manifest error = %v, want %q", err, test.want)
			}
			if requests != len(test.pages) {
				t.Fatalf("requests = %d, want %d", requests, len(test.pages))
			}
		})
	}
}

func ptrUint32(value uint32) *uint32 { return &value }

func TestManifestRevisionZeroDoesNotContactServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("empty workspace revision must not request a manifest")
		http.Error(w, "unexpected", http.StatusBadRequest)
	}))
	defer server.Close()
	client, err := New(server.URL, "test-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := client.manifest(context.Background(), testWorkspace, 0)
	if err != nil || manifest.FileCount != 0 || manifest.TotalBytes != 0 || len(manifest.Files) != 0 || len(manifest.EmptyDirectories) != 0 {
		t.Fatalf("empty manifest = %#v, %v", manifest, err)
	}
}

func TestDownloadActionsRejectUnsafeOrUnverifiedChanges(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, test := range []struct {
		name    string
		actions []DownloadAction
		policy  string
	}{
		{"missing action list", nil, "live"},
		{"parent traversal", []DownloadAction{{Path: "../outside", Action: "delete"}}, "live"},
		{"case collision", []DownloadAction{{Path: "File", Action: "delete"}, {Path: "file", Action: "delete"}}, "live"},
		{"unknown action", []DownloadAction{{Path: "file", Action: "rename"}}, "live"},
		{"delete during fill missing", []DownloadAction{{Path: "file", Action: "delete"}}, "fill_missing"},
		{"delete with digest", []DownloadAction{{Path: "file", Action: "delete", SHA256: &digest}}, "live"},
		{"upsert without digest", []DownloadAction{{Path: "file", Action: "upsert"}}, "live"},
		{"upsert with negative size", []DownloadAction{{Path: "file", Action: "upsert", SHA256: &digest, SizeBytes: -1}}, "live"},
		{"reserved directory name", []DownloadAction{{Path: "CON", Action: "directory_delete"}}, "live"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := downloadActionMap(test.actions, test.policy); err == nil {
				t.Fatal("unsafe download actions were accepted")
			}
		})
	}
	actions, err := downloadActionMap([]DownloadAction{
		{Path: ".", Action: "directory_upsert"},
		{Path: "docs", Action: "directory_delete"},
		{Path: "file", Action: "upsert", SHA256: &digest, SizeBytes: 1},
	}, "live")
	if err != nil || len(actions) != 3 {
		t.Fatalf("valid live actions = %#v, %v", actions, err)
	}
}

func TestTransferBlocksRejectInvalidOrDuplicatePlanEntries(t *testing.T) {
	valid := TransferBlock{Chunk: Chunk{SHA256: strings.Repeat("a", 64), SizeBytes: 1}, Role: "upload"}
	for _, blocks := range [][]TransferBlock{
		{valid, valid},
		{{Chunk: Chunk{SHA256: "bad", SizeBytes: 1}, Role: "upload"}},
		{{Chunk: Chunk{SHA256: valid.Chunk.SHA256, SizeBytes: 0}, Role: "upload"}},
		{{Chunk: Chunk{SHA256: valid.Chunk.SHA256, SizeBytes: mordesync.BlockSize + 1}, Role: "upload"}},
		{{Chunk: valid.Chunk, Role: "other"}},
	} {
		if _, err := transferBlockMap(blocks); err == nil {
			t.Errorf("invalid transfer blocks accepted: %#v", blocks)
		}
	}
	download := valid
	download.Role = "download"
	if result, err := transferBlockMap([]TransferBlock{valid, download}); err != nil || len(result) != 2 {
		t.Fatalf("different roles for same block = %#v, %v", result, err)
	}
}
