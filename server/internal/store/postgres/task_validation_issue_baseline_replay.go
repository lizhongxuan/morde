package postgres

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// readTaskValidationIssueBaselineReplay projects only a single immutable B01
// receipt, revalidating the Task, Workspace input, current authorization, and
// every approved operation in the same transaction as the typed replay read.
func (s *Store) readTaskValidationIssueBaselineReplay(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	current taskValidationReplayTask) (*app.TaskValidationIssueBaselineReplayEvidence, error) {
	projection := &app.TaskValidationIssueBaselineReplayEvidence{State: app.TaskValidationIssueBaselineReplayPending}
	if current.ownerID != claim.OwnerID || current.initiatorID != claim.InitiatorID ||
		current.conversationID != claim.ConversationID || current.currentRevision != claim.TaskRevision ||
		current.desiredRevision != claim.TaskRevision {
		projection.State = app.TaskValidationIssueBaselineReplayIncomplete
		return projection, nil
	}

	lockedTask, err := lockTaskGitHubIssueBaselineTask(ctx, tx, claim.OwnerID, claim.TaskID, false)
	if errors.Is(err, pgx.ErrNoRows) || domain.CodeOf(err) == domain.CodeNotFound {
		projection.State = app.TaskValidationIssueBaselineReplayIncomplete
		return projection, nil
	}
	if err != nil {
		return nil, err
	}
	if lockedTask.ID != claim.TaskID || lockedTask.OwnerID != current.ownerID ||
		lockedTask.InitiatorID != current.initiatorID || lockedTask.ConversationID != current.conversationID ||
		lockedTask.CurrentRevision == nil || *lockedTask.CurrentRevision != current.currentRevision ||
		lockedTask.DesiredRevision == nil || *lockedTask.DesiredRevision != current.desiredRevision ||
		lockedTask.Authorization.Version != current.authVersion || lockedTask.WorkspaceID != current.workspaceID ||
		lockedTask.InputRevision == nil || !current.inputRevision.Valid ||
		*lockedTask.InputRevision != current.inputRevision.Int64 ||
		lockedTask.WorkspaceCheckpointRevision == nil || !current.checkpointRevision.Valid ||
		*lockedTask.WorkspaceCheckpointRevision != current.checkpointRevision.Int64 {
		projection.State = app.TaskValidationIssueBaselineReplayIncomplete
		return projection, nil
	}

	rows, err := tx.Query(ctx, `SELECT id FROM task_github_issue_baselines
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 ORDER BY id FOR SHARE`, claim.OwnerID, claim.TaskID, claim.TaskRevision)
	if err != nil {
		return nil, fmt.Errorf("find Task validation Issue baseline receipts: %w", err)
	}
	ids := make([]int64, 0, 2)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan Task validation Issue baseline receipt: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate Task validation Issue baseline receipts: %w", err)
	}
	rows.Close()
	projection.ReceiptCount = len(ids)
	if len(ids) == 0 {
		return projection, nil
	}
	if len(ids) != 1 {
		projection.State = app.TaskValidationIssueBaselineReplayIncomplete
		return projection, nil
	}

	record, err := s.loadTaskGitHubIssueBaseline(ctx, tx, ids[0])
	if err != nil {
		if domain.CodeOf(err) == domain.CodeInvalidState && !taskReplayOperationResultExpired(err) {
			projection.State = app.TaskValidationIssueBaselineReplayIncomplete
			return projection, nil
		}
		return nil, err
	}
	evidence := record.Evidence
	projection.IssueURL = evidence.IssueURL
	projection.IssueNumber = evidence.IssueNumber
	projection.Repository = evidence.Repository
	projection.CommitSHA = evidence.CommitSHA
	projection.RootTreeSHA = evidence.RootTreeSHA
	projection.ReceiptSHA256 = hex.EncodeToString(evidence.ReceiptSHA256)
	projection.WorkspaceID = evidence.WorkspaceID
	projection.WorkspaceBindingVersion = evidence.BindingVersion
	projection.InputRevision = evidence.InputRevision
	projection.InputManifestSHA256 = hex.EncodeToString(evidence.WorkspaceInputSHA256)
	projection.CheckpointRevision = evidence.CheckpointRevision
	projection.SourceContentVerified = evidence.MatchesSourceContent

	if err := s.verifyTaskGitHubIssueBaselineCurrent(ctx, tx, lockedTask, evidence, false); err != nil {
		if !taskReplayOperationResultExpired(err) && (baselineStalenessError(err) || domain.CodeOf(err) == domain.CodeInvalidState) {
			projection.State = app.TaskValidationIssueBaselineReplayIncomplete
			return projection, nil
		}
		return nil, err
	}
	if view := evidence.BaselineView; view != nil {
		projection.BaselineViewPinned = view.ReadOnly
		projection.BaselineSourceViewID = view.SourceViewID
		projection.BaselineSourceSHA256 = view.SourceSnapshotSHA256
		projection.BaselineViewID = view.ViewID
		projection.BaselineViewSHA256 = view.SnapshotSHA256
		projection.PairingReceiptSHA256 = view.PairingReceiptSHA256
	}
	projection.StoreCurrent = true
	if projection.SourceContentVerified {
		projection.State = app.TaskValidationIssueBaselineReplayCurrent
	} else {
		projection.State = app.TaskValidationIssueBaselineReplayIncomplete
	}
	return projection, nil
}
