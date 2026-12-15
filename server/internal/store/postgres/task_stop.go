package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"

	"github.com/jackc/pgx/v5"
)

const (
	stopLeaseMinMillis = int64(1)
	stopLeaseMaxMillis = int64((24 * time.Hour) / time.Millisecond)
)

// RequestTaskAction atomically fences the current task worker and persists the
// user's pause, resume, or cancel request. Pause and cancel remain transitional
// until a stop worker has settled every runtime operation and safe_after passes.
func (s *Store) RequestTaskAction(ctx context.Context, record app.IdempotencyRecord, taskID string, action task.Action, expectedStatus task.Status, revisionFence *app.TaskActionRevisionFence, requestID string) (app.TaskActionResult, error) {
	if err := validateTaskActionRequest(record, taskID, action, expectedStatus, revisionFence, requestID); err != nil {
		return app.TaskActionResult{}, err
	}
	var result app.TaskActionResult
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		return s.requestTaskActionInTx(ctx, tx, record, taskID, action, expectedStatus, revisionFence, requestID, &result)
	})
	return result, err
}

func validateTaskActionRequest(record app.IdempotencyRecord, taskID string, action task.Action, expectedStatus task.Status, revisionFence *app.TaskActionRevisionFence, requestID string) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidTaskActionID(requestID) || !validRequestedAction(action, expectedStatus) {
		return domain.InvalidArgument("action", "task action fields are invalid")
	}
	if revisionFence != nil && (revisionFence.CurrentRevision < 0 || revisionFence.DesiredRevision < 0) {
		return domain.InvalidArgument("revision", "expected task revisions must be non-negative")
	}
	if err := validateIdempotency(record); err != nil {
		return err
	}
	if record.Operation != "task.action."+string(action) || record.ResourceID != requestID || record.RelatedID != taskID {
		return domain.InvalidArgument("idempotency", "task action idempotency identity is invalid")
	}
	if record.OwnerID == "" {
		return domain.InvalidArgument("idempotency", "task action owner is required")
	}

	return nil
}

