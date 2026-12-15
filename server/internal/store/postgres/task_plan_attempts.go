package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// insertTaskPlanDAGContractForNewTaskInTx is for the Task creation
// transaction. It must not be used to switch an already running legacy Task.
func insertTaskPlanDAGContractForNewTaskInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string) error {
	if tx == nil || !domain.ValidTaskID(taskID) || !domain.ValidUserID(ownerID) {
		return domain.InvalidArgument("task_plan_contract", "task plan contract identity is invalid")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_plan_dag_contracts(task_id,owner_id,version) VALUES($1,$2,1)`, taskID, ownerID); err != nil {
		return fmt.Errorf("select new Task DAG contract: %w", err)
	}
	return nil
}

func (s *Store) ReadTaskPlanDAGContract(ctx context.Context, current task.Task) (int16, error) {
	if ctx == nil || !domain.ValidTaskID(current.ID) || !domain.ValidUserID(current.OwnerID) ||
		!domain.ValidUserID(current.InitiatorID) {
		return 0, domain.InvalidArgument("task_plan_contract", "task plan contract identity is invalid")
	}
	var version int16
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		owner, err := taskOwnerIDForActor(ctx, tx, current.ID, current.InitiatorID, false, false)
		if err != nil {
			return err
		}
		if owner != current.OwnerID {
			return missingTaskError()
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM task_plan_dag_contracts
WHERE task_id=$1 AND owner_id=$2),0)`, current.ID, current.OwnerID).Scan(&version); err != nil {
			return fmt.Errorf("read task plan contract: %w", err)
		}
		if version != 0 && version != 1 {
			return domain.NewError(domain.CodeUnsupported, "task plan contract version is unsupported")
		}
		return nil
	})
	return version, err
}

var _ app.TaskPlanDAGContractReader = (*Store)(nil)

// markTaskPlanAttemptSourceUnknownInTx must be called only after the original
// source ledger has become unknown, in that same transaction and while the
// Task row is locked. The source check prevents an unfenced status change.
// Legacy Tasks without a matching attempt remain unaffected.
func markTaskPlanAttemptSourceUnknownInTx(ctx context.Context, tx pgx.Tx, taskID, kind, executionID string) error {
	if ctx == nil || tx == nil || !domain.ValidTaskID(taskID) || executionID == "" || len(executionID) > 256 {
		return domain.InvalidArgument("task_plan_attempt", "unknown source identity is invalid")
	}
	var sourceQuery string
	switch kind {
	case planStepExecutionOperation:
		sourceQuery = `SELECT EXISTS(SELECT 1 FROM task_operations WHERE task_id=$1 AND id=$2 AND status='unknown')`
	case planStepExecutionMCP:
		sourceQuery = `SELECT EXISTS(SELECT 1 FROM task_mcp_connector_operations WHERE task_id=$1 AND id=$2 AND status='unknown')`
	case planStepExecutionHub:
		sourceQuery = `SELECT EXISTS(SELECT 1 FROM task_hub_operations WHERE task_id=$1 AND operation_key=$2 AND status='unknown')`
	case planStepExecutionChild:
		sourceQuery = `SELECT EXISTS(SELECT 1 FROM task_agent_sessions child JOIN task_steps step
ON step.task_id=child.task_id AND step.id=child.step_id WHERE child.task_id=$1 AND child.session_id=$2 AND step.status='unknown')`
	default:
		return domain.InvalidArgument("task_plan_attempt", "unknown source kind is invalid")
	}
	var sourceUnknown bool
	if err := tx.QueryRow(ctx, sourceQuery, taskID, executionID).Scan(&sourceUnknown); err != nil {
		return fmt.Errorf("read unknown task plan source: %w", err)
	}
	if !sourceUnknown {
		return domain.NewError(domain.CodeConflict, "task plan source is not unknown")
	}
	if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts a SET state='unknown',updated_at=clock_timestamp()
FROM task_plan_step_execution_bindings b WHERE b.task_id=$1 AND b.execution_kind=$2 AND b.execution_id=$3
 AND b.attempt_id=a.attempt_id AND a.task_id=b.task_id AND a.state IN ('prepared','running')`, taskID, kind, executionID); err != nil {
		return fmt.Errorf("mark task plan attempt source unknown: %w", err)
	}
	return nil
}

// markTaskPlanAttemptUnknownHostOperationsInTx projects a Task's existing
// unknown Host operation ledger entries onto their active DAG attempts. Call
// after the lease-reclaim transaction has marked dispatched operations
// unknown and while it still holds the Task row lock.
func markTaskPlanAttemptUnknownHostOperationsInTx(ctx context.Context, tx pgx.Tx, taskID string) error {
	if ctx == nil || tx == nil || !domain.ValidTaskID(taskID) {
		return domain.InvalidArgument("task_plan_attempt", "unknown Task identity is invalid")
	}
	if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts a SET state='unknown',updated_at=clock_timestamp()
FROM task_plan_step_execution_bindings b JOIN task_operations op ON op.task_id=b.task_id AND op.id=b.execution_id
WHERE b.task_id=$1 AND b.execution_kind='operation' AND op.status='unknown' AND b.attempt_id=a.attempt_id
 AND a.task_id=b.task_id AND a.state IN ('prepared','running')`, taskID); err != nil {
		return fmt.Errorf("mark task plan attempts with unknown Host operations: %w", err)
	}
	return nil
}

