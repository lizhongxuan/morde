package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/store/postgres/sqlcgen"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const maxMCPConnectorOperationResultBytes = 64 << 10

func (s *Store) PrepareMCPConnectorOperation(ctx context.Context, value app.MCPConnectorOperation, leaseOwner string) (app.MCPConnectorOperation, bool, error) {
	if !validMCPConnectorOperationForDispatch(value) || leaseOwner == "" || len(leaseOwner) > 255 {
		return app.MCPConnectorOperation{}, false, domain.InvalidArgument("operation", "MCP connector operation fields are invalid")
	}
	var result app.MCPConnectorOperation
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		// Unknown outcomes remain readable after a grant is revoked. For all
		// other Workspace operations, take the project/Workspace locks before
		// the Task lock, matching the revocation lock order.
		var status string
		statusErr := tx.QueryRow(ctx, `SELECT status FROM task_mcp_connector_operations
WHERE task_id=$1 AND owner_id=$2 AND COALESCE(connector_id,'builtin:' || builtin_service)=$3 AND operation_key=$4`,
			value.TaskID, value.OwnerID, value.ConnectorID, value.Key).Scan(&status)
		if statusErr != nil && !errors.Is(statusErr, pgx.ErrNoRows) {
			return fmt.Errorf("inspect MCP operation before Workspace fence: %w", statusErr)
		}
		skippedWorkspaceFence := value.WorkspaceID != "" && status == string(task.OperationUnknown)
		var projectFence projectTaskWorkspaceFence
		if value.WorkspaceID != "" && !skippedWorkspaceFence {
			var err error
			projectFence, err = lockProjectTaskWorkspaceFence(ctx, tx, value.TaskID, false)
			if err != nil {
				return err
			}
		}
		if err := lockMCPConnectorTaskLease(ctx, tx, value, leaseOwner); err != nil {
			return err
		}
		if projectFence.projectID != "" {
			if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.TaskID, projectFence); err != nil {
				return err
			}
		}
		stored, err := s.getMCPConnectorOperationForUpdate(ctx, tx, value.OwnerID, value.TaskID, value.ConnectorID, value.Key)
		if err == nil {
			if !sameMCPConnectorOperationRequest(stored, value) {
				return idempotencyConflict()
			}
			// An unknown outcome must never be resent. Returning the stored
			// ledger record is a read-only replay, so it remains available after
			// the connector credential or selection used for dispatch is revoked.
			if stored.Status == task.OperationUnknown {
				result, replayed = stored, true
				return nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read MCP connector operation before authorization: %w", err)
		}
		if skippedWorkspaceFence {
			// The pre-lock status observation only permits the immutable unknown
			// replay above. Never enter a dispatchable path without the earlier
			// project Workspace fence if the row changed in the meantime.
			return domain.NewError(domain.CodeConflict, "MCP connector operation changed before unknown replay")
		}
		if err := lockMCPConnectorOperationApproval(ctx, tx, value); err != nil {
			return err
		}
		if err := lockCurrentTaskMCPConnectorGrant(ctx, tx, value); err != nil {
			return err
		}
		stored, err = s.getMCPConnectorOperationForUpdate(ctx, tx, value.OwnerID, value.TaskID, value.ConnectorID, value.Key)
		if err == nil {
			if !sameMCPConnectorOperationRequest(stored, value) {
				return idempotencyConflict()
			}
			if err := requireMCPConnectorTaskWorkspaceSnapshot(ctx, tx, value); err != nil {
				return err
			}
			if stored.Status == task.OperationPrepared {
				if err := lockMCPConnectorWorkspaceFence(ctx, tx, value); err != nil {
					return err
				}
			}
			if stored.Status == task.OperationPrepared && stored.LeaseVersion != value.LeaseVersion {
				if err := adoptPreparedMCPConnectorOperation(ctx, tx, &stored, value.LeaseVersion); err != nil {
					return err
				}
			}
			result, replayed = stored, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read MCP connector operation before prepare: %w", err)
		}
		var unknown bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_mcp_connector_operations
WHERE task_id=$1 AND status='unknown')`, value.TaskID).Scan(&unknown); err != nil {
			return fmt.Errorf("check unresolved MCP operation: %w", err)
		}
		if unknown {
			return domain.NewError(domain.CodeConflict, "previous MCP operation requires reconciliation")
		}
		if err := requireMCPConnectorTaskWorkspaceSnapshot(ctx, tx, value); err != nil {
			return err
		}
		if err := ensureNoPendingTaskWorkspacePublish(ctx, tx, value.TaskID); err != nil {
			return err
		}
		if err := lockMCPConnectorWorkspaceFence(ctx, tx, value); err != nil {
			return err
		}
		connectorID, builtinService := mcpOperationSourceColumns(value.ConnectorID)
		emptyResult, err := s.encodeOperationResult(mcpOperationResultIdentity(value), "")
		if err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `INSERT INTO task_mcp_connector_operations (
id, task_id, owner_id, connector_id, builtin_service, connector_revision, credential_version, grant_version, lease_version,
host_id, workspace_id, binding_version, input_revision, workspace_checkpoint_revision,
task_revision, call_id, approval_id, approval_version, approval_request_hash,
operation_key, tool_name, request_hash, status, result_format, result_ciphertext, result_sha256
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,'prepared',$23,$24,$25)
ON CONFLICT (task_id, connector_id, builtin_service, operation_key) DO NOTHING`,
			value.ID, value.TaskID, value.OwnerID, connectorID, builtinService, value.ConnectorRevision, value.CredentialVersion,
			value.GrantVersion, value.LeaseVersion, value.HostID, value.WorkspaceID, value.BindingVersion,
			taskUsageTokens(value.InputRevision), taskUsageTokens(value.WorkspaceCheckpointRevision), nullableMCPRevision(value.TaskRevision),
			nullableString(value.CallID), nullableString(value.ApprovalID), nullableInt64(value.ApprovalID != "", value.ApprovalVersion),
			value.ApprovalRequestHash, value.Key, value.ToolName, value.RequestHash,
			emptyResult.Format, emptyResult.Ciphertext, emptyResult.SHA256)
		if err != nil {
			return fmt.Errorf("prepare MCP connector operation: %w", err)
		}
		if command.RowsAffected() == 1 {
			result, err = s.getMCPConnectorOperationForUpdate(ctx, tx, value.OwnerID, value.TaskID, value.ConnectorID, value.Key)
			if err != nil {
				return fmt.Errorf("read prepared MCP connector operation: %w", err)
			}
			return nil
		}
		stored, err = s.getMCPConnectorOperationForUpdate(ctx, tx, value.OwnerID, value.TaskID, value.ConnectorID, value.Key)
		if err != nil {
			return fmt.Errorf("read existing MCP connector operation: %w", err)
		}
		if !sameMCPConnectorOperationRequest(stored, value) {
			return idempotencyConflict()
		}
		if stored.Status == task.OperationPrepared && stored.LeaseVersion != value.LeaseVersion {
			if err := adoptPreparedMCPConnectorOperation(ctx, tx, &stored, value.LeaseVersion); err != nil {
				return err
			}
		}
		result, replayed = stored, true
		return nil
	})
	return result, replayed, err
}

func adoptPreparedMCPConnectorOperation(ctx context.Context, tx pgx.Tx, stored *app.MCPConnectorOperation, leaseVersion int64) error {
	if err := tx.QueryRow(ctx, `UPDATE task_mcp_connector_operations