// requestTaskActionInTx applies the same fenced Task action inside an existing transaction.
func (s *Store) requestTaskActionInTx(ctx context.Context, tx pgx.Tx, record app.IdempotencyRecord, taskID string, action task.Action, expectedStatus task.Status, revisionFence *app.TaskActionRevisionFence, requestID string, result *app.TaskActionResult) error {
	if err := validateTaskActionRequest(record, taskID, action, expectedStatus, revisionFence, requestID); err != nil {
		return err
	}
	var executionGate executionGate
	var resumeReplayed bool
	if action == task.ActionResume {
		_, replayed, err := findIdempotency(ctx, tx, record)
		if err != nil {
			return err
		}
		resumeReplayed = replayed
		if !replayed {
			executionGate, err = requireOwnerExecutionEnabled(ctx, tx, record.OwnerID, nil)
			if err != nil {
				return err
			}
		}
	}
	var status, workspaceID, waitingReason, initiatorID string
	var leaseVersion, workspaceCheckpointRevision, currentRevision, desiredRevision int64
	var taskEpoch int64
	var workspaceFence projectTaskWorkspaceFence
	if action == task.ActionResume && !resumeReplayed {
		if _, err := taskOwnerIDForActor(ctx, tx, taskID, record.OwnerID, true, false); err != nil {
			return err
		}
		var err error
		workspaceFence, err = lockProjectTaskWorkspaceFence(ctx, tx, taskID, false)
		if err != nil {
			return err
		}
		if workspaceFence.actorID != record.OwnerID {
			return missingTaskError()
		}
	}
	taskOwnerID, err := taskOwnerIDForActor(ctx, tx, taskID, record.OwnerID, true, true)
	if err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `SELECT status, lease_version, execution_epoch, COALESCE(workspace_id,''),
COALESCE(workspace_checkpoint_revision,-1), waiting_reason, initiator_id,current_revision,desired_revision
FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, taskOwnerID).
		Scan(&status, &leaseVersion, &taskEpoch, &workspaceID, &workspaceCheckpointRevision, &waitingReason, &initiatorID, &currentRevision, &desiredRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return missingTaskError()
	}
	if err != nil {
		return fmt.Errorf("lock task for action: %w", err)
	}
	if action == task.ActionResume && !resumeReplayed {
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, workspaceFence); err != nil {
			return err
		}
	}
	if action == task.ActionResume && executionGate.epoch > 0 && taskEpoch != executionGate.epoch {
		return ownerExecutionDisabledError(executionGate)
	}

	stored, replayed, err := findIdempotency(ctx, tx, record)
	if err != nil {
		return err
	}
	requestIDToUse := requestID
	if replayed {
		if stored.RelatedID != taskID || !domain.ValidTaskActionID(stored.ResourceID) {
			return idempotencyConflict()
		}
		requestIDToUse = stored.ResourceID
	} else {
		// The task row is locked by taskOwnerIDForActor above. Compare both
		// observed revisions before reserving idempotency or writing any action
		// state so stale clients receive a side-effect-free conflict.
		if revisionFence != nil &&
			(currentRevision != revisionFence.CurrentRevision || desiredRevision != revisionFence.DesiredRevision) {
			return domain.NewError(domain.CodeConflict, "task revision does not match expected revisions")
		}
		if action == task.ActionResume && currentRevision != desiredRevision {
			return domain.NewError(domain.CodeConflict, "task has an unapplied revision")
		}
		if action == task.ActionResume && workspaceID != "" {
			workspaceOwnerID := initiatorID
			if workspaceFence.projectID != "" {
				workspaceOwnerID = workspaceFence.workspaceOwnerID
			} else {
				if err := lockTaskWorkspaceForExecution(ctx, tx, workspaceID, initiatorID); err != nil {
					return err
				}
			}
			var currentRevision int64
			var workspaceState string
			err := tx.QueryRow(ctx, `SELECT revision, state FROM workspaces WHERE id=$1 AND owner_id=$2`, workspaceID, workspaceOwnerID).
				Scan(&currentRevision, &workspaceState)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && (workspaceState != "ready" || currentRevision != workspaceCheckpointRevision || waitingReason == "workspace_input_changed")) {
				return domain.NewError(domain.CodeWorkspaceConflict, "Workspace input changed; submit a new task with the current files")
			}
			if err != nil {
				return fmt.Errorf("check Workspace input before task resume: %w", err)
			}
		}
		if status != string(expectedStatus) {
			conflict := domain.NewError(domain.CodeConflict, "task status does not match expected_status")
			conflict.Details["status"] = status
			return conflict
		}
		if !actionAllowedFrom(action, task.Status(status)) {
			conflict := domain.NewError(domain.CodeConflict, "task action is not allowed in its current status")
			conflict.Details["status"] = status
			return conflict
		}
		stored, replayed, err = reserveIdempotency(ctx, tx, record, requestID, taskID)
		if err != nil {
			return err
		}
		if replayed {
			if stored.RelatedID != taskID || !domain.ValidTaskActionID(stored.ResourceID) {
				return idempotencyConflict()
			}
			requestIDToUse = stored.ResourceID
		}
	}

	if !replayed {
		if leaseVersion == math.MaxInt64 {
			return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
		}
		switch action {
		case task.ActionPause, task.ActionCancel:
			if err := queueTaskStopInTx(ctx, tx, taskID, taskOwnerID, action, task.Status(status), requestIDToUse); err != nil {
				return err
			}
		case task.ActionResume:
			if err := closeTaskActiveTimeIntervalInTx(ctx, tx, taskID, nil); err != nil {
				return err
			}
			var sequence int64
			err := tx.QueryRow(ctx, `UPDATE tasks SET status='queued', lease_version=lease_version+1, lease_owner='', lease_expires_at=NULL,
waiting_reason='', finished_at=NULL, event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='paused' RETURNING event_seq`, taskID, taskOwnerID).Scan(&sequence)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "task state changed while resuming")
			}
			if err != nil {
				return fmt.Errorf("resume paused task: %w", err)
			}
			if err := insertTaskStatusEvent(ctx, tx, taskID, sequence, task.StatusQueued, action, requestIDToUse); err != nil {
				return err
			}
		}
	}

	taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: taskOwnerID})
	if err != nil {
		return fmt.Errorf("read task after action: %w", err)
	}
	var unsettled []string
	if taskRow.Status == string(task.StatusPausing) || taskRow.Status == string(task.StatusCancelling) {
		stop, operationIDs, err := loadTaskStopState(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if stop != nil && stop.ID == requestIDToUse && stop.Status == task.StopRequestPending {
			unsettled = operationIDs
		}
	}
	*result = app.TaskActionResult{Task: rowTaskDomain(taskRow), Action: action, UnsettledOperationIDs: unsettled}
	return nil
}

// queueTaskStopInTx publishes the ordinary Task stop request after the caller
// has locked the Task and checked its lease version and allowed status.
func queueTaskStopInTx(ctx context.Context, tx pgx.Tx, taskID, taskOwnerID string, action task.Action, status task.Status, requestID string) error {
	if action == task.ActionCancel && status == task.StatusPaused {
		// Keep cancellation recoverable if a prior incomplete pause row is
		// present; normal finalized pauses already mark it completed.
		if _, err := tx.Exec(ctx, `UPDATE task_stop_requests SET status='completed', lease_owner='', lease_expires_at=NULL,
completed_at=clock_timestamp(), updated_at=clock_timestamp()
WHERE task_id=$1 AND action='pause' AND status='pending'`, taskID); err != nil {
			return fmt.Errorf("complete paused stop request before cancellation: %w", err)
		}
	}
	var safeAfter time.Time
	err := tx.QueryRow(ctx, `SELECT GREATEST(
COALESCE(runtime_lease_safe_after, '-infinity'::timestamptz),
COALESCE(lease_expires_at, '-infinity'::timestamptz), clock_timestamp())
FROM tasks WHERE id=$1`, taskID).Scan(&safeAfter)
	if err != nil {
		return fmt.Errorf("compute task stop safe_after: %w", err)
	}
	targetStatus := task.StatusPausing
	if action == task.ActionCancel {
		targetStatus = task.StatusCancelling
		if err := cancelPendingTaskRequest(ctx, tx, taskID); err != nil {
			return err
		}
	}
	if err := closeTaskActiveTimeIntervalInTx(ctx, tx, taskID, nil); err != nil {
		return err
	}
	var sequence int64
	err = tx.QueryRow(ctx, `UPDATE tasks SET status=$3, lease_version=lease_version+1,`+taskSettleActiveTimeAndClearAssignment+`, lease_owner='', lease_expires_at=NULL,
waiting_reason='', finished_at=NULL, event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status=$4 RETURNING event_seq`,
		taskID, taskOwnerID, string(targetStatus), string(status)).Scan(&sequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "task state changed while applying the action")
	}
	if err != nil {
		return fmt.Errorf("begin task stop transition: %w", err)
	}
	if err := interruptAssistantMessageSnapshot(ctx, tx, taskID, "", true); err != nil {
		return err
	}
	// Fence any in-flight MCP result before the stop request becomes
	// visible. The Task row is already locked, matching MCP result
	// settlement's Task-before-operation lock order.
	if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET cancel_requested=true, updated_at=clock_timestamp()
WHERE task_id=$1 AND status='dispatched' AND cancel_requested=false`, taskID); err != nil {
		return fmt.Errorf("request cancellation of in-flight MCP operations during task stop: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_stop_requests (id, task_id, action, status, safe_after)
VALUES ($1,$2,$3,'pending',$4)`, requestID, taskID, string(action), safeAfter); err != nil {
		return fmt.Errorf("persist task stop request: %w", err)
	}
	if err := insertTaskStatusEvent(ctx, tx, taskID, sequence, targetStatus, action, requestID); err != nil {
		return err
	}
	if action == task.ActionCancel {
		if err := requestActiveTaskAgentChildCancellations(ctx, tx, taskID, taskOwnerID); err != nil {
			return err
		}
		if err := settleStoppedCurrentTaskAgentChildrenIfProven(ctx, tx, taskID, taskOwnerID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ClaimNextTaskStop(ctx context.Context, worker string, leaseDuration time.Duration) (app.TaskStopClaim, bool, error) {
	if worker == "" || len(worker) > 255 || leaseDuration <= 0 {
		return app.TaskStopClaim{}, false, domain.InvalidArgument("lease", "worker and positive lease duration are required")
	}
	leaseMillis := leaseDuration.Milliseconds()
	if leaseMillis < stopLeaseMinMillis {
		leaseMillis = stopLeaseMinMillis
	}
	if leaseMillis > stopLeaseMaxMillis {
		return app.TaskStopClaim{}, false, domain.InvalidArgument("lease", "stop lease duration is too large")
	}
	var claim app.TaskStopClaim
	found := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var taskID, ownerID, requestID string
		var oldVersion int64
		err := tx.QueryRow(ctx, `SELECT t.id, t.owner_id, sr.id, sr.lease_version
FROM tasks AS t JOIN task_stop_requests AS sr ON sr.task_id=t.id
WHERE t.status IN ('pausing','cancelling') AND sr.status='pending'
  AND sr.next_attempt_at <= clock_timestamp()
  AND (sr.lease_expires_at IS NULL OR sr.lease_expires_at <= clock_timestamp())
ORDER BY sr.next_attempt_at, sr.created_at, sr.id
LIMIT 1 FOR UPDATE OF t SKIP LOCKED`).Scan(&taskID, &ownerID, &requestID, &oldVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim next task stop request: %w", err)
		}
		if oldVersion == math.MaxInt64 {
			return domain.NewError(domain.CodeInvalidState, "task stop lease version is exhausted")
		}
		var row task.StopRequest
		var leaseExpiresAt *time.Time
		err = tx.QueryRow(ctx, `UPDATE task_stop_requests SET lease_owner=$2, lease_version=lease_version+1,
lease_expires_at=clock_timestamp()+($3::bigint * interval '1 millisecond'), attempts=attempts+1, updated_at=clock_timestamp()
WHERE id=$1 AND status='pending' AND (lease_expires_at IS NULL OR lease_expires_at <= clock_timestamp())
RETURNING id, task_id, action, status, safe_after, lease_owner, lease_version, lease_expires_at, created_at, updated_at`,
			requestID, worker, leaseMillis).Scan(&row.ID, &row.TaskID, &row.Action, &row.Status, &row.SafeAfter,
			&row.LeaseOwner, &row.LeaseVersion, &leaseExpiresAt, &row.CreatedAt, &row.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("persist task stop worker lease: %w", err)
		}
		row.LeaseExpiresAt = leaseExpiresAt
		// A prepared connector call has not crossed the external side-effect
		// boundary. Cancel it while holding the Task lock so a stale worker cannot
		// dispatch it after this stop request has fenced the Task lease.
		if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET status='cancelled', updated_at=clock_timestamp()
WHERE task_id=$1 AND status='prepared'`, taskID); err != nil {
			return fmt.Errorf("cancel prepared MCP connector operations during task stop: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET cancel_requested=true, updated_at=clock_timestamp()
WHERE task_id=$1 AND status='dispatched' AND cancel_requested=false`, taskID); err != nil {
			return fmt.Errorf("request cancellation of dispatched MCP connector operations during stop recovery: %w", err)
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
		if err != nil {
			return fmt.Errorf("read task for stop worker: %w", err)
		}
		operations, err := s.listStopOperations(ctx, tx, taskID)
		if err != nil {
			return err
		}
		claim = app.TaskStopClaim{Task: rowTaskDomain(taskRow), Request: row, Operations: operations}
		found = true
		return nil
	})
	return claim, found, err
}

func (s *Store) RenewTaskStopClaim(ctx context.Context, taskID, stopID, worker string, version int64, leaseDuration time.Duration) error {
	leaseMillis, err := validStopClaimLease(taskID, stopID, worker, version, leaseDuration)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockStopClaimTask(ctx, tx, taskID); err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `UPDATE task_stop_requests SET lease_expires_at=clock_timestamp()+($5::bigint * interval '1 millisecond'),
updated_at=clock_timestamp()
WHERE task_id=$1 AND id=$2 AND status='pending' AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at > clock_timestamp()
AND EXISTS (SELECT 1 FROM tasks WHERE id=$1 AND status IN ('pausing','cancelling'))`, taskID, stopID, worker, version, leaseMillis)
		if err != nil {
			return fmt.Errorf("renew task stop worker lease: %w", err)
		}
		if command.RowsAffected() != 1 {
			return stopClaimConflict()
		}
		return nil
	})
}

func (s *Store) SettleTaskStopOperation(ctx context.Context, taskID, stopID, worker string, version int64, operationID string, status task.OperationStatus, result string, requireSafeAfter bool) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidTaskActionID(stopID) || worker == "" || len(worker) > 255 || version < 1 || !domain.ValidOperationID(operationID) ||
		(status != task.OperationCancelled && status != task.OperationSucceeded && status != task.OperationFailed) || len(result) > 8192 {
		return domain.InvalidArgument("operation", "task stop operation settlement fields are invalid")
	}
	if requireSafeAfter && status != task.OperationCancelled {
		return domain.InvalidArgument("operation", "safe-after confirmation only applies to cancellation")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockStopClaimTask(ctx, tx, taskID); err != nil {
			return err
		}
		if err := requireStopClaim(ctx, tx, taskID, stopID, worker, version); err != nil {
			return err
		}
		var operation task.Operation
		operation, err := s.loadOperationByID(ctx, tx, taskID, operationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "task operation not found")
		}
		if err != nil {
			return fmt.Errorf("read operation for stop settlement: %w", err)
		}
		if requireSafeAfter {
			var safeAfterReached bool
			err := tx.QueryRow(ctx, `SELECT safe_after <= clock_timestamp() FROM task_stop_requests
WHERE task_id=$1 AND id=$2 AND status='pending' AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at > clock_timestamp()
FOR SHARE`, taskID, stopID, worker, version).Scan(&safeAfterReached)
			if errors.Is(err, pgx.ErrNoRows) {
				return stopClaimConflict()
			}
			if err != nil {
				return fmt.Errorf("check database safe_after before operation cancellation: %w", err)
			}
			if !safeAfterReached {
				return domain.NewError(domain.CodeConflict, "runtime operation not-found cannot be accepted before safe_after")
			}
		}
		if operation.Status == status {
			if operation.Result == result {
				return nil
			}
			return domain.NewError(domain.CodeConflict, "operation settlement result changed")
		}
		if operation.Status != task.OperationPrepared && operation.Status != task.OperationDispatched && operation.Status != task.OperationUnknown {
			return domain.NewError(domain.CodeConflict, "task operation is already settled")
		}
		if operation.Status == task.OperationPrepared && status != task.OperationCancelled {
			return domain.NewError(domain.CodeConflict, "a prepared operation can only be cancelled")
		}
		if !task.CanTransitionOperation(operation.Status, status) {
			return domain.NewError(domain.CodeConflict, "task operation cannot be settled to the requested status")
		}
		var ownerID string
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM tasks WHERE id=$1`, taskID).Scan(&ownerID); err != nil {
			return fmt.Errorf("read task owner for stopped operation: %w", err)
		}
		envelope, err := s.encodeOperationResult(operationResultIdentity{Kind: operationResultKindHost, OwnerID: ownerID,
			TaskID: taskID, OperationID: operation.ID, OperationKey: operation.Key, RequestHash: operation.RequestHash}, result)
		if err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `UPDATE task_operations SET status=$3, result=$4, result_format=$6, result_ciphertext=$7, result_sha256=$8, updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND status=$5`, operation.ID, taskID, string(status), envelope.Legacy, string(operation.Status),
			envelope.Format, envelope.Ciphertext, envelope.SHA256)
		if err != nil {
			return fmt.Errorf("persist stopped operation settlement: %w", err)
		}
		if command.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "task operation changed while settling")
		}
		payload, err := json.Marshal(map[string]any{"operation_id": operation.ID, "operation_key": operation.Key,
			"previous_status": string(operation.Status), "status": string(status), "stop_request_id": stopID})
		if err != nil {
			return fmt.Errorf("encode stopped operation event: %w", err)
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, taskID)
		if err != nil {
			return err
		}
		return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.operation", Payload: payload})
	})
}