// claimTaskPlanNodeAttemptInTx is called after the existing Task, plan,
// authorization, lease, dependency, and execution-source checks. Its caller
// holds the Task row lock, so the attempt and the execution binding commit
// together with the existing dispatch transaction.
func claimTaskPlanNodeAttemptInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID string, binding taskPlanStepExecutionBinding, dispatched bool) (string, error) {
	if fence.dagContractVersion == 0 {
		return "", nil
	}
	if fence.dagContractVersion != 1 {
		return "", domain.NewError(domain.CodeUnsupported, "task plan DAG contract version is unsupported")
	}
	if tx == nil || planStepID != fence.planStepID || binding.agentSessionID == "" ||
		binding.authorizationVersion != fence.authorizationVersion || binding.callID == "" || len(binding.callID) > 256 ||
		len(binding.requestDigest) != 32 || fence.agentInstanceID == "" || fence.agentGeneration < 1 ||
		fence.leaseOwner == "" || fence.leaseVersion < 1 {
		return "", domain.InvalidArgument("task_plan_attempt", "task plan attempt identity is invalid")
	}
	if binding.agentSessionID == fence.agentSessionID &&
		(binding.kind == planStepExecutionOperation || binding.kind == planStepExecutionHub ||
			binding.kind == planStepExecutionMCP && !app.CloudDSHRequirementRebaseReadOnlyTool(binding.toolName)) {
		return "", domain.NewError(domain.CodeForbidden, "task plan operation requires an authorized delegated child")
	}
	if binding.agentSessionID != fence.agentSessionID {
		if err := requireTaskPlanChildActorInTx(ctx, tx, fence, planStepID, binding); err != nil {
			return "", err
		}
	}

	// A replay may not move an existing call to another node or revision, even
	// if the model supplies a new plan selector with the old call identity.
	var previousTaskRevision, previousPlanRevision int64
	var previousStep string
	var previousDigest []byte
	err := tx.QueryRow(ctx, `SELECT task_revision,plan_revision,plan_step_id,request_digest
FROM task_plan_step_execution_bindings WHERE task_id=$1 AND owner_id=$2 AND agent_session_id=$3 AND call_id=$4
ORDER BY created_at LIMIT 1 FOR SHARE`, fence.taskID, fence.ownerID, binding.agentSessionID, binding.callID).
		Scan(&previousTaskRevision, &previousPlanRevision, &previousStep, &previousDigest)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("read task plan call binding: %w", err)
	}
	if err == nil && (previousTaskRevision != fence.taskRevision || previousPlanRevision != fence.planRevision ||
		previousStep != planStepID || !bytes.Equal(previousDigest, binding.requestDigest)) {
		return "", domain.NewError(domain.CodeIdempotencyConflict, "task plan call identity was reused")
	}

	var id, state, sessionID, instanceID, leaseOwner string
	var generation, leaseVersion, authVersion int64
	err = tx.QueryRow(ctx, `SELECT attempt_id,state,agent_session_id,agent_instance_id,agent_generation,
lease_owner,lease_version,authorization_version FROM task_plan_node_attempts
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4 AND plan_step_id=$5
 AND state IN ('prepared','running','unknown') FOR UPDATE`, fence.ownerID, fence.taskID, fence.taskRevision,
		fence.planRevision, planStepID).Scan(&id, &state, &sessionID, &instanceID, &generation,
		&leaseOwner, &leaseVersion, &authVersion)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("read active task plan attempt: %w", err)
	}
	if err == nil {
		if state == "unknown" {
			// A reconciled attempt can continue only when every prior effect
			// has an unequivocal successful receipt. The same authenticated
			// child may still be running; a new lease is never proof of safety.
			oldBindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, planStepID, id)
			if err != nil {
				return "", err
			}
			if len(oldBindings) == 0 {
				return "", taskPlanStepBindingConflict(planStepReadinessUnknown)
			}
			for _, old := range oldBindings {
				reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, old)
				if err != nil {
					return "", err
				}
				// The executing child cannot be settled before it continues the
				// same Attempt. Its pending status is safe only for this already
				// authenticated child and the unchanged instance and lease; every
				// operation and every other binding must have a confirmed result.
				if old.kind == planStepExecutionChild && old.executionID == binding.agentSessionID &&
					binding.agentSessionID != fence.agentSessionID && reason == planStepReadinessPending &&
					sessionID == fence.agentSessionID && instanceID == fence.agentInstanceID && generation == fence.agentGeneration &&
					leaseOwner == fence.leaseOwner && leaseVersion == fence.leaseVersion && authVersion == fence.authorizationVersion {
					continue
				}
				if reason != "" {
					return "", taskPlanStepBindingConflict(planStepReadinessUnknown)
				}
				if binding.agentSessionID != fence.agentSessionID &&
					(old.kind == planStepExecutionOperation || old.kind == planStepExecutionHub || old.kind == planStepExecutionMCP) {
					confirmed, err := taskPlanReconciledChildOperationInTx(ctx, tx, fence, binding, old)
					if err != nil {
						return "", err
					}
					if !confirmed {
						return "", taskPlanStepBindingConflict(planStepReadinessUnknown)
					}
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET state='running',updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state='unknown'`, id); err != nil {
				return "", fmt.Errorf("resume reconciled task plan attempt: %w", err)
			}
			state = "running"
		}
		if sessionID != fence.agentSessionID || instanceID != fence.agentInstanceID || generation != fence.agentGeneration ||
			leaseOwner != fence.leaseOwner || leaseVersion != fence.leaseVersion || authVersion != fence.authorizationVersion {
			// Never infer safety from lease expiry. Existing source ledgers must
			// prove that the prior calls settled or the same operation was
			// explicitly adopted as still prepared under the new lease.
			if sessionID != fence.agentSessionID || authVersion != fence.authorizationVersion {
				return "", taskPlanStepBindingConflict(planStepReadinessAuthorization)
			}
			safe, err := canAdoptTaskPlanAttemptInTx(ctx, tx, fence, planStepID, binding)
			if err != nil {
				return "", err
			}
			if !safe {
				return "", taskPlanStepBindingConflict(planStepReadinessUnknown)
			}
			if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET agent_instance_id=$2,agent_generation=$3,
lease_owner=$4,lease_version=$5,updated_at=clock_timestamp() WHERE attempt_id=$1 AND state IN ('prepared','running')`,
				id, fence.agentInstanceID, fence.agentGeneration, fence.leaseOwner, fence.leaseVersion); err != nil {
				return "", fmt.Errorf("adopt reconciled task plan attempt: %w", err)
			}
		}
	} else {
		var prior int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(attempt_no),0) FROM task_plan_node_attempts
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4 AND plan_step_id=$5`,
			fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, planStepID).Scan(&prior); err != nil {
			return "", fmt.Errorf("read prior task plan attempts: %w", err)
		}
		if prior != 0 {
			// A subsequent attempt requires an explicit, evidenced safe-retry
			// decision. The automatic admission path cannot assert one.
			return "", taskPlanStepBindingConflict(planStepReadinessPending)
		}
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", fmt.Errorf("create task plan attempt identity: %w", err)
		}
		id = "pa_" + hex.EncodeToString(random[:])
		if _, err := tx.Exec(ctx, `INSERT INTO task_plan_node_attempts
