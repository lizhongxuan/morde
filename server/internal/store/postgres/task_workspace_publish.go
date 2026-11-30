package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/store/postgres/sqlcgen"
)

func (s *Store) ReserveTaskWorkspacePublish(ctx context.Context, value app.TaskWorkspacePublishCommand) (app.TaskWorkspacePublishReceipt, error) {
	if err := app.ValidateTaskWorkspacePublishCommand(value); err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	if err := validateTaskWorkspacePublishApprovalCommand(value); err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	var receipt app.TaskWorkspacePublishReceipt
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockWorkspaceMutationFence(ctx, tx, value.WorkspaceID, false); err != nil {
			return err
		}
		projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, value.TaskID, true)
		if err != nil {
			return err
		}
		if err := requireProjectWorkspacePublishCommand(value, projectFence); err != nil {
			return err
		}
		actorID, expectedWorkspaceOwner := value.OwnerID, value.OwnerID
		if projectFence.projectID != "" {
			actorID, expectedWorkspaceOwner = projectFence.actorID, projectFence.workspaceOwnerID
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, actorID, nil)
		if err != nil {
			return err
		}
		var ownerID, status, leaseOwner string
		var hostID pgtype.Text
		var leaseVersion, executionEpoch, currentTaskRevision, desiredTaskRevision int64
		var leaseActive bool
		var workspaceID pgtype.Text
		var inputRevision, checkpointRevision pgtype.Int8
		if err := tx.QueryRow(ctx, `SELECT owner_id, host_id, status, lease_owner, lease_version,
COALESCE(lease_expires_at > clock_timestamp(), false), execution_epoch, workspace_id, input_revision, workspace_checkpoint_revision, current_revision, desired_revision
FROM tasks WHERE id=$1 FOR UPDATE`, value.TaskID).Scan(
			&ownerID, &hostID, &status, &leaseOwner, &leaseVersion, &leaseActive, &executionEpoch,
			&workspaceID, &inputRevision, &checkpointRevision, &currentTaskRevision, &desiredTaskRevision); err != nil {
			return storeError("lock Task before Workspace publish reservation", "task", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.TaskID, projectFence); err != nil {
			return err
		}
		if err := requireProjectWorkspacePublishAgent(ctx, tx, value.TaskID, ownerID, projectFence); err != nil {
			return err
		}
		if projectFence.projectID != "" && (status != string(task.StatusRunning) || leaseOwner != value.LeaseOwner ||
			leaseVersion != value.LeaseVersion || !leaseActive || executionEpoch != gate.epoch) {
			return taskLeaseConflict()
		}
		if !taskWorkspacePublishHostMatches(hostID, value.HostID) {
			return missingTaskError()
		}
		if err := verifyTaskWorkspacePublishApproval(ctx, tx, value, currentTaskRevision, desiredTaskRevision); err != nil {
			return err
		}
		existing, err := getTaskWorkspacePublishReceiptTx(ctx, tx, value, false)
		if err == nil {
			receipt = existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var workspaceOwner, workspaceState string
		if err := tx.QueryRow(ctx, `SELECT owner_id, state FROM workspaces WHERE id=$1 FOR UPDATE`, value.WorkspaceID).
			Scan(&workspaceOwner, &workspaceState); err != nil {
			return storeError("lock Workspace for Task publish reservation", "workspace", err)
		}
		if err := requireWorkspaceOwnershipTransferNotFrozen(ctx, tx, value.WorkspaceID); err != nil {
			return err
		}
		if workspaceOwner != expectedWorkspaceOwner || workspaceState != string(workspace.StateReady) {
			return domain.NewError(domain.CodeWorkspaceBusy, "Workspace is not available for Task publish")
		}
		if err := requireNoPendingWorkspaceLegacyImport(ctx, tx, value.WorkspaceID); err != nil {
			return err
		}
		if err := ensureNoWorkspaceSyncReceive(ctx, tx, value.WorkspaceID, ""); err != nil {
			return err
		}
		if ownerID != value.OwnerID || !taskWorkspacePublishHostMatches(hostID, value.HostID) || executionEpoch != gate.epoch {
			return missingTaskError()
		}
		if status != string(task.StatusRunning) || leaseOwner != value.LeaseOwner || leaseVersion != value.LeaseVersion || !leaseActive {
			return taskLeaseConflict()
		}
		if !workspaceID.Valid || workspaceID.String != value.WorkspaceID || !inputRevision.Valid || inputRevision.Int64 != value.InputRevision ||
			!checkpointRevision.Valid || checkpointRevision.Int64 != value.BaseRevision {
			return domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace checkpoint changed before publish reservation")
		}
		if err := ensureNoPendingTaskWorkspacePublishOperation(ctx, tx, value.TaskID); err != nil {
			return err
		}
		taskRevision, callID, toolName, approvalID, approvalVersion, approvalRequestHash := taskWorkspacePublishApprovalSQLValues(value)
		if _, err := tx.Exec(ctx, `INSERT INTO task_workspace_publish_receipts
(task_id, owner_id, workspace_id, operation_key, request_hash, base_revision, state, direct_directory_source,
 task_revision, call_id, tool_name, approval_id, approval_version, approval_request_hash)
VALUES ($1,$2,$3,$4,$5,$6,'pending',$7,$8,$9,$10,$11,$12,$13) ON CONFLICT (task_id, operation_key) DO NOTHING`,
			value.TaskID, value.OwnerID, value.WorkspaceID, value.OperationKey, value.RequestHash, value.BaseRevision,
			value.DirectDirectorySource, taskRevision, callID, toolName, approvalID, approvalVersion, approvalRequestHash); err != nil {
			return fmt.Errorf("reserve Task Workspace publish receipt: %w", err)
		}
		receipt, err = getTaskWorkspacePublishReceiptTx(ctx, tx, value, false)
		return err
	})
	return receipt, err
}

func taskWorkspacePublishHostMatches(storedHostID pgtype.Text, commandHostID string) bool {
	if commandHostID == "" {
		return !storedHostID.Valid
	}
	return storedHostID.Valid && storedHostID.String == commandHostID
}

