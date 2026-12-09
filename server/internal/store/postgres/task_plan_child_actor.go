package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// taskPlanOperationActorInTx recovers the actor from the server's prior
// admission record, never from plan arguments. Older/root-only callers without
// an admission row retain their original root behavior.
func taskPlanOperationActorInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	operationKey string) (string, error) {
	if fence.dagContractVersion != 1 {
		return fence.agentSessionID, nil
	}
	var actor, root, instance string
	var generation int64
	err := tx.QueryRow(ctx, `SELECT call_session_id,root_session_id,agent_instance_id,agent_generation
FROM task_agent_tool_call_admissions WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 FOR SHARE`,
		fence.taskID, fence.ownerID, operationKey).Scan(&actor, &root, &instance, &generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return fence.agentSessionID, nil
	}
	if err != nil {
		return "", fmt.Errorf("read task plan operation actor: %w", err)
	}
	if root != fence.agentSessionID || instance != fence.agentInstanceID || generation != fence.agentGeneration || actor == "" {
		return "", domain.NewError(domain.CodeUnauthenticated, "task plan operation actor is unavailable")
	}
	return actor, nil
}

// requireTaskPlanChildActorInTx validates a child tool against the durable
// delegation, original tool admission and the active Task fence. A child can
// act only within the exact node and tool subset selected by its parent.
// The caller holds the Task row lock; no model-supplied identity grants access.
func requireTaskPlanChildActorInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID string, binding taskPlanStepExecutionBinding) error {
	if binding.kind == planStepExecutionChild || binding.agentSessionID == "" || binding.toolName == "" ||
		binding.callID == "" || len(binding.requestDigest) != 32 {
		return domain.NewError(domain.CodeForbidden, "child Agent operation is outside its delegated step")
	}
	var allowed bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_tool_call_admissions adm
JOIN task_agent_tool_call_usage usage ON usage.task_id=adm.task_id AND usage.owner_id=adm.owner_id
 AND usage.operation_key=adm.operation_key
JOIN task_agent_sessions child ON child.task_id=adm.task_id AND child.owner_id=adm.owner_id
 AND child.session_id=adm.call_session_id
JOIN task_steps child_step ON child_step.task_id=child.task_id AND child_step.id=child.step_id
JOIN task_plan_step_execution_bindings delegated ON delegated.owner_id=child.owner_id AND delegated.task_id=child.task_id
 AND delegated.execution_kind='child_session' AND delegated.execution_id=child.session_id
JOIN task_plan_node_attempts attempt ON attempt.attempt_id=delegated.attempt_id
WHERE adm.task_id=$1 AND adm.owner_id=$2 AND adm.operation_key=$3
 AND adm.root_session_id=$4 AND adm.call_session_id=$5 AND adm.agent_instance_id=$6 AND adm.agent_generation=$7
 AND usage.task_revision=$8 AND usage.agent_session_id=$5 AND usage.request_digest=$9
 AND usage.state IN ('reserved','dispatched')
 AND child.parent_session_id=$4 AND child.task_revision=$8 AND child.cancel_requested_at IS NULL
 AND child_step.status='running' AND child.allowed_tools ? $10
 AND delegated.agent_session_id=$4 AND delegated.task_revision=$8 AND delegated.plan_revision=$11
 AND delegated.plan_step_id=$12 AND delegated.authorization_version=$13
 AND attempt.owner_id=$2 AND attempt.task_id=$1 AND attempt.task_revision=$8 AND attempt.plan_revision=$11
 AND attempt.plan_step_id=$12 AND attempt.agent_session_id=$4 AND attempt.authorization_version=$13
 AND attempt.state IN ('prepared','running','unknown'))`, fence.taskID, fence.ownerID, app.AgentOperationKey(binding.callID),
		fence.agentSessionID, binding.agentSessionID, fence.agentInstanceID, fence.agentGeneration, fence.taskRevision,
		binding.requestDigest, binding.toolName, fence.planRevision, planStepID, fence.authorizationVersion).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("verify task plan child operation actor: %w", err)
	}
	if !allowed {
		return domain.NewError(domain.CodeForbidden, "child Agent operation is outside its delegated step")
	}
	return nil
}
