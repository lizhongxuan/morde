package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// RespondToPendingRequest consumes one exact active approval and queues its
// task in the same transaction. Idempotent retries return success without
// applying the decision twice.
func (s *Store) RespondToPendingRequest(ctx context.Context, record app.IdempotencyRecord, taskID, pendingID string, version int64, decision task.PendingDecision) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidPendingRequestID(pendingID) || version < 1 ||
		(decision != task.PendingDecisionApprove && decision != task.PendingDecisionReject) {
		return domain.InvalidArgument("pending_request", "pending request response fields are invalid")
	}
	if err := validateIdempotency(record); err != nil {
		return err
	}
	if record.Operation != "task.pending.respond" || record.ResourceID != taskID || record.RelatedID != pendingID {
		return domain.InvalidArgument("idempotency", "pending request idempotency identity is invalid")
	}
	requestExpired := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, replayed, err := findIdempotency(ctx, tx, record); err != nil {
			return err
		} else if replayed {
			return nil
		}
		projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, taskID, false)
		if err != nil {
			return err
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, record.OwnerID, nil)
		if err != nil {
			return err
		}
		var status, waitingReason, workspaceID, initiatorID, leaseOwner, agentSessionID string
		var leaseVersion, taskEpoch, currentRevision, desiredRevision, agentGeneration int64
		var leaseExpiresAt pgtype.Timestamptz
		var leaseValid bool
		taskOwnerID, err := taskOwnerIDForActor(ctx, tx, taskID, record.OwnerID, true, true)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT status,waiting_reason,lease_version,execution_epoch,COALESCE(workspace_id,''),initiator_id,