func (s *Store) CompleteTaskStop(ctx context.Context, taskID, stopID, worker string, version int64) (task.Task, error) {
	if !domain.ValidTaskID(taskID) || !domain.ValidTaskActionID(stopID) || worker == "" || len(worker) > 255 || version < 1 {
		return task.Task{}, domain.InvalidArgument("stop_request", "task stop completion fields are invalid")
	}
	var result task.Task
	var deferredConflict error
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockStopClaimTask(ctx, tx, taskID); err != nil {
			return err
		}
		var action task.Action
		var safeAfter time.Time
		if err := tx.QueryRow(ctx, `SELECT action, safe_after FROM task_stop_requests
WHERE task_id=$1 AND id=$2 AND status='pending' AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at > clock_timestamp()
FOR UPDATE`, taskID, stopID, worker, version).Scan(&action, &safeAfter); errors.Is(err, pgx.ErrNoRows) {
			return stopClaimConflict()
		} else if err != nil {
			return fmt.Errorf("lock task stop request for completion: %w", err)
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return fmt.Errorf("read database time for task stop: %w", err)
		}
		if now.Before(safeAfter) {
			conflict := domain.NewError(domain.CodeConflict, "task stop is not yet safe to finalize")
			conflict.Details["safe_after"] = safeAfter
			return conflict
		}
		// At safe_after, a dispatched connector call can no longer be proven to
		// have a live call manager. Preserve its uncertain outcome and reject any
		// late result instead of claiming safe cancellation or replaying the call.
		if err := s.markDispatchedMCPUnknownForStop(ctx, tx, taskID); err != nil {
			return fmt.Errorf("mark dispatched MCP connector operations unknown during task stop: %w", err)
		}
		var activeCount int64
		if err := countUnsettledTaskOperations(ctx, tx, taskID, &activeCount); err != nil {
			return fmt.Errorf("count unsettled task operations: %w", err)
		}
		if activeCount != 0 {
			conflict := domain.NewError(domain.CodeConflict, "task stop is not yet safe to finalize")
			conflict.Details["unsettled_operations"] = activeCount
			conflict.Details["safe_after"] = safeAfter
			deferredConflict = conflict
			return nil
		}
		var agentStopUnconfirmed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
	SELECT 1 FROM task_agent_instances WHERE task_id=$1 AND state <> 'stopped'
) OR EXISTS (
	SELECT 1 FROM tasks t
	LEFT JOIN task_agent_instances i ON i.task_id=t.id AND i.agent_generation=t.agent_generation AND i.agent_instance_id=t.agent_instance_id
	WHERE t.id=$1 AND t.agent_instance_id <> '' AND (i.task_id IS NULL OR i.state <> 'stopped')
)`, taskID).Scan(&agentStopUnconfirmed); err != nil {
			return fmt.Errorf("check active task agent before stop finalization: %w", err)
		}
		if agentStopUnconfirmed {
			deferredConflict = domain.NewError(domain.CodeConflict, "task agent stop is unconfirmed")
			return nil
		}
		var status, ownerID, workspaceID, workspaceOwnerID, waitingReason string
		var workspaceCheckpointRevision int64
		if err := tx.QueryRow(ctx, `SELECT status, owner_id, COALESCE(workspace_id,''), COALESCE(workspace_owner_id,owner_id), COALESCE(workspace_checkpoint_revision,-1), waiting_reason
FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&status, &ownerID, &workspaceID, &workspaceOwnerID, &workspaceCheckpointRevision, &waitingReason); err != nil {
			return fmt.Errorf("read task status for stop completion: %w", err)
		}
		if action == task.ActionPause && waitingReason == "project_recovery_unavailable" {
			var unconfirmed bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_instances
WHERE task_id=$1 AND (state<>'stopped' OR (guardian_task_stop_ack_required AND guardian_stop_acknowledged_at IS NULL)
 OR NOT ((stop_receipt IS NOT NULL AND stop_receipt_digest=sha256(stop_receipt)) IS TRUE
      OR (guardian_stop_attestation IS NOT NULL AND guardian_stop_attestation_digest=sha256(guardian_stop_attestation)) IS TRUE)))`, taskID).Scan(&unconfirmed); err != nil {
				return fmt.Errorf("check project recovery Agent stop evidence: %w", err)
			}
			if unconfirmed {
				deferredConflict = domain.NewError(domain.CodeConflict, "project recovery Agent stop evidence is unconfirmed")
				return nil
			}
		}
		workspaceInputChanged := false
		if action == task.ActionPause && waitingReason != "project_recovery_unavailable" && workspaceID != "" && workspaceCheckpointRevision >= 0 {
			changed, err := taskWorkspaceInputChanged(ctx, tx, workspaceOwnerID, workspaceID, workspaceCheckpointRevision)
			if err != nil {
				return err
			}
			workspaceInputChanged = changed || waitingReason == "workspace_input_changed"
		}
		target := task.StatusPaused
		if action == task.ActionCancel {
			target = task.StatusCancelled
		} else if waitingReason == "project_recovery_unavailable" {
			target = task.StatusWaitingUser
		}
		expected := task.StatusPausing
		if action == task.ActionCancel {
			expected = task.StatusCancelling
		}
		if status != string(expected) {
			return domain.NewError(domain.CodeConflict, "task status changed before stop finalization")
		}
		if action == task.ActionCancel {
			if err := settleCancelledTaskToolSteps(ctx, tx, taskID); err != nil {
				return err
			}
		}
		var sequence int64
		err := tx.QueryRow(ctx, `UPDATE tasks SET status=$2, lease_owner='', lease_expires_at=NULL,
