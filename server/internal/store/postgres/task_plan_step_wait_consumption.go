package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// ConsumeTaskPlanStepWait reconciles a trusted Worker's verified receipt.
// The checkpoint, usage and receipt should normally commit together through
// SaveAgentCheckpoint to avoid leaving a partially applied result on a crash.
func (s *Store) ConsumeTaskPlanStepWait(ctx context.Context, input app.TaskPlanStepWaitConsumption) (bool, error) {
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		replayed, err = consumeTaskPlanStepWaitInTx(ctx, tx, input)
		return err
	})
	return replayed, err
}

// The verified checkpoint and this receipt can be committed in one transaction.
func consumeTaskPlanStepWaitInTx(ctx context.Context, tx pgx.Tx, input app.TaskPlanStepWaitConsumption) (bool, error) {
	if ctx == nil || tx == nil || input.Fence.Validate() != nil || input.TaskRevision < 0 || input.AttemptID == "" || input.WaitSequence < 1 ||
		!app.ValidDSHModelToolCallID(input.ChildSessionID) || !domain.ValidOperationID(input.EventID) ||
		input.CheckpointThrough < 0 || len(input.CheckpointDigest) != 32 || len(input.ResultDigest) != 32 {
		return false, domain.InvalidArgument("task_step_wait", "step wait consumption receipt is invalid")
	}
	var replayed bool
	err := func() error {
		if err := lockTaskPlanStepWaitFence(ctx, tx, input.Fence); err != nil {
			return err
		}
		var lockedAttempt string
		if err := tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_node_attempts WHERE attempt_id=$1 AND task_id=$2 AND owner_id=$3 FOR UPDATE`,
			input.AttemptID, input.Fence.TaskID, input.Fence.OwnerID).Scan(&lockedAttempt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "step wait Attempt is unavailable")
			}
			return err
		}
		var state, childID, callID, planStepID string
		var waitRevision, originalThrough, planRevision int64
		var admissionDigest []byte
		var eventID *string
		var consumedThrough *int64
		var consumedCheckpoint, consumedResult []byte
		err := tx.QueryRow(ctx, `SELECT w.state,w.child_session_id,w.call_id,w.task_revision,w.checkpoint_through_sequence,
w.plan_revision,w.plan_step_id,w.admission_digest,
w.consumed_event_id,w.consumed_checkpoint_through,w.consumed_checkpoint_digest,w.consumed_result_digest
FROM task_plan_step_waits w JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id AND a.task_id=w.task_id
JOIN tasks t ON t.id=w.task_id AND t.owner_id=w.owner_id
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.attempt_id=$3 AND w.wait_seq=$4
 AND w.authorization_version=$5 AND w.root_session_id=$6 AND w.agent_instance_id=$7 AND w.agent_generation=$8
 AND w.lease_owner=$9 AND w.lease_version=$10 AND w.resumed_lease_owner=$9 AND w.resumed_lease_version=$10
 AND a.state='running' AND a.agent_instance_id=$7 AND a.agent_generation=$8 AND a.lease_owner=$9 AND a.lease_version=$10
 AND t.current_revision=w.task_revision AND t.desired_revision=w.task_revision
 AND (w.state='consumed' OR w.business_deadline_at IS NULL OR w.business_deadline_at>clock_timestamp())
FOR UPDATE OF w`, input.Fence.TaskID, input.Fence.OwnerID, input.AttemptID, input.WaitSequence,
			input.Fence.AuthorizationVersion, input.Fence.AgentSessionID, input.Fence.AgentInstanceID, input.Fence.AgentGeneration,
			input.Fence.LeaseOwner, input.Fence.LeaseVersion).Scan(&state, &childID, &callID, &waitRevision, &originalThrough,
			&planRevision, &planStepID, &admissionDigest,
			&eventID, &consumedThrough, &consumedCheckpoint, &consumedResult)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "step wait consumption fence changed")
		}
		if err != nil {
			return fmt.Errorf("lock step wait for consumption: %w", err)
		}
		if waitRevision != input.TaskRevision || childID != input.ChildSessionID || input.CheckpointThrough <= originalThrough {
			return domain.NewError(domain.CodeConflict, "step wait consumption identity changed")
		}
		if state == "consumed" {
			if eventID == nil || *eventID != input.EventID || consumedThrough == nil || *consumedThrough != input.CheckpointThrough ||
				!bytes.Equal(consumedCheckpoint, input.CheckpointDigest) || !bytes.Equal(consumedResult, input.ResultDigest) {
				return domain.NewError(domain.CodeIdempotencyConflict, "step wait consumption changed on replay")
			}
			replayed = true
			return nil
		}
		if state != "ready" {
			return domain.NewError(domain.CodeConflict, "step wait is not ready")
		}
		var newerSourceChange bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_timer_receipts
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND event_type='source_changed' AND event_id<>$4)`,
			input.Fence.TaskID, input.TaskRevision, input.WaitSequence, input.EventID).Scan(&newerSourceChange); err != nil {
			return err
		}
		if newerSourceChange {
			conflict := domain.NewError(domain.CodeConflict, "step wait source changed before wake was checkpointed")
			conflict.Err = app.ErrTaskPlanStepWaitWakeSuperseded
			return conflict
		}
		plan, err := latestTaskPlan(ctx, tx, input.Fence.TaskID, input.TaskRevision)
		if err != nil {
			return err
		}
		if plan == nil || plan.Revision != planRevision || !planHasStep(*plan, planStepID) {
			return domain.NewError(domain.CodeConflict, "step wait plan changed")
		}
		if err := lockCurrentTaskPlanStepWaitWakeSource(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID,
			input.TaskRevision, input.WaitSequence, input.Fence.AuthorizationVersion, input.EventID); err != nil {
			return err
		}
		var proven bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_events event
WHERE event.task_id=$1 AND event.owner_id=$2 AND event.task_revision=$3 AND event.wait_seq=$4 AND event.event_id=$5)
AND EXISTS(SELECT 1 FROM task_agent_sessions child JOIN task_agent_checkpoints checkpoint
 ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id AND checkpoint.agent_session_id=child.session_id
 AND checkpoint.agent_root_session_id=$6 AND checkpoint.through_seq=child.checkpoint_through_seq AND checkpoint.digest=child.checkpoint_digest
WHERE child.task_id=$1 AND child.owner_id=$2 AND child.session_id=$7 AND child.parent_session_id=$6
 AND child.task_revision=$3 AND child.cancel_requested_at IS NULL AND child.checkpoint_through_seq=$8 AND child.checkpoint_digest=$9)`,
			input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, input.WaitSequence, input.EventID,
			input.Fence.AgentSessionID, input.ChildSessionID, input.CheckpointThrough, input.CheckpointDigest).Scan(&proven)
		if err != nil {
			return err
		}
		if !proven {
			return domain.NewError(domain.CodeConflict, "step wake receipt is not checkpointed")
		}
		operationKey := app.AgentOperationKey(callID)
		var usageState string
		err = tx.QueryRow(ctx, `SELECT usage.state FROM task_agent_tool_call_usage usage JOIN task_agent_tool_call_admissions admission
 ON admission.task_id=usage.task_id AND admission.owner_id=usage.owner_id AND admission.operation_key=usage.operation_key