SET lease_version=$2, updated_at=clock_timestamp()
WHERE id=$1 AND status='prepared' RETURNING updated_at`, stored.ID, leaseVersion).Scan(&stored.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "MCP connector operation changed before lease adoption")
		}
		return fmt.Errorf("adopt prepared MCP connector operation: %w", err)
	}
	stored.LeaseVersion = leaseVersion
	return nil
}

func (s *Store) MarkMCPConnectorOperationDispatched(ctx context.Context, value app.MCPConnectorOperation, leaseOwner string) (app.MCPConnectorOperation, error) {
	if !validMCPConnectorOperationForDispatch(value) || leaseOwner == "" || len(leaseOwner) > 255 {
		return app.MCPConnectorOperation{}, domain.InvalidArgument("operation", "MCP connector operation fields are invalid")
	}
	var result app.MCPConnectorOperation
	var inputPending bool
	var supersedingMessages []app.AgentConversationMessage
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var projectFence projectTaskWorkspaceFence
		if value.WorkspaceID != "" {
			var err error
			projectFence, err = lockProjectTaskWorkspaceFence(ctx, tx, value.TaskID, false)
			if err != nil {
				return err
			}
		}
		if err := lockMCPConnectorTaskLease(ctx, tx, value, leaseOwner); err != nil {
			return err
		}
		if projectFence.projectID != "" {
			if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.TaskID, projectFence); err != nil {
				return err
			}
		}
		if err := lockMCPConnectorOperationApproval(ctx, tx, value); err != nil {
			return err
		}
		if err := requireMCPConnectorTaskWorkspaceSnapshot(ctx, tx, value); err != nil {
			return err
		}
		if err := lockMCPConnectorWorkspaceFence(ctx, tx, value); err != nil {
			return err
		}
		if err := lockCurrentTaskMCPConnectorGrant(ctx, tx, value); err != nil {
			return err
		}
		stored, err := s.getMCPConnectorOperationForUpdate(ctx, tx, value.OwnerID, value.TaskID, value.ConnectorID, value.Key)
		if err != nil {
			return fmt.Errorf("read MCP connector operation for dispatch: %w", err)
		}
		if !sameMCPConnectorOperationRequest(stored, value) || stored.LeaseVersion != value.LeaseVersion {
			return idempotencyConflict()
		}
		if err := ensureNoPendingTaskWorkspacePublish(ctx, tx, value.TaskID); err != nil {
			return err
		}
		if stored.Status == task.OperationDispatched {
			bound, err := admitMCPConnectorOperationTaskPlanStepInTx(ctx, tx, stored, value.PlanRevision, value.PlanStepID)
			if err != nil {
				return err
			}
			if !bound {
				return domain.NewError(domain.CodeConflict, "MCP connector operation is no longer prepared")
			}
			result = stored
			return nil
		}
		if stored.Status != task.OperationPrepared {
			return domain.NewError(domain.CodeConflict, "MCP connector operation is no longer prepared")
		}
		supersedingMessages, err = pendingTaskAgentToolMessagesForOperation(ctx, tx, value.TaskID, value.OwnerID, value.Key)
		if err != nil {
			return err
		}
		if len(supersedingMessages) != 0 {
			if err := persistTaskAgentToolSupersession(ctx, tx, value.TaskID, value.OwnerID, value.Key, supersedingMessages); err != nil {
				return err
			}
			if err := failPreparedAgentToolOperations(ctx, tx, value.TaskID, value.OwnerID, value.Key); err != nil {
				return err
			}
			stored.Status = task.OperationFailed
			stored.Result = app.TaskAgentToolSupersededOperationResult
			result = stored
			inputPending = true
			return nil
		}
		if err := s.requireMCPConnectorDispatchCooldownElapsed(ctx, tx, stored); err != nil {
			return err
		}
		if _, err := admitMCPConnectorOperationTaskPlanStepInTx(ctx, tx, stored, value.PlanRevision, value.PlanStepID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE task_mcp_connector_operations SET status='dispatched', updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND owner_id=$3 AND COALESCE(connector_id, 'builtin:' || builtin_service)=$4 AND operation_key=$5 AND status='prepared' RETURNING updated_at`,
			stored.ID, stored.TaskID, stored.OwnerID, stored.ConnectorID, stored.Key).Scan(&stored.UpdatedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "MCP connector operation changed before dispatch")
			}
			return fmt.Errorf("mark MCP connector operation dispatched: %w", err)
		}
		stored.Status = task.OperationDispatched
		result = stored
		return nil
	})
	if err == nil && inputPending {
		return result, app.NewTaskInputPendingError(supersedingMessages)
	}
	return result, err
}

