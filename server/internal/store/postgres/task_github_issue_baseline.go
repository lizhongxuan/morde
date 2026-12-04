package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/store/postgres/sqlcgen"
)

type taskGitHubIssueBaselineRecord struct {
	ID       int64
	Evidence app.TaskGitHubIssueBaselineEvidence
}

// RecordTaskGitHubIssueBaseline appends a receipt only after its Task,
// Workspace, current MCP grant, approved reads, and durable results agree in
// one transaction. Project Workspace locks precede the Task lock; the Task
// identity is rechecked after locking so revision updates cannot race insertion.
func (s *Store) RecordTaskGitHubIssueBaseline(ctx context.Context, value app.TaskGitHubIssueBaselineEvidence) (
	app.StoredTaskGitHubIssueBaseline, bool, error) {
	if ctx == nil {
		return app.StoredTaskGitHubIssueBaseline{}, false, domain.InvalidArgument("github_issue_baseline", "context is required")
	}
	if err := app.ValidateTaskGitHubIssueBaselineEvidence(value); err != nil {
		return app.StoredTaskGitHubIssueBaseline{}, false, err
	}
	var result app.StoredTaskGitHubIssueBaseline
	replayed := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		fence, projectScoped, err := lockGitHubBaselineProjectWorkspaceFence(ctx, tx, value)
		if err != nil {
			return err
		}
		current, err := lockTaskGitHubIssueBaselineTask(ctx, tx, value.OwnerID, value.TaskID, true)
		if err != nil {
			return err
		}
		if projectScoped {
			if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.TaskID, fence); err != nil {
				return err
			}
		}
		var existingID int64
		err = tx.QueryRow(ctx, `SELECT id FROM task_github_issue_baselines
WHERE task_id=$1 AND task_revision=$2 AND receipt_sha256=$3`, value.TaskID, value.TaskRevision, value.ReceiptSHA256).Scan(&existingID)
		if err == nil {
			existing, loadErr := s.loadTaskGitHubIssueBaseline(ctx, tx, existingID)
			if loadErr != nil {
				return loadErr
			}
			if !sameTaskGitHubIssueBaseline(existing.Evidence, value) {
				return domain.NewError(domain.CodeIdempotencyConflict, "Issue baseline receipt identity changed")
			}
			if err := s.verifyTaskGitHubIssueBaselineCurrent(ctx, tx, current, existing.Evidence, false); err != nil {
				return err
			}
			result, replayed = app.StoredTaskGitHubIssueBaseline{Evidence: existing.Evidence, Current: true}, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check existing GitHub Issue baseline: %w", err)
		}
		if err := s.verifyTaskGitHubIssueBaselineCurrent(ctx, tx, current, value, true); err != nil {
			return err
		}
		var copyRevision any
		var copyDigest any
		if value.WorkspaceCopyObserved {
			copyRevision, copyDigest = value.WorkspaceCopyRevision, value.WorkspaceCopySHA256
		}
		var projectID any
		var projectGrantVersion any
		if value.ProjectID != "" {
			projectID, projectGrantVersion = value.ProjectID, value.ProjectGrantVersion
		}
		var id int64
		err = tx.QueryRow(ctx, `INSERT INTO task_github_issue_baselines
(task_id,owner_id,initiator_id,conversation_id,task_revision,connector_id,connector_owner_id,project_id,project_grant_version,
 task_authorization_version,
 connector_revision,credential_version,grant_version,tool_schema_sha256,repository,issue_number,issue_url,commit_sha,root_tree_sha,
 workspace_id,workspace_owner_id,workspace_project_resource_version,binding_version,input_revision,checkpoint_revision,
 workspace_input_sha256,workspace_copy_revision,workspace_copy_sha256,workspace_copy_observed,matches_source_content,receipt,receipt_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31::jsonb,$32)
RETURNING id`, value.TaskID, value.OwnerID, value.InitiatorID, value.ConversationID, value.TaskRevision,
			value.ConnectorID, value.ConnectorOwnerID, projectID, projectGrantVersion, value.TaskAuthorizationVersion, value.ConnectorRevision,
			value.CredentialVersion, value.GrantVersion, value.ToolSchemaSHA256, value.Repository, value.IssueNumber,
			value.IssueURL, value.CommitSHA, value.RootTreeSHA, value.WorkspaceID, value.WorkspaceOwnerID,
			value.WorkspaceProjectResourceVersion, value.BindingVersion, value.InputRevision, value.CheckpointRevision,
			value.WorkspaceInputSHA256, copyRevision, copyDigest, value.WorkspaceCopyObserved, value.MatchesSourceContent,
			value.Receipt, value.ReceiptSHA256).Scan(&id)
		if err != nil {
			return storeError("record GitHub Issue baseline", "GitHub Issue baseline", err)
		}
		for ordinal, operation := range value.Operations {
			if _, err := tx.Exec(ctx, `INSERT INTO task_github_issue_baseline_operations
(baseline_id,ordinal,operation_kind,source_path,operation_id,call_id,tool_name,request_sha256,approval_id,approval_version,
 approval_request_sha256,result_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, id, ordinal, operation.Kind, operation.Path,
				operation.OperationID, operation.CallID, operation.ToolName, operation.RequestSHA256, operation.ApprovalID,
				operation.ApprovalVersion, operation.ApprovalRequestSHA256, operation.ResultSHA256); err != nil {
				return storeError("record GitHub Issue baseline operation", "GitHub Issue baseline operation", err)
			}
		}
		result = app.StoredTaskGitHubIssueBaseline{Evidence: value, Current: true}
		return nil
	})
	return result, replayed, err
}

// GetTaskGitHubIssueBaseline returns the original receipt and independently
// reports whether its Task revision, Workspace input, connector grant, and
// approved operation rows are still current.
func (s *Store) GetTaskGitHubIssueBaseline(ctx context.Context, ownerID, taskID string, revision int64,
	receiptSHA256 []byte) (app.StoredTaskGitHubIssueBaseline, error) {
	if ctx == nil || !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) || revision < 0 || len(receiptSHA256) != sha256.Size {
		return app.StoredTaskGitHubIssueBaseline{}, domain.InvalidArgument("github_issue_baseline", "baseline identity is invalid")
	}
	var result app.StoredTaskGitHubIssueBaseline
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `SELECT id FROM task_github_issue_baselines
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND receipt_sha256=$4`, ownerID, taskID, revision, receiptSHA256).Scan(&id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "Issue baseline not found")
			}
			return fmt.Errorf("find GitHub Issue baseline: %w", err)
		}
		record, err := s.loadTaskGitHubIssueBaseline(ctx, tx, id)
		if err != nil {
			return err
		}
		fence, projectScoped, err := lockGitHubBaselineProjectWorkspaceFence(ctx, tx, record.Evidence)
		if err != nil {
			if baselineStalenessError(err) {
				result = app.StoredTaskGitHubIssueBaseline{Evidence: record.Evidence, Current: false}
				return nil
			}
			return err
		}
		current, err := lockTaskGitHubIssueBaselineTask(ctx, tx, ownerID, taskID, false)
		if errors.Is(err, pgx.ErrNoRows) || domain.CodeOf(err) == domain.CodeNotFound {
			result = app.StoredTaskGitHubIssueBaseline{Evidence: record.Evidence, Current: false}
			return nil
		}
		if err != nil {
			return err
		}
		if projectScoped {
			if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, fence); err != nil {
				if baselineStalenessError(err) {
					result = app.StoredTaskGitHubIssueBaseline{Evidence: record.Evidence, Current: false}
					return nil
				}
				return err
			}
		}
		if current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != revision || *current.DesiredRevision != revision {
			result = app.StoredTaskGitHubIssueBaseline{Evidence: record.Evidence, Current: false}
			return nil
		}
		if err := s.verifyTaskGitHubIssueBaselineCurrent(ctx, tx, current, record.Evidence, false); err != nil {
			if baselineStalenessError(err) {
				result = app.StoredTaskGitHubIssueBaseline{Evidence: record.Evidence, Current: false}
				return nil
			}
			return err
		}
		result = app.StoredTaskGitHubIssueBaseline{Evidence: record.Evidence, Current: true}
		return nil
	})
	return result, err
}

// ReadCurrentTaskGitHubIssueBaseline selects no receipt when the current Task
// revision has zero or multiple Issue baselines. The caller cannot make a
// baseline view choice from an ambiguous history.
func (s *Store) ReadCurrentTaskGitHubIssueBaseline(ctx context.Context, ownerID, taskID string, revision int64) (
	app.StoredTaskGitHubIssueBaseline, error) {
	if ctx == nil || !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) || revision < 0 {
		return app.StoredTaskGitHubIssueBaseline{}, domain.InvalidArgument("github_issue_baseline", "baseline identity is invalid")
	}
	var result app.StoredTaskGitHubIssueBaseline
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM task_github_issue_baselines
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 ORDER BY id LIMIT 2 FOR SHARE`, ownerID, taskID, revision)
		if err != nil {
			return fmt.Errorf("find current GitHub Issue baseline: %w", err)
		}
		ids := make([]int64, 0, 2)
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("scan current GitHub Issue baseline: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate current GitHub Issue baseline: %w", err)
		}
		rows.Close()
		if len(ids) != 1 {
			return nil
		}
		record, err := s.loadTaskGitHubIssueBaseline(ctx, tx, ids[0])
		if err != nil {
			return err
		}
		fence, projectScoped, err := lockGitHubBaselineProjectWorkspaceFence(ctx, tx, record.Evidence)
		if err != nil {
			if baselineStalenessError(err) || domain.CodeOf(err) == domain.CodeInvalidState {
				return nil
			}
			return err
		}
		current, err := lockTaskGitHubIssueBaselineTask(ctx, tx, ownerID, taskID, false)
		if errors.Is(err, pgx.ErrNoRows) || domain.CodeOf(err) == domain.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if projectScoped {
			if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, fence); err != nil {
				if baselineStalenessError(err) || domain.CodeOf(err) == domain.CodeInvalidState {
					return nil
				}
				return err
			}
		}
		if current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != revision || *current.DesiredRevision != revision {
			return nil
		}
		if err := s.verifyTaskGitHubIssueBaselineCurrent(ctx, tx, current, record.Evidence, false); err != nil {
			if !taskReplayOperationResultExpired(err) && (baselineStalenessError(err) || domain.CodeOf(err) == domain.CodeInvalidState) {
				return nil
			}
			return err
		}
		result = app.StoredTaskGitHubIssueBaseline{Evidence: record.Evidence, Current: true}
		return nil
	})
	return result, err
}