func validateTaskWorkspacePublishApprovalCommand(value app.TaskWorkspacePublishCommand) error {
	if value.TaskRevision < 0 {
		return domain.InvalidArgument("task_workspace_publish", "Task Workspace publish Task revision is invalid")
	}
	if value.ApprovalID == "" {
		if value.TaskRevision != 0 || value.CallID != "" || value.ToolName != "" || value.ApprovalVersion != 0 || len(value.ApprovalRequestHash) != 0 {
			return domain.InvalidArgument("task_workspace_publish", "non-media Workspace publish must not include approval binding fields")
		}
		return nil
	}
	if !domain.ValidPendingRequestID(value.ApprovalID) || value.ApprovalVersion < 1 || value.CallID == "" || len(value.CallID) > 256 ||
		value.ToolName == "" || len(value.ToolName) > 128 || len(value.ApprovalRequestHash) != 32 {
		return domain.InvalidArgument("task_workspace_publish", "media Workspace publish approval binding is invalid")
	}
	return nil
}

func taskWorkspacePublishApprovalSQLValues(value app.TaskWorkspacePublishCommand) (any, any, any, any, any, any) {
	if value.ApprovalID == "" {
		return nil, nil, nil, nil, nil, nil
	}
	return value.TaskRevision, value.CallID, value.ToolName, value.ApprovalID, value.ApprovalVersion, value.ApprovalRequestHash
}

func verifyTaskWorkspacePublishApproval(ctx context.Context, tx pgx.Tx, value app.TaskWorkspacePublishCommand,
	currentTaskRevision, desiredTaskRevision int64) error {
	if value.ApprovalID == "" {
		return nil
	}
	if currentTaskRevision != desiredTaskRevision || value.TaskRevision != currentTaskRevision {
		return domain.NewError(domain.CodeConflict, "Task revision is changing before approved media Workspace publish")
	}
	var pendingRevision pgtype.Int8
	var responderID pgtype.Text
	var version int64
	var callID, toolName, status, decision string
	var requestHash []byte
	var responseNotExpired bool
	err := tx.QueryRow(ctx, `SELECT task_revision, version, call_id, tool_name, request_hash, status, decision,
responded_by_user_id, (responded_at IS NOT NULL AND responded_at <= clock_timestamp() AND
  (expires_at IS NULL OR responded_at < expires_at))
FROM task_pending_requests WHERE task_id=$1 AND id=$2 FOR UPDATE`, value.TaskID, value.ApprovalID).
		Scan(&pendingRevision, &version, &callID, &toolName, &requestHash, &status, &decision, &responderID, &responseNotExpired)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "approved Task media request no longer exists")
	}
	if err != nil {
		return fmt.Errorf("lock pending approval before Task media Workspace publish: %w", err)
	}
	if !pendingRevision.Valid || pendingRevision.Int64 != currentTaskRevision || version != value.ApprovalVersion ||
		callID != value.CallID || toolName != value.ToolName || !equalOperationHash(requestHash, value.ApprovalRequestHash) ||
		status != string(task.PendingRequestApproved) || decision != string(task.PendingDecisionApprove) ||
		!responderID.Valid || !domain.ValidUserID(responderID.String) || !responseNotExpired {
		return domain.NewError(domain.CodeConflict, "Task media approval no longer matches the Workspace publish")
	}
	return nil
}

func (s *Store) GetTaskWorkspacePublishReceipt(ctx context.Context, value app.TaskWorkspacePublishCommand) (app.TaskWorkspacePublishReceipt, error) {
	if err := app.ValidateTaskWorkspacePublishCommand(value); err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	if err := validateTaskWorkspacePublishApprovalCommand(value); err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	var receipt app.TaskWorkspacePublishReceipt
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		receipt, err = getTaskWorkspacePublishReceiptTx(ctx, tx, value, false)
		return err
	})
	return receipt, err
}

func (s *Store) RejectTaskWorkspacePublishQuota(ctx context.Context, value app.TaskWorkspacePublishCommand) error {
	if err := app.ValidateTaskWorkspacePublishCommand(value); err != nil {
		return err
	}
	if err := validateTaskWorkspacePublishApprovalCommand(value); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockWorkspaceMutationFence(ctx, tx, value.WorkspaceID, false); err != nil {
			return err
		}
		projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, value.TaskID, true)
		if err != nil {
			return err
		}
		if err := requireProjectWorkspacePublishCommand(value, projectFence); err != nil {
			return err
		}
		actorID := value.OwnerID
		if projectFence.projectID != "" {
			actorID = projectFence.actorID
		}
		if _, err := requireOwnerExecutionEnabled(ctx, tx, actorID, nil); err != nil {
			return err
		}
		var ownerID string
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM tasks WHERE id=$1 FOR UPDATE`, value.TaskID).Scan(&ownerID); err != nil {
			return storeError("lock Task before rejecting Workspace publish quota", "task", err)
		}
		if ownerID != value.OwnerID {
			return missingTaskError()
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.TaskID, projectFence); err != nil {
			return err
		}
		if err := requireProjectWorkspacePublishAgent(ctx, tx, value.TaskID, ownerID, projectFence); err != nil {
			return err
		}
		receipt, err := getTaskWorkspacePublishReceiptTx(ctx, tx, value, true)
		if err != nil {
			return err
		}
		if receipt.State != app.TaskWorkspacePublishPending {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE task_workspace_publish_receipts SET state='quota_rejected', updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2 AND state='pending'`, value.TaskID, value.OperationKey); err != nil {
			return fmt.Errorf("reject Task Workspace publish for physical quota: %w", err)
		}
		return nil
	})
}

func (s *Store) RejectTaskWorkspacePublishConflict(ctx context.Context, value app.TaskWorkspacePublishCommand) error {
	if err := app.ValidateTaskWorkspacePublishCommand(value); err != nil {
		return err
	}
	if err := validateTaskWorkspacePublishApprovalCommand(value); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		receipt, err := getTaskWorkspacePublishReceiptTx(ctx, tx, value, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "Task Workspace publish receipt not found")
		}
		if err != nil || receipt.State != app.TaskWorkspacePublishPending {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE task_workspace_publish_receipts SET state='conflict', updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2 AND state='pending'`, value.TaskID, value.OperationKey); err != nil {
			return fmt.Errorf("reject Task Workspace publish conflict: %w", err)
		}
		return nil
	})
}

func ensureNoPendingTaskWorkspacePublish(ctx context.Context, tx pgx.Tx, taskID string) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_workspace_publish_receipts WHERE task_id=$1 AND state='pending'
)`, taskID).Scan(&pending); err != nil {
		return fmt.Errorf("check pending Task Workspace publish: %w", err)
	}
	if pending {
		return domain.NewError(domain.CodeWorkspaceBusy, "Task Workspace publish is pending; retry after it settles")
	}
	return nil
}