// requireMCPConnectorDispatchCooldownElapsed prevents a new operation key
// from skipping a proven Retry-After. The Task lease row is locked by the
// caller; completing a previous dispatch also takes that lock.
func (s *Store) requireMCPConnectorDispatchCooldownElapsed(ctx context.Context, tx pgx.Tx, operation app.MCPConnectorOperation) error {
	connectorID, builtinService := mcpOperationSourceColumns(operation.ConnectorID)
	rows, err := tx.Query(ctx, `SELECT id,owner_id,task_id,operation_key,request_hash,result,result_format,result_ciphertext,result_sha256,updated_at,statement_timestamp()
FROM task_mcp_connector_operations
WHERE task_id=$1 AND owner_id=$2 AND connector_id IS NOT DISTINCT FROM $3::text AND builtin_service IS NOT DISTINCT FROM $4::text
  AND connector_revision=$5 AND credential_version=$6 AND grant_version=$7 AND task_revision=$8
  AND status='failed' AND updated_at > statement_timestamp()-interval '24 hours'`,
		operation.TaskID, operation.OwnerID, connectorID, builtinService, operation.ConnectorRevision,
		operation.CredentialVersion, operation.GrantVersion, nullableMCPRevision(operation.TaskRevision))
	if err != nil {
		return fmt.Errorf("read MCP connector cooldown: %w", err)
	}
	defer rows.Close()
	var latestUntil, observedAt time.Time
	for rows.Next() {
		var identity operationResultIdentity
		var envelope operationResultEnvelope
		var failedAt time.Time
		identity.Kind = operationResultKindMCP
		if err := rows.Scan(&identity.OperationID, &identity.OwnerID, &identity.TaskID, &identity.OperationKey,
			&identity.RequestHash, &envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256,
			&failedAt, &observedAt); err != nil {
			return fmt.Errorf("read MCP connector cooldown evidence: %w", err)
		}
		encoded, err := s.decodeOperationResult(identity, envelope)
		if err != nil {
			return fmt.Errorf("authenticate MCP connector cooldown evidence: %w", err)
		}
		if seconds, ok := app.MCPConnectorTerminalRetryAfterSeconds(encoded); ok {
			until := failedAt.Add(time.Duration(seconds) * time.Second)
			if until.After(latestUntil) {
				latestUntil = until
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate MCP connector cooldown evidence: %w", err)
	}
	if latestUntil.After(observedAt) {
		err := domain.NewError(domain.CodeRateLimited, "the connector is still in its confirmed rate-limit cooldown")
		err.RetryAfter = latestUntil.Sub(observedAt)
		err.Details["reason"] = "connector_rate_limit_cooldown"
		err.Details["retry_not_before"] = latestUntil.UTC().Format(time.RFC3339Nano)
		return err
	}
	return nil
}

// admitMCPConnectorOperationTaskPlanStepInTx gates MCP dispatch using the
// durable plan, Task, TaskStep, dependency settlement, and operation rows.
// Plan selectors are caller input; they only choose which persisted step to
// bind the already prepared operation to.
func admitMCPConnectorOperationTaskPlanStepInTx(ctx context.Context, tx pgx.Tx, operation app.MCPConnectorOperation,
	planRevision int64, planStepID string) (bool, error) {
	if (planRevision == 0) != (planStepID == "") {
		return false, domain.InvalidArgument("task_plan_step", "task plan step metadata is incomplete")
	}
	row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: operation.TaskID, OwnerID: operation.OwnerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, missingTaskError()
	}
	if err != nil {
		return false, fmt.Errorf("read Task for MCP plan admission: %w", err)
	}
	current := rowTaskDomain(row)
	var desiredRevision int64
	if err := tx.QueryRow(ctx, `SELECT desired_revision FROM tasks WHERE id=$1 AND owner_id=$2`, operation.TaskID, operation.OwnerID).
		Scan(&desiredRevision); err != nil {
		return false, fmt.Errorf("read MCP Task desired revision: %w", err)
	}
	current.DesiredRevision = &desiredRevision
	if operation.Status == task.OperationPrepared && !app.CloudDSHRequirementRebaseReadOnlyTool(operation.ToolName) {
		if err := requireTaskRequirementRebaseConfirmationsForDispatch(ctx, tx, current); err != nil {
			return false, err
		}
	}
	plan, err := latestTaskPlan(ctx, tx, current.ID, *current.CurrentRevision)
	if err != nil {
		return false, err
	}
	if plan == nil {
		if planRevision != 0 || planStepID != "" {
			return false, taskPlanStepBindingConflict(planStepReadinessPlanMissing)
		}
		return false, nil
	}
	if planRevision < 1 || planStepID == "" {
		return false, taskPlanStepBindingConflict(planStepReadinessStepMissing)
	}
	if planRevision != plan.Revision {
		return false, taskPlanStepBindingConflict(planStepReadinessPlanRevisionStale)
	}
	if operation.TaskRevision == nil || *operation.TaskRevision != *current.CurrentRevision || operation.TaskID != current.ID ||
		operation.OwnerID != current.OwnerID || operation.CallID == "" || operation.ToolName == "" || len(operation.RequestHash) != 32 {
		return false, taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	toolCall := app.TaskToolCallProgress{AgentSessionID: current.AgentSessionID,
		AuthorizationVersion: current.Authorization.Version, TaskRevision: *operation.TaskRevision,
		CallKey: operation.CallID, ToolName: operation.ToolName, RequestDigest: append([]byte(nil), operation.RequestHash...)}
	if !validPlanStepToolCall(current, planRevision, planStepID, toolCall) {
		return false, taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, planRevision, planStepID,
		toolCall.AuthorizationVersion, true)
	if err != nil {
		return false, err
	}
	if blocked != "" {
		return false, taskPlanStepBindingConflict(blocked)
	}
	actor, err := taskPlanOperationActorInTx(ctx, tx, fence, operation.Key)
	if err != nil {
		return false, err
	}
	binding := taskPlanStepExecutionBinding{kind: planStepExecutionMCP, executionID: operation.ID,
		agentSessionID: actor, callID: toolCall.CallKey, toolName: toolCall.ToolName,
		connectorID: operation.ConnectorID, requestDigest: toolCall.RequestDigest,
		authorizationVersion: toolCall.AuthorizationVersion}
	if err := verifyTaskPlanStepExecutionSource(ctx, tx, fence, &binding); err != nil {
		return false, err
	}
	if operation.Status == task.OperationPrepared {
		ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, planStepID)
		if err != nil {
			return false, err
		}
		if !ready {
			return false, taskPlanStepBindingConflict(reason)
		}
		if err := persistTaskPlanStepExecutionBindingInTx(ctx, tx, fence, planStepID, binding, true); err != nil {
			return false, err
		}
		return true, nil
	}
	if operation.Status == task.OperationDispatched {
		if err := requireExistingTaskPlanStepOperationBindingInTx(ctx, tx, fence, planStepID, binding); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, domain.NewError(domain.CodeConflict, "MCP connector operation is no longer dispatchable")
}

func requireMCPConnectorTaskWorkspaceSnapshot(ctx context.Context, tx pgx.Tx, value app.MCPConnectorOperation) error {
	var taskHostID pgtype.Text
	var taskWorkspaceID pgtype.Text
	var taskInputRevision, taskCheckpointRevision pgtype.Int8
	if err := tx.QueryRow(ctx, `SELECT host_id, workspace_id, input_revision, workspace_checkpoint_revision
FROM tasks WHERE id=$1 AND owner_id=$2`, value.TaskID, value.OwnerID).Scan(
		&taskHostID, &taskWorkspaceID, &taskInputRevision, &taskCheckpointRevision); err != nil {
		return fmt.Errorf("read MCP task Workspace snapshot: %w", err)
	}
	if !sameMCPWorkspaceHostID(taskHostID, value.HostID) || !sameMCPWorkspaceID(taskWorkspaceID, value.WorkspaceID) ||
		!sameMCPWorkspaceRevision(taskInputRevision, value.InputRevision) ||
		!sameMCPWorkspaceRevision(taskCheckpointRevision, value.WorkspaceCheckpointRevision) {
		return domain.NewError(domain.CodeWorkspaceConflict, "MCP operation Task Workspace snapshot changed")
	}
	return nil
}

func lockMCPConnectorWorkspaceFence(ctx context.Context, tx pgx.Tx, value app.MCPConnectorOperation) error {
	if value.WorkspaceID == "" {
		if value.BindingVersion != 0 || value.InputRevision != nil || value.WorkspaceCheckpointRevision != nil {
			return domain.NewError(domain.CodeWorkspaceConflict, "MCP operation Workspace fence is incomplete")
		}
		return nil
	}
	if value.InputRevision == nil || value.WorkspaceCheckpointRevision == nil ||
		*value.InputRevision < 0 || *value.WorkspaceCheckpointRevision < *value.InputRevision || value.BindingVersion <= 0 {
		return domain.NewError(domain.CodeWorkspaceConflict, "MCP operation Workspace fence is invalid")
	}
	var actorID, projectID, workspaceOwnerID string
	var workspaceProjectResourceVersion pgtype.Int8
	if err := tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(initiator_id,''),owner_id),COALESCE(project_id,''),
COALESCE(NULLIF(workspace_owner_id,''),owner_id),workspace_project_resource_version
FROM tasks WHERE id=$1 AND owner_id=$2`, value.TaskID, value.OwnerID).
		Scan(&actorID, &projectID, &workspaceOwnerID, &workspaceProjectResourceVersion); err != nil {
		return fmt.Errorf("read MCP operation Task actor: %w", err)
	}
	if projectID != "" {
		ownerID, version, err := lockProjectTaskWorkspaceAccess(ctx, tx, projectID, actorID, value.WorkspaceID, false)
		if err != nil {
			return err
		}
		if !workspaceProjectResourceVersion.Valid || ownerID != workspaceOwnerID || version != workspaceProjectResourceVersion.Int64 {
			return domain.NewError(domain.CodeForbidden, "project MCP Workspace authorization changed")
		}
		if err := verifyProjectTaskWorkspaceGrant(ctx, tx, value.TaskID, projectID, actorID, ownerID, value.WorkspaceID); err != nil {
			return err
		}
		if actorID != ownerID {
			grant, err := lockProjectWorkspaceGrant(ctx, tx, actorID, ownerID, value.WorkspaceID)
			if err != nil {
				return err
			}
			if grant.hostID != value.HostID {
				return domain.NewError(domain.CodeForbidden, "project MCP Workspace Host grant changed")
			}
		}
	} else if workspaceProjectResourceVersion.Valid || workspaceOwnerID != actorID {
		return domain.NewError(domain.CodeForbidden, "personal MCP Workspace authorization changed")
	}
	var hostOwner, hostState string
	var hostDeleted bool
	if err := tx.QueryRow(ctx, `SELECT owner_id, state, deleted_at IS NOT NULL FROM hosts WHERE id=$1 FOR SHARE`, value.HostID).
		Scan(&hostOwner, &hostState, &hostDeleted); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeWorkspaceConflict, "MCP operation Host is no longer available")
		}
		return fmt.Errorf("lock Host for MCP Workspace fence: %w", err)
	}
	if hostOwner != workspaceOwnerID || hostState != string(host.StateRunning) || hostDeleted {
		return domain.NewError(domain.CodeWorkspaceConflict, "MCP operation Host changed after Task preparation")
	}
	var workspaceOwner, workspaceState string
	var workspaceRevision int64
	if err := tx.QueryRow(ctx, `SELECT owner_id, state, revision FROM workspaces WHERE id=$1 FOR SHARE`, value.WorkspaceID).
		Scan(&workspaceOwner, &workspaceState, &workspaceRevision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeWorkspaceConflict, "MCP operation Workspace is no longer available")
		}
		return fmt.Errorf("lock Workspace for MCP operation fence: %w", err)
	}
	checkpoint := *value.WorkspaceCheckpointRevision
	if workspaceOwner != workspaceOwnerID || workspaceState != string(workspace.StateReady) || workspaceRevision != checkpoint {
		return domain.NewError(domain.CodeWorkspaceConflict, "Workspace changed after this Task checkpoint was confirmed")
	}
	if err := requireNoPendingWorkspaceLegacyImport(ctx, tx, value.WorkspaceID); err != nil {
		return err
	}
	var bindingOwner, bindingState, syncState string
	var bindingVersion, desiredRevision, appliedRevision int64
	if err := tx.QueryRow(ctx, `SELECT owner_id, state, sync_state, binding_version, desired_revision, applied_revision
FROM workspace_bindings WHERE host_id=$1 AND workspace_id=$2 FOR SHARE`, value.HostID, value.WorkspaceID).
		Scan(&bindingOwner, &bindingState, &syncState, &bindingVersion, &desiredRevision, &appliedRevision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeWorkspaceConflict, "MCP operation Host Workspace binding is unavailable")
		}
		return fmt.Errorf("lock Host Workspace binding for MCP operation fence: %w", err)
	}
	if bindingOwner != workspaceOwnerID || bindingState != string(workspace.BindingActive) || syncState != string(workspace.BindingSyncHealthy) ||
		bindingVersion != value.BindingVersion || desiredRevision != checkpoint || appliedRevision != checkpoint {
		return domain.NewError(domain.CodeWorkspaceConflict, "Host Workspace binding changed after Task preparation")
	}
	return nil
}

func sameMCPWorkspaceID(stored pgtype.Text, expected string) bool {
	return expected == "" && !stored.Valid || expected != "" && stored.Valid && stored.String == expected
}

func sameMCPWorkspaceHostID(stored pgtype.Text, expected string) bool {
	return expected == "" && (!stored.Valid || stored.String == "") || expected != "" && stored.Valid && stored.String == expected
}

func sameMCPWorkspaceRevision(stored pgtype.Int8, expected *int64) bool {
	return expected == nil && !stored.Valid || expected != nil && stored.Valid && stored.Int64 == *expected
}

func (s *Store) CompleteMCPConnectorOperation(ctx context.Context, value app.MCPConnectorOperation, leaseOwner string, status task.OperationStatus, output string) (app.MCPConnectorOperation, error) {
	if !validMCPConnectorOperation(value) || leaseOwner == "" || len(leaseOwner) > 255 ||
		(status != task.OperationSucceeded && status != task.OperationFailed) || len(output) > maxMCPConnectorOperationResultBytes {
		return app.MCPConnectorOperation{}, domain.InvalidArgument("operation", "MCP connector operation result is invalid")
	}
	var result app.MCPConnectorOperation
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMCPConnectorTask(ctx, tx, value.TaskID, value.OwnerID); err != nil {
			return err
		}
		// Keep the result commit behind current grants. A deleted Connector is the
		// exception: its already-dispatched operation still needs a durable result.
		grantErr := lockCurrentTaskMCPConnectorGrant(ctx, tx, value)
		if grantErr != nil && domain.CodeOf(grantErr) != domain.CodeForbidden {
			return grantErr
		}
		stored, err := s.getMCPConnectorOperationForUpdate(ctx, tx, value.OwnerID, value.TaskID, value.ConnectorID, value.Key)
		if err != nil {
			return fmt.Errorf("read MCP connector operation for completion: %w", err)
		}
		if !sameMCPConnectorOperationRequest(stored, value) || stored.LeaseVersion != value.LeaseVersion {
			return idempotencyConflict()
		}
		if grantErr != nil {
			if value.ConnectorID == app.BuiltinSearchMCPConnectorID {
				return grantErr
			}
			if stored.CancelRequested {
				return domain.NewError(domain.CodeConflict, "MCP connector operation was revoked before result commit")
			}
			var connectorExists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_connectors WHERE id=$1)`, value.ConnectorID).Scan(&connectorExists); err != nil {
				return fmt.Errorf("check MCP connector before result settlement: %w", err)
			}
			if connectorExists || stored.Status != task.OperationDispatched {
				return grantErr
			}
		}
		if stored.Status == status && stored.Result == output {
			result = stored
			return nil
		}
		if stored.CancelRequested {
			return domain.NewError(domain.CodeConflict, "MCP connector operation was revoked before result commit")
		}
		if stored.Status != task.OperationDispatched || !task.CanTransitionOperation(stored.Status, status) {
			return domain.NewError(domain.CodeConflict, "MCP connector operation is not dispatchable to a terminal result")
		}
		envelope, err := s.encodeOperationResult(mcpOperationResultIdentity(stored), output)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE task_mcp_connector_operations