(attempt_id,owner_id,task_id,task_revision,plan_revision,plan_step_id,attempt_no,state,agent_session_id,
 agent_instance_id,agent_generation,lease_owner,lease_version,authorization_version,claim_call_id,claim_request_digest)
VALUES ($1,$2,$3,$4,$5,$6,1,'prepared',$7,$8,$9,$10,$11,$12,$13,$14)`, id, fence.ownerID, fence.taskID,
			fence.taskRevision, fence.planRevision, planStepID, fence.agentSessionID, fence.agentInstanceID,
			fence.agentGeneration, fence.leaseOwner, fence.leaseVersion, fence.authorizationVersion,
			binding.callID, binding.requestDigest); err != nil {
			return "", fmt.Errorf("create task plan attempt: %w", err)
		}
	}
	if dispatched {
		if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET state='running',updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state='prepared'`, id); err != nil {
			return "", fmt.Errorf("mark task plan attempt dispatched: %w", err)
		}
	}
	return id, nil
}

// Only an exact, settled operation belonging to the same child may clear an
// unknown Attempt. The next call must be admitted at a later authenticated
// child checkpoint; operation and step evidence are checked separately by
// taskPlanStepExecutionSettlementReason before reaching this check.
func taskPlanReconciledChildOperationInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	incoming, old taskPlanStepExecutionBinding) (bool, error) {
	if old.agentSessionID != incoming.agentSessionID || old.agentSessionID == fence.agentSessionID || len(old.requestDigest) != 32 {
		return false, nil
	}
	var confirmed bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_tool_call_admissions old_call
JOIN task_agent_tool_call_usage old_usage ON old_usage.task_id=old_call.task_id AND old_usage.owner_id=old_call.owner_id
 AND old_usage.operation_key=old_call.operation_key
JOIN task_agent_tool_call_admissions next_call ON next_call.task_id=old_call.task_id AND next_call.owner_id=old_call.owner_id
JOIN task_agent_sessions child ON child.task_id=old_call.task_id AND child.owner_id=old_call.owner_id
 AND child.session_id=old_call.call_session_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
 AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=old_call.root_session_id
 AND checkpoint.through_seq=child.checkpoint_through_seq AND checkpoint.digest=child.checkpoint_digest
WHERE old_call.task_id=$1 AND old_call.owner_id=$2 AND old_call.operation_key=$3
 AND old_call.root_session_id=$4 AND old_call.call_session_id=$5 AND old_call.agent_instance_id=$6 AND old_call.agent_generation=$7
 AND old_usage.state='settled' AND old_usage.task_revision=$8 AND old_usage.agent_session_id=$5 AND old_usage.request_digest=$9
 AND next_call.operation_key=$10 AND next_call.root_session_id=$4 AND next_call.call_session_id=$5
 AND next_call.agent_instance_id=$6 AND next_call.agent_generation=$7 AND next_call.through_sequence=checkpoint.through_seq
 AND checkpoint.through_seq>old_call.through_sequence AND checkpoint.agent_instance_id=$6 AND checkpoint.agent_generation=$7
 AND checkpoint.auth_version=$11 AND checkpoint.lease_version=$12)`, fence.taskID, fence.ownerID, app.AgentOperationKey(old.callID),
		fence.agentSessionID, incoming.agentSessionID, fence.agentInstanceID, fence.agentGeneration, fence.taskRevision, old.requestDigest,
		app.AgentOperationKey(incoming.callID), fence.authorizationVersion, fence.leaseVersion).Scan(&confirmed)
	if err != nil {
		return false, fmt.Errorf("verify reconciled child operation receipt: %w", err)
	}
	return confirmed, nil
}

func canAdoptTaskPlanAttemptInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID string, incoming taskPlanStepExecutionBinding) (bool, error) {
	bindings, err := loadTaskPlanStepBindings(ctx, tx, fence, planStepID)
	if err != nil || len(bindings) == 0 {
		return false, err
	}
	for _, old := range bindings {
		reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, old)
		if err != nil {
			return false, err
		}
		if reason == "" {
			continue
		}
		if reason != planStepReadinessPending || old.kind != planStepExecutionOperation ||
			!sameTaskPlanStepExecutionBinding(old, incoming) {
			return false, nil
		}
		var status string
		var leaseVersion int64
		err = tx.QueryRow(ctx, `SELECT status,lease_version FROM task_operations