// Project Workspace and Host revocation acquire project/Host locks before the
// Task lock. Take the same fence before locking the Task, then recheck the
// Task's binding after the lock. Personal Tasks retain their existing order.
func lockGitHubBaselineProjectWorkspaceFence(ctx context.Context, tx pgx.Tx,
	value app.TaskGitHubIssueBaselineEvidence) (projectTaskWorkspaceFence, bool, error) {
	if value.ProjectID == "" {
		return projectTaskWorkspaceFence{}, false, nil
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND owner_id=$2)`, value.TaskID, value.OwnerID).Scan(&exists); err != nil {
		return projectTaskWorkspaceFence{}, false, fmt.Errorf("inspect GitHub Issue baseline Task owner: %w", err)
	}
	if !exists {
		return projectTaskWorkspaceFence{}, false, domain.NewError(domain.CodeNotFound, "task not found")
	}
	fence, err := lockProjectTaskWorkspaceFence(ctx, tx, value.TaskID, false)
	if err != nil {
		return projectTaskWorkspaceFence{}, false, err
	}
	if fence.projectID != value.ProjectID || fence.actorID != value.InitiatorID || fence.workspaceID != value.WorkspaceID ||
		fence.workspaceOwnerID != value.WorkspaceOwnerID || fence.resourceVersion == nil ||
		*fence.resourceVersion != value.WorkspaceProjectResourceVersion {
		return projectTaskWorkspaceFence{}, false, domain.NewError(domain.CodeConflict, "GitHub Issue baseline project Workspace changed")
	}
	return fence, true, nil
}

func lockTaskGitHubIssueBaselineTask(ctx context.Context, tx pgx.Tx, ownerID, taskID string, forUpdate bool) (task.Task, error) {
	var id string
	lock := "FOR SHARE"
	if forUpdate {
		lock = "FOR UPDATE"
	}
	err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE owner_id=$1 AND id=$2 `+lock, ownerID, taskID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return task.Task{}, domain.NewError(domain.CodeNotFound, "task not found")
	}
	if err != nil {
		return task.Task{}, fmt.Errorf("lock GitHub Issue baseline Task: %w", err)
	}
	row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: id, OwnerID: ownerID})
	if err != nil {
		return task.Task{}, fmt.Errorf("read GitHub Issue baseline Task: %w", err)
	}
	return taskDomain(row), nil
}

