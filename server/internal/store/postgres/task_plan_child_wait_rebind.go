package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// RebindTaskPlanChildWait retains the original Attempt and child checkpoint.
// It runs only in a current fenced Worker and never consumes the ready wait;
// the Worker must checkpoint the delivered wake result before consuming it.
func (s *Store) RebindTaskPlanChildWait(ctx context.Context, input app.TaskPlanChildWaitRebind) (bool, error) {
	if ctx == nil || input.Fence.Validate() != nil || len(input.AttemptID) != 35 || input.WaitSequence < 1 {
		return false, domain.InvalidArgument("task_step_wait", "step wait recovery identity is invalid")
	}
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		// This shared helper locks Workspace, Host authorization, Task and the
		// current Agent instance before the Attempt and wait are locked below.
		if err := lockTaskPlanStepWaitFence(ctx, tx, input.Fence); err != nil {
			return err
		}
		var taskRevision, desiredRevision int64
		if err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision FROM tasks WHERE id=$1 AND owner_id=$2`,
			input.Fence.TaskID, input.Fence.OwnerID).Scan(&taskRevision, &desiredRevision); err != nil {
			return err
		}
		if taskRevision != desiredRevision {
			return domain.NewError(domain.CodeConflict, "step wait Task revision changed")
		}
		var revision, planRevision, oldGeneration, oldLeaseVersion, authorizationVersion int64
		var planStepID, state, rootSessionID, oldInstanceID, oldLeaseOwner string
		err := tx.QueryRow(ctx, `SELECT task_revision,plan_revision,plan_step_id,state,agent_session_id,
agent_instance_id,agent_generation,lease_owner,lease_version,authorization_version
FROM task_plan_node_attempts WHERE attempt_id=$1 AND task_id=$2 AND owner_id=$3 FOR UPDATE`,
			input.AttemptID, input.Fence.TaskID, input.Fence.OwnerID).
			Scan(&revision, &planRevision, &planStepID, &state, &rootSessionID, &oldInstanceID,
				&oldGeneration, &oldLeaseOwner, &oldLeaseVersion, &authorizationVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "step wait Attempt is unavailable")
		}
		if err != nil {
			return fmt.Errorf("lock step wait Attempt for recovery: %w", err)
		}
		if revision != taskRevision || state != "running" || rootSessionID != input.Fence.AgentSessionID ||
			authorizationVersion != input.Fence.AuthorizationVersion {
			return domain.NewError(domain.CodeConflict, "step wait Attempt is no longer recoverable")
		}
		if err := validateTaskPlanStepWaitRebindInTx(ctx, tx, input.Fence, input.AttemptID, input.WaitSequence); err != nil {
			return err
		}
		var childSessionID, childStatus, waitCallID string
		var waitThrough int64
		var waitDigest []byte
		var resumedOwner *string
		var resumedVersion *int64
		if err := tx.QueryRow(ctx, `SELECT wait.child_session_id,step.status,wait.call_id,wait.checkpoint_through_sequence,wait.admission_digest,
wait.resumed_lease_owner,wait.resumed_lease_version FROM task_plan_step_waits wait
JOIN task_agent_sessions child ON child.task_id=wait.task_id AND child.owner_id=wait.owner_id AND child.session_id=wait.child_session_id
JOIN task_steps step ON step.task_id=child.task_id AND step.id=child.step_id
WHERE wait.task_id=$1 AND wait.owner_id=$2 AND wait.attempt_id=$3 AND wait.wait_seq=$4 FOR UPDATE OF wait,child,step`,
			input.Fence.TaskID, input.Fence.OwnerID, input.AttemptID, input.WaitSequence).
			Scan(&childSessionID, &childStatus, &waitCallID, &waitThrough, &waitDigest, &resumedOwner, &resumedVersion); err != nil {
			return err
		}
		if childStatus != "running" {
			return domain.NewError(domain.CodeConflict, "step wait child is no longer running")
		}
		plan, planSequence, err := currentCloudDSHTaskPlanForStep(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID,
			taskRevision, planRevision, input.Fence.AgentSessionID, input.Fence.AuthorizationVersion)
		if err != nil || !planHasStep(plan, planStepID) {
			return domain.NewError(domain.CodeConflict, "step wait plan is unavailable")
		}
		fence := taskPlanStepBindingFence{ownerID: input.Fence.OwnerID, taskID: input.Fence.TaskID,
			taskRevision: taskRevision, planRevision: planRevision, planStepID: planStepID, plan: plan,
			agentSessionID: input.Fence.AgentSessionID, authorizationVersion: input.Fence.AuthorizationVersion,
			dagContractVersion: 1, planTaskStepSequence: planSequence}
		bindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, planStepID, input.AttemptID)
		if err != nil {
			return err
		}
		foundChild := false
		for _, binding := range bindings {
			if binding.kind == planStepExecutionChild && binding.executionID == childSessionID {
				foundChild = true
				continue
			}
			reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, binding)
			if err != nil {
				return err
			}
			if reason != "" && reason != planStepReadinessFailed && reason != planStepReadinessCancelled {
				return domain.NewError(domain.CodeConflict, "step wait has unconfirmed execution results")
			}
		}
		if !foundChild {
			return domain.NewError(domain.CodeConflict, "step wait child binding is unavailable")
		}
		// A failed TaskStep must not mask an unknown or still-dispatched
		// external operation. Each original operation ledger is authoritative.
		var ambiguousOperation bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
 SELECT 1 FROM task_plan_step_execution_bindings b
 LEFT JOIN task_operations host ON b.execution_kind='operation' AND host.task_id=b.task_id AND host.id=b.execution_id
 LEFT JOIN task_mcp_connector_operations mcp ON b.execution_kind='mcp_connector' AND mcp.task_id=b.task_id AND mcp.id=b.execution_id
 LEFT JOIN task_hub_operations hub ON b.execution_kind='hub_operation' AND hub.task_id=b.task_id AND hub.operation_key=b.execution_id
 WHERE b.attempt_id=$1 AND (host.status IN ('dispatched','unknown') OR mcp.status IN ('dispatched','unknown')
 OR hub.status IN ('dispatched','unknown')))`, input.AttemptID).Scan(&ambiguousOperation); err != nil {
			return fmt.Errorf("verify step wait operation ledgers: %w", err)
		}
		if ambiguousOperation {
			return domain.NewError(domain.CodeConflict, "step wait has unconfirmed external operations")
		}
		var usageState string
		err = tx.QueryRow(ctx, `SELECT usage.state FROM task_agent_tool_call_admissions admission
JOIN task_agent_tool_call_usage usage ON usage.task_id=admission.task_id AND usage.owner_id=admission.owner_id
 AND usage.operation_key=admission.operation_key
WHERE admission.task_id=$1 AND admission.owner_id=$2 AND admission.operation_key=$3
 AND admission.root_session_id=$4 AND admission.call_session_id=$5 AND usage.task_revision=$6
 AND usage.agent_session_id=$5 AND usage.request_digest=$7 AND admission.agent_instance_id=$8
 AND admission.agent_generation=$9 AND admission.through_sequence=$10 FOR UPDATE OF admission,usage`,
			input.Fence.TaskID, input.Fence.OwnerID, app.AgentOperationKey(waitCallID), input.Fence.AgentSessionID,
			childSessionID, taskRevision, waitDigest, oldInstanceID, oldGeneration, waitThrough).Scan(&usageState)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "step wait call admission changed")
		}
		if err != nil {
			return err
		}
		var outstanding bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_tool_call_usage usage