waiting_reason=CASE WHEN $4 THEN 'workspace_input_changed' ELSE waiting_reason END,
finished_at=CASE WHEN $2='cancelled' THEN clock_timestamp() ELSE NULL END,
event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND status=$3 RETURNING event_seq`, taskID, string(target), string(expected), workspaceInputChanged).Scan(&sequence)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "task status changed before stop finalization")
		}
		if err != nil {
			return fmt.Errorf("finalize task stop state: %w", err)
		}
		command, err := tx.Exec(ctx, `UPDATE task_stop_requests SET status='completed', lease_owner='', lease_expires_at=NULL,
completed_at=clock_timestamp(),
next_attempt_at=clock_timestamp(), updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND status='pending'`, stopID, taskID)
		if err != nil {
			return fmt.Errorf("persist completed task stop request: %w", err)
		}
		if command.RowsAffected() != 1 {
			return stopClaimConflict()
		}
		if target == task.StatusWaitingUser {
			payload, err := json.Marshal(map[string]string{"status": "waiting_user", "reason": "project_recovery_unavailable",
				"message": "项目任务的权限或原始上下文已变化，无法安全恢复；请重新发送消息。"})
			if err != nil {
				return fmt.Errorf("encode project recovery waiting event: %w", err)
			}
			if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.waiting_user", Payload: payload}); err != nil {
				return err
			}
		} else if err := insertTaskStatusEvent(ctx, tx, taskID, sequence, target, action, stopID); err != nil {
			return err
		}
		if target == task.StatusCancelled {
			if err := enqueueTaskTerminalDeliveryInTx(ctx, tx, taskID, sequence, "task.status"); err != nil {
				return err
			}
		}
		if action == task.ActionPause && workspaceInputChanged {
			if err := insertWorkspaceInputChangedEvent(ctx, tx, taskID); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM tasks WHERE id=$1`, taskID).Scan(&ownerID); err != nil {
			return fmt.Errorf("read task owner after stop: %w", err)
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
		if err != nil {
			return fmt.Errorf("read finalized task: %w", err)
		}
		result = rowTaskDomain(row)
		return nil
	})
	if err != nil {
		return task.Task{}, err
	}
	if deferredConflict != nil {
		return task.Task{}, deferredConflict
	}
	return result, nil
}

// Stop completion can report cancellation only when durable evidence proves
// that the exact call did not cross its dispatch boundary. Other interrupted
// tool calls retain an unknown outcome, including legacy unbound activities.
func settleCancelledTaskToolSteps(ctx context.Context, tx pgx.Tx, taskID string) error {
	rows, err := tx.Query(ctx, `SELECT id,sequence,status,title,COALESCE(tool_call_key,''),COALESCE(tool_name,''),task_revision,request_digest
FROM task_steps WHERE task_id=$1 AND kind='tool' AND status IN ('queued','running','waiting_user')
ORDER BY sequence FOR UPDATE`, taskID)
	if err != nil {
		return fmt.Errorf("lock interrupted task tool steps: %w", err)
	}
	type interruptedStep struct {
		id, status, title, callID, toolName string
		sequence                            int64
		revision                            *int64
		digest                              []byte
	}
	var steps []interruptedStep
	for rows.Next() {
		var step interruptedStep
		if err := rows.Scan(&step.id, &step.sequence, &step.status, &step.title, &step.callID, &step.toolName, &step.revision, &step.digest); err != nil {
			rows.Close()
			return fmt.Errorf("read interrupted task tool step: %w", err)
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate interrupted task tool steps: %w", err)
	}
	rows.Close()

	for _, step := range steps {
		status, summary := task.StepUnknown, "The task stopped before this tool result could be confirmed."
		if step.callID != "" && step.toolName != "" && step.revision != nil && len(step.digest) == 32 {
			key := app.AgentOperationKey(step.callID)
			var matchingSteps, operations int64
			var cancelledMCP, cancelledHost, cancelledApproval, unconsumedRetry bool
			err := tx.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM task_steps WHERE task_id=$1 AND tool_call_key=$3),
  (SELECT count(*) FROM task_operations WHERE task_id=$1 AND (operation_key=$2 OR call_id=$3)) +
  (SELECT count(*) FROM task_mcp_connector_operations WHERE task_id=$1 AND (operation_key=$2 OR call_id=$3)) +
  (SELECT count(*) FROM task_hub_operations WHERE task_id=$1 AND operation_key=$2) +
  (SELECT count(*) FROM task_workspace_publish_receipts WHERE task_id=$1 AND (operation_key=$2 OR call_id=$3)),
  EXISTS (SELECT 1 FROM task_mcp_connector_operations WHERE task_id=$1 AND operation_key=$2 AND call_id=$3
    AND task_revision=$4 AND tool_name=$5 AND request_hash=$6 AND status='cancelled'),
  EXISTS (SELECT 1 FROM task_operations op WHERE op.task_id=$1 AND op.operation_key=$2 AND op.call_id=$3
    AND op.task_revision=$4 AND op.tool_name=$5 AND op.request_hash=$6 AND op.status='cancelled'
    AND EXISTS (SELECT 1 FROM task_events e WHERE e.task_id=$1 AND e.event_type='task.operation'
      AND e.payload->>'operation_id'=op.id AND e.payload->>'status'='cancelled' AND e.payload->>'previous_status'='prepared')),
  EXISTS (SELECT 1 FROM task_pending_requests p JOIN tasks t ON t.id=p.task_id
    WHERE p.task_id=$1 AND p.call_id=$3 AND p.task_revision=$4 AND p.tool_name=$5
      AND p.status='cancelled' AND p.decision='' AND COALESCE(p.media_preview_operation_id,'')=''
      AND t.current_step=$7 AND $8='waiting_user'),
  EXISTS (SELECT 1 FROM task_step_retry_intents r WHERE r.task_id=$1 AND r.attempt_step_id=$7
    AND r.retry_call_id=$3 AND r.task_revision=$4 AND r.tool_name=$5 AND r.request_digest=$6
    AND r.agent_session_id=(SELECT agent_session_id FROM task_steps WHERE task_id=$1 AND id=$7)
    AND r.state='pending' AND $8='queued')`, taskID, key, step.callID, *step.revision, step.toolName,
				step.digest, step.id, step.status).Scan(&matchingSteps, &operations, &cancelledMCP, &cancelledHost,
				&cancelledApproval, &unconsumedRetry)
			if err != nil {
				return fmt.Errorf("check interrupted task tool evidence: %w", err)
			}
			if matchingSteps == 1 && ((operations == 1 && (cancelledMCP || cancelledHost)) ||
				(operations == 0 && (cancelledApproval || unconsumedRetry))) {
				status, summary = task.StepCancelled, "The task was stopped before this tool call was dispatched."
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE task_steps SET status=$3,phase=$3,summary=$4,failure_reason=NULL,retryable=false
WHERE task_id=$1 AND id=$2`, taskID, step.id, string(status), summary); err != nil {
			return fmt.Errorf("settle interrupted task tool step: %w", err)
		}
		payload, err := json.Marshal(map[string]any{"step_id": step.id, "sequence": step.sequence, "kind": "tool",
			"status": string(status), "phase": string(status), "title": step.title, "summary": summary})
		if err != nil {
			return fmt.Errorf("encode interrupted task tool step event: %w", err)
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.step", Payload: payload}); err != nil {
			return err
		}
	}
	return nil
}

