package postgres

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	mordesync "morde-sync"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/store/postgres/sqlcgen"
)

type taskValidationCurrentCandidate struct {
	published taskCompletionWorkspaceCandidate
	snapshot  string
	files     []workspace.File
}

// The caller evaluates under the Task/Workspace fences. The result event and
// publish receipt remain locked while the durable revision is reconstructed.
func taskValidationCandidateForReplay(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	current taskValidationReplayTask) (*taskValidationCurrentCandidate, error) {
	if current.workspaceID == "" || !current.inputRevision.Valid || !current.checkpointRevision.Valid {
		return nil, nil
	}
	owner, err := lockWorkspaceOwnershipForRead(ctx, tx, current.workspaceID)
	if err != nil {
		return nil, err
	}
	if owner != current.workspaceOwnerID {
		return nil, nil
	}
	var lockedTask string
	if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 AND owner_id=$2 FOR SHARE`, claim.TaskID, claim.OwnerID).Scan(&lockedTask); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("lock Task candidate for validation: %w", err)
	}
	var payload []byte
	if err := tx.QueryRow(ctx, `SELECT payload FROM task_events WHERE task_id=$1 AND sequence=$2
AND event_type='task.result' AND task_revision=$3 AND result_content_sha256=$4 FOR SHARE`,
		claim.TaskID, claim.ResultEventSequence, claim.TaskRevision, claim.ResultSHA256).Scan(&payload); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read Task candidate result event: %w", err)
	}
	candidate, err := parseTaskCompletionWorkspaceCandidate("task.result", payload)
	if err != nil || candidate == nil {
		return nil, nil
	}
	if candidate.TaskRevision != claim.TaskRevision || candidate.WorkspaceID != current.workspaceID ||
		candidate.InputRevision != current.inputRevision.Int64 || candidate.WorkspaceRevision != current.checkpointRevision.Int64 ||
		candidate.InputManifestSHA256 != hex.EncodeToString(current.contextDigest) {
		return nil, nil
	}
	taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: claim.TaskID, OwnerID: claim.OwnerID})
	if err != nil {
		return nil, fmt.Errorf("read Task candidate identity: %w", err)
	}
	if err := verifyTaskCompletionWorkspaceCandidate(ctx, tx, taskRow, claim.TaskRevision, taskRow.CurrentStep, *candidate); err != nil {
		if domain.CodeOf(err) == domain.CodeWorkspaceConflict {
			return nil, nil
		}
		return nil, err
	}
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, candidate.WorkspaceID, candidate.WorkspaceRevision)
	if err != nil {
		return nil, err
	}
	manifest, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil || manifest != candidate.ManifestSHA256 {
		return nil, nil
	}
	snapshot, err := taskValidationWorkspaceSnapshotSHA256(files, emptyDirectories, directories)
	if err != nil {
		return nil, nil
	}
	return &taskValidationCurrentCandidate{published: *candidate, snapshot: snapshot, files: files}, nil
}

// taskValidationWorkspaceSnapshotSHA256 uses the Runtime's content digest,
// which differs from the persisted publish-manifest digest.
func taskValidationWorkspaceSnapshotSHA256(files []workspace.File, emptyDirectories []string, directories []workspace.Directory) (string, error) {
	manifest := mordesync.Manifest{FileCount: int64(len(files)), Files: make([]mordesync.File, 0, len(files)),
		EmptyDirectories: append([]string{}, emptyDirectories...), Directories: make([]mordesync.Directory, 0, len(directories))}
	for _, file := range files {
		if file.SizeBytes < 0 || manifest.TotalBytes > math.MaxInt64-file.SizeBytes {
			return "", errors.New("candidate Workspace size is invalid")
		}
		manifest.TotalBytes += file.SizeBytes
		value := mordesync.File{Path: file.Path, Kind: file.Kind, SymlinkTarget: file.SymlinkTarget,
			HardlinkTo: file.HardlinkTo, MetadataKnown: file.MetadataKnown,
			Xattrs: taskValidationSnapshotXattrs(file.Xattrs), ACL: taskValidationSnapshotACL(file.ACL),
			Size: file.SizeBytes, Mode: file.Mode, SHA256: file.SHA256, Blocks: make([]mordesync.Block, 0, len(file.Chunks))}
		if file.ModTimeNS != nil {
			value.ModTimeNS, value.ModTimeKnown = *file.ModTimeNS, true
		}
		var offset int64
		for _, chunk := range file.Chunks {
			if chunk.SizeBytes < 0 || offset > math.MaxInt64-chunk.SizeBytes {
				return "", errors.New("candidate Workspace chunk size is invalid")
			}
			value.Blocks = append(value.Blocks, mordesync.Block{Offset: offset, Size: chunk.SizeBytes, SHA256: chunk.SHA256})
			offset += chunk.SizeBytes
		}
		manifest.Files = append(manifest.Files, value)
	}
	for _, directory := range directories {
		value := mordesync.Directory{Path: directory.Path, MetadataKnown: directory.MetadataKnown,
			Xattrs: taskValidationSnapshotXattrs(directory.Xattrs), ACL: taskValidationSnapshotACL(directory.ACL)}
		if directory.Mode != nil {
			value.Mode, value.ModeKnown = *directory.Mode, true
		}
		if directory.ModTimeNS != nil {
			value.ModTimeNS, value.ModTimeKnown = *directory.ModTimeNS, true
		}
		manifest.Directories = append(manifest.Directories, value)
	}
	return mordesync.TaskWorkspaceSnapshotSHA256(manifest)
}

func taskValidationSnapshotXattrs(values []workspace.ExtendedAttribute) []mordesync.ExtendedAttribute {
	result := make([]mordesync.ExtendedAttribute, len(values))
	for index, value := range values {
		result[index] = mordesync.ExtendedAttribute{Name: value.Name, Value: value.Value}
	}
	return result
}

func taskValidationSnapshotACL(value *workspace.NativeACL) *mordesync.NativeACL {
	if value == nil {
		return nil
	}
	return &mordesync.NativeACL{Platform: value.Platform, Format: value.Format, Data: value.Data}
}