WHERE usage.task_id=$1 AND usage.owner_id=$2 AND usage.agent_session_id=$3 AND usage.operation_key<>$4
 AND usage.state IN ('reserved','dispatched','unknown'))`, input.Fence.TaskID, input.Fence.OwnerID,
			childSessionID, app.AgentOperationKey(waitCallID)).Scan(&outstanding); err != nil {
			return err
		}
		if outstanding || (usageState != "reserved" && usageState != "dispatched" && usageState != "settled") {
			return domain.NewError(domain.CodeConflict, "step wait has unconfirmed child calls")
		}
		sameFence := oldInstanceID == input.Fence.AgentInstanceID && oldGeneration == input.Fence.AgentGeneration &&
			oldLeaseOwner == input.Fence.LeaseOwner && oldLeaseVersion == input.Fence.LeaseVersion
		if !sameFence {
			// A late result from the stopped Agent is not the verified wake
			// result. Keep it for reconciliation instead of adopting it.
			if usageState == "settled" {
				return domain.NewError(domain.CodeConflict, "step wait has a prior unverified result")
			}
			if oldGeneration >= input.Fence.AgentGeneration {
				return domain.NewError(domain.CodeConflict, "old step wait Agent was not replaced")
			}
			old, err := lockAgentInstance(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID, oldGeneration)
			if err != nil {
				return err
			}
			if old.State != "stopped" || !validAgentStopEvidence(old) || old.Fence.AgentInstanceID != oldInstanceID ||
				old.Fence.AgentSessionID != rootSessionID || old.Fence.LeaseOwner != oldLeaseOwner ||
				old.Fence.LeaseVersion != oldLeaseVersion || old.Fence.AuthorizationVersion != authorizationVersion ||
				old.Fence.EngineVersion != input.Fence.EngineVersion || old.Fence.ProfileVersion != input.Fence.ProfileVersion {
				return domain.NewError(domain.CodeConflict, "old step wait Agent stop is unconfirmed")
			}
			updated, err := tx.Exec(ctx, `UPDATE task_agent_tool_call_admissions SET agent_instance_id=$4,agent_generation=$5,
updated_at=clock_timestamp() WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND agent_instance_id=$6
 AND agent_generation=$7 AND root_session_id=$8 AND call_session_id=$9 AND through_sequence=$10`,
				input.Fence.TaskID, input.Fence.OwnerID, app.AgentOperationKey(waitCallID), input.Fence.AgentInstanceID,
				input.Fence.AgentGeneration, oldInstanceID, oldGeneration, rootSessionID, childSessionID, waitThrough)
			if err != nil {
				return fmt.Errorf("rebind step wait call admission: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "step wait call admission changed")
			}
		}
		replayed = sameFence && resumedOwner != nil && resumedVersion != nil &&
			*resumedOwner == input.Fence.LeaseOwner && *resumedVersion == input.Fence.LeaseVersion
		if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET agent_instance_id=$2,agent_generation=$3,
lease_owner=$4,lease_version=$5,updated_at=clock_timestamp() WHERE attempt_id=$1 AND state='running'`,
			input.AttemptID, input.Fence.AgentInstanceID, input.Fence.AgentGeneration,
			input.Fence.LeaseOwner, input.Fence.LeaseVersion); err != nil {
			return fmt.Errorf("rebind waiting Attempt: %w", err)
		}
		return markTaskPlanStepWaitReboundInTx(ctx, tx, input.Fence, input.AttemptID, input.WaitSequence)
	})
	return replayed, err
}

var _ app.TaskPlanChildWaitRebindStore = (*Store)(nil)