SET status=$2,result='',result_format=$3,result_ciphertext=$4,result_sha256=$5,updated_at=clock_timestamp()
WHERE id=$1 AND status='dispatched' RETURNING updated_at`, stored.ID, string(status), envelope.Format,
			envelope.Ciphertext, envelope.SHA256).Scan(&stored.UpdatedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "MCP connector operation changed before completion")
			}
			return fmt.Errorf("persist MCP connector operation result: %w", err)
		}
		stored.Status, stored.Result = status, output
		result = stored
		return nil
	})
	return result, err
}

func (s *Store) MarkMCPConnectorOperationUnknown(ctx context.Context, value app.MCPConnectorOperation, leaseOwner string, resultText string) error {
	if !validMCPConnectorOperation(value) || leaseOwner == "" || len(leaseOwner) > 255 || len(resultText) > maxMCPConnectorOperationResultBytes {
		return domain.InvalidArgument("operation", "MCP connector operation fields are invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMCPConnectorTask(ctx, tx, value.TaskID, value.OwnerID); err != nil {
			return err
		}
		stored, err := s.getMCPConnectorOperationForUpdate(ctx, tx, value.OwnerID, value.TaskID, value.ConnectorID, value.Key)
		if err != nil {
			return fmt.Errorf("read MCP connector operation to mark unknown: %w", err)
		}
		if !sameMCPConnectorOperationRequest(stored, value) || stored.LeaseVersion != value.LeaseVersion {
			return idempotencyConflict()
		}
		if stored.Status == task.OperationUnknown && stored.Result == resultText {
			return markTaskPlanAttemptSourceUnknownInTx(ctx, tx, stored.TaskID, planStepExecutionMCP, stored.ID)
		}
		if stored.Status != task.OperationDispatched || !task.CanTransitionOperation(stored.Status, task.OperationUnknown) {
			return domain.NewError(domain.CodeConflict, "MCP connector operation is not dispatched")
		}
		envelope, err := s.encodeOperationResult(mcpOperationResultIdentity(stored), resultText)
		if err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET status='unknown',result='',result_format=$2,result_ciphertext=$3,result_sha256=$4,updated_at=clock_timestamp()
WHERE id=$1 AND status='dispatched'`, stored.ID, envelope.Format, envelope.Ciphertext, envelope.SHA256)
		if err != nil {
			return fmt.Errorf("persist unknown MCP connector operation: %w", err)
		}
		if command.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "MCP connector operation changed before unknown settlement")
		}
		return markTaskPlanAttemptSourceUnknownInTx(ctx, tx, stored.TaskID, planStepExecutionMCP, stored.ID)
	})
}