func (s *Store) verifyTaskGitHubIssueBaselineCurrent(ctx context.Context, tx pgx.Tx, current task.Task,
	value app.TaskGitHubIssueBaselineEvidence, creating bool) error {
	workspaceOwner := current.WorkspaceOwnerID
	if workspaceOwner == "" {
		workspaceOwner = current.OwnerID
	}
	if current.ID != value.TaskID || current.OwnerID != value.OwnerID || current.InitiatorID != value.InitiatorID ||
		current.ConversationID != value.ConversationID || current.ProjectID != value.ProjectID ||
		current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != value.TaskRevision ||
		*current.DesiredRevision != value.TaskRevision || current.WorkspaceID != value.WorkspaceID ||
		current.Authorization.Version != value.TaskAuthorizationVersion ||
		workspaceOwner != value.WorkspaceOwnerID || current.InputRevision == nil ||
		*current.InputRevision != value.InputRevision || current.WorkspaceCheckpointRevision == nil ||
		creating && *current.WorkspaceCheckpointRevision != value.CheckpointRevision ||
		!creating && *current.WorkspaceCheckpointRevision < value.CheckpointRevision ||
		!bytes.Equal(current.ContextDigest, value.WorkspaceInputSHA256) ||
		workspaceProjectResourceVersion(current) != value.WorkspaceProjectResourceVersion {
		return domain.NewError(domain.CodeConflict, "GitHub Issue baseline Task or Workspace snapshot is stale")
	}
	if creating && (current.Status != task.StatusRunning || current.Lease.Owner == "" || current.Lease.ExpiresAt == nil) {
		return domain.NewError(domain.CodeConflict, "GitHub Issue baseline requires the current running Task lease")
	}
	if creating {
		var leaseCurrent bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(lease_expires_at>clock_timestamp(),false)
FROM tasks WHERE id=$1 AND owner_id=$2`, current.ID, current.OwnerID).Scan(&leaseCurrent); err != nil {
			return fmt.Errorf("check GitHub Issue baseline Task lease: %w", err)
		}
		if !leaseCurrent {
			return domain.NewError(domain.CodeConflict, "GitHub Issue baseline requires the current running Task lease")
		}
	}
	if current.ProjectID != "" {
		ownerID, version, err := lockProjectTaskWorkspaceAccess(contextWithoutProjectWorkspacePermit(ctx), tx,
			current.ProjectID, current.InitiatorID, current.WorkspaceID, false)
		if err != nil || ownerID != value.WorkspaceOwnerID || version != value.WorkspaceProjectResourceVersion {
			return domain.NewError(domain.CodeForbidden, "GitHub Issue baseline Workspace authorization changed")
		}
	} else if value.WorkspaceOwnerID != workspaceOwner || current.WorkspaceProjectResourceVersion != nil {
		return domain.NewError(domain.CodeForbidden, "personal Workspace authorization does not match the Task")
	}
	var workspaceOwnerID, workspaceState string
	var workspaceRevision int64
	var deleted bool
	if err := tx.QueryRow(ctx, `SELECT owner_id,state,revision,deleted_at IS NOT NULL FROM workspaces
WHERE id=$1 FOR SHARE`, value.WorkspaceID).Scan(&workspaceOwnerID, &workspaceState, &workspaceRevision, &deleted); err != nil ||
		workspaceOwnerID != value.WorkspaceOwnerID || workspaceState != string(workspace.StateReady) || deleted ||
		workspaceRevision < value.CheckpointRevision || workspaceRevision < *current.WorkspaceCheckpointRevision ||
		creating && value.WorkspaceCopyObserved && workspaceRevision != value.WorkspaceCopyRevision {
		return domain.NewError(domain.CodeConflict, "GitHub Issue baseline Workspace is unavailable or changed")
	}
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, value.WorkspaceID, value.InputRevision)
	if err != nil {
		return domain.NewError(domain.CodeConflict, "GitHub Issue baseline Workspace input snapshot is unavailable")
	}
	manifestDigest, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil || !bytes.Equal(mustHexDigest(manifestDigest), value.WorkspaceInputSHA256) {
		return domain.NewError(domain.CodeWorkspaceConflict, "GitHub Issue baseline Task input digest does not match its Workspace revision")
	}
	if err := verifyCurrentGitHubIssueBaselineGrant(ctx, tx, current, value); err != nil {
		return err
	}
	return s.verifyGitHubIssueBaselineOperations(ctx, tx, current, value)
}

func verifyCurrentGitHubIssueBaselineGrant(ctx context.Context, tx pgx.Tx, current task.Task,
	value app.TaskGitHubIssueBaselineEvidence) error {
	storedTask, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: current.ID, OwnerID: current.OwnerID})
	if err != nil {
		return fmt.Errorf("read current GitHub Issue baseline Task authorization: %w", err)
	}
	if err := checkCurrentTaskMCPAuthorization(ctx, tx, storedTask, nil); err != nil {
		return err
	}
	if current.CurrentRevision == nil {
		return domain.NewError(domain.CodeConflict, "GitHub Issue baseline Task revision is stale")
	}
	selection, err := loadTaskMCPSelection(ctx, tx, current, *current.CurrentRevision)
	if err != nil {
		return err
	}
	selected := false
	for _, connectorID := range selection.IDs {
		selected = selected || connectorID == value.ConnectorID
	}
	if !selected {
		return domain.NewError(domain.CodeForbidden, "GitHub Issue baseline connector is not selected for the current Task revision")
	}
	var connectorOwnerID, projectID, endpoint, repository string
	var projectGrantVersion pgtype.Int8
	var grantConnectorRevision, grantCredentialVersion, grantVersion int64
	var connectorRevision, credentialVersion int64
	var schemaSHA256 []byte
	var revoked bool
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT g.connector_owner_id,COALESCE(g.project_id,''),g.project_grant_version,
 g.connector_revision,g.credential_version,g.grant_version,g.tool_schema_sha256,g.revoked_at IS NOT NULL,
 c.revision,c.credential_version,c.enabled,c.endpoint_url
FROM task_mcp_connector_grants g JOIN mcp_connectors c ON c.id=g.connector_id AND c.owner_id=g.connector_owner_id
WHERE g.task_id=$1 AND g.owner_id=$2 AND g.connector_id=$3 FOR SHARE OF g,c`,
		value.TaskID, value.OwnerID, value.ConnectorID).Scan(&connectorOwnerID, &projectID, &projectGrantVersion,
		&grantConnectorRevision, &grantCredentialVersion, &grantVersion, &schemaSHA256, &revoked,
		&connectorRevision, &credentialVersion, &enabled, &endpoint)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (revoked || !enabled) {
		return domain.NewError(domain.CodeForbidden, "GitHub Issue baseline connector authorization is unavailable")
	}
	if err != nil {
		return fmt.Errorf("read GitHub Issue baseline MCP grant: %w", err)
	}
	err = tx.QueryRow(ctx, `SELECT repository FROM mcp_github_repository_scopes WHERE connector_id=$1 FOR SHARE`,
		value.ConnectorID).Scan(&repository)
	if errors.Is(err, pgx.ErrNoRows) {
		repository = ""
	} else if err != nil {
		return fmt.Errorf("read GitHub Issue baseline repository scope: %w", err)
	}
	projectVersion := int64(0)
	if projectGrantVersion.Valid {
		projectVersion = projectGrantVersion.Int64
	}
	if connectorOwnerID != value.ConnectorOwnerID || projectID != value.ProjectID || projectVersion != value.ProjectGrantVersion ||
		grantConnectorRevision != value.ConnectorRevision || grantCredentialVersion != value.CredentialVersion ||
		grantVersion != value.GrantVersion || !bytes.Equal(schemaSHA256, value.ToolSchemaSHA256) ||
		connectorRevision != value.ConnectorRevision || credentialVersion != value.CredentialVersion ||
		endpoint != "https://api.githubcopilot.com/mcp/" || repository != value.Repository {
		return domain.NewError(domain.CodeConflict, "GitHub Issue baseline connector scope or version changed")
	}
	if projectID != current.ProjectID || projectID == "" && connectorOwnerID != current.InitiatorID {
		return domain.NewError(domain.CodeForbidden, "GitHub Issue baseline connector is outside the Task authorization scope")
	}
	if projectID != "" {
		if err := authorizeProjectMCPConnectorInTx(ctx, tx, projectID, current.InitiatorID, connectorOwnerID,
			value.ConnectorID, projectVersion); err != nil {
			return err
		}
	}
	var selectionMatches bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_mcp_selection_sources
WHERE task_id=$1 AND owner_id=$2 AND connector_id=$3 AND grant_version=$4)`,
		value.TaskID, value.OwnerID, value.ConnectorID, value.GrantVersion).Scan(&selectionMatches); err != nil {
		return fmt.Errorf("verify GitHub Issue baseline MCP selection: %w", err)
	}
	if projectID != "" && !selectionMatches {
		return domain.NewError(domain.CodeForbidden, "GitHub Issue baseline connector selection is unavailable")
	}
	return nil
}

func (s *Store) verifyGitHubIssueBaselineOperations(ctx context.Context, tx pgx.Tx, current task.Task,
	value app.TaskGitHubIssueBaselineEvidence) error {
	for _, evidence := range value.Operations {
		var operation app.MCPConnectorOperation
		var envelope operationResultEnvelope
		var taskRevision, approvalVersion, inputRevision, checkpointRevision pgtype.Int8
		var callID, approvalID pgtype.Text
		err := tx.QueryRow(ctx, `SELECT id,task_id,owner_id,connector_id,operation_key,task_revision,call_id,approval_id,
 approval_version,approval_request_hash,tool_name,connector_revision,credential_version,grant_version,lease_version,
 host_id,workspace_id,binding_version,input_revision,workspace_checkpoint_revision,request_hash,status,cancel_requested,
 result,result_format,result_ciphertext,result_sha256