// ReconcileStaleWorkspaceTasks fences tasks that were submitted against an
// older Workspace revision and routes them through the existing safe-stop flow.
func (s *Store) ReconcileStaleWorkspaceTasks(ctx context.Context) error {
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT t.id, t.owner_id, t.workspace_id, COALESCE(t.workspace_owner_id,t.owner_id), t.workspace_checkpoint_revision,
t.status, t.waiting_reason
FROM tasks t JOIN workspaces w ON w.id=t.workspace_id
WHERE t.workspace_checkpoint_revision IS NOT NULL
  AND (w.state <> 'ready' OR w.deleted_at IS NOT NULL OR w.owner_id IS DISTINCT FROM t.workspace_owner_id
       OR w.revision <> t.workspace_checkpoint_revision)
  AND t.status IN ('queued','running','waiting_user','paused')
  AND NOT (t.status='paused' AND t.waiting_reason='workspace_input_changed')
ORDER BY t.updated_at, t.id LIMIT 100 FOR UPDATE OF t SKIP LOCKED`)
		if err != nil {
			return fmt.Errorf("list tasks with stale Workspace inputs: %w", err)
		}
		type staleTask struct {
			id, ownerID, workspaceID, workspaceOwnerID, status, waitingReason string
			workspaceCheckpointRevision                                       int64
		}
		stale := make([]staleTask, 0)
		for rows.Next() {
			var item staleTask
			if err := rows.Scan(&item.id, &item.ownerID, &item.workspaceID, &item.workspaceOwnerID, &item.workspaceCheckpointRevision,
				&item.status, &item.waitingReason); err != nil {
				rows.Close()
				return fmt.Errorf("read task with stale Workspace input: %w", err)
			}
			stale = append(stale, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate tasks with stale Workspace inputs: %w", err)
		}
		rows.Close()

		for _, item := range stale {
			changed, err := taskWorkspaceInputChanged(ctx, tx, item.workspaceOwnerID, item.workspaceID, item.workspaceCheckpointRevision)
			if err != nil {
				return err
			}
			if !changed {
				continue
			}
			if item.status == string(task.StatusPaused) {
				var sequence int64
				err := tx.QueryRow(ctx, `UPDATE tasks SET waiting_reason='workspace_input_changed', event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND status='paused' RETURNING event_seq`, item.id).Scan(&sequence)
				if err != nil {
					return fmt.Errorf("mark paused task as requiring a new Workspace input: %w", err)
				}
				if err := insertTaskStatusEvent(ctx, tx, item.id, sequence, task.StatusPaused, task.ActionPause, ""); err != nil {
					return err
				}
				if err := insertWorkspaceInputChangedEvent(ctx, tx, item.id); err != nil {
					return err
				}
				continue
			}
			if item.status == string(task.StatusWaitingUser) {
				if err := cancelPendingTaskRequest(ctx, tx, item.id); err != nil {
					return err
				}
			}
			var safeAfter time.Time
			if err := tx.QueryRow(ctx, `SELECT GREATEST(
COALESCE(runtime_lease_safe_after, '-infinity'::timestamptz),
COALESCE(lease_expires_at, '-infinity'::timestamptz), clock_timestamp())
FROM tasks WHERE id=$1`, item.id).Scan(&safeAfter); err != nil {
				return fmt.Errorf("compute stale Workspace task stop safe_after: %w", err)
			}
			if err := closeTaskActiveTimeIntervalInTx(ctx, tx, item.id, nil); err != nil {
				return err
			}
			var sequence int64
			err = tx.QueryRow(ctx, `UPDATE tasks SET status='pausing', lease_version=lease_version+1,`+taskSettleActiveTimeAndClearAssignment+`, lease_owner='', lease_expires_at=NULL,
waiting_reason='workspace_input_changed', finished_at=NULL, event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND status=$2 RETURNING event_seq`, item.id, item.status).Scan(&sequence)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("fence task with stale Workspace input: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET cancel_requested=true, updated_at=clock_timestamp()
WHERE task_id=$1 AND status='dispatched' AND cancel_requested=false`, item.id); err != nil {
				return fmt.Errorf("cancel task MCP operations after Workspace input changed: %w", err)
			}
			stopID, err := domain.NewTaskActionID()
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO task_stop_requests (id, task_id, action, status, safe_after)
VALUES ($1,$2,'pause','pending',$3)`, stopID, item.id, safeAfter); err != nil {
				return fmt.Errorf("persist stale Workspace task stop: %w", err)
			}
			if err := insertTaskStatusEvent(ctx, tx, item.id, sequence, task.StatusPausing, task.ActionPause, stopID); err != nil {
				return err
			}
		}
		return nil
	})
}

func taskWorkspaceInputChanged(ctx context.Context, tx pgx.Tx, ownerID, workspaceID string, checkpointRevision int64) (bool, error) {
	var currentRevision int64
	var state string
	err := tx.QueryRow(ctx, `SELECT revision, state FROM workspaces WHERE id=$1 AND owner_id=$2`, workspaceID, ownerID).
		Scan(&currentRevision, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read current Workspace revision for task: %w", err)
	}
	return state != "ready" || currentRevision != checkpointRevision, nil
}

func insertWorkspaceInputChangedEvent(ctx context.Context, tx pgx.Tx, taskID string) error {
	sequence, err := incrementTaskEventSequence(ctx, tx, taskID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{"reason": "workspace_input_changed"})
	if err != nil {
		return fmt.Errorf("encode Workspace input change event: %w", err)
	}
	return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.waiting_user", Payload: payload})
}

func (s *Store) ReleaseTaskStopClaim(ctx context.Context, taskID, stopID, worker string, version int64, retryAfter time.Duration) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidTaskActionID(stopID) || worker == "" || len(worker) > 255 || version < 1 || retryAfter < 0 || retryAfter > 24*time.Hour {
		return domain.InvalidArgument("retry_after", "task stop retry delay is out of range")
	}
	retryMillis := retryAfter.Milliseconds()
	if retryMillis < 1 {
		retryMillis = 1
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockStopClaimTask(ctx, tx, taskID); err != nil {
			return err
		}
		var safeAfter time.Time
		if err := tx.QueryRow(ctx, `SELECT safe_after FROM task_stop_requests WHERE task_id=$1 AND id=$2 AND status='pending'
AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at > clock_timestamp() FOR UPDATE`, taskID, stopID, worker, version).Scan(&safeAfter); errors.Is(err, pgx.ErrNoRows) {
			return stopClaimConflict()
		} else if err != nil {
			return fmt.Errorf("lock task stop request for release: %w", err)
		}
		var activeCount int64
		if err := countUnsettledTaskOperations(ctx, tx, taskID, &activeCount); err != nil {
			return fmt.Errorf("count unsettled task operations before release: %w", err)
		}
		command, err := tx.Exec(ctx, `UPDATE task_stop_requests SET lease_owner='', lease_expires_at=NULL,
next_attempt_at=GREATEST(clock_timestamp()+($5::bigint * interval '1 millisecond'), CASE WHEN $6=0 THEN $7 ELSE clock_timestamp() END),
updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND status='pending' AND lease_owner=$3 AND lease_version=$4`,
			stopID, taskID, worker, version, retryMillis, activeCount, safeAfter)
		if err != nil {
			return fmt.Errorf("release task stop worker lease: %w", err)
		}
		if command.RowsAffected() != 1 {
			return stopClaimConflict()
		}
		return nil
	})
}

func loadTaskStopState(ctx context.Context, tx pgx.Tx, taskID string) (*task.StopRequest, []string, error) {
	var request task.StopRequest
	var expiresAt *time.Time
	err := tx.QueryRow(ctx, `SELECT id, task_id, action, status, safe_after, lease_owner, lease_version,
lease_expires_at, created_at, updated_at FROM task_stop_requests WHERE task_id=$1
ORDER BY created_at DESC, id DESC LIMIT 1`, taskID).Scan(
		&request.ID, &request.TaskID, &request.Action, &request.Status, &request.SafeAfter,
		&request.LeaseOwner, &request.LeaseVersion, &expiresAt, &request.CreatedAt, &request.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read latest task stop request: %w", err)
	}
	request.LeaseExpiresAt = expiresAt
	if request.Status == task.StopRequestCompleted {
		return &request, []string{}, nil
	}
	ids, err := listUnsettledOperationIDs(ctx, tx, taskID)
	if err != nil {
		return nil, nil, err
	}
	return &request, ids, nil
}

func listUnsettledOperationIDs(ctx context.Context, tx pgx.Tx, taskID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM (
  SELECT id, operation_key FROM task_operations WHERE task_id=$1 AND status IN ('prepared','dispatched','unknown')
  UNION ALL
  SELECT id, operation_key FROM task_mcp_connector_operations WHERE task_id=$1 AND status IN ('prepared','dispatched')
) unsettled ORDER BY operation_key, id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list unsettled task operations: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read unsettled task operation id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unsettled task operations: %w", err)
	}
	return ids, nil
}

func countUnsettledTaskOperations(ctx context.Context, tx pgx.Tx, taskID string, count *int64) error {
	return tx.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM task_operations WHERE task_id=$1 AND status IN ('prepared','dispatched','unknown')) +
  (SELECT count(*) FROM task_mcp_connector_operations WHERE task_id=$1 AND status IN ('prepared','dispatched'))`, taskID).Scan(count)
}