func (s *Store) GetMCPConnectorOperation(ctx context.Context, ownerID, taskID, connectorID, key string) (app.MCPConnectorOperation, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) || !validMCPConnectorOperationSource(connectorID) || !validMCPConnectorOperationKey(key) {
		return app.MCPConnectorOperation{}, domain.InvalidArgument("operation", "MCP connector operation identity is invalid")
	}
	var result app.MCPConnectorOperation
	var envelope operationResultEnvelope
	var inputRevision, workspaceCheckpointRevision, taskRevision, approvalVersion pgtype.Int8
	var callID, approvalID pgtype.Text
	err := s.pool.QueryRow(ctx, `SELECT id, task_id, owner_id, COALESCE(connector_id, 'builtin:' || builtin_service), connector_revision, credential_version,
grant_version, lease_version, host_id, workspace_id, binding_version, input_revision, workspace_checkpoint_revision,
task_revision, call_id, approval_id, approval_version, approval_request_hash,
operation_key, tool_name, request_hash, status, cancel_requested, result, result_format, result_ciphertext, result_sha256, created_at, updated_at
FROM task_mcp_connector_operations WHERE owner_id=$1 AND task_id=$2 AND COALESCE(connector_id, 'builtin:' || builtin_service)=$3 AND operation_key=$4`,
		ownerID, taskID, connectorID, key).Scan(
		&result.ID, &result.TaskID, &result.OwnerID, &result.ConnectorID, &result.ConnectorRevision, &result.CredentialVersion,
		&result.GrantVersion, &result.LeaseVersion, &result.HostID, &result.WorkspaceID, &result.BindingVersion, &inputRevision,
		&workspaceCheckpointRevision, &taskRevision, &callID, &approvalID, &approvalVersion, &result.ApprovalRequestHash,
		&result.Key, &result.ToolName, &result.RequestHash, &result.Status, &result.CancelRequested,
		&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256, &result.CreatedAt, &result.UpdatedAt)
	if err != nil {
		return app.MCPConnectorOperation{}, storeError("get MCP connector operation", "MCP connector operation", err)
	}
	result.InputRevision = int64Pointer(inputRevision)
	result.WorkspaceCheckpointRevision = int64Pointer(workspaceCheckpointRevision)
	result.TaskRevision = int64Pointer(taskRevision)
	result.CallID, result.ApprovalID = callID.String, approvalID.String
	if approvalVersion.Valid {
		result.ApprovalVersion = approvalVersion.Int64
	}
	result.Result, err = s.decodeOperationResult(mcpOperationResultIdentity(result), envelope)
	if err != nil {
		return app.MCPConnectorOperation{}, fmt.Errorf("authenticate MCP connector operation result: %w", err)
	}
	return result, nil
}