WHERE usage.task_id=$1 AND usage.owner_id=$2 AND usage.operation_key=$3 AND usage.task_revision=$4
 AND usage.agent_session_id=$5 AND usage.request_digest=$6 AND admission.root_session_id=$7 AND admission.call_session_id=$5
 AND admission.agent_instance_id=$8 AND admission.agent_generation=$9 AND admission.through_sequence=$10
FOR UPDATE OF usage,admission`, input.Fence.TaskID, input.Fence.OwnerID, operationKey, input.TaskRevision,
			input.ChildSessionID, admissionDigest, input.Fence.AgentSessionID, input.Fence.AgentInstanceID,
			input.Fence.AgentGeneration, originalThrough).Scan(&usageState)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "step wait call admission changed")
		}
		if err != nil {
			return fmt.Errorf("lock step wait usage for settlement: %w", err)
		}
		if usageState != "reserved" && usageState != "dispatched" && usageState != "settled" {
			return domain.NewError(domain.CodeConflict, "step wait call requires reconciliation")
		}
		if _, err := transitionTaskAgentToolCallUsage(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID, operationKey,
			usageState, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceWorkerResult); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `UPDATE task_plan_step_waits SET state='consumed',consumed_event_id=$5,
consumed_checkpoint_through=$6,consumed_checkpoint_digest=$7,consumed_result_digest=$8,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND state='ready'`, input.Fence.TaskID,
			input.Fence.OwnerID, input.TaskRevision, input.WaitSequence, input.EventID, input.CheckpointThrough,
			input.CheckpointDigest, input.ResultDigest)
		if err != nil {
			return err
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "step wait changed before consumption")
		}
		if err := publishStepWaitIssueResolutionInTx(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, input.WaitSequence); err != nil {
			return err
		}
		return nil
	}()
	return replayed, err
}