FROM task_mcp_connector_operations WHERE id=$1 FOR SHARE`, evidence.OperationID).Scan(
			&operation.ID, &operation.TaskID, &operation.OwnerID, &operation.ConnectorID, &operation.Key, &taskRevision,
			&callID, &approvalID, &approvalVersion, &operation.ApprovalRequestHash, &operation.ToolName,
			&operation.ConnectorRevision, &operation.CredentialVersion, &operation.GrantVersion, &operation.LeaseVersion,
			&operation.HostID, &operation.WorkspaceID, &operation.BindingVersion, &inputRevision, &checkpointRevision,
			&operation.RequestHash, &operation.Status, &operation.CancelRequested,
			&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "GitHub Issue baseline MCP operation is unavailable")
		}
		if err != nil {
			return fmt.Errorf("read GitHub Issue baseline MCP operation: %w", err)
		}
		if operation.TaskID != value.TaskID || operation.OwnerID != value.OwnerID || operation.ConnectorID != value.ConnectorID {
			return domain.NewError(domain.CodeConflict, "GitHub Issue baseline MCP operation no longer matches its approved result")
		}
		operation.Result, err = s.decodeOperationResult(mcpOperationResultIdentity(operation), envelope)
		if err != nil {
			return taskReplayOperationResultError(err)
		}
		operation.TaskRevision = int64Pointer(taskRevision)
		operation.InputRevision = int64Pointer(inputRevision)
		operation.WorkspaceCheckpointRevision = int64Pointer(checkpointRevision)
		operation.CallID, operation.ApprovalID = callID.String, approvalID.String
		if approvalVersion.Valid {
			operation.ApprovalVersion = approvalVersion.Int64
		}
		resultDigest := sha256.Sum256([]byte(operation.Result))
		if operation.TaskID != value.TaskID || operation.OwnerID != value.OwnerID || operation.ConnectorID != value.ConnectorID ||
			operation.CallID != evidence.CallID || operation.ToolName != evidence.ToolName ||
			operation.Status != task.OperationSucceeded || operation.CancelRequested ||
			operation.TaskRevision == nil || *operation.TaskRevision != value.TaskRevision ||
			operation.ConnectorRevision != value.ConnectorRevision || operation.CredentialVersion != value.CredentialVersion ||
			operation.GrantVersion != value.GrantVersion || operation.HostID != current.HostID ||
			operation.WorkspaceID != value.WorkspaceID || operation.BindingVersion != value.BindingVersion ||
			!sameTaskInputRevision(operation.InputRevision, &value.InputRevision) ||
			!sameTaskInputRevision(operation.WorkspaceCheckpointRevision, &value.CheckpointRevision) ||
			!bytes.Equal(operation.RequestHash, evidence.RequestSHA256) ||
			!bytes.Equal(operation.ApprovalRequestHash, evidence.ApprovalRequestSHA256) ||
			operation.ApprovalID != evidence.ApprovalID || operation.ApprovalVersion != evidence.ApprovalVersion ||
			!bytes.Equal(resultDigest[:], evidence.ResultSHA256) || !bytes.Equal([]byte(operation.Result), evidence.Result) || operation.Result == "" {
			return domain.NewError(domain.CodeConflict, "GitHub Issue baseline MCP operation no longer matches its approved result")
		}
		if err := lockMCPConnectorOperationApproval(ctx, tx, operation); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) loadTaskGitHubIssueBaseline(ctx context.Context, tx pgx.Tx, id int64) (taskGitHubIssueBaselineRecord, error) {
	var result taskGitHubIssueBaselineRecord
	evidence := &result.Evidence
	var projectVersion pgtype.Int8
	var copyRevision pgtype.Int8
	err := tx.QueryRow(ctx, `SELECT id,task_id,owner_id,initiator_id,conversation_id,task_revision,task_authorization_version,connector_id,
 connector_owner_id,COALESCE(project_id,''),project_grant_version,connector_revision,credential_version,grant_version,
 tool_schema_sha256,repository,issue_number,issue_url,commit_sha,root_tree_sha,workspace_id,workspace_owner_id,
 workspace_project_resource_version,binding_version,input_revision,checkpoint_revision,workspace_input_sha256,
 workspace_copy_revision,COALESCE(workspace_copy_sha256,''::bytea),workspace_copy_observed,matches_source_content,
 receipt,receipt_sha256