WHERE id=$1 AND task_id=$2 FOR SHARE`, old.executionID, fence.taskID).Scan(&status, &leaseVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read prepared operation for attempt recovery: %w", err)
		}
		if status != "prepared" || leaseVersion != fence.leaseVersion {
			return false, nil
		}
	}
	return true, nil
}

// taskPlanAttemptSafeToRetryInTx verifies that a previously failed Attempt has
// no in-flight or unknown bound executions before allowing a new attempt_no.
func taskPlanAttemptSafeToRetryInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID, priorAttemptID string) (bool, string, error) {
	bindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, planStepID, priorAttemptID)
	if err != nil {
		return false, "", err
	}
	for _, old := range bindings {
		reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, old)
		if err != nil {
			return false, "", err
		}
		if reason == planStepReadinessUnknown || reason == planStepReadinessPending {
			return false, reason, nil
		}
	}
	return true, "", nil
}

// taskPlanAttemptUnDispatchedInTx confirms no bound execution of a prepared
// Attempt has left the prepared state, so a replacement lease may safely adopt
// the original Attempt without duplicating side effects.
func taskPlanAttemptUnDispatchedInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID, attemptID string) (bool, error) {
	bindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, planStepID, attemptID)
	if err != nil {
		return false, err
	}
	if len(bindings) == 0 {
		return true, nil
	}
	for _, old := range bindings {
		if old.kind != planStepExecutionOperation {
			return false, nil
		}
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM task_operations WHERE id=$1 AND task_id=$2 FOR SHARE`,
			old.executionID, fence.taskID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read prepared operation status for attempt adoption: %w", err)
		}
		if status != string(task.OperationPrepared) {
			return false, nil
		}
	}
	return true, nil
}