func lockMCPConnectorTaskLease(ctx context.Context, tx pgx.Tx, value app.MCPConnectorOperation, leaseOwner string) error {
	var initiatorID string
	if err := tx.QueryRow(ctx, `SELECT initiator_id FROM tasks WHERE id=$1 AND owner_id=$2`, value.TaskID, value.OwnerID).Scan(&initiatorID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		return fmt.Errorf("read MCP connector Task initiator: %w", err)
	}
	if _, err := lockTaskInitiatorInTx(ctx, tx, value.TaskID, value.OwnerID, initiatorID); err != nil {
		return err
	}
	gate, err := requireOwnerExecutionEnabled(ctx, tx, initiatorID, nil)
	if err != nil {
		return err
	}
	var status, storedOwner string
	var leaseVersion int64
	var leaseValid bool
	var currentRevision, desiredRevision pgtype.Int8
	err = tx.QueryRow(ctx, `SELECT status, lease_owner, lease_version, current_revision, desired_revision,
 COALESCE(lease_expires_at > clock_timestamp(), false) AND current_revision=desired_revision AND execution_epoch=$3
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, value.TaskID, value.OwnerID, gate.epoch).
		Scan(&status, &storedOwner, &leaseVersion, &currentRevision, &desiredRevision, &leaseValid)
	if errors.Is(err, pgx.ErrNoRows) {
		return missingTaskError()
	}
	if err != nil {
		return fmt.Errorf("lock MCP connector task lease: %w", err)
	}
	if status != string(task.StatusRunning) || storedOwner != leaseOwner || leaseVersion != value.LeaseVersion || !leaseValid {
		return domain.NewError(domain.CodeInvalidState, "task lease is not current for MCP connector operation")
	}
	if value.TaskRevision == nil || !currentRevision.Valid || !desiredRevision.Valid ||
		currentRevision.Int64 != *value.TaskRevision || desiredRevision.Int64 != *value.TaskRevision {
		return domain.NewError(domain.CodeConflict, "MCP connector operation Task revision is not current")
	}
	if value.ConnectorID != app.BuiltinSearchMCPConnectorID {
		stored, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: value.TaskID, OwnerID: value.OwnerID})
		if err != nil {
			return fmt.Errorf("read MCP connector Task authorization: %w", err)
		}
		if err := checkCurrentTaskMCPAuthorization(ctx, tx, stored, nil); err != nil {
			return err
		}
	}
	return nil
}

func lockMCPConnectorOperationApproval(ctx context.Context, tx pgx.Tx, value app.MCPConnectorOperation) error {
	if value.ConnectorID == app.BuiltinSearchMCPConnectorID {
		if value.ApprovalID != "" || value.ApprovalVersion != 0 || len(value.ApprovalRequestHash) != 0 {
			return domain.NewError(domain.CodeInvalidArgument, "built-in MCP search must not carry a per-call approval")
		}
		return nil
	}
	var taskRevision pgtype.Int8
	var responderID pgtype.Text
	var pendingTaskID, kind, callID, toolName, runtimeInstanceID, status, decision string
	var requestHash []byte
	var version, runtimeGeneration, controlVersion int64
	var hasResponder, responseNotExpired bool
	err := tx.QueryRow(ctx, `SELECT task_id,version,task_revision,kind,call_id,tool_name,request_hash,
runtime_generation,runtime_instance_id,control_version,status,decision,responded_by_user_id,
(responded_at IS NOT NULL AND (expires_at IS NULL OR responded_at < expires_at))
FROM task_pending_requests
WHERE task_id=$1 AND id=$2 AND version=$3 FOR UPDATE`,
		value.TaskID, value.ApprovalID, value.ApprovalVersion).Scan(
		&pendingTaskID, &version, &taskRevision, &kind, &callID, &toolName, &requestHash,
		&runtimeGeneration, &runtimeInstanceID, &controlVersion, &status, &decision, &responderID, &responseNotExpired)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeForbidden, "MCP connector approval is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock MCP connector approval: %w", err)
	}
	hasResponder = responderID.Valid && domain.ValidUserID(responderID.String)
	if !taskRevision.Valid || pendingTaskID != value.TaskID || version != value.ApprovalVersion ||
		kind != "approval" || callID != value.CallID || toolName != value.ToolName ||
		!bytes.Equal(requestHash, value.ApprovalRequestHash) || runtimeGeneration != value.ConnectorRevision ||
		runtimeInstanceID != "mcp-connector:"+value.ConnectorID || controlVersion != value.GrantVersion ||
		value.TaskRevision == nil || taskRevision.Int64 != *value.TaskRevision ||
		status != string(task.PendingRequestApproved) || decision != string(task.PendingDecisionApprove) ||
		!hasResponder || !responseNotExpired {
		return domain.NewError(domain.CodeForbidden, "MCP connector approval does not match this exact operation")
	}
	return nil
}

func lockMCPConnectorTask(ctx context.Context, tx pgx.Tx, taskID, ownerID string) error {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, ownerID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return missingTaskError()
	}
	if err != nil {
		return fmt.Errorf("lock task for MCP connector operation result: %w", err)
	}
	return nil
}

func lockCurrentTaskMCPConnectorGrant(ctx context.Context, tx pgx.Tx, value app.MCPConnectorOperation) error {
	if value.ConnectorID == app.BuiltinSearchMCPConnectorID {
		current, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: value.TaskID, OwnerID: value.OwnerID})
		if err != nil {
			return fmt.Errorf("load built-in MCP task authorization: %w", err)
		}
		principal := identity.Principal{Kind: identity.Kind(current.AuthKind), Scopes: scheduleTaskScopes(current.AuthScopes)}
		if current.ExecutionLocation != "server" || current.AuthVersion != value.GrantVersion || value.ConnectorRevision != 1 ||
			value.CredentialVersion != 0 || !principal.HasScope(identity.ScopeTaskRead) || !principal.HasScope(identity.ScopeTaskSubmit) {
			return domain.NewError(domain.CodeForbidden, "built-in MCP task authorization is unavailable")
		}
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM owner_execution_controls ec JOIN tasks t ON t.initiator_id=ec.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND ec.state='enabled' AND ec.epoch=t.execution_epoch
)`, value.TaskID, value.OwnerID).Scan(&enabled); err != nil {
			return fmt.Errorf("check built-in MCP task execution gate: %w", err)
		}
		if !enabled {
			return domain.NewError(domain.CodeForbidden, "built-in MCP task execution is disabled")
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, current)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeForbidden, "built-in MCP task authorization changed")
		}
		return nil
	}
	stored, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: value.TaskID, OwnerID: value.OwnerID})
	if err != nil {
		return fmt.Errorf("read Task MCP selection: %w", err)
	}
	taskValue := taskDomain(stored)
	var currentRevision int64
	if err := tx.QueryRow(ctx, `SELECT current_revision FROM tasks WHERE id=$1 AND owner_id=$2
 AND current_revision=desired_revision`, value.TaskID, value.OwnerID).Scan(&currentRevision); err != nil {
		return domain.NewError(domain.CodeConflict, "task revision is being adjusted")
	}
	selection, err := loadTaskMCPSelection(ctx, tx, taskValue, currentRevision)
	if err != nil {
		return err
	}
	selected := false
	for _, id := range selection.IDs {
		selected = selected || id == value.ConnectorID
	}
	if !selected {
		return domain.NewError(domain.CodeForbidden, "MCP connector was not selected for this task")
	}
	if selection.MessageID != "" {
		var matching bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_mcp_selection_sources
WHERE task_id=$1 AND owner_id=$2 AND connector_id=$3 AND message_id=$4 AND task_revision=$5 AND grant_version=$6)`,
			value.TaskID, value.OwnerID, value.ConnectorID, selection.MessageID, selection.Revision, value.GrantVersion).Scan(&matching); err != nil {
			return fmt.Errorf("check Task MCP selection provenance: %w", err)
		}
		if !matching {
			return domain.NewError(domain.CodeForbidden, "MCP grant does not match the current selection")
		}
	}
	var grantConnectorRevision, grantCredentialVersion, grantVersion int64
	var connectorRevision, credentialVersion int64
	var enabled bool
	var projectID, taskProjectID, taskInitiatorID, connectorOwnerID string
	var projectGrantVersion *int64
	err = tx.QueryRow(ctx, `SELECT COALESCE(g.project_id,''),COALESCE(t.project_id,''),COALESCE(NULLIF(t.initiator_id,''),t.owner_id),
       g.connector_owner_id,g.project_grant_version