lease_owner,lease_expires_at,COALESCE(lease_expires_at>clock_timestamp(),false),current_revision,desired_revision,agent_session_id,agent_generation
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, taskOwnerID).
			Scan(&status, &waitingReason, &leaseVersion, &taskEpoch, &workspaceID, &initiatorID, &leaseOwner, &leaseExpiresAt,
				&leaseValid, &currentRevision, &desiredRevision, &agentSessionID, &agentGeneration); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock task for pending response: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, projectFence); err != nil {
			return err
		}
		if workspaceID != "" && projectFence.projectID == "" {
			if err := lockTaskWorkspaceForExecution(ctx, tx, workspaceID, initiatorID); err != nil {
				return err
			}
		}
		if taskEpoch != gate.epoch {
			return ownerExecutionDisabledError(gate)
		}
		if _, replayed, err := findIdempotency(ctx, tx, record); err != nil {
			return err
		} else if replayed {
			return nil
		}
		var storedVersion int64
		var requestStatus, mediaPreviewOperationID, waitScope, blockedStepID, callID, toolName, operationKey, operationID, stepToolName string
		var requestRevision pgtype.Int8
		var requestHash, stepDigest []byte
		var expired bool
		if err := tx.QueryRow(ctx, `SELECT version,status,COALESCE(media_preview_operation_id,''),
(expires_at IS NOT NULL AND expires_at <= clock_timestamp()),wait_scope,COALESCE(blocked_step_id,''),task_revision,
call_id,tool_name,operation_key,operation_id,request_hash,blocked_step_tool_name,blocked_step_request_digest
FROM task_pending_requests WHERE id=$1 AND task_id=$2 FOR UPDATE`, pendingID, taskID).
			Scan(&storedVersion, &requestStatus, &mediaPreviewOperationID, &expired, &waitScope, &blockedStepID, &requestRevision,
				&callID, &toolName, &operationKey, &operationID, &requestHash, &stepToolName, &stepDigest); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "pending request is no longer active")
		} else if err != nil {
			return fmt.Errorf("lock pending request: %w", err)
		}
		if storedVersion != version || requestStatus != string(task.PendingRequestPending) {
			return domain.NewError(domain.CodeConflict, "pending request version is stale or already resolved")
		}
		if waitScope != task.WaitScopeWholeTask && waitScope != task.WaitScopeStep {
			return domain.NewError(domain.CodeInvalidState, "pending request wait scope is invalid")
		}
		queueAfterResponse := status == string(task.StatusWaitingUser) && waitingReason == "approval_required" && leaseOwner == "" && !leaseExpiresAt.Valid
		runningStepGate := waitScope == task.WaitScopeStep && status == string(task.StatusRunning) &&
			currentRevision == desiredRevision && requestRevision.Valid && requestRevision.Int64 == currentRevision &&
			leaseOwner != "" && leaseExpiresAt.Valid
		if (!queueAfterResponse && !runningStepGate) || (waitScope == task.WaitScopeWholeTask && !queueAfterResponse) ||
			(runningStepGate && !leaseValid && !expired) {
			return domain.NewError(domain.CodeConflict, "task is no longer waiting for this response")
		}
		if queueAfterResponse && leaseVersion == int64(^uint64(0)>>1) {
			return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
		}
		if waitScope == task.WaitScopeStep {
			if currentRevision != desiredRevision || !requestRevision.Valid || requestRevision.Int64 != currentRevision ||
				agentSessionID == "" || agentGeneration < 1 || len(requestHash) != 32 || operationKey != app.AgentOperationKey(callID) {
				return domain.NewError(domain.CodeConflict, "step-scoped approval identity is stale")
			}
			if runningStepGate && !leaseValid && !expired {
				return domain.NewError(domain.CodeConflict, "task lease expired before the approval response")
			}
			if err := verifyStepTaskGateBindingTx(ctx, tx, taskID, blockedStepID, callID, stepToolName, stepDigest,
				agentSessionID, currentRevision); err != nil {
				return err
			}
			foundOperationID, err := findStepTaskGateOperationIDTx(ctx, tx, taskID, operationKey, callID, toolName,
				requestHash, currentRevision, operationID)
			if err != nil {
				return err
			}
			if operationID == "" && foundOperationID != "" {
				return domain.NewError(domain.CodeConflict, "step-scoped approval operation was prepared before the decision")
			}
		}
		if expired {
			if err := expirePendingRequestTx(ctx, tx, taskID, pendingID, version, leaseVersion); err != nil {
				return err
			}
			requestExpired = true
			return nil
		}
		requestStatus = string(task.PendingRequestApproved)
		if decision == task.PendingDecisionReject {
			requestStatus = string(task.PendingRequestRejected)
		}
		var decisionRows int64
		if waitScope == task.WaitScopeStep {
			updated, err := tx.Exec(ctx, `UPDATE task_pending_requests
SET status=$4,decision=$5,responded_at=clock_timestamp(),responded_by_user_id=$6
WHERE id=$1 AND task_id=$2 AND version=$3 AND wait_scope='step' AND status='pending'
  AND task_revision=$7 AND blocked_step_id=$8 AND call_id=$9 AND tool_name=$10 AND operation_key=$11
  AND operation_id=$12 AND request_hash=$13 AND (expires_at IS NULL OR expires_at>clock_timestamp())`,
				pendingID, taskID, version, requestStatus, string(decision), record.OwnerID, requestRevision.Int64,
				blockedStepID, callID, toolName, operationKey, operationID, requestHash)
			if err != nil {
				return fmt.Errorf("persist step-scoped pending request decision: %w", err)
			}
			decisionRows = updated.RowsAffected()
		} else {
			updated, err := tx.Exec(ctx, `UPDATE task_pending_requests SET status=$4,decision=$5,responded_at=clock_timestamp(),responded_by_user_id=$6
WHERE id=$1 AND task_id=$2 AND version=$3 AND wait_scope='whole' AND status='pending'
  AND (expires_at IS NULL OR expires_at>clock_timestamp())`,
				pendingID, taskID, version, requestStatus, string(decision), record.OwnerID)
			if err != nil {
				return fmt.Errorf("persist pending request decision: %w", err)
			}
			decisionRows = updated.RowsAffected()
		}
		if decisionRows != 1 {
			if err := expirePendingRequestTx(ctx, tx, taskID, pendingID, version, leaseVersion); err != nil {
				return err
			}
			requestExpired = true
			return nil
		}
		stored, replayed, err := reserveIdempotency(ctx, tx, record, taskID, pendingID)
		if err != nil {
			return err
		}
		if replayed {
			return domain.NewError(domain.CodeConflict, "pending request was already answered")
		}
		if mediaPreviewOperationID != "" {
			if !domain.ValidOperationID(mediaPreviewOperationID) {
				return domain.NewError(domain.CodeInternal, "pending media preview identity is invalid")
			}
			nextState := "discarded"
			if decision == task.PendingDecisionApprove {
				nextState = "saving"
			}
			updated, err := tx.Exec(ctx, `UPDATE task_media_staged_objects
SET state=$3, updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_id=$2 AND state='preview' AND cleanup_state='pending'
  AND ($3='discarded' OR expires_at > clock_timestamp())`, taskID, mediaPreviewOperationID, nextState)
			if err != nil {
				return fmt.Errorf("transition pending media preview: %w", err)
			}
			if decision == task.PendingDecisionApprove && updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "task media preview is expired or no longer available")
			}
		}
		nextStatus := string(task.StatusQueued)
		nextLeaseVersion := leaseVersion + 1
		if runningStepGate {
			nextStatus = string(task.StatusRunning)
			nextLeaseVersion = leaseVersion
		}
		payload, err := json.Marshal(map[string]any{
			"pending_id": pendingID, "pending_version": version, "decision": string(decision),
			"idempotency_replayed": false, "status": nextStatus, "lease_version": nextLeaseVersion,
		})
		if err != nil {
			return fmt.Errorf("encode pending response event: %w", err)
		}
		var sequence int64
		if runningStepGate {
			err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='running' AND current_revision=$3 AND desired_revision=$3
  AND lease_owner=$4 AND lease_version=$5 AND lease_expires_at>clock_timestamp()
RETURNING event_seq`, taskID, taskOwnerID, currentRevision, leaseOwner, leaseVersion).Scan(&sequence)
		} else {
			err = tx.QueryRow(ctx, `UPDATE tasks SET status='queued',lease_version=lease_version+1,waiting_reason='',event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='waiting_user' AND waiting_reason='approval_required' AND lease_owner='' AND lease_expires_at IS NULL
RETURNING event_seq`, taskID, taskOwnerID).Scan(&sequence)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "task state changed while applying the response")
		}
		if err != nil {
			return fmt.Errorf("queue task after pending response: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.response", Payload: payload}); err != nil {
			return err
		}
		_ = stored
		return nil
	})
	if err != nil {
		return err
	}
	if requestExpired {
		return domain.NewError(domain.CodeConflict, "pending request has expired")
	}
	return nil
}

// ParkTaskForPendingGate releases the current Task lease only while the exact
// step gate remains pending under the caller's current Task and Agent fence.
func (s *Store) ParkTaskForPendingGate(ctx context.Context, current task.Task, requestID string, requestVersion int64) error {
	if !domain.ValidTaskID(current.ID) || !domain.ValidUserID(current.OwnerID) || !domain.ValidUserID(current.InitiatorID) ||
		!domain.ValidPendingRequestID(requestID) || requestVersion < 1 || current.Status != task.StatusRunning ||
		current.ExecutionLocation != "server" || current.CurrentRevision == nil || *current.CurrentRevision < 0 ||
		current.AgentInstanceID == "" || current.AgentGeneration < 1 || current.AgentSessionID == "" ||
		current.AgentEngineVersion == "" || current.AgentProfileVersion == "" || current.Authorization.Version < 1 ||
		current.Lease.Owner == "" || current.Lease.Version < 1 {
		return domain.InvalidArgument("task_gate", "task gate parking fence is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, current.ID, false)
		if err != nil {
			return err
		}
		taskOwnerID, err := taskOwnerIDForActor(ctx, tx, current.ID, current.InitiatorID, true, true)
		if err != nil {
			return err
		}
		if taskOwnerID != current.OwnerID {
			return taskGateParkConflict("task_fence_changed", "task owner changed before the gate could be parked")
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, current.InitiatorID, nil)
		if err != nil {
			return err
		}
		var status, waitingReason, leaseOwner, agentInstanceID, agentSessionID, engineVersion, profileVersion, executionLocation string
		var workspaceID string
		var leaseVersion, executionEpoch, authVersion, currentRevision, desiredRevision, agentGeneration int64
		var leaseExpiresAt pgtype.Timestamptz
		var leaseValid bool
		if err := tx.QueryRow(ctx, `SELECT status,waiting_reason,lease_owner,lease_expires_at,COALESCE(lease_expires_at>clock_timestamp(),false),
lease_version,execution_epoch,auth_version,agent_instance_id,agent_generation,agent_session_id,agent_engine_version,agent_profile_version,
execution_location,COALESCE(workspace_id,''),current_revision,desired_revision
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, current.ID, current.OwnerID).
			Scan(&status, &waitingReason, &leaseOwner, &leaseExpiresAt, &leaseValid, &leaseVersion, &executionEpoch, &authVersion,
				&agentInstanceID, &agentGeneration, &agentSessionID, &engineVersion, &profileVersion, &executionLocation,
				&workspaceID, &currentRevision, &desiredRevision); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock Task before parking pending gate: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, current.ID, projectFence); err != nil {
			return err
		}
		if status != string(task.StatusRunning) || leaseOwner != current.Lease.Owner || leaseVersion != current.Lease.Version || !leaseValid ||
			executionEpoch != gate.epoch || authVersion != current.Authorization.Version || agentInstanceID != current.AgentInstanceID ||
			agentGeneration != current.AgentGeneration || agentSessionID != current.AgentSessionID || engineVersion != current.AgentEngineVersion ||
			profileVersion != current.AgentProfileVersion || executionLocation != "server" || currentRevision != *current.CurrentRevision ||
			currentRevision != desiredRevision {
			return taskGateParkConflict("task_fence_changed", "task or lease fence changed before the gate could be parked")
		}
		if workspaceID != "" && current.ProjectID == "" {
			if err := lockTaskWorkspaceForExecution(ctx, tx, workspaceID, current.InitiatorID); err != nil {
				return err
			}
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: current.ID, OwnerID: current.OwnerID})
		if err != nil {
			return fmt.Errorf("read Task authorization before parking gate: %w", err)
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
		if err != nil {
			return err
		}
		if !authorized {
			return taskGateParkConflict("task_fence_changed", "task authorization changed before the gate could be parked")
		}
		var activeInstanceID string
		if err := tx.QueryRow(ctx, `SELECT agent_instance_id FROM task_agent_instances
WHERE task_id=$1 AND owner_id=$2 AND agent_instance_id=$3 AND agent_generation=$4 AND agent_session_id=$5
  AND engine_version=$6 AND profile_version=$7 AND lease_owner=$8 AND lease_version=$9 AND auth_version=$10
  AND state='active' AND lease_expires_at>clock_timestamp() FOR UPDATE`, current.ID, current.OwnerID, current.AgentInstanceID,
			current.AgentGeneration, current.AgentSessionID, current.AgentEngineVersion, current.AgentProfileVersion,
			current.Lease.Owner, current.Lease.Version, current.Authorization.Version).Scan(&activeInstanceID); errors.Is(err, pgx.ErrNoRows) {
			return taskGateParkConflict("task_fence_changed", "agent lease changed before the gate could be parked")
		} else if err != nil {
			return fmt.Errorf("lock active Agent lease before parking gate: %w", err)
		}
		var parentSessionID string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,'') FROM task_agent_sessions
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`, current.ID, current.OwnerID, current.AgentSessionID).
			Scan(&parentSessionID); errors.Is(err, pgx.ErrNoRows) {
			return taskGateParkConflict("task_fence_changed", "root Agent session changed before the gate could be parked")
		} else if err != nil {
			return fmt.Errorf("lock root Agent session before parking gate: %w", err)
		}
		if parentSessionID != "" {
			return taskGateParkConflict("task_fence_changed", "only the root Agent session can park a Task gate")
		}

		var kind, gateWaitScope, gateStatus, blockedStepID, callID, toolName, operationKey, operationID, stepToolName string
		var requestHash, stepDigest []byte
		var gateRevision pgtype.Int8
		var requestExpired bool
		var approvalExists, clarificationExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_pending_requests WHERE task_id=$1 AND id=$2 AND version=$3),
EXISTS(SELECT 1 FROM task_clarification_requests WHERE task_id=$1 AND id=$2 AND version=$3)`,
			current.ID, requestID, requestVersion).Scan(&approvalExists, &clarificationExists); err != nil {
			return fmt.Errorf("find pending Task gate to park: %w", err)
		}
		if approvalExists == clarificationExists {
			return taskGateParkConflict("gate_not_pending", "requested Task gate is missing or ambiguous")
		}
		if approvalExists {
			kind = "approval"
			err = tx.QueryRow(ctx, `SELECT wait_scope,status,task_revision,COALESCE(blocked_step_id,''),call_id,tool_name,
request_hash,operation_key,operation_id,(expires_at IS NOT NULL AND expires_at<=clock_timestamp()),blocked_step_tool_name,blocked_step_request_digest
FROM task_pending_requests WHERE task_id=$1 AND id=$2 AND version=$3 FOR UPDATE`,
				current.ID, requestID, requestVersion).Scan(&gateWaitScope, &gateStatus, &gateRevision, &blockedStepID, &callID,
				&toolName, &requestHash, &operationKey, &operationID, &requestExpired, &stepToolName, &stepDigest)
		} else {
			kind = "clarification"
			err = tx.QueryRow(ctx, `SELECT wait_scope,status,task_revision,COALESCE(blocked_step_id,''),call_id,tool_name,
request_hash,operation_key,operation_id,false,tool_name,request_hash
FROM task_clarification_requests WHERE task_id=$1 AND id=$2 AND version=$3 FOR UPDATE`,
				current.ID, requestID, requestVersion).Scan(&gateWaitScope, &gateStatus, &gateRevision, &blockedStepID, &callID,
				&toolName, &requestHash, &operationKey, &operationID, &requestExpired, &stepToolName, &stepDigest)
		}
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return taskGateParkConflict("gate_not_pending", "requested Task gate changed before it could be parked")
			}
			return fmt.Errorf("lock pending Task gate before parking: %w", err)
		}
		if approvalExists && gateWaitScope == task.WaitScopeStep && gateStatus == string(task.PendingRequestApproved) {
			var replacementID string
			var replacementVersion int64
			err = tx.QueryRow(ctx, `SELECT id,version,wait_scope,status,task_revision,COALESCE(blocked_step_id,''),call_id,tool_name,
request_hash,operation_key,operation_id,(expires_at IS NOT NULL AND expires_at<=clock_timestamp()),blocked_step_tool_name,blocked_step_request_digest
FROM task_pending_requests
WHERE task_id=$1 AND task_revision=$2 AND wait_scope='step' AND blocked_step_id=$3 AND call_id=$4
  AND blocked_step_tool_name=$5 AND blocked_step_request_digest=$6 AND operation_key=$7 AND operation_id=$8 AND version>$9
ORDER BY version DESC LIMIT 1 FOR UPDATE`, current.ID, currentRevision, blockedStepID, callID, stepToolName, stepDigest,
				operationKey, operationID, requestVersion).Scan(&replacementID, &replacementVersion, &gateWaitScope, &gateStatus,
				&gateRevision, &blockedStepID, &callID, &toolName, &requestHash, &operationKey, &operationID,
				&requestExpired, &stepToolName, &stepDigest)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("lock renewed Task approval before parking: %w", err)
			}
			if err == nil {
				requestID, requestVersion = replacementID, replacementVersion
			}
		}
		if gateWaitScope != task.WaitScopeStep || gateStatus != "pending" || requestExpired || !gateRevision.Valid ||
			gateRevision.Int64 != currentRevision || blockedStepID == "" || callID == "" || toolName == "" || len(requestHash) != 32 ||
			operationKey != app.AgentOperationKey(callID) {
			return taskGateParkConflict("gate_not_pending", "requested Task gate is no longer pending for this revision")
		}
		if err := verifyStepTaskGateBindingTx(ctx, tx, current.ID, blockedStepID, callID, stepToolName,
			stepDigest, current.AgentSessionID, currentRevision); err != nil {
			return taskGateParkConflict("gate_not_pending", "requested Task gate no longer matches its blocked step")
		}
		preparedOperationID, err := findStepTaskGateOperationIDTx(ctx, tx, current.ID, operationKey, callID, toolName,
			requestHash, currentRevision, operationID)
		if err != nil || (operationID == "" && preparedOperationID != "") {
			return taskGateParkConflict("gate_not_pending", "requested Task gate operation changed before parking")
		}
		waitingReason = "approval_required"
		if kind == "clarification" {
			waitingReason = "clarification_required"
		}
		payload, err := json.Marshal(map[string]any{
			"status": string(task.StatusWaitingUser), "reason": waitingReason, "request_id": requestID,
			"request_version": requestVersion, "blocked_step_id": blockedStepID, "lease_version": leaseVersion,
		})
		if err != nil {
			return fmt.Errorf("encode Task gate parked event: %w", err)
		}
		if err := closeTaskActiveTimeIntervalInTx(ctx, tx, current.ID, nil); err != nil {
			return err
		}
		var sequence int64
		err = tx.QueryRow(ctx, `UPDATE tasks SET status='waiting_user',current_step=$4,waiting_reason=$5,
`+taskSettleActiveTimeAndClearAssignment+`,lease_owner='',lease_expires_at=NULL,
event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='running' AND current_revision=$3 AND desired_revision=$3
  AND lease_owner=$6 AND lease_version=$7 AND lease_expires_at>clock_timestamp()
RETURNING event_seq`, current.ID, current.OwnerID, currentRevision, blockedStepID, waitingReason,
			current.Lease.Owner, current.Lease.Version).Scan(&sequence)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskGateParkConflict("task_fence_changed", "task or lease fence changed before the gate could be parked")
		}
		if err != nil {
			return fmt.Errorf("park Task for pending gate: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: current.ID, Sequence: sequence, Type: "task.waiting_user", Payload: payload}); err != nil {
			return err
		}
		if err := enqueueTaskWaitingUnknownDeliveryInTx(ctx, tx, current.ID, sequence, "task.waiting_user"); err != nil {
			return err
		}
		return interruptAssistantMessageSnapshot(ctx, tx, current.ID, "", true)
	})
}

