package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// ResolveTaskPlanChildWaitTarget reads only a directly delegated, background
// v1 child and its bound running Attempt under the active root fence. Later
// registration repeats these checks atomically with the original call digest.
func (s *Store) ResolveTaskPlanChildWaitTarget(ctx context.Context, fence app.AgentInstanceFence,
	childID string) (app.TaskPlanChildWaitTarget, error) {
	if ctx == nil || fence.Validate() != nil || !app.ValidDSHModelToolCallID(childID) || childID == fence.AgentSessionID {
		return app.TaskPlanChildWaitTarget{}, domain.InvalidArgument("task_step_wait", "step wait child identity is invalid")
	}
	var result app.TaskPlanChildWaitTarget
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockTaskPlanStepWaitFence(ctx, tx, fence); err != nil {
			return err
		}
		var revision, desired int64
		var contract int16
		if err := tx.QueryRow(ctx, `SELECT t.current_revision,t.desired_revision,
COALESCE((SELECT version FROM task_plan_dag_contracts WHERE task_id=t.id AND owner_id=t.owner_id),0)
FROM tasks t WHERE t.id=$1 AND t.owner_id=$2`, fence.TaskID, fence.OwnerID).Scan(&revision, &desired, &contract); err != nil {
			return err
		}
		if revision != desired || contract != 1 {
			return domain.NewError(domain.CodeConflict, "step wait Task contract is unavailable")
		}
		plan, err := latestTaskPlan(ctx, tx, fence.TaskID, revision)
		if err != nil {
			return err
		}
		if plan == nil {
			return domain.NewError(domain.CodeConflict, "step wait plan is unavailable")
		}
		rows, err := tx.Query(ctx, `SELECT a.task_revision,a.plan_revision,a.plan_step_id,a.attempt_id,
child.session_id,child.checkpoint_through_seq,child.checkpoint_digest
FROM task_agent_sessions child JOIN task_steps step ON step.task_id=child.task_id AND step.id=child.step_id
JOIN task_plan_step_execution_bindings binding ON binding.task_id=child.task_id AND binding.owner_id=child.owner_id
 AND binding.execution_kind='child_session' AND binding.execution_id=child.session_id
JOIN task_plan_node_attempts a ON a.attempt_id=binding.attempt_id AND a.task_id=binding.task_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
 AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=$4
 AND checkpoint.through_seq=child.checkpoint_through_seq AND checkpoint.digest=child.checkpoint_digest
WHERE child.task_id=$1 AND child.owner_id=$2 AND child.session_id=$3 AND child.parent_session_id=$4
 AND child.task_revision=$5 AND child.is_background AND child.cancel_requested_at IS NULL AND step.status='running'
 AND child.allowed_tools ? $6 AND binding.agent_session_id=$4 AND binding.task_revision=$5 AND binding.plan_revision=$7
 AND binding.authorization_version=$8 AND a.owner_id=$2 AND a.task_revision=$5 AND a.plan_revision=$7
 AND a.plan_step_id=binding.plan_step_id AND a.state='running' AND a.agent_session_id=$4
 AND a.agent_instance_id=$9 AND a.agent_generation=$10 AND a.lease_owner=$11 AND a.lease_version=$12
 AND a.authorization_version=$8 FOR SHARE OF child,step,binding,a,checkpoint`, fence.TaskID, fence.OwnerID, childID,
			fence.AgentSessionID, revision, app.CloudDSHTaskWaitToolName, plan.Revision, fence.AuthorizationVersion,
			fence.AgentInstanceID, fence.AgentGeneration, fence.LeaseOwner, fence.LeaseVersion)
		if err != nil {
			return fmt.Errorf("resolve step wait child target: %w", err)
		}
		defer rows.Close()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return domain.NewError(domain.CodeConflict, "step wait child is not authorized or checkpointed")
		}
		if err := rows.Scan(&result.TaskRevision, &result.PlanRevision, &result.PlanStepID, &result.AttemptID,
			&result.ChildSessionID, &result.CheckpointThroughSequence, &result.CheckpointDigest); err != nil {
			return err
		}
		if rows.Next() {
			return domain.NewError(domain.CodeConflict, "step wait child target is ambiguous")
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if result.CheckpointThroughSequence < 0 || len(result.CheckpointDigest) != 32 || !planHasStep(*plan, result.PlanStepID) {
			return domain.NewError(domain.CodeConflict, "step wait child target is unavailable")
		}
		result.CheckpointDigest = append([]byte(nil), result.CheckpointDigest...)
		return nil
	})
	return result, err
}

var _ app.TaskPlanChildWaitTargetStore = (*Store)(nil)