FROM task_mcp_connector_grants g
JOIN tasks t ON t.id=g.task_id AND t.owner_id=g.owner_id
WHERE g.task_id=$1 AND g.owner_id=$2 AND g.connector_id=$3 AND g.revoked_at IS NULL`,
		value.TaskID, value.OwnerID, value.ConnectorID).Scan(&projectID, &taskProjectID, &taskInitiatorID, &connectorOwnerID, &projectGrantVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeForbidden, "MCP connector grant is not available for this task")
	}
	if err != nil {
		return fmt.Errorf("load task MCP connector grant scope: %w", err)
	}
	if projectID != taskProjectID {
		return domain.NewError(domain.CodeForbidden, "MCP connector grant project scope does not match the task")
	}
	if projectID != "" {
		if projectGrantVersion == nil || *projectGrantVersion < 1 {
			return domain.NewError(domain.CodeForbidden, "project MCP connector grant version is unavailable")
		}
		if err := authorizeProjectMCPConnectorInTx(ctx, tx, projectID, taskInitiatorID, connectorOwnerID, value.ConnectorID, *projectGrantVersion); err != nil {
			return err
		}
	} else if projectGrantVersion != nil {
		return domain.NewError(domain.CodeInternal, "personal MCP connector grant has a project version")
	}
	err = tx.QueryRow(ctx, `SELECT g.connector_revision,g.credential_version,g.grant_version,c.revision,c.credential_version,c.enabled
FROM task_mcp_connector_grants g
JOIN mcp_connectors c ON c.id=g.connector_id AND c.owner_id=g.connector_owner_id
WHERE g.task_id=$1 AND g.owner_id=$2 AND g.connector_id=$3 AND g.revoked_at IS NULL
  AND COALESCE(g.project_id,'')=$4 AND g.connector_owner_id=$5 AND g.project_grant_version IS NOT DISTINCT FROM $6
FOR SHARE OF g,c`, value.TaskID, value.OwnerID, value.ConnectorID, projectID, connectorOwnerID, projectGrantVersion).Scan(
		&grantConnectorRevision, &grantCredentialVersion, &grantVersion, &connectorRevision, &credentialVersion, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeForbidden, "MCP connector grant is not available for this task")
	}
	if err != nil {
		return fmt.Errorf("lock task MCP connector grant: %w", err)
	}
	if !enabled || grantConnectorRevision != value.ConnectorRevision || grantCredentialVersion != value.CredentialVersion ||
		connectorRevision != value.ConnectorRevision || credentialVersion != value.CredentialVersion || grantVersion != value.GrantVersion {
		return domain.NewError(domain.CodeConflict, "MCP connector grant changed before dispatch")
	}
	return nil
}

func authorizeProjectMCPConnectorInTx(ctx context.Context, tx pgx.Tx, projectID, actorID, connectorOwnerID, connectorID string, expectedVersion int64) error {
	var authorized int
	err := tx.QueryRow(ctx, `SELECT 1
FROM project_mcp_connector_grants g
JOIN project_members actor_member ON actor_member.project_id=g.project_id AND actor_member.user_id=$2
JOIN users actor_user ON actor_user.id=actor_member.user_id AND actor_user.status='approved'
JOIN project_members connector_owner_member ON connector_owner_member.project_id=g.project_id AND connector_owner_member.user_id=g.connector_owner_id
JOIN users connector_owner_user ON connector_owner_user.id=connector_owner_member.user_id AND connector_owner_user.status='approved'
JOIN mcp_connectors c ON c.id=g.connector_id AND c.owner_id=g.connector_owner_id AND c.enabled
WHERE g.project_id=$1 AND actor_member.user_id=$2 AND g.connector_owner_id=$3 AND g.connector_id=$4
  AND g.active AND g.version=$5 AND g.authorized_by=g.connector_owner_id