func (s *Store) FindTaskWorkspacePublishReceipt(ctx context.Context, ownerID, taskID, workspaceID, operationKey string) (app.TaskWorkspacePublishReceipt, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) || !domain.ValidWorkspaceID(workspaceID) || operationKey == "" || len(operationKey) > 255 {
		return app.TaskWorkspacePublishReceipt{}, domain.InvalidArgument("task_workspace_publish", "Task Workspace publish receipt identity is invalid")
	}
	var receipt app.TaskWorkspacePublishReceipt
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var storedOwner, storedWorkspace string
		var state string
		var requestHash []byte
		var baseRevision int64
		var directDirectorySource bool
		var manifestSHA pgtype.Text
		var publishedRevision pgtype.Int8
		var taskRevision, approvalVersion pgtype.Int8
		var callID, toolName, approvalID pgtype.Text
		var approvalRequestHash []byte
		err := tx.QueryRow(ctx, `SELECT owner_id, workspace_id, request_hash, base_revision, state, manifest_sha256, published_revision, direct_directory_source,
task_revision, call_id, tool_name, approval_id, approval_version, approval_request_hash
FROM task_workspace_publish_receipts WHERE task_id=$1 AND operation_key=$2`, taskID, operationKey).
			Scan(&storedOwner, &storedWorkspace, &requestHash, &baseRevision, &state, &manifestSHA, &publishedRevision, &directDirectorySource,
				&taskRevision, &callID, &toolName, &approvalID, &approvalVersion, &approvalRequestHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return storeError("find Task Workspace publish receipt", "Task Workspace publish receipt", err)
		}
		if err != nil {
			return fmt.Errorf("find Task Workspace publish receipt: %w", err)
		}
		if storedOwner != ownerID || storedWorkspace != workspaceID {
			return domain.NewError(domain.CodeNotFound, "Task Workspace publish receipt not found")
		}
		receipt = app.TaskWorkspacePublishReceipt{State: app.TaskWorkspacePublishState(state), WorkspaceID: storedWorkspace,
			BaseRevision: baseRevision, RequestHash: hex.EncodeToString(requestHash), DirectDirectorySource: directDirectorySource}
		populateTaskWorkspacePublishApprovalReceipt(&receipt, taskRevision, callID, toolName, approvalID, approvalVersion, approvalRequestHash)
		if manifestSHA.Valid {
			receipt.ManifestSHA256 = manifestSHA.String
		}
		if publishedRevision.Valid {
			receipt.PublishedRevision = publishedRevision.Int64
		}
		if receipt.State == app.TaskWorkspacePublishSuperseded {
			var initiatorID string
			if err := tx.QueryRow(ctx, `SELECT initiator_id FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).Scan(&initiatorID); err != nil {
				return fmt.Errorf("read Task actor for superseded Workspace publish: %w", err)
			}
			messages, found, err := readTaskAgentToolSupersession(ctx, tx, app.ModelTaskFence{TaskID: taskID,
				OwnerID: ownerID, InitiatorID: initiatorID}, operationKey)
			if err != nil {
				return err
			}
			if !found {
				return domain.NewError(domain.CodeInternal, "superseded Workspace publish has no Task input receipt")
			}
			receipt.SupersedingMessages = messages
		}
		return nil
	})
	return receipt, err
}

func taskWorkspacePublishReceiptBindingMatches(value app.TaskWorkspacePublishCommand, taskRevision pgtype.Int8,
	callID, toolName, approvalID pgtype.Text, approvalVersion pgtype.Int8, approvalRequestHash []byte) bool {
	if value.ApprovalID == "" {
		return !taskRevision.Valid && !callID.Valid && !toolName.Valid && !approvalID.Valid && !approvalVersion.Valid && len(approvalRequestHash) == 0
	}
	return taskRevision.Valid && taskRevision.Int64 == value.TaskRevision &&
		callID.Valid && callID.String == value.CallID && toolName.Valid && toolName.String == value.ToolName &&
		approvalID.Valid && approvalID.String == value.ApprovalID && approvalVersion.Valid && approvalVersion.Int64 == value.ApprovalVersion &&
		equalOperationHash(approvalRequestHash, value.ApprovalRequestHash)
}

func populateTaskWorkspacePublishApprovalReceipt(receipt *app.TaskWorkspacePublishReceipt, taskRevision pgtype.Int8,
	callID, toolName, approvalID pgtype.Text, approvalVersion pgtype.Int8, approvalRequestHash []byte) {
	if taskRevision.Valid {
		receipt.TaskRevision = taskRevision.Int64
	}
	if callID.Valid {
		receipt.CallID = callID.String
	}
	if toolName.Valid {
		receipt.ToolName = toolName.String
	}
	if approvalID.Valid {
		receipt.ApprovalID = approvalID.String
	}
	if approvalVersion.Valid {
		receipt.ApprovalVersion = approvalVersion.Int64
	}
	if len(approvalRequestHash) != 0 {
		receipt.ApprovalRequestHash = hex.EncodeToString(approvalRequestHash)
	}
}

func getTaskWorkspacePublishReceiptTx(ctx context.Context, tx pgx.Tx, value app.TaskWorkspacePublishCommand, forUpdate bool) (app.TaskWorkspacePublishReceipt, error) {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	var ownerID, workspaceID, state string
	var requestHash []byte
	var baseRevision int64
	var directDirectorySource bool
	var manifestSHA pgtype.Text
	var publishedRevision pgtype.Int8
	var taskRevision, approvalVersion pgtype.Int8
	var callID, toolName, approvalID pgtype.Text
	var approvalRequestHash []byte
	err := tx.QueryRow(ctx, `SELECT owner_id, workspace_id, request_hash, base_revision, state, manifest_sha256, published_revision, direct_directory_source,
task_revision, call_id, tool_name, approval_id, approval_version, approval_request_hash
FROM task_workspace_publish_receipts WHERE task_id=$1 AND operation_key=$2`+lock, value.TaskID, value.OperationKey).
		Scan(&ownerID, &workspaceID, &requestHash, &baseRevision, &state, &manifestSHA, &publishedRevision, &directDirectorySource,
			&taskRevision, &callID, &toolName, &approvalID, &approvalVersion, &approvalRequestHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskWorkspacePublishReceipt{}, pgx.ErrNoRows
	}
	if err != nil {
		return app.TaskWorkspacePublishReceipt{}, fmt.Errorf("read Task Workspace publish receipt: %w", err)
	}
	if ownerID != value.OwnerID || workspaceID != value.WorkspaceID || baseRevision != value.BaseRevision ||
		directDirectorySource != value.DirectDirectorySource || !equalOperationHash(requestHash, value.RequestHash) ||
		!taskWorkspacePublishReceiptBindingMatches(value, taskRevision, callID, toolName, approvalID, approvalVersion, approvalRequestHash) {
		return app.TaskWorkspacePublishReceipt{}, idempotencyConflict()
	}
	receipt := app.TaskWorkspacePublishReceipt{State: app.TaskWorkspacePublishState(state), WorkspaceID: workspaceID,
		BaseRevision: baseRevision, RequestHash: hex.EncodeToString(requestHash), DirectDirectorySource: directDirectorySource}
	populateTaskWorkspacePublishApprovalReceipt(&receipt, taskRevision, callID, toolName, approvalID, approvalVersion, approvalRequestHash)
	if manifestSHA.Valid {
		receipt.ManifestSHA256 = manifestSHA.String
	}
	if publishedRevision.Valid {
		receipt.PublishedRevision = publishedRevision.Int64
	}
	if receipt.State == app.TaskWorkspacePublishSuperseded {
		messages, found, err := readTaskAgentToolSupersession(ctx, tx, app.ModelTaskFence{TaskID: value.TaskID,
			OwnerID: value.OwnerID, InitiatorID: value.InitiatorID}, value.OperationKey)
		if err != nil {
			return app.TaskWorkspacePublishReceipt{}, err
		}
		if !found {
			return app.TaskWorkspacePublishReceipt{}, domain.NewError(domain.CodeInternal, "superseded Workspace publish has no Task input receipt")
		}
		receipt.SupersedingMessages = messages
	}
	return receipt, nil
}

func (s *Store) CommitTaskWorkspacePublish(ctx context.Context, value app.TaskWorkspacePublishCommand, files []workspace.File, emptyDirectories []string,
	directories []workspace.Directory, manifestSHA string) (app.TaskWorkspacePublishReceipt, error) {
	if err := app.ValidateTaskWorkspacePublishCommand(value); err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	if err := validateTaskWorkspacePublishApprovalCommand(value); err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	actualManifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil || actualManifestSHA != manifestSHA {
		return app.TaskWorkspacePublishReceipt{}, domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace output manifest digest changed")
	}
	if _, _, err := validateWorkspaceCopySnapshot(files, emptyDirectories, directories, true); err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	var receipt app.TaskWorkspacePublishReceipt
	var rejected error
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockWorkspaceMutationFence(ctx, tx, value.WorkspaceID, false); err != nil {
			return err
		}
		projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, value.TaskID, true)
		if err != nil {
			return err
		}
		if err := requireProjectWorkspacePublishCommand(value, projectFence); err != nil {
			return err
		}
		actorID, expectedWorkspaceOwner := value.OwnerID, value.OwnerID
		if projectFence.projectID != "" {
			actorID, expectedWorkspaceOwner = projectFence.actorID, projectFence.workspaceOwnerID
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, actorID, nil)
		if err != nil {
			return err
		}
		var ownerID, status, leaseOwner string
		var hostID pgtype.Text
		var leaseVersion, executionEpoch, currentTaskRevision, desiredTaskRevision int64
		var leaseActive bool
		var workspaceID pgtype.Text
		var inputRevision, checkpointRevision pgtype.Int8
		if err := tx.QueryRow(ctx, `SELECT owner_id, host_id, status, lease_owner, lease_version,
COALESCE(lease_expires_at > clock_timestamp(), false), execution_epoch, workspace_id, input_revision, workspace_checkpoint_revision, current_revision, desired_revision
FROM tasks WHERE id=$1 FOR UPDATE`, value.TaskID).Scan(
			&ownerID, &hostID, &status, &leaseOwner, &leaseVersion, &leaseActive, &executionEpoch,
			&workspaceID, &inputRevision, &checkpointRevision, &currentTaskRevision, &desiredTaskRevision); err != nil {
			return storeError("lock Task before Workspace publish", "task", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.TaskID, projectFence); err != nil {
			return err
		}
		if err := requireProjectWorkspacePublishAgent(ctx, tx, value.TaskID, ownerID, projectFence); err != nil {
			return err
		}
		if ownerID != value.OwnerID || !taskWorkspacePublishHostMatches(hostID, value.HostID) || executionEpoch != gate.epoch {
			return missingTaskError()
		}
		if err := verifyTaskWorkspacePublishApproval(ctx, tx, value, currentTaskRevision, desiredTaskRevision); err != nil {
			return err
		}
		stored, err := getTaskWorkspacePublishReceiptTx(ctx, tx, value, true)
		if err != nil {
			return err
		}
		receipt = stored
		switch stored.State {
		case app.TaskWorkspacePublishSucceeded:
			return nil
		case app.TaskWorkspacePublishConflict:
			rejected = domain.NewError(domain.CodeWorkspaceConflict, "Workspace changed after this task checkpoint was confirmed")
			return nil
		case app.TaskWorkspacePublishQuotaRejected:
			rejected = domain.NewError(domain.CodeQuotaExceeded, "Workspace storage quota would be exceeded")
			return nil
		case app.TaskWorkspacePublishSuperseded:
			messages, found, err := readTaskAgentToolSupersession(ctx, tx, app.ModelTaskFence{TaskID: value.TaskID,
				OwnerID: value.OwnerID, InitiatorID: value.InitiatorID}, value.OperationKey)
			if err != nil {
				return err
			}
			if !found {
				return domain.NewError(domain.CodeInternal, "superseded Workspace publish has no Task input receipt")
			}
			rejected = app.NewTaskInputPendingError(messages)
			return nil
		case app.TaskWorkspacePublishPending:
		default:
			return domain.NewError(domain.CodeInternal, "Task Workspace publish receipt state is invalid")
		}
		if status != string(task.StatusRunning) || leaseOwner != value.LeaseOwner || leaseVersion != value.LeaseVersion || !leaseActive {
			return taskLeaseConflict()
		}
		if !workspaceID.Valid || workspaceID.String != value.WorkspaceID || !inputRevision.Valid || inputRevision.Int64 != value.InputRevision ||
			!checkpointRevision.Valid || checkpointRevision.Int64 != value.BaseRevision {
			return markTaskWorkspacePublishRejected(ctx, tx, value, &receipt, &rejected,
				domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace checkpoint changed before publish"), app.TaskWorkspacePublishConflict)
		}
		if err := ensureNoPendingTaskWorkspacePublishOperation(ctx, tx, value.TaskID); err != nil {
			return err
		}
		supersedingMessages, err := pendingTaskAgentToolMessagesForOperation(ctx, tx, value.TaskID, value.OwnerID, value.OperationKey)
		if err != nil {
			return err
		}
		if len(supersedingMessages) != 0 {
			if err := persistTaskAgentToolSupersession(ctx, tx, value.TaskID, value.OwnerID, value.OperationKey, supersedingMessages); err != nil {
				return err
			}
			if err := failPreparedAgentToolOperations(ctx, tx, value.TaskID, value.OwnerID, value.OperationKey); err != nil {
				return err
			}
			receipt.State = app.TaskWorkspacePublishSuperseded
			receipt.SupersedingMessages = append([]app.AgentConversationMessage(nil), supersedingMessages...)
			rejected = app.NewTaskInputPendingError(supersedingMessages)
			return nil
		}
		if value.HostID != "" {
			var hostOwner, hostState, hostControl string
			var generation, controlVersion int64
			var instanceID string
			var deleted bool
			hostLock := " FOR SHARE"
			if permit := projectWorkspaceTaskPermit(ctx, value.TaskID, actorID); permit != nil &&
				permit.taskHostID == value.HostID && permit.grantHostID == value.HostID {
				hostLock = ""
			}
			if err := tx.QueryRow(ctx, `SELECT owner_id, state, control_state, runtime_generation, COALESCE(runtime_instance_id,''), control_version, deleted_at IS NOT NULL
FROM hosts WHERE id=$1`+hostLock, value.HostID).Scan(&hostOwner, &hostState, &hostControl, &generation, &instanceID, &controlVersion, &deleted); err != nil {
				return storeError("lock Host before Task Workspace publish", "host", err)
			}
			if hostOwner != expectedWorkspaceOwner || hostState != string(host.StateRunning) || hostControl != "ai" || deleted ||
				generation != value.HostFence.RuntimeGeneration || instanceID != value.HostFence.RuntimeInstanceID || controlVersion != value.HostFence.ControlVersion {
				return domain.NewError(domain.CodeInvalidState, "Host runtime or control state changed before Task Workspace publish")
			}
		}
		var workspaceOwner, workspaceState string
		var currentRevision, currentBytes, quotaBytes, currentFileCount, revisionBytes int64
		if err := tx.QueryRow(ctx, `SELECT owner_id, state, revision, used_bytes, quota_bytes FROM workspaces WHERE id=$1 FOR UPDATE`, value.WorkspaceID).
			Scan(&workspaceOwner, &workspaceState, &currentRevision, &currentBytes, &quotaBytes); err != nil {
			return storeError("lock Workspace for Task publish", "workspace", err)
		}
		if err := requireWorkspaceOwnershipTransferNotFrozen(ctx, tx, value.WorkspaceID); err != nil {
			return err
		}
		if workspaceOwner != expectedWorkspaceOwner || workspaceState != string(workspace.StateReady) {
			return domain.NewError(domain.CodeWorkspaceBusy, "Workspace is not available for Task publish")
		}
		if err := requireNoPendingWorkspaceLegacyImport(ctx, tx, value.WorkspaceID); err != nil {
			return err
		}
		if err := ensureNoWorkspaceSyncReceive(ctx, tx, value.WorkspaceID, ""); err != nil {
			return err
		}
		if currentRevision != value.BaseRevision {
			if err := refreshHostlessTaskWorkspaceCheckpointAfterPublishConflict(ctx, tx, value, ownerID, hostID,
				status, leaseOwner, leaseVersion, leaseActive, executionEpoch, gate.epoch, workspaceID, inputRevision,
				checkpointRevision, currentTaskRevision, desiredTaskRevision, currentRevision); err != nil {
				return err
			}
			return markTaskWorkspacePublishRejected(ctx, tx, value, &receipt, &rejected,
				domain.NewError(domain.CodeWorkspaceConflict, "Workspace changed after this task checkpoint was confirmed"), app.TaskWorkspacePublishConflict)
		}
		if err := tx.QueryRow(ctx, `SELECT file_count, total_bytes FROM workspace_revisions WHERE workspace_id=$1 AND revision=$2`,
			value.WorkspaceID, currentRevision).Scan(&currentFileCount, &revisionBytes); err != nil {
			return storeError("read locked Workspace revision for Task publish", "workspace revision", err)
		}
		if currentBytes != revisionBytes {
			return domain.NewError(domain.CodeInternal, "Workspace storage usage does not match its latest manifest")
		}
		if value.HostID != "" {
			var bindingOwner, bindingState, syncState string
			var bindingVersion, desiredRevision, appliedRevision int64
			if err := tx.QueryRow(ctx, `SELECT owner_id, state, sync_state, binding_version, desired_revision, applied_revision
FROM workspace_bindings WHERE host_id=$1 AND workspace_id=$2 FOR UPDATE`, value.HostID, value.WorkspaceID).
				Scan(&bindingOwner, &bindingState, &syncState, &bindingVersion, &desiredRevision, &appliedRevision); err != nil {
				return storeError("lock Host Workspace binding before Task publish", "workspace binding", err)
			}
			if bindingOwner != expectedWorkspaceOwner || bindingState != string(workspace.BindingActive) || syncState != string(workspace.BindingSyncHealthy) ||
				bindingVersion != value.BindingVersion || desiredRevision != value.BaseRevision || appliedRevision != value.BaseRevision {
				return markTaskWorkspacePublishRejected(ctx, tx, value, &receipt, &rejected,
					domain.NewError(domain.CodeWorkspaceConflict, "Host Workspace binding changed before Task publish"), app.TaskWorkspacePublishConflict)
			}
		}
		mutations, directoryMutations, directoryMetadataMutations, err := taskWorkspacePublishMutations(ctx, tx, value.WorkspaceID, currentRevision, files, emptyDirectories, directories)
		if err != nil {
			return err
		}
		if err := ensureWorkspaceMutationsBlockUsageStored(ctx, tx, value.WorkspaceID, mutations); err != nil {
			return err
		}
		if len(mutations)+len(directoryMutations)+len(directoryMetadataMutations) > 0 {
			if _, err := tx.Exec(ctx, `SAVEPOINT task_workspace_publish_apply`); err != nil {
				return fmt.Errorf("start Task Workspace publish savepoint: %w", err)
			}
			if err := applyWorkspaceSyncTreeMutations(ctx, tx, value.WorkspaceID, currentRevision, currentFileCount, currentBytes, quotaBytes,
				mutations, directoryMutations, directories, directoryMetadataMutations); err != nil {
				if domain.CodeOf(err) != domain.CodeQuotaExceeded {
					return err
				}
				if _, rollbackErr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT task_workspace_publish_apply`); rollbackErr != nil {
					return fmt.Errorf("rollback over-quota Task Workspace publish: %w", rollbackErr)
				}
				return markTaskWorkspacePublishRejected(ctx, tx, value, &receipt, &rejected, err, app.TaskWorkspacePublishQuotaRejected)
			}
		}
		publishedRevision := currentRevision
		if len(mutations)+len(directoryMutations)+len(directoryMetadataMutations) > 0 {
			publishedRevision++
		}
		if !value.DirectDirectorySource {
			if err := enqueueWorkspaceCurrentMaterialization(ctx, tx, value.WorkspaceID, publishedRevision); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `UPDATE workspace_bindings SET desired_revision=$2, applied_revision=$2,
sync_state='healthy', sync_conflicts='{}'::text[], updated_at=clock_timestamp()
WHERE workspace_id=$1 AND state='active'`, value.WorkspaceID, publishedRevision); err != nil {
				return fmt.Errorf("record shared Workspace directory revision on Host binding: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2, updated_at=clock_timestamp() WHERE id=$1`, value.TaskID, publishedRevision); err != nil {
			return fmt.Errorf("advance Task Workspace checkpoint: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_workspace_publish_receipts
SET state='succeeded', manifest_sha256=$3, published_revision=$4, updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2 AND state='pending'`, value.TaskID, value.OperationKey, manifestSHA, publishedRevision); err != nil {
			return fmt.Errorf("commit Task Workspace publish receipt: %w", err)
		}
		receipt.State, receipt.ManifestSHA256, receipt.PublishedRevision = app.TaskWorkspacePublishSucceeded, manifestSHA, publishedRevision
		receipt.DirectDirectorySource = value.DirectDirectorySource
		return nil
	})
	if err != nil {
		return app.TaskWorkspacePublishReceipt{}, err
	}
	if rejected != nil {
		return receipt, rejected
	}
	return receipt, nil
}

func refreshHostlessTaskWorkspaceCheckpointAfterPublishConflict(ctx context.Context, tx pgx.Tx, value app.TaskWorkspacePublishCommand,
	ownerID string, hostID pgtype.Text, status, leaseOwner string, leaseVersion int64, leaseActive bool, executionEpoch, taskEpoch int64,
	workspaceID pgtype.Text, inputRevision, checkpointRevision pgtype.Int8, currentTaskRevision, desiredTaskRevision, currentWorkspaceRevision int64) error {
	if value.DirectDirectorySource || value.HostID != "" || hostID.Valid || status != string(task.StatusRunning) ||
		leaseOwner != value.LeaseOwner || leaseVersion != value.LeaseVersion || !leaseActive || executionEpoch != taskEpoch ||
		ownerID != value.OwnerID || !workspaceID.Valid || workspaceID.String != value.WorkspaceID ||
		!inputRevision.Valid || inputRevision.Int64 != value.InputRevision || !checkpointRevision.Valid ||
		checkpointRevision.Int64 != value.BaseRevision || currentWorkspaceRevision <= value.BaseRevision ||
		currentWorkspaceRevision < inputRevision.Int64 || currentTaskRevision != desiredTaskRevision {
		return nil
	}
	row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: value.TaskID, OwnerID: value.OwnerID})
	if err != nil {
		return storeError("read Task authorization before Workspace checkpoint refresh", "task", err)
	}
	authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
	if err != nil {
		return err
	}
	if !authorized {
		return domain.NewError(domain.CodeUnauthenticated, "Task authorization changed before Workspace checkpoint refresh")
	}
	if row.ProjectID.Valid && !projectWorkspaceAuthorizationPermit(ctx, row) {
		return domain.NewError(domain.CodeForbidden, "project Workspace authorization changed before checkpoint refresh")
	}
	var pendingPublish bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_workspace_publish_receipts
WHERE task_id=$1 AND state='pending' AND operation_key<>$2)`, value.TaskID, value.OperationKey).Scan(&pendingPublish); err != nil {
		return fmt.Errorf("check pending Workspace publish before checkpoint refresh: %w", err)
	}
	if pendingPublish {
		return domain.NewError(domain.CodeWorkspaceBusy, "an unresolved Workspace publish prevents checkpoint refresh")
	}
	if err := ensureNoPendingTaskWorkspacePublishOperation(ctx, tx, value.TaskID); err != nil {
		if domain.CodeOf(err) == domain.CodeWorkspaceBusy {
			return nil
		}
		return err
	}
	update, err := tx.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2, updated_at=clock_timestamp()
WHERE id=$1 AND workspace_checkpoint_revision=$3`, value.TaskID, currentWorkspaceRevision, value.BaseRevision)
	if err != nil {
		return fmt.Errorf("advance Task Workspace checkpoint after publish conflict: %w", err)
	}
	if update.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "Task Workspace checkpoint changed before concurrent publish recovery")
	}
	sequence, err := incrementTaskEventSequence(ctx, tx, value.TaskID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]int64{"previous_revision": value.BaseRevision, "current_revision": currentWorkspaceRevision})
	if err != nil {
		return fmt.Errorf("encode Workspace checkpoint refresh event: %w", err)
	}
	if err := insertTaskEvent(ctx, tx, task.Event{TaskID: value.TaskID, Sequence: sequence,
		Type: "task.workspace_checkpoint_refreshed", Payload: payload}); err != nil {
		return err
	}
	return nil
}

func requireProjectWorkspacePublishCommand(value app.TaskWorkspacePublishCommand, fence projectTaskWorkspaceFence) error {
	if fence.projectID == "" {
		if value.ProjectID != "" {
			return domain.NewError(domain.CodeForbidden, "Workspace publish project changed")
		}
		return nil
	}
	if value.ProjectID != fence.projectID || value.InitiatorID != fence.actorID ||
		value.WorkspaceID != fence.workspaceID || value.WorkspaceOwnerID != fence.workspaceOwnerID {
		return domain.NewError(domain.CodeForbidden, "project Workspace publish identity changed")
	}
	return nil
}

func requireProjectWorkspacePublishAgent(ctx context.Context, tx pgx.Tx, taskID, taskOwnerID string, fence projectTaskWorkspaceFence) error {
	if fence.projectID == "" {
		return nil
	}
	row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: taskOwnerID})
	if err != nil {
		return domain.NewError(domain.CodeUnauthenticated, "project Task Workspace authorization is unavailable")
	}
	authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
	if err != nil || !authorized {
		return domain.NewError(domain.CodeUnauthenticated, "project Task Workspace authorization is unavailable")
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_instances agent JOIN service_identity instance
ON instance.singleton=true AND instance.instance_id=agent.service_instance_id
WHERE agent.task_id=$1 AND agent.owner_id=$2 AND agent.agent_instance_id=$3 AND agent.agent_generation=$4
 AND agent.agent_session_id=$5 AND ((agent.state='active' AND agent.lease_expires_at>clock_timestamp()) OR
   (agent.state='stopped' AND (NOT agent.guardian_task_stop_ack_required OR agent.guardian_stop_acknowledged_at IS NOT NULL)
    AND ((agent.stop_receipt IS NOT NULL AND agent.stop_receipt_digest=sha256(agent.stop_receipt)) IS TRUE OR
         (agent.guardian_stop_attestation IS NOT NULL AND agent.guardian_stop_attestation_digest=sha256(agent.guardian_stop_attestation)) IS TRUE)))
 AND agent.lease_owner=$6 AND agent.lease_version=$7 AND agent.auth_version=$8)`,
		row.ID, row.OwnerID, row.AgentInstanceID, row.AgentGeneration, row.AgentSessionID,
		row.LeaseOwner, row.LeaseVersion, row.AuthVersion).Scan(&active); err != nil || !active {
		return domain.NewError(domain.CodeUnauthenticated, "project Task Agent lease is unavailable")
	}
	return nil
}