FROM task_github_issue_baselines WHERE id=$1`, id).Scan(
		&result.ID, &evidence.TaskID, &evidence.OwnerID, &evidence.InitiatorID, &evidence.ConversationID, &evidence.TaskRevision,
		&evidence.TaskAuthorizationVersion,
		&evidence.ConnectorID, &evidence.ConnectorOwnerID, &evidence.ProjectID, &projectVersion, &evidence.ConnectorRevision,
		&evidence.CredentialVersion, &evidence.GrantVersion, &evidence.ToolSchemaSHA256, &evidence.Repository,
		&evidence.IssueNumber, &evidence.IssueURL, &evidence.CommitSHA, &evidence.RootTreeSHA, &evidence.WorkspaceID,
		&evidence.WorkspaceOwnerID, &evidence.WorkspaceProjectResourceVersion, &evidence.BindingVersion, &evidence.InputRevision,
		&evidence.CheckpointRevision, &evidence.WorkspaceInputSHA256, &copyRevision, &evidence.WorkspaceCopySHA256,
		&evidence.WorkspaceCopyObserved, &evidence.MatchesSourceContent, &evidence.Receipt, &evidence.ReceiptSHA256)
	if err != nil {
		return taskGitHubIssueBaselineRecord{}, storeError("read GitHub Issue baseline", "GitHub Issue baseline", err)
	}
	if projectVersion.Valid {
		evidence.ProjectGrantVersion = projectVersion.Int64
	}
	if evidence.WorkspaceCopyObserved && copyRevision.Valid {
		evidence.WorkspaceCopyRevision = copyRevision.Int64
	} else {
		evidence.WorkspaceCopyRevision = -1
	}
	var receiptView struct {
		WorkspaceCopy struct {
			BaselineView *app.TaskGitHubIssueBaselineWorkspaceView `json:"baseline_view"`
		} `json:"workspace_copy"`
	}
	if err := json.Unmarshal(evidence.Receipt, &receiptView); err != nil {
		return taskGitHubIssueBaselineRecord{}, domain.NewError(domain.CodeInvalidState, "stored GitHub Issue baseline receipt is invalid")
	}
	evidence.BaselineView = receiptView.WorkspaceCopy.BaselineView
	rows, err := tx.Query(ctx, `SELECT evidence.operation_kind,evidence.source_path,evidence.operation_id,evidence.call_id,
 evidence.tool_name,evidence.request_sha256,evidence.approval_id,evidence.approval_version,
 evidence.approval_request_sha256,evidence.result_sha256,
 operation.id,operation.owner_id,operation.task_id,operation.operation_key,operation.request_hash,
 operation.result,operation.result_format,operation.result_ciphertext,operation.result_sha256