// RecordLateTaskPlanAttemptReceipt backfills immutable reconciliation facts
// onto an original historical Attempt identified by (task_id, attempt_id,
// task_revision, plan_revision, agent_session_id, claim_call_id) without
// requiring the Task's current revision or latest plan revision to still match.
// It rejects conflicting receipt digests/identities and NEVER advances the
// Task's current revision or enqueues downstream wakeups.
func (s *Store) RecordLateTaskPlanAttemptReceipt(ctx context.Context,
	receipt app.TaskPlanLateAttemptReceipt) (app.TaskPlanLateAttemptReceiptResult, error) {
	if ctx == nil {
		return app.TaskPlanLateAttemptReceiptResult{}, domain.InvalidArgument("task_plan_late_receipt", "context is required")
	}
	if err := receipt.Validate(); err != nil {
		return app.TaskPlanLateAttemptReceiptResult{}, err
	}
	var result app.TaskPlanLateAttemptReceiptResult
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var currentRevision, desiredRevision int64
		var taskStatus string
		if err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision,status FROM tasks
WHERE id=$1 AND owner_id=$2 FOR SHARE`, receipt.TaskID, receipt.OwnerID).Scan(
			&currentRevision, &desiredRevision, &taskStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return missingTaskError()
			}
			return fmt.Errorf("read task for late attempt receipt: %w", err)
		}
		var latestPlanRevision int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX((payload #>> '{plan,revision}')::bigint),0)
FROM task_events WHERE task_id=$1 AND event_type='task.plan' AND payload #>> '{plan,task_revision}'=$2`,
			receipt.TaskID, fmt.Sprint(currentRevision)).Scan(&latestPlanRevision); err != nil {
			return fmt.Errorf("read latest plan revision for late receipt: %w", err)
		}
		stale := receipt.TaskRevision != currentRevision || desiredRevision != currentRevision ||
			latestPlanRevision != receipt.PlanRevision || taskStatus != string(task.StatusRunning)

		var storedStepID, storedState, storedVerificationState string
		var storedReceiptID *string
		var storedReceiptDigest []byte
		var storedVerificationRev pgtype.Int8
		err := tx.QueryRow(ctx, `SELECT plan_step_id,state,receipt_id,receipt_digest,verification_state,verification_workspace_revision
FROM task_plan_node_attempts
WHERE owner_id=$1 AND task_id=$2 AND attempt_id=$3 AND task_revision=$4 AND plan_revision=$5
 AND agent_session_id=$6 AND claim_call_id=$7 FOR UPDATE`,
			receipt.OwnerID, receipt.TaskID, receipt.AttemptID, receipt.TaskRevision, receipt.PlanRevision,
			receipt.AgentSessionID, receipt.ClaimCallID).Scan(&storedStepID, &storedState, &storedReceiptID,
			&storedReceiptDigest, &storedVerificationState, &storedVerificationRev)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "original task plan attempt not found")
		}
		if err != nil {
			return fmt.Errorf("lock original task plan attempt for late receipt: %w", err)
		}
		if receipt.PlanStepID != "" && receipt.PlanStepID != storedStepID {
			return domain.NewError(domain.CodeConflict, "late receipt plan step does not match original attempt")
		}
		targetVerificationState := receipt.VerificationState
		if receipt.OutcomeState == app.TaskPlanAttemptSucceeded && targetVerificationState == "" {
			targetVerificationState = "not_required"
		}
		if storedReceiptID != nil {
			sameVerification := true
			if receipt.OutcomeState == app.TaskPlanAttemptSucceeded {
				sameVerification = storedVerificationState == targetVerificationState &&
					((receipt.VerificationWorkspaceRevision == nil && !storedVerificationRev.Valid) ||
						(receipt.VerificationWorkspaceRevision != nil && storedVerificationRev.Valid &&
							*receipt.VerificationWorkspaceRevision == storedVerificationRev.Int64))
			}
			if *storedReceiptID == receipt.ReceiptID && bytes.Equal(storedReceiptDigest, receipt.ReceiptDigest) &&
				storedState == string(receipt.OutcomeState) && sameVerification {
				result = app.TaskPlanLateAttemptReceiptResult{
					AttemptID: receipt.AttemptID, State: app.TaskPlanAttemptState(storedState),
					Stale: stale, Replayed: true, WakeupQueued: false,
				}
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "late attempt receipt conflicts with recorded receipt")
		}
		var otherAttemptID string
		err = tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_node_attempts
