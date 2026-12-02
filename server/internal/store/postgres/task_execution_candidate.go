package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/domain"
	"morde/server/internal/store/postgres/sqlcgen"
)

type taskCompletionWorkspaceCandidate struct {
	TaskRevision        int64
	AgentGeneration     int64
	WorkspaceID         string
	InputRevision       int64
	InputManifestSHA256 string
	BaseRevision        int64
	WorkspaceRevision   int64
	ManifestSHA256      string
}

// Older Task results do not carry a candidate. When a candidate is supplied,
// its complete identity must be present before it can be checked in the commit.
func parseTaskCompletionWorkspaceCandidate(eventType string, payload []byte) (*taskCompletionWorkspaceCandidate, error) {
	if eventType != "task.result" {
		return nil, nil
	}
	var event map[string]json.RawMessage
	if json.Unmarshal(payload, &event) != nil {
		return nil, nil
	}
	var detail map[string]json.RawMessage
	if json.Unmarshal(event["detail"], &detail) != nil {
		return nil, nil
	}
	stateJSON, hasState := detail["workspace_candidate_state"]
	candidateJSON, hasCandidate := detail["workspace_candidate"]
	if !hasState && !hasCandidate {
		return nil, nil
	}
	var state string
	if !hasState || json.Unmarshal(stateJSON, &state) != nil {
		return nil, domain.InvalidArgument("workspace_candidate", "Task Workspace candidate state is invalid")
	}
	if state == "unfixed" {
		if hasCandidate {
			return nil, domain.InvalidArgument("workspace_candidate", "unfixed Task Workspace candidate must not include a fixed identity")
		}
		return nil, nil
	}
	if state != "fixed" || !hasCandidate {
		return nil, domain.InvalidArgument("workspace_candidate", "fixed Task Workspace candidate identity is required")
	}
	var value struct {
		TaskRevision        *int64  `json:"task_revision"`
		AgentGeneration     *int64  `json:"agent_generation"`
		WorkspaceID         *string `json:"workspace_id"`
		InputRevision       *int64  `json:"input_revision"`
		InputManifestSHA256 *string `json:"input_manifest_sha256"`
		BaseRevision        *int64  `json:"base_revision"`
		WorkspaceRevision   *int64  `json:"workspace_revision"`
		ManifestSHA256      *string `json:"manifest_sha256"`
	}
	if json.Unmarshal(candidateJSON, &value) != nil || value.TaskRevision == nil || value.AgentGeneration == nil ||
		value.WorkspaceID == nil || value.InputRevision == nil || value.InputManifestSHA256 == nil ||
		value.BaseRevision == nil || value.WorkspaceRevision == nil || value.ManifestSHA256 == nil {
		return nil, domain.InvalidArgument("workspace_candidate", "fixed Task Workspace candidate identity is incomplete")
	}
	if *value.TaskRevision < 0 || *value.AgentGeneration < 1 || !domain.ValidWorkspaceID(*value.WorkspaceID) ||
		*value.InputRevision < 0 || *value.BaseRevision < *value.InputRevision || *value.WorkspaceRevision <= *value.BaseRevision ||
		!validReplayDigest(*value.InputManifestSHA256) || !validReplayDigest(*value.ManifestSHA256) {
		return nil, domain.InvalidArgument("workspace_candidate", "fixed Task Workspace candidate identity is invalid")
	}
	return &taskCompletionWorkspaceCandidate{TaskRevision: *value.TaskRevision, AgentGeneration: *value.AgentGeneration,
		WorkspaceID: *value.WorkspaceID, InputRevision: *value.InputRevision, InputManifestSHA256: *value.InputManifestSHA256,
		BaseRevision: *value.BaseRevision, WorkspaceRevision: *value.WorkspaceRevision, ManifestSHA256: *value.ManifestSHA256}, nil
}

// The caller holds the Task and Workspace locks. A later Workspace publish
// therefore cannot advance the checkpoint between this check and completion.
func verifyTaskCompletionWorkspaceCandidate(ctx context.Context, tx pgx.Tx, current sqlcgen.Task, revision int64, stepID string,
	candidate taskCompletionWorkspaceCandidate) error {
	if revision != candidate.TaskRevision || current.AgentGeneration != candidate.AgentGeneration ||
		!domain.ValidStepID(stepID) ||
		!current.WorkspaceID.Valid || current.WorkspaceID.String != candidate.WorkspaceID ||
		!current.InputRevision.Valid || current.InputRevision.Int64 != candidate.InputRevision ||
		!current.WorkspaceCheckpointRevision.Valid || current.WorkspaceCheckpointRevision.Int64 != candidate.WorkspaceRevision {
		return domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace candidate changed before completion")
	}
	var inputDigest []byte
	if err := tx.QueryRow(ctx, `SELECT context_digest FROM tasks WHERE id=$1`, current.ID).Scan(&inputDigest); err != nil {
		return fmt.Errorf("read Task input digest before candidate completion: %w", err)
	}
	if hex.EncodeToString(inputDigest) != candidate.InputManifestSHA256 {
		return domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace candidate input changed before completion")
	}
	var found int
	err := tx.QueryRow(ctx, `SELECT 1 FROM task_workspace_publish_receipts receipt
JOIN workspace_revisions revision ON revision.workspace_id=receipt.workspace_id AND revision.revision=receipt.published_revision
WHERE receipt.task_id=$1 AND receipt.owner_id=$2 AND receipt.workspace_id=$3 AND receipt.state='succeeded'
  AND receipt.base_revision=$4 AND receipt.published_revision=$5 AND receipt.manifest_sha256=$6
  AND (receipt.task_revision=$7 OR (receipt.task_revision IS NULL AND
    $8::boolean AND receipt.operation_key=$9))
LIMIT 1 FOR SHARE OF receipt,revision`, current.ID, current.OwnerID, candidate.WorkspaceID,
		candidate.BaseRevision, candidate.WorkspaceRevision, candidate.ManifestSHA256, candidate.TaskRevision,
		current.HostID.Valid, "task-workspace-publish:"+stepID+":"+candidate.WorkspaceID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace candidate receipt is unavailable")
	}
	if err != nil {
		return fmt.Errorf("read Task Workspace candidate receipt: %w", err)
	}
	return nil
}