FOR SHARE OF g,actor_member,actor_user,connector_owner_member,connector_owner_user,c`,
		projectID, actorID, connectorOwnerID, connectorID, expectedVersion).Scan(&authorized)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeForbidden, "project connector authorization is no longer active")
	}
	if err != nil {
		return fmt.Errorf("lock current project MCP connector authorization: %w", err)
	}
	return nil
}

func (s *Store) getMCPConnectorOperationForUpdate(ctx context.Context, tx pgx.Tx, ownerID, taskID, connectorID, key string) (app.MCPConnectorOperation, error) {
	var result app.MCPConnectorOperation
	var envelope operationResultEnvelope
	var inputRevision, workspaceCheckpointRevision, taskRevision, approvalVersion pgtype.Int8
	var callID, approvalID pgtype.Text
	err := tx.QueryRow(ctx, `SELECT id, task_id, owner_id, COALESCE(connector_id, 'builtin:' || builtin_service), connector_revision, credential_version,
grant_version, lease_version, host_id, workspace_id, binding_version, input_revision, workspace_checkpoint_revision,
task_revision, call_id, approval_id, approval_version, approval_request_hash,
operation_key, tool_name, request_hash, status, cancel_requested, result, result_format, result_ciphertext, result_sha256, created_at, updated_at
FROM task_mcp_connector_operations
WHERE owner_id=$1 AND task_id=$2 AND COALESCE(connector_id, 'builtin:' || builtin_service)=$3 AND operation_key=$4 FOR UPDATE`,
		ownerID, taskID, connectorID, key).Scan(
		&result.ID, &result.TaskID, &result.OwnerID, &result.ConnectorID, &result.ConnectorRevision, &result.CredentialVersion,
		&result.GrantVersion, &result.LeaseVersion, &result.HostID, &result.WorkspaceID, &result.BindingVersion, &inputRevision,
		&workspaceCheckpointRevision, &taskRevision, &callID, &approvalID, &approvalVersion, &result.ApprovalRequestHash,
		&result.Key, &result.ToolName, &result.RequestHash, &result.Status, &result.CancelRequested,
		&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256, &result.CreatedAt, &result.UpdatedAt)
	if err != nil {
		return app.MCPConnectorOperation{}, err
	}
	result.InputRevision = int64Pointer(inputRevision)
	result.WorkspaceCheckpointRevision = int64Pointer(workspaceCheckpointRevision)
	result.TaskRevision = int64Pointer(taskRevision)
	result.CallID, result.ApprovalID = callID.String, approvalID.String
	if approvalVersion.Valid {
		result.ApprovalVersion = approvalVersion.Int64
	}
	result.Result, err = s.decodeOperationResult(mcpOperationResultIdentity(result), envelope)
	if err != nil {
		return app.MCPConnectorOperation{}, fmt.Errorf("authenticate MCP connector operation result: %w", err)
	}
	return result, nil
}

func validMCPConnectorOperation(value app.MCPConnectorOperation) bool {
	return domain.ValidOperationID(value.ID) && domain.ValidTaskID(value.TaskID) && domain.ValidUserID(value.OwnerID) &&
		validMCPConnectorOperationSource(value.ConnectorID) && validMCPConnectorOperationKey(value.Key) &&
		value.ToolName != "" && len(value.ToolName) <= 128 && value.ConnectorRevision > 0 && value.CredentialVersion >= 0 &&
		value.GrantVersion > 0 && value.LeaseVersion > 0 && (value.HostID == "" || domain.ValidHostID(value.HostID)) &&
		validMCPConnectorWorkspaceFence(value) && len(value.RequestHash) == 32 && len(value.Result) <= maxMCPConnectorOperationResultBytes
}

func validMCPConnectorOperationForDispatch(value app.MCPConnectorOperation) bool {
	if !validMCPConnectorOperation(value) || value.TaskRevision == nil || *value.TaskRevision < 0 || !validMCPCallID(value.CallID) {
		return false
	}
	if value.ConnectorID == app.BuiltinSearchMCPConnectorID {
		return (value.ToolName == "morde_web_search" || value.ToolName == "morde_web_read") &&
			value.ApprovalID == "" && value.ApprovalVersion == 0 && len(value.ApprovalRequestHash) == 0
	}
	return domain.ValidPendingRequestID(value.ApprovalID) && value.ApprovalVersion > 0 && len(value.ApprovalRequestHash) == 32
}

func validMCPCallID(value string) bool {
	return value != "" && len(value) <= 256 && utf8.ValidString(value) && !strings.ContainsRune(value, '\x00') && strings.TrimSpace(value) == value
}

func validMCPConnectorOperationSource(value string) bool {
	return domain.ValidMCPConnectorID(value) || value == app.BuiltinSearchMCPConnectorID
}

func mcpOperationSourceColumns(value string) (any, any) {
	if value == app.BuiltinSearchMCPConnectorID {
		return nil, strings.TrimPrefix(value, "builtin:")
	}
	return value, nil
}

func validMCPConnectorWorkspaceFence(value app.MCPConnectorOperation) bool {
	if value.WorkspaceID == "" {
		return value.BindingVersion == 0 && value.InputRevision == nil && value.WorkspaceCheckpointRevision == nil
	}
	return domain.ValidHostID(value.HostID) && domain.ValidWorkspaceID(value.WorkspaceID) && value.BindingVersion > 0 && value.InputRevision != nil &&
		*value.InputRevision >= 0 && value.WorkspaceCheckpointRevision != nil && *value.WorkspaceCheckpointRevision >= *value.InputRevision
}

func validMCPConnectorOperationKey(value string) bool {
	return value != "" && len(value) <= 512 && strings.TrimSpace(value) == value
}

func sameMCPConnectorOperationRequest(stored, requested app.MCPConnectorOperation) bool {
	return stored.TaskID == requested.TaskID && stored.OwnerID == requested.OwnerID && stored.ConnectorID == requested.ConnectorID &&
		stored.ConnectorRevision == requested.ConnectorRevision && stored.CredentialVersion == requested.CredentialVersion &&
		stored.GrantVersion == requested.GrantVersion && stored.HostID == requested.HostID && stored.WorkspaceID == requested.WorkspaceID &&
		stored.BindingVersion == requested.BindingVersion && sameMCPNullableRevision(stored.InputRevision, requested.InputRevision) &&
		sameMCPNullableRevision(stored.WorkspaceCheckpointRevision, requested.WorkspaceCheckpointRevision) &&
		sameMCPNullableRevision(stored.TaskRevision, requested.TaskRevision) && stored.CallID == requested.CallID &&
		stored.ApprovalID == requested.ApprovalID && stored.ApprovalVersion == requested.ApprovalVersion &&
		bytes.Equal(stored.ApprovalRequestHash, requested.ApprovalRequestHash) &&
		stored.Key == requested.Key && stored.ToolName == requested.ToolName && bytes.Equal(stored.RequestHash, requested.RequestHash)
}

func sameMCPNullableRevision(a, b *int64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func nullableMCPRevision(value *int64) pgtype.Int8 {
	if value == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *value, Valid: true}
}

var _ app.MCPConnectorOperationStore = (*Store)(nil)
