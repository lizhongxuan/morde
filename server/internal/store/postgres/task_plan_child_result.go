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

func (s *Store) NeedsTaskPlanChildResult(ctx context.Context, fence app.AgentInstanceFence,
	childSessionID string, taskRevision int64) (bool, error) {
	if ctx == nil || fence.Validate() != nil || childSessionID == "" || childSessionID == fence.AgentSessionID || taskRevision < 0 {
		return false, domain.InvalidArgument("task_plan_child_result", "child result identity is invalid")
	}
	var needed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		var currentRevision, desiredRevision int64
		if err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision FROM tasks WHERE id=$1 AND owner_id=$2`,
			fence.TaskID, fence.OwnerID).Scan(&currentRevision, &desiredRevision); err != nil {
			return fmt.Errorf("read child result Task revision: %w", err)
		}
		if currentRevision != taskRevision || desiredRevision != taskRevision {
			return domain.NewError(domain.CodeConflict, "child result Task revision is stale")
		}
		plan, err := latestTaskPlan(ctx, tx, fence.TaskID, taskRevision)
		if err != nil || plan == nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_plan_step_execution_bindings b
JOIN task_plan_node_attempts a ON a.attempt_id=b.attempt_id AND a.task_id=b.task_id
JOIN task_agent_sessions child ON child.task_id=b.task_id AND child.owner_id=b.owner_id AND child.session_id=b.execution_id
WHERE b.task_id=$1 AND b.owner_id=$2 AND b.execution_kind='child_session' AND b.execution_id=$3
 AND b.agent_session_id=$4 AND b.task_revision=$5 AND b.plan_revision=$6 AND b.authorization_version=$7
 AND child.parent_session_id=$4 AND child.task_revision=$5 AND a.agent_session_id=$4)`, fence.TaskID, fence.OwnerID,
			childSessionID, fence.AgentSessionID, taskRevision, plan.Revision, fence.AuthorizationVersion).Scan(&needed); err != nil {
			return fmt.Errorf("find task plan child result requirement: %w", err)
		}
		return nil
	})
	return needed, err
}

// RecordTaskPlanChildResult stores only the identity and digest of a result
// that the Worker has verified from the encrypted child checkpoint. It never
// makes the child conclusion or the Task's verification verdict authoritative.
func (s *Store) RecordTaskPlanChildResult(ctx context.Context, receipt app.TaskPlanChildResultReceipt) (bool, error) {
	if ctx == nil || receipt.Fence.Validate() != nil || receipt.ParentSessionID != receipt.Fence.AgentSessionID ||
		receipt.ChildSessionID == "" || receipt.ChildSessionID == receipt.ParentSessionID || receipt.TaskRevision < 0 ||
		receipt.CheckpointThrough < 0 || len(receipt.CheckpointDigest) != 32 || receipt.ResultBytes < 1 ||
		receipt.ResultBytes > 1<<20 || len(receipt.ResultSHA256) != 32 {
		return false, domain.InvalidArgument("task_plan_child_result", "child result receipt is invalid")
	}
	var recorded bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, receipt.Fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, receipt.Fence, receipt.ParentSessionID); err != nil {
			return err
		}
		var currentRevision, desiredRevision int64
		if err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision FROM tasks WHERE id=$1 AND owner_id=$2`,
			receipt.Fence.TaskID, receipt.Fence.OwnerID).Scan(&currentRevision, &desiredRevision); err != nil {
			return fmt.Errorf("read child result Task revision: %w", err)
		}
		if currentRevision != receipt.TaskRevision || desiredRevision != receipt.TaskRevision {
			return domain.NewError(domain.CodeConflict, "child result Task revision is stale")
		}
		plan, err := latestTaskPlan(ctx, tx, receipt.Fence.TaskID, currentRevision)
		if err != nil || plan == nil {
			return err
		}
		var attemptID, attemptState string
		err = tx.QueryRow(ctx, `SELECT a.attempt_id,a.state FROM task_plan_step_execution_bindings b
JOIN task_plan_node_attempts a ON a.attempt_id=b.attempt_id AND a.task_id=b.task_id
JOIN task_agent_sessions child ON child.task_id=b.task_id AND child.owner_id=b.owner_id AND child.session_id=b.execution_id
JOIN task_steps child_step ON child_step.task_id=child.task_id AND child_step.id=child.step_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
 AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=$4
 AND checkpoint.through_seq=child.checkpoint_through_seq AND checkpoint.digest=child.checkpoint_digest
WHERE b.task_id=$1 AND b.owner_id=$2 AND b.execution_kind='child_session' AND b.execution_id=$3
 AND b.agent_session_id=$4 AND b.task_revision=$5 AND b.plan_revision=$6 AND b.authorization_version=$7
 AND child.parent_session_id=$4 AND child.task_revision=$5 AND child.cancel_requested_at IS NULL
 AND child_step.status='succeeded' AND child.checkpoint_through_seq=$8 AND child.checkpoint_digest=$9
 AND child.result_bytes=$10 AND child.result_sha256=$11
 AND a.owner_id=$2 AND a.task_revision=$5 AND a.plan_revision=$6 AND a.authorization_version=$7
 AND a.agent_session_id=$4 FOR UPDATE OF a`, receipt.Fence.TaskID, receipt.Fence.OwnerID, receipt.ChildSessionID,
			receipt.ParentSessionID, receipt.TaskRevision, plan.Revision, receipt.Fence.AuthorizationVersion,
			receipt.CheckpointThrough, receipt.CheckpointDigest, receipt.ResultBytes, receipt.ResultSHA256).
			Scan(&attemptID, &attemptState)
		if errors.Is(err, pgx.ErrNoRows) {
			// A legacy or no-plan child remains available through its existing
			// checkpoint, but is not evidence for the strict DAG contract.
			return nil
		}
		if err != nil {
			return fmt.Errorf("find authorized task plan child result: %w", err)
		}
		var storedThrough, storedBytes int64
		var storedCheckpoint, storedResult []byte
		err = tx.QueryRow(ctx, `SELECT checkpoint_through,checkpoint_digest,result_bytes,result_sha256
FROM task_plan_node_child_results WHERE attempt_id=$1 AND child_session_id=$2 FOR SHARE`, attemptID, receipt.ChildSessionID).
			Scan(&storedThrough, &storedCheckpoint, &storedBytes, &storedResult)
		if err == nil {
			if storedThrough != receipt.CheckpointThrough || storedBytes != receipt.ResultBytes ||
				!bytes.Equal(storedCheckpoint, receipt.CheckpointDigest) || !bytes.Equal(storedResult, receipt.ResultSHA256) {
				return domain.NewError(domain.CodeIdempotencyConflict, "child result receipt changed")
			}
			recorded = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read task plan child result receipt: %w", err)
		}
		if attemptState != "prepared" && attemptState != "running" {
			return domain.NewError(domain.CodeConflict, "child result attempt is not active")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_plan_node_child_results
(attempt_id,task_id,child_session_id,checkpoint_through,checkpoint_digest,result_bytes,result_sha256)
VALUES($1,$2,$3,$4,$5,$6,$7)`, attemptID, receipt.Fence.TaskID, receipt.ChildSessionID,
			receipt.CheckpointThrough, receipt.CheckpointDigest, receipt.ResultBytes, receipt.ResultSHA256); err != nil {
			return fmt.Errorf("record verified task plan child result: %w", err)
		}
		recorded = true
		return nil
	})
	return recorded, err
}

var _ app.TaskPlanChildResultReceiptStore = (*Store)(nil)