WHERE task_id=$1 AND agent_session_id=$2 AND receipt_id=$3 FOR SHARE`,
			receipt.TaskID, receipt.AgentSessionID, receipt.ReceiptID).Scan(&otherAttemptID)
		if err == nil && otherAttemptID != receipt.AttemptID {
			return domain.NewError(domain.CodeIdempotencyConflict, "late attempt receipt ID was reused by another attempt")
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check duplicate late attempt receipt ID: %w", err)
		}
		switch receipt.OutcomeState {
		case app.TaskPlanAttemptSucceeded:
			var verificationRev pgtype.Int8
			if receipt.VerificationWorkspaceRevision != nil {
				verificationRev = pgtype.Int8{Int64: *receipt.VerificationWorkspaceRevision, Valid: true}
			}
			tag, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts
SET state='succeeded',receipt_id=$2,receipt_digest=$3,verification_state=$4,verification_workspace_revision=$5,
    settled_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE attempt_id=$1 AND receipt_id IS NULL AND state IN ('prepared','running','unknown')`,
				receipt.AttemptID, receipt.ReceiptID, receipt.ReceiptDigest, targetVerificationState, verificationRev)
			if err != nil {
				return fmt.Errorf("backfill late succeeded attempt receipt: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "original attempt changed concurrently during late receipt backfill")
			}
		case app.TaskPlanAttemptFailed, app.TaskPlanAttemptCancelled:
			tag, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts
SET state=$2,receipt_id=$3,receipt_digest=$4,settled_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE attempt_id=$1 AND receipt_id IS NULL AND state IN ('prepared','running','unknown')`,
				receipt.AttemptID, string(receipt.OutcomeState), receipt.ReceiptID, receipt.ReceiptDigest)
			if err != nil {
				return fmt.Errorf("backfill late terminal attempt receipt: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "original attempt changed concurrently during late receipt backfill")
			}
		case app.TaskPlanAttemptUnknown:
			tag, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts
SET state='unknown',receipt_id=$2,receipt_digest=$3,updated_at=clock_timestamp()
WHERE attempt_id=$1 AND receipt_id IS NULL AND state IN ('prepared','running','unknown')`,
				receipt.AttemptID, receipt.ReceiptID, receipt.ReceiptDigest)
			if err != nil {
				return fmt.Errorf("backfill late unknown attempt receipt: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "original attempt changed concurrently during late receipt backfill")
			}
		default:
			return domain.InvalidArgument("task_plan_late_receipt", "late receipt outcome state is invalid")
		}
		// Never modify tasks.current_revision, ready_step_ids, or insert into
		// task_plan_node_attempt_wakeups for late reconciliation backfills.
		result = app.TaskPlanLateAttemptReceiptResult{
			AttemptID: receipt.AttemptID, State: receipt.OutcomeState,
			Stale: stale, Replayed: false, WakeupQueued: false,
		}
		return nil
	})
	return result, err
}

func (s *Store) RecordLateReceipt(ctx context.Context,
	receipt app.TaskPlanLateAttemptReceipt) (app.TaskPlanLateAttemptReceiptResult, error) {
	return s.RecordLateTaskPlanAttemptReceipt(ctx, receipt)
}