func markTaskWorkspacePublishRejected(ctx context.Context, tx pgx.Tx, value app.TaskWorkspacePublishCommand, receipt *app.TaskWorkspacePublishReceipt, rejected *error, cause error, state app.TaskWorkspacePublishState) error {
	if _, err := tx.Exec(ctx, `UPDATE task_workspace_publish_receipts SET state=$3, updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2 AND state='pending'`, value.TaskID, value.OperationKey, string(state)); err != nil {
		return fmt.Errorf("persist Task Workspace publish rejection: %w", err)
	}
	receipt.State = state
	*rejected = cause
	return nil
}

func ensureNoPendingTaskWorkspacePublishOperation(ctx context.Context, tx pgx.Tx, taskID string) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT
EXISTS (SELECT 1 FROM task_operations WHERE task_id=$1 AND status IN ('prepared','dispatched','unknown')) OR
EXISTS (SELECT 1 FROM task_mcp_connector_operations WHERE task_id=$1 AND status IN ('prepared','dispatched','unknown')) OR
EXISTS (SELECT 1 FROM task_stop_requests WHERE task_id=$1 AND status='pending')`, taskID).Scan(&pending); err != nil {
		return fmt.Errorf("check Task operations before Workspace publish: %w", err)
	}
	if pending {
		return domain.NewError(domain.CodeWorkspaceBusy, "Task has an in-flight operation; retry Workspace publish after it settles")
	}
	return nil
}

func (s *Store) ReserveTaskWorkspaceBlockUsage(ctx context.Context, workspaceID string, reservations []app.WorkspaceBlockReservation, maxOwnerBytes int64) error {
	if !domain.ValidWorkspaceID(workspaceID) || maxOwnerBytes <= 0 {
		return domain.InvalidArgument("workspace_block_reservation", "workspace block reservation fields are invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, state string
		if err := tx.QueryRow(ctx, `SELECT owner_id, state FROM workspaces WHERE id=$1 FOR UPDATE`, workspaceID).Scan(&ownerID, &state); err != nil {
			return storeError("lock Workspace before reserving Task output blocks", "workspace", err)
		}
		if err := requireWorkspaceOwnershipTransferNotFrozen(ctx, tx, workspaceID); err != nil {
			return err
		}
		if state != string(workspace.StateReady) {
			return domain.NewError(domain.CodeWorkspaceBusy, "Workspace is not available for Task publish")
		}
		if err := ensureNoWorkspaceSyncReceive(ctx, tx, workspaceID, ""); err != nil {
			return err
		}
		return reserveWorkspaceBlockUsage(ctx, tx, workspaceID, ownerID, reservations, maxOwnerBytes)
	})
}

func taskWorkspacePublishMutations(ctx context.Context, tx pgx.Tx, workspaceID string, revision int64, files []workspace.File, emptyDirectories []string,
	directories []workspace.Directory) ([]syncMutation, []syncDirectoryMutation, []syncDirectoryMetadataMutation, error) {
	rows, err := tx.Query(ctx, `SELECT file_path, size_bytes, sha256, mode, kind, symlink_target, mod_time_ns, hardlink_to, chunks, xattrs, acl, metadata_known FROM workspace_revision_files