FROM task_github_issue_baseline_operations evidence
JOIN task_mcp_connector_operations operation ON operation.id=evidence.operation_id
WHERE evidence.baseline_id=$1 ORDER BY evidence.ordinal`, id)
	if err != nil {
		return taskGitHubIssueBaselineRecord{}, fmt.Errorf("read GitHub Issue baseline operation evidence: %w", err)
	}
	defer rows.Close()
	evidence.Operations = make([]app.TaskGitHubIssueBaselineOperation, 0, app.MaxTaskGitHubIssueBaselineReads)
	for rows.Next() {
		var operation app.TaskGitHubIssueBaselineOperation
		var identity operationResultIdentity
		var envelope operationResultEnvelope
		if err := rows.Scan(&operation.Kind, &operation.Path, &operation.OperationID, &operation.CallID, &operation.ToolName,
			&operation.RequestSHA256, &operation.ApprovalID, &operation.ApprovalVersion,
			&operation.ApprovalRequestSHA256, &operation.ResultSHA256,
			&identity.OperationID, &identity.OwnerID, &identity.TaskID, &identity.OperationKey, &identity.RequestHash,
			&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256); err != nil {
			return taskGitHubIssueBaselineRecord{}, fmt.Errorf("scan GitHub Issue baseline operation evidence: %w", err)
		}
		identity.Kind = operationResultKindMCP
		result, err := s.decodeOperationResult(identity, envelope)
		if err != nil {
			return taskGitHubIssueBaselineRecord{}, taskReplayOperationResultError(err)
		}
		operation.Result = []byte(result)
		evidence.Operations = append(evidence.Operations, operation)
	}
	if err := rows.Err(); err != nil {
		return taskGitHubIssueBaselineRecord{}, fmt.Errorf("iterate GitHub Issue baseline operations: %w", err)
	}
	if err := app.ValidateTaskGitHubIssueBaselineEvidence(*evidence); err != nil {
		return taskGitHubIssueBaselineRecord{}, domain.NewError(domain.CodeInvalidState, "stored GitHub Issue baseline evidence is invalid")
	}
	return result, nil
}

func sameTaskGitHubIssueBaseline(left, right app.TaskGitHubIssueBaselineEvidence) bool {
	return left.TaskID == right.TaskID && left.OwnerID == right.OwnerID && left.InitiatorID == right.InitiatorID &&
		left.ConversationID == right.ConversationID && left.TaskRevision == right.TaskRevision &&
		left.TaskAuthorizationVersion == right.TaskAuthorizationVersion &&
		left.ConnectorOwnerID == right.ConnectorOwnerID && left.ProjectID == right.ProjectID &&
		left.ProjectGrantVersion == right.ProjectGrantVersion && left.ConnectorID == right.ConnectorID &&
		left.ConnectorRevision == right.ConnectorRevision && left.CredentialVersion == right.CredentialVersion &&
		left.GrantVersion == right.GrantVersion && bytes.Equal(left.ToolSchemaSHA256, right.ToolSchemaSHA256) &&
		left.Repository == right.Repository && left.IssueNumber == right.IssueNumber && left.IssueURL == right.IssueURL &&
		left.CommitSHA == right.CommitSHA && left.RootTreeSHA == right.RootTreeSHA && left.WorkspaceID == right.WorkspaceID &&
		left.WorkspaceOwnerID == right.WorkspaceOwnerID && left.WorkspaceProjectResourceVersion == right.WorkspaceProjectResourceVersion &&
		left.BindingVersion == right.BindingVersion && left.InputRevision == right.InputRevision &&
		left.CheckpointRevision == right.CheckpointRevision && bytes.Equal(left.WorkspaceInputSHA256, right.WorkspaceInputSHA256) &&
		bytes.Equal(left.WorkspaceCopySHA256, right.WorkspaceCopySHA256) && left.WorkspaceCopyRevision == right.WorkspaceCopyRevision &&
		left.WorkspaceCopyObserved == right.WorkspaceCopyObserved && left.MatchesSourceContent == right.MatchesSourceContent &&
		bytes.Equal(left.ReceiptSHA256, right.ReceiptSHA256)
}

func baselineStalenessError(err error) bool {
	switch domain.CodeOf(err) {
	case domain.CodeConflict, domain.CodeForbidden, domain.CodeUnauthenticated, domain.CodeWorkspaceConflict, domain.CodeNotFound:
		return true
	default:
		return false
	}
}

func workspaceProjectResourceVersion(value task.Task) int64 {
	if value.WorkspaceProjectResourceVersion == nil {
		return 0
	}
	return *value.WorkspaceProjectResourceVersion
}

func mustHexDigest(value string) []byte {
	decoded, _ := hex.DecodeString(value)
	return decoded
}