func (s *Store) listStopOperations(ctx context.Context, tx pgx.Tx, taskID string) ([]task.Operation, error) {
	rows, err := tx.Query(ctx, `SELECT id, task_id, operation_key, request_hash, host_id, workspace_id, binding_version, input_revision, workspace_checkpoint_revision, runtime_generation,
runtime_instance_id, control_version, lease_version, runtime_lease_version, status, external_id, result,
result_format, result_ciphertext, result_sha256, (SELECT owner_id FROM tasks WHERE id=task_operations.task_id), created_at, updated_at
FROM task_operations WHERE task_id=$1 AND status IN ('prepared','dispatched','unknown') ORDER BY operation_key`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list task operations for stop: %w", err)
	}
	defer rows.Close()
	operations := make([]task.Operation, 0)
	for rows.Next() {
		var row sqlcgen.TaskOperation
		var envelope operationResultEnvelope
		var ownerID string
		if err := rows.Scan(&row.ID, &row.TaskID, &row.OperationKey, &row.RequestHash, &row.HostID,
			&row.WorkspaceID, &row.BindingVersion, &row.InputRevision, &row.WorkspaceCheckpointRevision, &row.RuntimeGeneration, &row.RuntimeInstanceID, &row.ControlVersion, &row.LeaseVersion,
			&row.RuntimeLeaseVersion, &row.Status, &row.ExternalID, &row.Result,
			&envelope.Format, &envelope.Ciphertext, &envelope.SHA256, &ownerID, &row.CreatedAt, &row.UpdatedAt); err != nil {
			return nil, fmt.Errorf("read task operation for stop: %w", err)
		}
		envelope.Legacy = row.Result
		row.Result, err = s.decodeOperationResult(operationResultIdentity{Kind: operationResultKindHost, OwnerID: ownerID,
			TaskID: row.TaskID, OperationID: row.ID, OperationKey: row.OperationKey, RequestHash: row.RequestHash}, envelope)
		if err != nil {
			return nil, fmt.Errorf("authenticate task operation for stop: %w", err)
		}
		operations = append(operations, taskOperationDomain(row))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task operations for stop: %w", err)
	}
	return operations, nil
}

func (s *Store) loadOperationByID(ctx context.Context, tx pgx.Tx, taskID, operationID string) (task.Operation, error) {
	var row sqlcgen.TaskOperation
	var envelope operationResultEnvelope
	var ownerID string
	err := tx.QueryRow(ctx, `SELECT id, task_id, operation_key, request_hash, host_id, workspace_id, binding_version, input_revision, workspace_checkpoint_revision, runtime_generation, runtime_instance_id,
control_version, lease_version, runtime_lease_version, status, external_id, result, result_format, result_ciphertext, result_sha256,
(SELECT owner_id FROM tasks WHERE id=task_operations.task_id), created_at, updated_at
FROM task_operations WHERE task_id=$1 AND id=$2`, taskID, operationID).Scan(
		&row.ID, &row.TaskID, &row.OperationKey, &row.RequestHash, &row.HostID, &row.WorkspaceID, &row.BindingVersion,
		&row.InputRevision, &row.WorkspaceCheckpointRevision, &row.RuntimeGeneration, &row.RuntimeInstanceID, &row.ControlVersion, &row.LeaseVersion, &row.RuntimeLeaseVersion,
		&row.Status, &row.ExternalID, &row.Result, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256, &ownerID, &row.CreatedAt, &row.UpdatedAt)
	if err != nil {
		return task.Operation{}, err
	}
	envelope.Legacy = row.Result
	row.Result, err = s.decodeOperationResult(operationResultIdentity{Kind: operationResultKindHost, OwnerID: ownerID,
		TaskID: row.TaskID, OperationID: row.ID, OperationKey: row.OperationKey, RequestHash: row.RequestHash}, envelope)
	if err != nil {
		return task.Operation{}, err
	}
	return taskOperationDomain(row), nil
}

func validRequestedAction(action task.Action, expected task.Status) bool {
	if !validTaskStatus(expected) {
		return false
	}
	switch action {
	case task.ActionPause:
		return expected == task.StatusQueued || expected == task.StatusRunning
	case task.ActionResume:
		return expected == task.StatusPaused
	case task.ActionCancel:
		return expected == task.StatusQueued || expected == task.StatusRunning || expected == task.StatusWaitingUser || expected == task.StatusPaused
	default:
		return false
	}
}

func actionAllowedFrom(action task.Action, status task.Status) bool {
	switch action {
	case task.ActionPause:
		return status == task.StatusQueued || status == task.StatusRunning
	case task.ActionResume:
		return status == task.StatusPaused
	case task.ActionCancel:
		return status == task.StatusQueued || status == task.StatusRunning || status == task.StatusWaitingUser || status == task.StatusPaused
	default:
		return false
	}
}

func insertTaskStatusEvent(ctx context.Context, tx pgx.Tx, taskID string, sequence int64, status task.Status, action task.Action, requestID string) error {
	payload, err := json.Marshal(map[string]string{"status": string(status), "action": string(action), "request_id": requestID})
	if err != nil {
		return fmt.Errorf("encode task action event: %w", err)
	}
	return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.status", Payload: payload})
}

func validStopClaimLease(taskID, stopID, worker string, version int64, duration time.Duration) (int64, error) {
	if !domain.ValidTaskID(taskID) || !domain.ValidTaskActionID(stopID) || worker == "" || len(worker) > 255 || version < 1 || duration <= 0 {
		return 0, domain.InvalidArgument("lease", "task, stop request, worker, version, and positive lease duration are required")
	}
	millis := duration.Milliseconds()
	if millis < stopLeaseMinMillis {
		millis = stopLeaseMinMillis
	}
	if millis > stopLeaseMaxMillis {
		return 0, domain.InvalidArgument("lease", "stop lease duration is too large")
	}
	return millis, nil
}

func lockStopClaimTask(ctx context.Context, tx pgx.Tx, taskID string) error {
	var locked string
	err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return missingTaskError()
	}
	if err != nil {
		return fmt.Errorf("lock task for stop worker action: %w", err)
	}
	return nil
}

func requireStopClaim(ctx context.Context, tx pgx.Tx, taskID, stopID, worker string, version int64) error {
	var valid bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_stop_requests sr JOIN tasks t ON t.id=sr.task_id
WHERE sr.task_id=$1 AND sr.id=$2 AND sr.status='pending' AND sr.lease_owner=$3 AND sr.lease_version=$4
AND sr.lease_expires_at > clock_timestamp() AND t.status IN ('pausing','cancelling'))`, taskID, stopID, worker, version).Scan(&valid)
	if err != nil {
		return fmt.Errorf("verify task stop worker lease: %w", err)
	}
	if !valid {
		return stopClaimConflict()
	}
	return nil
}

func stopClaimConflict() error {
	return domain.NewError(domain.CodeConflict, "task stop worker lease is stale")
}

var _ app.TaskActionStore = (*Store)(nil)