WHERE workspace_id=$1 AND valid_from_revision <= $2 AND (valid_to_revision IS NULL OR valid_to_revision > $2)
ORDER BY file_path`, workspaceID, revision)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read current Workspace files for Task publish: %w", err)
	}
	currentFiles := make([]workspace.File, 0)
	for rows.Next() {
		var filePath, digest, kind string
		var size int64
		var mode int32
		var symlinkTarget pgtype.Text
		var modTimeNS pgtype.Int8
		var hardlinkTo pgtype.Text
		var chunks, xattrs, acl []byte
		var metadataKnown bool
		if err := rows.Scan(&filePath, &size, &digest, &mode, &kind, &symlinkTarget, &modTimeNS, &hardlinkTo, &chunks, &xattrs, &acl, &metadataKnown); err != nil {
			rows.Close()
			return nil, nil, nil, fmt.Errorf("scan current Workspace file for Task publish: %w", err)
		}
		file, err := workspaceFileFromRow(filePath, size, digest, mode, kind, symlinkTarget, modTimeNS, hardlinkTo, chunks, xattrs, acl, metadataKnown)
		if err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		currentFiles = append(currentFiles, file)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, nil, fmt.Errorf("iterate current Workspace files for Task publish: %w", err)
	}
	rows.Close()
	currentByPath := fileMapByFoldedPath(currentFiles)
	outputByPath := fileMapByFoldedPath(files)
	mutations := make([]syncMutation, 0, len(currentFiles)+len(files))
	for _, current := range currentFiles {
		output, exists := outputByPath[strings.ToLower(current.Path)]
		if !exists {
			mutations = append(mutations, syncMutation{path: current.Path})
			continue
		}
		if !sameWorkspaceFile(current, output) {
			file := output
			mutations = append(mutations, syncMutation{path: output.Path, file: &file})
		}
	}
	for _, output := range files {
		if _, exists := currentByPath[strings.ToLower(output.Path)]; !exists {
			file := output
			mutations = append(mutations, syncMutation{path: output.Path, file: &file})
		}
	}
	directoryRows, err := tx.Query(ctx, `SELECT directory_path FROM workspace_revision_empty_directories
