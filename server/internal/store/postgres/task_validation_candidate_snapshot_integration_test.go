package postgres

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mordesync "morde-sync"

	"morde/server/internal/domain/workspace"
)

// The Runtime and the stored revision use different canonical digests; both
// must describe the same scanned tree, including its native metadata.
func TestTaskValidationCandidateSnapshotMatchesRealScanAndStoredRevision(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src", "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "src", "a.txt")
	if err := os.WriteFile(file, []byte("candidate test output"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(root, "src", "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(root, "src", "link")); err != nil {
		t.Fatal(err)
	}
	scanned, err := mordesync.Scan(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, err := mordesync.TaskWorkspaceSnapshotSHA256(scanned)
	if err != nil {
		t.Fatal(err)
	}
	store, pool := newTemporaryStore(t)
	owner := createTestUser(t, store, 3, 10_000, 20_000)
	value := createTestWorkspace(t, ctx, store, owner.ID, "task-validation-snapshot")
	if _, err := pool.Exec(ctx, `DELETE FROM workspace_revision_directories WHERE workspace_id=$1`, value.ID); err != nil {
		t.Fatal(err)
	}
	for _, file := range scanned.Files {
		chunks := make([]workspace.Chunk, 0, len(file.Blocks))
		for _, block := range file.Blocks {
			chunks = append(chunks, workspace.Chunk{SHA256: block.SHA256, SizeBytes: block.Size})
		}
		chunksJSON, err := json.Marshal(chunks)
		if err != nil {
			t.Fatal(err)
		}
		xattrsJSON, err := json.Marshal(append([]mordesync.ExtendedAttribute{}, file.Xattrs...))
		if err != nil {
			t.Fatal(err)
		}
		var aclJSON any
		if file.ACL != nil {
			aclJSON, err = json.Marshal(file.ACL)
			if err != nil {
				t.Fatal(err)
			}
		}
		var target, hardlink, modified any
		if file.SymlinkTarget != "" {
			target = file.SymlinkTarget
		}
		if file.HardlinkTo != "" {
			hardlink = file.HardlinkTo
		}
		if file.ModTimeKnown {
			modified = file.ModTimeNS
		}
		kind := file.Kind
		if kind == "" {
			kind = workspace.FileKindRegular
		}
		if _, err := pool.Exec(ctx, `INSERT INTO workspace_revision_files
(workspace_id,valid_from_revision,file_path,folded_path,size_bytes,sha256,mode,chunks,kind,symlink_target,hardlink_to,mod_time_ns,metadata_known,xattrs,acl)
VALUES ($1,0,$2,$3,$4,$5,$6,$7::jsonb,$8,$9,$10,$11,$12,$13::jsonb,$14::jsonb)`, value.ID,
			file.Path, strings.ToLower(file.Path), file.Size, file.SHA256, file.Mode, chunksJSON, kind, target,
			hardlink, modified, file.MetadataKnown, xattrsJSON, aclJSON); err != nil {
			t.Fatalf("persist scanned file %s: %v", file.Path, err)
		}
	}
	for _, directory := range scanned.Directories {
		xattrsJSON, err := json.Marshal(append([]mordesync.ExtendedAttribute{}, directory.Xattrs...))
		if err != nil {
			t.Fatal(err)
		}
		var aclJSON, mode, modified any
		if directory.ACL != nil {
			aclJSON, err = json.Marshal(directory.ACL)
			if err != nil {
				t.Fatal(err)
			}
		}
		if directory.ModeKnown {
			mode = directory.Mode
		}
		if directory.ModTimeKnown {
			modified = directory.ModTimeNS
		}
		if _, err := pool.Exec(ctx, `INSERT INTO workspace_revision_directories
(workspace_id,valid_from_revision,directory_path,folded_path,mode,mod_time_ns,metadata_known,xattrs,acl)
VALUES ($1,0,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb)`, value.ID, directory.Path,
			strings.ToLower(directory.Path), mode, modified, directory.MetadataKnown, xattrsJSON, aclJSON); err != nil {
			t.Fatalf("persist scanned directory %s: %v", directory.Path, err)
		}
	}
	for _, directory := range scanned.EmptyDirectories {
		if _, err := pool.Exec(ctx, `INSERT INTO workspace_revision_empty_directories
(workspace_id,valid_from_revision,directory_path,folded_path) VALUES ($1,0,$2,$3)`, value.ID,
			directory, strings.ToLower(directory)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE workspace_revisions SET file_count=$2,total_bytes=$3,directory_count=$4
WHERE workspace_id=$1 AND revision=0`, value.ID, scanned.FileCount, scanned.TotalBytes, len(scanned.EmptyDirectories)); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, value.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := taskValidationWorkspaceSnapshotSHA256(files, emptyDirectories, directories)
	if err != nil || got != want {
		t.Fatalf("stored candidate snapshot differs from Runtime scan: got %s want %s err %v", got, want, err)
	}
	published, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil || published == want {
		t.Fatalf("publish manifest and Runtime snapshot use different digest contracts: published=%s runtime=%s err=%v", published, want, err)
	}
	if len(directories) == 0 || directories[0].Mode == nil {
		t.Fatal("scanned candidate directory mode is missing")
	}
	changedMode := *directories[0].Mode ^ 0o100
	directories[0].Mode = &changedMode
	changed, err := taskValidationWorkspaceSnapshotSHA256(files, emptyDirectories, directories)
	if err != nil || changed == want {
		t.Fatalf("candidate directory metadata change did not change Runtime snapshot: %s, %v", changed, err)
	}
}