func taskGateParkConflict(reason, message string) error {
	err := domain.NewError(domain.CodeConflict, message)
	err.Details["reason"] = reason
	return err
}

func validateStepGateResponseBindingTx(ctx context.Context, tx pgx.Tx, taskID, agentSessionID, blockedStepID, callID, toolName,
	operationKey, operationID string, requestHash []byte, taskRevision int64) error {
	if agentSessionID == "" || !domain.ValidStepID(blockedStepID) || callID == "" || toolName == "" || len(requestHash) != 32 ||
		operationKey != app.AgentOperationKey(callID) {
		return domain.NewError(domain.CodeConflict, "step-scoped gate identity is stale")
	}
	if err := verifyStepTaskGateBindingTx(ctx, tx, taskID, blockedStepID, callID, toolName, requestHash, agentSessionID, taskRevision); err != nil {
		return err
	}
	foundOperationID, err := findStepTaskGateOperationIDTx(ctx, tx, taskID, operationKey, callID, toolName,
		requestHash, taskRevision, operationID)
	if err != nil {
		return err
	}
	if operationID == "" && foundOperationID != "" {
		return domain.NewError(domain.CodeConflict, "step-scoped gate operation was prepared before the decision")
	}
	return nil
}

var _ app.TaskPendingGateParkingStore = (*Store)(nil)