WHERE workspace_id=$1 AND valid_from_revision <= $2 AND (valid_to_revision IS NULL OR valid_to_revision > $2)
ORDER BY directory_path`, workspaceID, revision)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read current Workspace directories for Task publish: %w", err)
	}
	currentDirectories := make([]string, 0)
	for directoryRows.Next() {
		var directory string
		if err := directoryRows.Scan(&directory); err != nil {
			directoryRows.Close()
			return nil, nil, nil, fmt.Errorf("scan current Workspace directory for Task publish: %w", err)
		}
		currentDirectories = append(currentDirectories, directory)
	}
	if err := directoryRows.Err(); err != nil {
		directoryRows.Close()
		return nil, nil, nil, fmt.Errorf("iterate current Workspace directories for Task publish: %w", err)
	}
	directoryRows.Close()
	currentDirectoriesByPath := make(map[string]string, len(currentDirectories))
	outputDirectoriesByPath := make(map[string]string, len(emptyDirectories))
	for _, directory := range currentDirectories {
		currentDirectoriesByPath[strings.ToLower(directory)] = directory
	}
	for _, directory := range emptyDirectories {
		outputDirectoriesByPath[strings.ToLower(directory)] = directory
	}
	directoryMutations := make([]syncDirectoryMutation, 0, len(currentDirectories)+len(emptyDirectories))
	for folded, current := range currentDirectoriesByPath {
		output, exists := outputDirectoriesByPath[folded]
		if !exists {
			directoryMutations = append(directoryMutations, syncDirectoryMutation{path: current, delete: true})
		} else if output != current {
			directoryMutations = append(directoryMutations,
				syncDirectoryMutation{path: current, delete: true},
				syncDirectoryMutation{path: output})
		}
	}
	for folded, output := range outputDirectoriesByPath {
		if _, exists := currentDirectoriesByPath[folded]; !exists {
			directoryMutations = append(directoryMutations, syncDirectoryMutation{path: output})
		}
	}
	currentItems := make([]workspaceManifestItem, 0, len(currentFiles)+len(currentDirectories))
	for index := range currentFiles {
		file := currentFiles[index]
		currentItems = append(currentItems, workspaceManifestItem{path: file.Path, file: &file})
	}
	for _, path := range currentDirectories {
		currentItems = append(currentItems, workspaceManifestItem{path: path})
	}
	currentDirectoryPaths := workspaceDirectoryAncestors(currentItems)
	currentDirectoryPaths = append(currentDirectoryPaths, ".")
	currentDirectoryMetadata, err := loadWorkspaceRevisionDirectories(ctx, tx, workspaceID, revision, uniqueWorkspacePaths(currentDirectoryPaths))
	if err != nil {
		return nil, nil, nil, err
	}
	currentMetadataByPath := workspaceDirectoryMapByFoldedPath(currentDirectoryMetadata)
	outputMetadataByPath := workspaceDirectoryMapByFoldedPath(directories)
	metadataMutations := make([]syncDirectoryMetadataMutation, 0, len(currentMetadataByPath)+len(outputMetadataByPath))
	for key, current := range currentMetadataByPath {
		output, exists := outputMetadataByPath[key]
		if !exists {
			metadataMutations = append(metadataMutations, syncDirectoryMetadataMutation{path: current.Path, delete: true})
			continue
		}
		if !workspace.SameDirectoryMetadata(current, output) {
			copy := output
			metadataMutations = append(metadataMutations, syncDirectoryMetadataMutation{path: output.Path, directory: &copy})
		}
	}
	for key, output := range outputMetadataByPath {
		if _, exists := currentMetadataByPath[key]; !exists {
			copy := output
			metadataMutations = append(metadataMutations, syncDirectoryMetadataMutation{path: output.Path, directory: &copy})
		}
	}
	return mutations, directoryMutations, metadataMutations, nil
}