// ExpirePendingRequest rejects an expired approval, records the Task event, and
// requeues only the Task waiting on that exact request version. The database
// clock is authoritative; a stale read or concurrent response is a no-op.
func (s *Store) ExpirePendingRequest(ctx context.Context, actorID, taskID, pendingID string, version int64) (bool, error) {
	if !domain.ValidUserID(actorID) || !domain.ValidTaskID(taskID) || !domain.ValidPendingRequestID(pendingID) || version < 1 {
		return false, domain.InvalidArgument("pending_request", "pending request expiry identity is invalid")
	}
	expired := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := taskOwnerIDForActor(ctx, tx, taskID, actorID, false, false); err != nil {
			return err
		}
		projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, taskID, false)
		if err != nil {
			return err
		}
		taskOwnerID, err := taskOwnerIDForActor(ctx, tx, taskID, actorID, false, true)
		if err != nil {
			return err
		}
		var taskStatus, waitingReason, workspaceID, initiatorID, leaseOwner string
		var leaseVersion, currentRevision, desiredRevision int64
		var leaseExpiresAt pgtype.Timestamptz
		if err := tx.QueryRow(ctx, `SELECT status,waiting_reason,lease_version,COALESCE(workspace_id,''),initiator_id,
lease_owner,lease_expires_at,current_revision,desired_revision FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, taskOwnerID).
			Scan(&taskStatus, &waitingReason, &leaseVersion, &workspaceID, &initiatorID, &leaseOwner, &leaseExpiresAt,
				&currentRevision, &desiredRevision); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock Task for pending approval expiry: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, projectFence); err != nil {
			return err
		}
		if workspaceID != "" && projectFence.projectID == "" {
			if err := lockTaskWorkspaceForExecution(ctx, tx, workspaceID, initiatorID); err != nil {
				return err
			}
		}
		var storedVersion int64
		var requestStatus, waitScope string
		var requestRevision pgtype.Int8
		var due bool
		if err := tx.QueryRow(ctx, `SELECT version,status,wait_scope,task_revision,
expires_at IS NOT NULL AND expires_at<=clock_timestamp()
FROM task_pending_requests WHERE id=$1 AND task_id=$2 FOR UPDATE`, pendingID, taskID).
			Scan(&storedVersion, &requestStatus, &waitScope, &requestRevision, &due); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("lock pending approval for expiry: %w", err)
		}
		if storedVersion != version || requestStatus != string(task.PendingRequestPending) || !due {
			return nil
		}
		parked := taskStatus == string(task.StatusWaitingUser) && waitingReason == "approval_required" && leaseOwner == "" && !leaseExpiresAt.Valid
		runningStep := waitScope == task.WaitScopeStep && taskStatus == string(task.StatusRunning) && requestRevision.Valid &&
			requestRevision.Int64 == currentRevision && currentRevision == desiredRevision
		if !parked && !runningStep {
			return nil
		}
		if parked && leaseVersion == int64(^uint64(0)>>1) {
			return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
		}
		if err := expirePendingRequestTx(ctx, tx, taskID, pendingID, version, leaseVersion); err != nil {
			return err
		}
		expired = true
		return nil
	})
	return expired, err
}

// ExpireNextPendingRequest advances one due approval without a client request.
// Lock project access before the Task and its request. Skip inaccessible or
// concurrently claimed candidates so one stale project cannot block others.
func (s *Store) ExpireNextPendingRequest(ctx context.Context) (bool, error) {
	expired := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var after pgtype.Timestamptz
		var afterTaskID, afterPendingID string
		for {
			var taskID, pendingID string
			var version int64
			var expiresAt pgtype.Timestamptz
			err := tx.QueryRow(ctx, `SELECT t.id,p.id,p.version,p.expires_at
FROM task_pending_requests p JOIN tasks t ON t.id=p.task_id
WHERE p.status='pending' AND p.expires_at IS NOT NULL AND p.expires_at<=clock_timestamp()
 AND ($1::timestamptz IS NULL OR (p.expires_at,p.task_id,p.id)>($1::timestamptz,$2::text,$3::text))
 AND ((p.wait_scope='whole' AND t.status='waiting_user' AND t.waiting_reason='approval_required'
       AND t.lease_owner='' AND t.lease_expires_at IS NULL AND t.lease_version<9223372036854775807)
   OR (p.wait_scope='step' AND (
       (t.status='running' AND t.current_revision=p.task_revision AND t.desired_revision=p.task_revision)
       OR (t.status='waiting_user' AND t.waiting_reason='approval_required' AND t.lease_owner='' AND t.lease_expires_at IS NULL
           AND t.lease_version<9223372036854775807))))
 AND (t.project_id IS NOT NULL OR t.workspace_id IS NULL OR EXISTS (
   SELECT 1 FROM workspaces w WHERE w.id=t.workspace_id AND w.owner_id=t.initiator_id
    AND NOT EXISTS (SELECT 1 FROM workspace_ownership_transfers transfer WHERE transfer.workspace_id=w.id
      AND transfer.state IN ('pending','accepting','unknown'))
    AND NOT EXISTS (SELECT 1 FROM workspace_copy_reservations copy
      WHERE (copy.source_workspace_id=w.id OR copy.target_workspace_id=w.id)
        AND (copy.state IN ('reserved','copying','unknown') OR copy.host_copy_pending))
 ))
ORDER BY p.expires_at,p.task_id,p.id LIMIT 1`, after, afterTaskID, afterPendingID).
				Scan(&taskID, &pendingID, &version, &expiresAt)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("select expired pending approval: %w", err)
			}
			after, afterTaskID, afterPendingID = expiresAt, taskID, pendingID
			projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, taskID, false)
			if err != nil {
				switch domain.CodeOf(err) {
				case domain.CodeForbidden, domain.CodeNotFound, domain.CodeConflict, domain.CodeWorkspaceBusy, domain.CodeWorkspaceUnavailable:
					continue
				default:
					return err
				}
			}
			var leaseVersion int64
			var workspaceID, initiatorID string
			err = tx.QueryRow(ctx, `SELECT t.lease_version,COALESCE(t.workspace_id,''),t.initiator_id
FROM tasks t JOIN task_pending_requests p ON p.task_id=t.id
WHERE t.id=$1 AND p.id=$2 AND p.version=$3 AND p.status='pending'
 AND p.expires_at IS NOT NULL AND p.expires_at<=clock_timestamp()
 AND ((p.wait_scope='whole' AND t.status='waiting_user' AND t.waiting_reason='approval_required'
       AND t.lease_owner='' AND t.lease_expires_at IS NULL AND t.lease_version<9223372036854775807)
   OR (p.wait_scope='step' AND (
       (t.status='running' AND t.current_revision=p.task_revision AND t.desired_revision=p.task_revision)
       OR (t.status='waiting_user' AND t.waiting_reason='approval_required' AND t.lease_owner='' AND t.lease_expires_at IS NULL
           AND t.lease_version<9223372036854775807))))
FOR UPDATE OF t SKIP LOCKED`, taskID, pendingID, version).Scan(&leaseVersion, &workspaceID, &initiatorID)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("lock expired approval Task: %w", err)
			}
			if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, projectFence); err != nil {
				return err
			}
			if workspaceID != "" && projectFence.projectID == "" {
				if err := lockTaskWorkspaceForExecution(ctx, tx, workspaceID, initiatorID); err != nil {
					return err
				}
			}
			var due bool
			err = tx.QueryRow(ctx, `SELECT status='pending' AND expires_at IS NOT NULL AND expires_at<=clock_timestamp()
FROM task_pending_requests WHERE id=$1 AND task_id=$2 AND version=$3 FOR UPDATE`, pendingID, taskID, version).Scan(&due)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !due {
				continue
			}
			if err != nil {
				return fmt.Errorf("lock expired pending approval: %w", err)
			}
			if err := expirePendingRequestTx(ctx, tx, taskID, pendingID, version, leaseVersion); err != nil {
				return err
			}
			expired = true
			return nil
		}
	})
	return expired, err
}

func expirePendingRequestTx(ctx context.Context, tx pgx.Tx, taskID, pendingID string, version, leaseVersion int64) error {
	var waitScope string
	var requestRevision pgtype.Int8
	if err := tx.QueryRow(ctx, `SELECT wait_scope,task_revision FROM task_pending_requests WHERE id=$1 AND task_id=$2 AND version=$3 FOR UPDATE`,
		pendingID, taskID, version).Scan(&waitScope, &requestRevision); errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "pending request changed while expiring")
	} else if err != nil {
		return fmt.Errorf("read pending approval scope before expiry: %w", err)
	}
	var taskStatus, waitingReason, leaseOwner string
	var currentRevision, desiredRevision, currentLeaseVersion int64
	var leaseExpiresAt pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `SELECT status,waiting_reason,lease_owner,lease_expires_at,lease_version,current_revision,desired_revision
FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&taskStatus, &waitingReason, &leaseOwner, &leaseExpiresAt, &currentLeaseVersion,
		&currentRevision, &desiredRevision); err != nil {
		return fmt.Errorf("lock Task before expiring pending approval: %w", err)
	}
	runningStepGate := waitScope == task.WaitScopeStep && taskStatus == string(task.StatusRunning) && requestRevision.Valid &&
		requestRevision.Int64 == currentRevision && currentRevision == desiredRevision
	parked := taskStatus == string(task.StatusWaitingUser) && waitingReason == "approval_required" && leaseOwner == "" && !leaseExpiresAt.Valid
	if !runningStepGate && !parked {
		return domain.NewError(domain.CodeConflict, "Task changed while expiring its approval")
	}
	if parked && currentLeaseVersion == int64(^uint64(0)>>1) {
		return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
	}
	updated, err := tx.Exec(ctx, `UPDATE task_pending_requests SET status='expired', decision='reject', responded_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND version=$3 AND status='pending' AND expires_at IS NOT NULL AND expires_at <= clock_timestamp()`,
		pendingID, taskID, version)
	if err != nil {
		return fmt.Errorf("reject expired pending approval: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "pending request changed while expiring")
	}
	nextStatus := string(task.StatusQueued)
	nextLeaseVersion := leaseVersion + 1
	var sequence int64
	if runningStepGate {
		nextStatus = string(task.StatusRunning)
		nextLeaseVersion = currentLeaseVersion
		err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND status='running' AND current_revision=$2 AND desired_revision=$2
RETURNING event_seq`, taskID, currentRevision).Scan(&sequence)
	} else {
		err = tx.QueryRow(ctx, `UPDATE tasks SET status='queued',lease_version=lease_version+1,waiting_reason='',event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND status='waiting_user' AND waiting_reason='approval_required' AND lease_owner='' AND lease_expires_at IS NULL
RETURNING event_seq`, taskID).Scan(&sequence)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "Task changed while expiring its approval")
	}
	if err != nil {
		return fmt.Errorf("requeue Task after approval expiry: %w", err)
	}
	payload, err := json.Marshal(map[string]any{
		"pending_id": pendingID, "pending_version": version, "decision": string(task.PendingDecisionReject),
		"reason": "approval_expired", "idempotency_replayed": false,
		"status": nextStatus, "lease_version": nextLeaseVersion,
	})
	if err != nil {
		return fmt.Errorf("encode expired approval event: %w", err)
	}
	return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.response", Payload: payload})
}

// AnswerStructuredClarificationRequest stores one complete, version-bound
// answer set in the existing clarification row and queues only its waiting
// Task. The answer string is canonical JSON for the existing Agent call to
// consume; this does not alter Task permissions or file-delivery intent.
func (s *Store) AnswerStructuredClarificationRequest(ctx context.Context, record app.IdempotencyRecord, taskID, clarificationID string,
	version int64, answers []task.ClarificationAnswer) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidPendingRequestID(clarificationID) || version < 1 || len(answers) == 0 || len(answers) > 8 {
		return domain.InvalidArgument("clarification", "structured clarification response fields are invalid")
	}
	if err := validateIdempotency(record); err != nil {
		return err
	}
	if record.Operation != "task.clarification.structured_answer" || record.ResourceID != taskID || record.RelatedID != clarificationID {
		return domain.InvalidArgument("idempotency", "structured clarification idempotency identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, replayed, err := findIdempotency(ctx, tx, record); err != nil {
			return err
		} else if replayed {
			return nil
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, record.OwnerID, nil)
		if err != nil {
			return err
		}
		taskOwnerID, err := taskOwnerIDForActor(ctx, tx, taskID, record.OwnerID, true, true)
		if err != nil {
			return err
		}
		var status, waitingReason, workspaceID, initiatorID, leaseOwner, agentSessionID string
		var leaseVersion, taskEpoch, currentRevision, desiredRevision int64
		var leaseExpiresAt pgtype.Timestamptz
		var leaseValid bool
		if err := tx.QueryRow(ctx, `SELECT status,waiting_reason,lease_version,execution_epoch,COALESCE(workspace_id,''),initiator_id,
lease_owner,lease_expires_at,COALESCE(lease_expires_at>clock_timestamp(),false),current_revision,desired_revision,agent_session_id
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, taskOwnerID).
			Scan(&status, &waitingReason, &leaseVersion, &taskEpoch, &workspaceID, &initiatorID, &leaseOwner, &leaseExpiresAt,
				&leaseValid, &currentRevision, &desiredRevision, &agentSessionID); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock task for structured clarification answer: %w", err)
		}
		if err := lockTaskWorkspaceForExecution(ctx, tx, workspaceID, initiatorID); err != nil {
			return err
		}
		if taskEpoch != gate.epoch {
			return ownerExecutionDisabledError(gate)
		}
		if _, replayed, err := reserveIdempotency(ctx, tx, record, taskID, clarificationID); err != nil {
			return err
		} else if replayed {
			return nil
		}
		var storedVersion int64
		var requestStatus, callID, waitScope, blockedStepID, toolName, operationKey, operationID string
		var requestRevision pgtype.Int8
		var requestHash []byte
		var questionsJSON []byte
		var batchItemID string
		var batchAttempt int32
		if err := tx.QueryRow(ctx, `SELECT version,status,call_id,questions,COALESCE(batch_item_id,''),COALESCE(batch_attempt,0),
wait_scope,task_revision,COALESCE(blocked_step_id,''),tool_name,request_hash,operation_key,operation_id
FROM task_clarification_requests WHERE id=$1 AND task_id=$2 FOR UPDATE`, clarificationID, taskID).
			Scan(&storedVersion, &requestStatus, &callID, &questionsJSON, &batchItemID, &batchAttempt,
				&waitScope, &requestRevision, &blockedStepID, &toolName, &requestHash, &operationKey, &operationID); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "clarification request is no longer active")
		} else if err != nil {
			return fmt.Errorf("lock structured clarification request: %w", err)
		}
		if storedVersion != version || requestStatus != string(task.ClarificationPending) {
			return domain.NewError(domain.CodeConflict, "clarification version is stale or already answered")
		}
		if callID == task.RouteFileDeliveryIntentClarificationCallID || callID == app.FileDeliveryIntentClarificationCallID ||
			batchItemID != "" || batchAttempt != 0 {
			return domain.NewError(domain.CodeConflict, "file delivery and batch clarifications require their existing response contract")
		}
		var questions []task.ClarificationQuestion
		if err := json.Unmarshal(questionsJSON, &questions); err != nil {
			return fmt.Errorf("decode structured clarification questions: %w", err)
		}
		if err := task.ValidateClarificationAnswers(questions, answers); err != nil {
			return domain.InvalidArgument("answers", "structured clarification answers do not match the active question group")
		}
		queueAfterAnswer := status == string(task.StatusWaitingUser) && waitingReason == "clarification_required" && leaseOwner == "" && !leaseExpiresAt.Valid
		runningStepGate := waitScope == task.WaitScopeStep && status == string(task.StatusRunning) && requestRevision.Valid &&
			requestRevision.Int64 == currentRevision && currentRevision == desiredRevision && leaseOwner != "" && leaseExpiresAt.Valid
		if (!queueAfterAnswer && !runningStepGate) || (waitScope == task.WaitScopeWholeTask && !queueAfterAnswer) ||
			(runningStepGate && !leaseValid) {
			return domain.NewError(domain.CodeConflict, "task is no longer waiting for this clarification")
		}
		if queueAfterAnswer && leaseVersion == int64(^uint64(0)>>1) {
			return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
		}
		if waitScope == task.WaitScopeStep {
			if !requestRevision.Valid || requestRevision.Int64 != currentRevision {
				return domain.NewError(domain.CodeConflict, "step-scoped clarification revision is stale")
			}
			if err := validateStepGateResponseBindingTx(ctx, tx, taskID, agentSessionID, blockedStepID, callID,
				toolName, operationKey, operationID, requestHash, currentRevision); err != nil {
				return err
			}
		} else if waitScope != task.WaitScopeWholeTask {
			return domain.NewError(domain.CodeInvalidState, "clarification wait scope is invalid")
		}
		answerPayload, err := json.Marshal(struct {
			QuestionGroupID string                     `json:"question_group_id"`
			Version         int64                      `json:"version"`
			Answers         []task.ClarificationAnswer `json:"answers"`
		}{QuestionGroupID: clarificationID, Version: version, Answers: answers})
		if err != nil {
			return fmt.Errorf("encode structured clarification answer: %w", err)
		}
		answer := string(answerPayload)
		if !validClarificationText(answer) {
			return domain.InvalidArgument("answers", "structured clarification response is too large")
		}
		updated, err := tx.Exec(ctx, `UPDATE task_clarification_requests SET status='answered',answer=$4,
answer_format='structured',responded_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND version=$3 AND status='pending' AND wait_scope=$5
  AND task_revision IS NOT DISTINCT FROM $6 AND blocked_step_id IS NOT DISTINCT FROM NULLIF($7,'')
  AND call_id=$8 AND tool_name=$9 AND request_hash=$10 AND operation_key=$11 AND operation_id=$12`,
			clarificationID, taskID, version, answer, waitScope, requestRevision, blockedStepID, callID, toolName, nonNullBytea(requestHash), operationKey, operationID)
		if err != nil {
			return fmt.Errorf("persist structured clarification answer: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "clarification changed while storing its answer")
		}
		nextStatus := string(task.StatusQueued)
		nextLeaseVersion := leaseVersion + 1
		if runningStepGate {
			nextStatus = string(task.StatusRunning)
			nextLeaseVersion = leaseVersion
		}
		payload, err := json.Marshal(map[string]any{
			"clarification_id": clarificationID, "clarification_version": version, "answer_format": string(task.ClarificationAnswerStructured),
			"answer": answer, "idempotency_replayed": false, "status": nextStatus, "lease_version": nextLeaseVersion,
		})
		if err != nil {
			return fmt.Errorf("encode structured clarification response event: %w", err)
		}
		var sequence int64
		if runningStepGate {
			err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='running' AND current_revision=$3 AND desired_revision=$3
  AND lease_owner=$4 AND lease_version=$5 AND lease_expires_at>clock_timestamp() RETURNING event_seq`,
				taskID, taskOwnerID, currentRevision, leaseOwner, leaseVersion).Scan(&sequence)
		} else {
			err = tx.QueryRow(ctx, `UPDATE tasks SET status='queued',lease_version=lease_version+1,waiting_reason='',
event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='waiting_user' AND waiting_reason='clarification_required'
AND lease_owner='' AND lease_expires_at IS NULL RETURNING event_seq`, taskID, taskOwnerID).Scan(&sequence)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "task state changed while applying the structured clarification")
		}
		if err != nil {
			return fmt.Errorf("queue task after structured clarification answer: %w", err)
		}
		return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.response", Payload: payload})
	})
}

// AnswerClarificationRequest stores a free-form answer and requeues only the
// task waiting for the exact active clarification version.
func (s *Store) AnswerClarificationRequest(ctx context.Context, record app.IdempotencyRecord, taskID, clarificationID string, version int64, answer string, fileIntent task.FileDeliveryIntent, objective string) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidPendingRequestID(clarificationID) || version < 1 || !validClarificationText(answer) {
		return domain.InvalidArgument("clarification", "clarification response fields are invalid")
	}
	if fileIntent == task.FileDeliveryUnclear || (fileIntent != "" && !fileIntent.Valid()) ||
		(fileIntent == "" && objective != "") || (fileIntent != "" && objective != "" && strings.TrimSpace(objective) == "") {
		return domain.InvalidArgument("clarification", "file delivery clarification resolution is invalid")
	}
	if err := validateIdempotency(record); err != nil {
		return err
	}
	if record.Operation != "task.clarification.answer" || record.ResourceID != taskID || record.RelatedID != clarificationID {
		return domain.InvalidArgument("idempotency", "clarification idempotency identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, replayed, err := findIdempotency(ctx, tx, record); err != nil {
			return err
		} else if replayed {
			return nil
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, record.OwnerID, nil)
		if err != nil {
			return err
		}
		var status, waitingReason, storedFileIntent, workspaceID, initiatorID, leaseOwner, agentSessionID string
		var leaseVersion, taskEpoch, currentRevision, desiredRevision int64
		var leaseExpiresAt pgtype.Timestamptz
		var leaseValid bool
		taskOwnerID, err := taskOwnerIDForActor(ctx, tx, taskID, record.OwnerID, true, true)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT status,waiting_reason,lease_version,execution_epoch,file_delivery_intent,
COALESCE(workspace_id,''),initiator_id,current_revision,desired_revision,lease_owner,lease_expires_at,
COALESCE(lease_expires_at>clock_timestamp(),false),agent_session_id
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, taskOwnerID).
			Scan(&status, &waitingReason, &leaseVersion, &taskEpoch, &storedFileIntent, &workspaceID, &initiatorID,
				&currentRevision, &desiredRevision, &leaseOwner, &leaseExpiresAt, &leaseValid, &agentSessionID); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock task for clarification answer: %w", err)
		}
		if err := lockTaskWorkspaceForExecution(ctx, tx, workspaceID, initiatorID); err != nil {
			return err
		}
		if taskEpoch != gate.epoch {
			return ownerExecutionDisabledError(gate)
		}
		if _, replayed, err := reserveIdempotency(ctx, tx, record, taskID, clarificationID); err != nil {
			return err
		} else if replayed {
			return nil
		}
		var storedVersion int64
		var requestStatus, callID, clarificationBatchItemID, waitScope, blockedStepID, toolName, operationKey, operationID string
		var requestRevision pgtype.Int8
		var requestHash []byte
		var clarificationBatchAttempt int32
		var questionCount int
		if err := tx.QueryRow(ctx, `SELECT version,status,call_id,COALESCE(batch_item_id,''),COALESCE(batch_attempt,0),jsonb_array_length(questions),
wait_scope,task_revision,COALESCE(blocked_step_id,''),tool_name,request_hash,operation_key,operation_id
FROM task_clarification_requests WHERE id=$1 AND task_id=$2 FOR UPDATE`, clarificationID, taskID).
			Scan(&storedVersion, &requestStatus, &callID, &clarificationBatchItemID, &clarificationBatchAttempt, &questionCount,
				&waitScope, &requestRevision, &blockedStepID, &toolName, &requestHash, &operationKey, &operationID); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "clarification request is no longer active")
		} else if err != nil {
			return fmt.Errorf("lock task clarification request: %w", err)
		}
		if storedVersion != version || requestStatus != string(task.ClarificationPending) {
			return domain.NewError(domain.CodeConflict, "clarification version is stale or already answered")
		}
		if questionCount > 0 {
			return domain.NewError(domain.CodeConflict, "structured clarification requires the versioned structured response endpoint")
		}
		if callID == task.RouteFileDeliveryIntentClarificationCallID {
			if waitScope != task.WaitScopeWholeTask {
				return domain.NewError(domain.CodeConflict, "file delivery clarification cannot use a step-scoped gate")
			}
			return answerConversationRouteFileDeliveryClarificationInTx(ctx, tx, record, taskID, clarificationID, version,
				answer, fileIntent, objective, taskOwnerID, status, waitingReason, currentRevision, desiredRevision, workspaceID)
		}
		queueAfterAnswer := status == string(task.StatusWaitingUser) && waitingReason == "clarification_required" && leaseOwner == "" && !leaseExpiresAt.Valid
		runningStepGate := waitScope == task.WaitScopeStep && status == string(task.StatusRunning) && requestRevision.Valid &&
			requestRevision.Int64 == currentRevision && currentRevision == desiredRevision && leaseOwner != "" && leaseExpiresAt.Valid
		if (!queueAfterAnswer && !runningStepGate) || (waitScope == task.WaitScopeWholeTask && !queueAfterAnswer) ||
			(runningStepGate && !leaseValid) {
			return domain.NewError(domain.CodeConflict, "task is no longer waiting for this clarification")
		}
		if queueAfterAnswer && leaseVersion == int64(^uint64(0)>>1) {
			return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
		}
		if waitScope == task.WaitScopeStep {
			if !requestRevision.Valid || requestRevision.Int64 != currentRevision || callID == app.FileDeliveryIntentClarificationCallID ||
				clarificationBatchItemID != "" || clarificationBatchAttempt != 0 || fileIntent != "" || objective != "" {
				return domain.NewError(domain.CodeConflict, "step-scoped clarification is stale or has file delivery side effects")
			}
			if err := validateStepGateResponseBindingTx(ctx, tx, taskID, agentSessionID, blockedStepID, callID,
				toolName, operationKey, operationID, requestHash, currentRevision); err != nil {
				return err
			}
		} else if waitScope != task.WaitScopeWholeTask {
			return domain.NewError(domain.CodeInvalidState, "clarification wait scope is invalid")
		}
		resolvedTaskFileIntent := fileIntent
		if callID == app.FileDeliveryIntentClarificationCallID {
			if fileIntent == "" || fileIntent == task.FileDeliveryUnclear || strings.TrimSpace(objective) == "" {
				return domain.NewError(domain.CodeConflict, "file delivery clarification resolution is missing or stale")
			}
			if fileIntent == task.FileDeliveryRequired && workspaceID == "" {
				return domain.InvalidArgument("workspace_id", "file delivery requires a Workspace")
			}
			var unclearBatchItems int64
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_batch_items WHERE task_id=$1 AND file_delivery_intent='unclear'`, taskID).
				Scan(&unclearBatchItems); err != nil {
				return fmt.Errorf("count unclear batch item file delivery intents: %w", err)
			}
			if clarificationBatchItemID == "" {
				if clarificationBatchAttempt != 0 || storedFileIntent != string(task.FileDeliveryUnclear) || unclearBatchItems != 0 {
					return domain.NewError(domain.CodeConflict, "file delivery clarification target is ambiguous or stale")
				}
			} else {
				if clarificationBatchAttempt < 1 || storedFileIntent == string(task.FileDeliveryUnclear) || unclearBatchItems != 1 {
					return domain.NewError(domain.CodeConflict, "batch item file delivery clarification target is ambiguous or stale")
				}
				var itemIntent string
				var itemAttempt int32
				if err := tx.QueryRow(ctx, `SELECT file_delivery_intent, attempt FROM task_batch_items
WHERE task_id=$1 AND id=$2 FOR UPDATE`, taskID, clarificationBatchItemID).Scan(&itemIntent, &itemAttempt); errors.Is(err, pgx.ErrNoRows) {
					return domain.NewError(domain.CodeConflict, "batch item file delivery clarification target is no longer available")
				} else if err != nil {
					return fmt.Errorf("lock batch item for file delivery clarification: %w", err)
				}
				if itemIntent != string(task.FileDeliveryUnclear) || itemAttempt != clarificationBatchAttempt {
					return domain.NewError(domain.CodeConflict, "batch item file delivery clarification attempt changed")
				}
				result, err := tx.Exec(ctx, `UPDATE task_batch_items SET file_delivery_intent=$3, updated_at=clock_timestamp()
WHERE task_id=$1 AND id=$2 AND attempt=$4 AND file_delivery_intent='unclear'`,
					taskID, clarificationBatchItemID, string(fileIntent), clarificationBatchAttempt)
				if err != nil {
					return fmt.Errorf("resolve batch item file delivery intent: %w", err)
				}
				if result.RowsAffected() != 1 {
					return domain.NewError(domain.CodeConflict, "batch item file delivery intent changed before clarification")
				}
				resolvedTaskFileIntent = ""
			}
		} else if fileIntent != "" || objective != "" {
			return domain.InvalidArgument("clarification", "only file delivery clarifications may change file delivery intent")
		} else if clarificationBatchItemID != "" || clarificationBatchAttempt != 0 {
			return domain.NewError(domain.CodeInvalidState, "non-file clarification has a batch item target")
		}
		updated, err := tx.Exec(ctx, `UPDATE task_clarification_requests SET status='answered',answer=$4,responded_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND version=$3 AND status='pending' AND wait_scope=$5
  AND task_revision IS NOT DISTINCT FROM $6 AND blocked_step_id IS NOT DISTINCT FROM NULLIF($7,'')
  AND call_id=$8 AND tool_name=$9 AND request_hash=$10 AND operation_key=$11 AND operation_id=$12`,
			clarificationID, taskID, version, answer, waitScope, requestRevision, blockedStepID, callID, toolName,
			nonNullBytea(requestHash), operationKey, operationID)
		if err != nil {
			return fmt.Errorf("persist task clarification answer: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "clarification changed while storing its answer")
		}
		nextStatus := string(task.StatusQueued)
		nextLeaseVersion := leaseVersion + 1
		if runningStepGate {
			nextStatus = string(task.StatusRunning)
			nextLeaseVersion = leaseVersion
		}
		payloadValues := map[string]any{
			"clarification_id": clarificationID, "clarification_version": version, "answer": answer,
			"idempotency_replayed": false, "status": nextStatus, "lease_version": nextLeaseVersion,
		}
		if fileIntent != "" {
			payloadValues["file_delivery_intent"] = fileIntent
			if clarificationBatchItemID != "" {
				payloadValues["batch_item_id"] = clarificationBatchItemID
				payloadValues["batch_attempt"] = clarificationBatchAttempt
			}
		}
		payload, err := json.Marshal(payloadValues)
		if err != nil {
			return fmt.Errorf("encode clarification answer event: %w", err)
		}
		var sequence int64
		if runningStepGate {
			err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='running' AND current_revision=$3 AND desired_revision=$3
  AND lease_owner=$4 AND lease_version=$5 AND lease_expires_at>clock_timestamp() RETURNING event_seq`,
				taskID, taskOwnerID, currentRevision, leaseOwner, leaseVersion).Scan(&sequence)
		} else {
			err = tx.QueryRow(ctx, `UPDATE tasks SET objective=CASE WHEN $3='' THEN objective ELSE $3 END,
file_delivery_intent=CASE WHEN $4='' THEN file_delivery_intent ELSE $4 END,
status='queued', lease_version=lease_version+1, waiting_reason='', event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='waiting_user' AND waiting_reason='clarification_required' AND lease_owner='' AND lease_expires_at IS NULL
				RETURNING event_seq`, taskID, taskOwnerID, objective, string(resolvedTaskFileIntent)).Scan(&sequence)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "task state changed while applying the clarification")
		}
		if err != nil {
			return fmt.Errorf("queue task after clarification answer: %w", err)
		}
		return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.response", Payload: payload})
	})
}

func answerConversationRouteFileDeliveryClarificationInTx(ctx context.Context, tx pgx.Tx, record app.IdempotencyRecord,
	taskID, clarificationID string, version int64, answer string, fileIntent task.FileDeliveryIntent, objective, taskOwnerID,
	taskStatus, waitingReason string, currentRevision, desiredRevision int64, workspaceID string) error {
	if (fileIntent != task.FileDeliveryNone && fileIntent != task.FileDeliveryRequired) || objective != "" {
		return domain.InvalidArgument("file_delivery_intent", "route clarification requires a structured file delivery choice")
	}
	if (taskStatus != string(task.StatusPausing) && taskStatus != string(task.StatusPaused)) || waitingReason != "" {
		return domain.NewError(domain.CodeConflict, "route clarification Task revision is no longer awaiting an answer")
	}
	var routeClaim app.ConversationRouteClaim
	var ownerID, actorID, conversationID, routeState, messageTaskID, intentState, clarificationState, boundTaskID string
	var expectedRevision, clarificationVersion int64
	err := tx.QueryRow(ctx, `SELECT clarification.message_id,clarification.task_id,clarification.owner_id,
clarification.initiator_id,clarification.conversation_id,clarification.expected_revision,clarification.clarification_version,
clarification.status,route.service_instance_id::text,route.client_message_id,route.state,message.sequence,message.content,
COALESCE(message.task_id,''),intent.state
FROM conversation_route_file_delivery_clarifications clarification
JOIN conversation_message_routes route ON route.message_id=clarification.message_id
JOIN conversation_messages message ON message.id=route.message_id AND message.owner_id=route.owner_id
 AND message.actor_id=route.actor_id AND message.conversation_id=route.conversation_id
JOIN task_revision_intents intent ON intent.message_id=clarification.message_id AND intent.task_id=clarification.task_id
 AND intent.expected_revision=clarification.expected_revision
WHERE clarification.clarification_id=$1 AND clarification.task_id=$2
FOR UPDATE OF clarification,route,message,intent`, clarificationID, taskID).Scan(
		&routeClaim.Message.ID, &boundTaskID, &ownerID, &actorID, &conversationID, &expectedRevision, &clarificationVersion,
		&clarificationState, &routeClaim.ServiceInstanceID, &routeClaim.Message.ClientMessageID, &routeState,
		&routeClaim.Message.Sequence, &routeClaim.Message.Content, &messageTaskID, &intentState)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "route file delivery clarification is no longer active")
	}
	if err != nil {
		return fmt.Errorf("lock route file delivery clarification binding: %w", err)
	}
	if ownerID != taskOwnerID || actorID != record.OwnerID || conversationID == "" || boundTaskID != taskID ||
		clarificationVersion != version || clarificationState != "pending" || routeState != "waiting_user" ||
		messageTaskID != taskID || intentState != "stopping" || expectedRevision != currentRevision ||
		desiredRevision != expectedRevision+1 {
		return domain.NewError(domain.CodeConflict, "route clarification source, Task revision, or stop state changed")
	}
	routeClaim.Message.OwnerID, routeClaim.Message.ActorID, routeClaim.Message.ConversationID = ownerID, actorID, conversationID
	if fileIntent == task.FileDeliveryRequired {
		if err := validateConversationRouteTaskFileDeliverySnapshot(ctx, tx, routeClaim, taskID, fileIntent); err != nil {
			return err
		}
	}
	result, err := tx.Exec(ctx, `UPDATE task_clarification_requests SET status='answered',answer=$4,responded_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND version=$3 AND call_id=$5 AND status='pending'`,
		clarificationID, taskID, version, answer, task.RouteFileDeliveryIntentClarificationCallID)
	if err != nil {
		return fmt.Errorf("answer route file delivery clarification request: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "route clarification version was answered or cancelled")
	}
	result, err = tx.Exec(ctx, `UPDATE conversation_route_file_delivery_clarifications
SET status='answered',file_delivery_intent=$5,answer=$6,responded_at=clock_timestamp()
WHERE message_id=$1 AND task_id=$2 AND expected_revision=$3 AND clarification_id=$4
 AND clarification_version=$7 AND status='pending'`, routeClaim.Message.ID, taskID, expectedRevision,
		clarificationID, string(fileIntent), answer, version)
	if err != nil {
		return fmt.Errorf("persist resolved route file delivery intent: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "route clarification binding changed before answer")
	}
	if err := finishConversationRouteClarificationInTx(ctx, tx, routeClaim); err != nil {
		return err
	}
	var sequence int64
	err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND initiator_id=$3 AND conversation_id=$4
 AND status=$5 AND waiting_reason='' AND current_revision=$6 AND desired_revision=$7
RETURNING event_seq`, taskID, taskOwnerID, actorID, conversationID, taskStatus, expectedRevision, expectedRevision+1).Scan(&sequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "Task revision changed while resolving route clarification")
	}
	if err != nil {
		return fmt.Errorf("record route clarification answer event: %w", err)
	}
	payload, err := json.Marshal(map[string]any{
		"clarification_id": clarificationID, "clarification_version": version, "answer": answer,
		"file_delivery_intent": fileIntent, "source_message_id": routeClaim.Message.ID,
		"expected_revision": expectedRevision, "status": taskStatus, "idempotency_replayed": false,
	})
	if err != nil {
		return fmt.Errorf("encode route clarification answer event: %w", err)
	}
	return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.response", Payload: payload})
}

func finishConversationRouteClarificationInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) error {
	result, err := tx.Exec(ctx, `UPDATE conversation_message_routes SET state='waiting_adjustment',
aggregation_state=CASE WHEN aggregation_state='cancelled' THEN 'cancelled' ELSE 'settled' END,
lease_owner='',lease_expires_at=NULL,lease_version=lease_version+1,failure_reason='',awaiting_predecessor=false,
updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND message_id=$5
 AND state='waiting_user' AND lease_owner='' AND lease_expires_at IS NULL`, claim.ServiceInstanceID,
		claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, claim.Message.ID)
	if err != nil {
		return fmt.Errorf("resolve route clarification state: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "route clarification was superseded before answer")
	}
	if err := syncConversationDuplicateMessages(ctx, tx, claim.Message.ID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `UPDATE conversation_message_routes SET state='pending',awaiting_predecessor=false,
available_after=clock_timestamp(),updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4
 AND previous_client_message_id=$5 AND state='waiting_user' AND awaiting_predecessor RETURNING message_id`,
		claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, claim.Message.ClientMessageID)
	if err != nil {
		return fmt.Errorf("resume route messages after clarification: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var messageID string
		if err := rows.Scan(&messageID); err != nil {
			return fmt.Errorf("read resumed route clarification message: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate resumed route clarification messages: %w", err)
	}
	return nil
}

// cancelPendingTaskRequest settles an outstanding approval in the same
// transaction that changes its task to cancelling, so a late user response
// cannot requeue work after cancellation began.
func cancelPendingTaskRequest(ctx context.Context, tx pgx.Tx, taskID string) error {
	var workspaceID string
	var checkpointRevision int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(workspace_id,''), COALESCE(workspace_checkpoint_revision,-1) FROM tasks WHERE id=$1`, taskID).
		Scan(&workspaceID, &checkpointRevision); err != nil {
		return fmt.Errorf("read task Workspace for media cancellation: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT status, COALESCE(media_preview_operation_id,'')
FROM task_pending_requests WHERE task_id=$1 AND status IN ('pending','approved') ORDER BY version FOR UPDATE`, taskID)
	if err != nil {
		return fmt.Errorf("lock pending media decisions for task cancellation: %w", err)
	}
	type mediaDecision struct{ status, operationID string }
	var decisions []mediaDecision
	for rows.Next() {
		var decision mediaDecision
		if err := rows.Scan(&decision.status, &decision.operationID); err != nil {
			rows.Close()
			return fmt.Errorf("scan pending media decision for task cancellation: %w", err)
		}
		if decision.operationID != "" {
			if !domain.ValidOperationID(decision.operationID) {
				rows.Close()
				return domain.NewError(domain.CodeInternal, "pending media preview identity is invalid")
			}
			decisions = append(decisions, decision)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read pending media decisions for task cancellation: %w", err)
	}
	rows.Close()
	for _, decision := range decisions {
		if decision.status == string(task.PendingRequestApproved) {
			var receiptState string
			var publishedRevision pgtype.Int8
			operationKey := ""
			stepID := "s" + decision.operationID[1:]
			if domain.ValidWorkspaceID(workspaceID) {
				operationKey = "task-workspace-publish:" + stepID + ":" + workspaceID
				err := tx.QueryRow(ctx, `SELECT state, published_revision FROM task_workspace_publish_receipts
WHERE task_id=$1 AND operation_key=$2 FOR UPDATE`, taskID, operationKey).Scan(&receiptState, &publishedRevision)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("read Task media publish receipt during cancellation: %w", err)
				}
			}
			if receiptState == string(app.TaskWorkspacePublishSucceeded) {
				if !publishedRevision.Valid || publishedRevision.Int64 != checkpointRevision {
					return domain.NewError(domain.CodeConflict, "published Task media checkpoint changed before cancellation")
				}
				var mediaType string
				var sizeBytes int64
				var sha256Bytes []byte
				if err := tx.QueryRow(ctx, `SELECT media_type, size_bytes, sha256 FROM task_media_staged_objects
WHERE task_id=$1 AND operation_id=$2`, taskID, decision.operationID).Scan(&mediaType, &sizeBytes, &sha256Bytes); err != nil {
					return fmt.Errorf("read published Task media metadata during cancellation: %w", err)
				}
				var artifactRecorded bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM task_artifacts
  WHERE task_id=$1 AND step_id=$2 AND workspace_id=$3 AND workspace_revision=$4
    AND size_bytes=$5 AND sha256=encode($6::bytea,'hex') AND media_type=$7
    AND path LIKE $8
)`, taskID, stepID, workspaceID, publishedRevision.Int64, sizeBytes, sha256Bytes, mediaType,
					"morde-media-"+decision.operationID+".%").Scan(&artifactRecorded); err != nil {
					return fmt.Errorf("check published Task media Artifact during cancellation: %w", err)
				}
				if !artifactRecorded {
					return domain.NewError(domain.CodeConflict, "Task media was published but its Artifact is still being recorded; retry cancellation")
				}
				if _, err := tx.Exec(ctx, `UPDATE task_media_staged_objects SET state='published', updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_id=$2 AND state='saving' AND cleanup_state='pending'`, taskID, decision.operationID); err != nil {
					return fmt.Errorf("settle published Task media during cancellation: %w", err)
				}
				continue
			}
			if operationKey != "" && receiptState == string(app.TaskWorkspacePublishPending) {
				if _, err := tx.Exec(ctx, `UPDATE task_workspace_publish_receipts SET state='conflict', updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2 AND state='pending'`, taskID, operationKey); err != nil {
					return fmt.Errorf("reject pending Task media publish during cancellation: %w", err)
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE task_media_staged_objects SET state='discarded', updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_id=$2 AND state='saving' AND cleanup_state='pending'`, taskID, decision.operationID); err != nil {
				return fmt.Errorf("discard approved Task media during cancellation: %w", err)
			}
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE task_media_staged_objects SET state='discarded', updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_id=$2 AND state='preview' AND cleanup_state='pending'`, taskID, decision.operationID); err != nil {
			return fmt.Errorf("discard pending media preview during task cancellation: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE task_pending_requests SET status='cancelled', decision='', responded_at=clock_timestamp()
WHERE task_id=$1 AND status='pending'`, taskID); err != nil {
		return fmt.Errorf("cancel pending task approval: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE task_clarification_requests SET status='cancelled', responded_at=clock_timestamp()
WHERE task_id=$1 AND status='pending'`, taskID); err != nil {
		return fmt.Errorf("cancel pending task clarification: %w", err)
	}
	if _, err := tx.Exec(ctx, `WITH cancelled AS (
 UPDATE conversation_route_file_delivery_clarifications SET status='cancelled',responded_at=clock_timestamp()
 WHERE task_id=$1 AND status='pending' RETURNING message_id
)
UPDATE conversation_message_routes route SET state='failed',failure_reason='route file delivery clarification cancelled',
 lease_owner='',lease_expires_at=NULL,lease_version=lease_version+1,updated_at=clock_timestamp()
FROM cancelled WHERE route.message_id=cancelled.message_id AND route.state='waiting_user'`, taskID); err != nil {
		return fmt.Errorf("cancel pending route file delivery clarification: %w", err)
	}
	return nil
}

// ExpireTaskMediaPreviewApproval rejects an approval whose preview bytes have
// expired, then requeues the exact waiting Task so its broker can settle the
// declined tool call without replaying generation.
func (s *Store) ExpireTaskMediaPreviewApproval(ctx context.Context, taskID, operationID string) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidOperationID(operationID) {
		return domain.InvalidArgument("task_media_preview", "expired Task media identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		var taskStatus, waitingReason string
		var leaseVersion int64
		if err := tx.QueryRow(ctx, `SELECT status, waiting_reason, lease_version FROM tasks WHERE id=$1 FOR UPDATE`, taskID).
			Scan(&taskStatus, &waitingReason, &leaseVersion); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock Task for expired media approval: %w", err)
		}
		var pendingID string
		var pendingVersion int64
		var pendingStatus string
		if err := tx.QueryRow(ctx, `SELECT id, version, status FROM task_pending_requests
WHERE task_id=$1 AND media_preview_operation_id=$2 FOR UPDATE`, taskID, operationID).
			Scan(&pendingID, &pendingVersion, &pendingStatus); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("lock approval for expired Task media: %w", err)
		}
		if pendingStatus != string(task.PendingRequestPending) {
			return nil
		}
		if taskStatus != string(task.StatusWaitingUser) || waitingReason != "approval_required" || leaseVersion == int64(^uint64(0)>>1) {
			return domain.NewError(domain.CodeConflict, "expired media approval is not attached to a waiting Task")
		}
		var mediaState string
		if err := tx.QueryRow(ctx, `SELECT state FROM task_media_staged_objects
WHERE task_id=$1 AND operation_id=$2 FOR UPDATE`, taskID, operationID).Scan(&mediaState); err != nil {
			return fmt.Errorf("lock expired Task media preview: %w", err)
		}
		if mediaState != string(app.TaskMediaPreviewExpired) {
			return domain.NewError(domain.CodeConflict, "Task media preview has not expired")
		}
		if _, err := tx.Exec(ctx, `UPDATE task_pending_requests
SET status='rejected', decision='reject', responded_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND version=$3 AND status='pending'`, pendingID, taskID, pendingVersion); err != nil {
			return fmt.Errorf("reject expired Task media approval: %w", err)
		}
		var sequence int64
		err := tx.QueryRow(ctx, `UPDATE tasks SET status='queued', lease_version=lease_version+1,
waiting_reason='', event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND status='waiting_user' AND lease_owner='' AND lease_expires_at IS NULL RETURNING event_seq`, taskID).Scan(&sequence)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "Task changed while expiring its media approval")
		}
		if err != nil {
			return fmt.Errorf("requeue Task after media preview expiry: %w", err)
		}
		payload, err := json.Marshal(map[string]any{
			"pending_id": pendingID, "pending_version": pendingVersion, "decision": string(task.PendingDecisionReject),
			"reason": "media_preview_expired", "idempotency_replayed": false,
			"status": string(task.StatusQueued), "lease_version": leaseVersion + 1,
		})
		if err != nil {
			return fmt.Errorf("encode expired media approval event: %w", err)
		}
		return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.response", Payload: payload})
	})
}

func (s *Store) CanCleanupTaskMediaStagedObject(ctx context.Context, taskID, operationID string) (bool, error) {
	if !domain.ValidTaskID(taskID) || !domain.ValidOperationID(operationID) {
		return false, domain.InvalidArgument("task_media_cleanup", "Task media cleanup identity is invalid")
	}
	stepID := "s" + operationID[1:]
	var taskStatus, stepStatus, pendingStatus string
	err := s.pool.QueryRow(ctx, `SELECT t.status, COALESCE(step.status,''), COALESCE(pending.status,'')
FROM tasks t
LEFT JOIN task_steps step ON step.task_id=t.id AND step.id=$3
LEFT JOIN task_pending_requests pending ON pending.task_id=t.id AND pending.media_preview_operation_id=$2
WHERE t.id=$1`, taskID, operationID, stepID).Scan(&taskStatus, &stepStatus, &pendingStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, missingTaskError()
	}
	if err != nil {
		return false, fmt.Errorf("check Task media cleanup readiness: %w", err)
	}
	return taskStatus == string(task.StatusCancelling) || taskStatus == string(task.StatusCancelled) ||
		taskStatus == string(task.StatusFailed) || taskStatus == string(task.StatusCompleted) ||
		stepStatus == string(task.StepFailed) || stepStatus == string(task.StepSucceeded) ||
		(stepStatus == "" && (pendingStatus == string(task.PendingRequestRejected) || pendingStatus == string(task.PendingRequestCancelled))), nil
}
