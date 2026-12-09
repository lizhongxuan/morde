package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

// CanReleaseTaskPlanStepWaits is a read-only preflight for a still-active
// Agent. The Worker must first checkpoint a completed root turn and ensure it
// has no unrecorded model or tool work. This snapshot never grants release:
// ReleaseTaskPlanStepWaits must recheck everything after the Agent has stopped.
func (s *Store) CanReleaseTaskPlanStepWaits(ctx context.Context, input app.TaskPlanStepWaitRelease) (bool, error) {
	if ctx == nil || input.Fence.Validate() != nil || input.TaskRevision < 0 || input.RootCheckpointThrough < 0 || len(input.RootCheckpointDigest) != 32 {
		return false, domain.InvalidArgument("task_step_wait", "step wait release identity is invalid")
	}
	var ready bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockTaskPlanStepWaitFence(ctx, tx, input.Fence); err != nil {
			return err
		}
		var currentRevision, desiredRevision, through int64
		var digest []byte
		err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision,checkpoint_through_seq,checkpoint_digest
FROM tasks WHERE id=$1 AND owner_id=$2`, input.Fence.TaskID, input.Fence.OwnerID).
			Scan(&currentRevision, &desiredRevision, &through, &digest)
		if err != nil {
			return err
		}
		if currentRevision != input.TaskRevision || desiredRevision != input.TaskRevision ||
			through != input.RootCheckpointThrough || !bytes.Equal(digest, input.RootCheckpointDigest) {
			return nil
		}
		var checkpointExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_sessions root JOIN task_agent_checkpoints checkpoint
ON checkpoint.task_id=root.task_id AND checkpoint.owner_id=root.owner_id AND checkpoint.agent_session_id=root.session_id
 AND checkpoint.agent_root_session_id=root.session_id AND checkpoint.through_seq=root.checkpoint_through_seq AND checkpoint.digest=root.checkpoint_digest
WHERE root.task_id=$1 AND root.owner_id=$2 AND root.session_id=$3 AND root.parent_session_id IS NULL
 AND root.checkpoint_through_seq=$4 AND root.checkpoint_digest=$5)`, input.Fence.TaskID, input.Fence.OwnerID,
			input.Fence.AgentSessionID, input.RootCheckpointThrough, input.RootCheckpointDigest).Scan(&checkpointExists); err != nil {
			return err
		}
		if !checkpointExists {
			return nil
		}
		plan, err := latestTaskPlan(ctx, tx, input.Fence.TaskID, input.TaskRevision)
		if err != nil {
			return err
		}
		if plan == nil || len(plan.Steps) == 0 {
			return nil
		}
		if err := validatePlanStepWaitReleaseInTx(ctx, tx, input, *plan); err != nil {
			if domain.CodeOf(err) == domain.CodeConflict {
				return nil
			}
			return err
		}
		ready = true
		return nil
	})
	return ready, err
}

// ReleaseTaskPlanStepWaits atomically parks only a stopped Agent whose current
// plan has no runnable node or unconfirmed work. It retains every Step wait and
// checkpoint; a later queue claim must satisfy taskPlanStepWaitReadyClaimPredicate.
func (s *Store) ReleaseTaskPlanStepWaits(ctx context.Context, input app.TaskPlanStepWaitRelease) error {
	if input.Fence.Validate() != nil || input.TaskRevision < 0 || input.RootCheckpointThrough < 0 || len(input.RootCheckpointDigest) != 32 {
		return domain.InvalidArgument("task_step_wait", "step wait release identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, input.Fence.TaskID, false)
		if err != nil {
			return err
		}
		if workspaceFence.actorID != input.Fence.InitiatorID {
			return domain.NewError(domain.CodeForbidden, "Task wait actor changed")
		}
		if err := lockTaskPlanStepWaitHost(ctx, tx, workspaceFence.hostID, workspaceFence.actorID); err != nil {
			return err
		}
		if err := lockTaskPlanStepWaitWorkspace(ctx, tx, workspaceFence); err != nil {
			return err
		}
		var status, reason, leaseOwner, agentID, rootID, conversationID string
		var currentRevision, desiredRevision, leaseVersion, authVersion, agentGeneration, rootThrough int64
		var leaseActive bool
		var rootDigest []byte
		err = tx.QueryRow(ctx, `SELECT status,waiting_reason,current_revision,desired_revision,lease_owner,lease_version,
COALESCE(lease_expires_at>clock_timestamp(),false),auth_version,agent_instance_id,agent_generation,agent_session_id,
checkpoint_through_seq,checkpoint_digest,conversation_id FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`,
			input.Fence.TaskID, input.Fence.OwnerID).Scan(&status, &reason, &currentRevision, &desiredRevision, &leaseOwner,
			&leaseVersion, &leaseActive, &authVersion, &agentID, &agentGeneration, &rootID, &rootThrough, &rootDigest, &conversationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return err
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, input.Fence.TaskID, workspaceFence); err != nil {
			return err
		}
		identityMatches := currentRevision == input.TaskRevision && desiredRevision == input.TaskRevision &&
			leaseVersion == input.Fence.LeaseVersion && authVersion == input.Fence.AuthorizationVersion &&
			agentID == input.Fence.AgentInstanceID && agentGeneration == input.Fence.AgentGeneration && rootID == input.Fence.AgentSessionID &&
			rootThrough == input.RootCheckpointThrough && bytes.Equal(rootDigest, input.RootCheckpointDigest)
		if status == string(task.StatusQueued) && reason == task.WaitingReasonPlanStepWaits && identityMatches && leaseOwner == "" {
			return nil
		}
		if status != string(task.StatusRunning) || !identityMatches || leaseOwner != input.Fence.LeaseOwner || !leaseActive {
			return domain.NewError(domain.CodeConflict, "Task lease or checkpoint changed before waiting")
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: input.Fence.TaskID, OwnerID: input.Fence.OwnerID})
		if err != nil {
			return err
		}
		authorized, err := requireCurrentTaskCredentialAuthorization(ctx, tx, row, true)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "Task wait authorization is unavailable")
		}
		var proof bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_instances agent
WHERE agent.task_id=$1 AND agent.owner_id=$2 AND agent.agent_instance_id=$3 AND agent.agent_generation=$4
 AND agent.agent_session_id=$5 AND agent.lease_owner=$6 AND agent.lease_version=$7 AND agent.auth_version=$8
 AND agent.state='stopped' AND ((agent.stop_receipt IS NOT NULL AND agent.stop_receipt_digest=sha256(agent.stop_receipt))
   OR (agent.guardian_stop_attestation IS NOT NULL AND agent.guardian_stop_attestation_digest=sha256(agent.guardian_stop_attestation))))
AND EXISTS(SELECT 1 FROM task_agent_sessions root JOIN task_agent_checkpoints checkpoint
 ON checkpoint.task_id=root.task_id AND checkpoint.owner_id=root.owner_id AND checkpoint.agent_session_id=root.session_id
 AND checkpoint.agent_root_session_id=root.session_id AND checkpoint.through_seq=root.checkpoint_through_seq AND checkpoint.digest=root.checkpoint_digest
WHERE root.task_id=$1 AND root.owner_id=$2 AND root.session_id=$5 AND root.parent_session_id IS NULL
 AND root.checkpoint_through_seq=$9 AND root.checkpoint_digest=$10)`, input.Fence.TaskID, input.Fence.OwnerID,
			input.Fence.AgentInstanceID, input.Fence.AgentGeneration, input.Fence.AgentSessionID, input.Fence.LeaseOwner,
			input.Fence.LeaseVersion, input.Fence.AuthorizationVersion, input.RootCheckpointThrough, input.RootCheckpointDigest).Scan(&proof)
		if err != nil {
			return err
		}
		if !proof {
			return domain.NewError(domain.CodeConflict, "Agent stop or root checkpoint is not proven")
		}
		plan, err := latestTaskPlan(ctx, tx, input.Fence.TaskID, input.TaskRevision)
		if err != nil {
			return err
		}
		if plan == nil || len(plan.Steps) == 0 {
			return domain.NewError(domain.CodeConflict, "Task has no current plan")
		}
		if err := validatePlanStepWaitReleaseInTx(ctx, tx, input, *plan); err != nil {
			return err
		}
		if err := closeTaskActiveTimeIntervalInTx(ctx, tx, input.Fence.TaskID, nil); err != nil {
			return err
		}
		var sequence int64
		err = tx.QueryRow(ctx, `UPDATE tasks SET status='queued',waiting_reason=$3,`+taskSettleActiveTimeAndClearAssignment+`,
lease_owner='',lease_expires_at=NULL,finished_at=NULL,event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='running' AND lease_owner=$4 AND lease_version=$5
 AND current_revision=$6 AND desired_revision=$6 AND auth_version=$7 RETURNING event_seq`, input.Fence.TaskID,
			input.Fence.OwnerID, task.WaitingReasonPlanStepWaits, input.Fence.LeaseOwner, input.Fence.LeaseVersion,
			input.TaskRevision, input.Fence.AuthorizationVersion).Scan(&sequence)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "Task changed before wait release")
		}
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{"status": "queued", "reason": task.WaitingReasonPlanStepWaits,
			"task_revision": input.TaskRevision, "plan_revision": plan.Revision})
		if err != nil {
			return err
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: input.Fence.TaskID, Sequence: sequence, Type: "task.status", Payload: payload}); err != nil {
			return err
		}
		return recordAccountObjectChanges(ctx, tx,
			accountObjectChange{OwnerID: input.Fence.OwnerID, ObjectType: "task", ObjectID: input.Fence.TaskID, Operation: "upsert"},
			accountObjectChange{OwnerID: input.Fence.OwnerID, ObjectType: "conversation", ObjectID: conversationID, Operation: "upsert"})
	})
}

func validatePlanStepWaitReleaseInTx(ctx context.Context, tx pgx.Tx, input app.TaskPlanStepWaitRelease, plan task.Plan) error {
	attemptRows, err := tx.Query(ctx, `SELECT attempt_id FROM task_plan_node_attempts WHERE task_id=$1 AND owner_id=$2
 AND task_revision=$3 AND plan_revision=$4 ORDER BY attempt_id FOR UPDATE`, input.Fence.TaskID,
		input.Fence.OwnerID, input.TaskRevision, plan.Revision)
	if err != nil {
		return err
	}
	for attemptRows.Next() {
		var id string
		if err := attemptRows.Scan(&id); err != nil {
			attemptRows.Close()
			return err
		}
	}
	if err := attemptRows.Err(); err != nil {
		attemptRows.Close()
		return err
	}
	attemptRows.Close()
	var unsafe bool
	err = tx.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM task_agent_tool_call_usage usage WHERE usage.task_id=$1 AND usage.owner_id=$2
  AND usage.state IN ('reserved','dispatched','unknown') AND NOT EXISTS (SELECT 1 FROM task_plan_step_waits w
   WHERE w.task_id=usage.task_id AND w.owner_id=usage.owner_id AND w.task_revision=$3 AND w.plan_revision=$4
    AND w.child_session_id=usage.agent_session_id AND w.state IN ('active','ready') AND usage.state IN ('reserved','dispatched')
    AND usage.operation_key=('agent:'||encode(sha256(convert_to(w.call_id,'UTF8')),'hex')))
  AND NOT EXISTS (SELECT 1 FROM task_agent_sessions child
   JOIN task_plan_step_execution_bindings binding ON binding.task_id=child.task_id AND binding.owner_id=child.owner_id
    AND binding.execution_kind='child_session' AND binding.execution_id=child.session_id
   JOIN task_plan_node_attempts attempt ON attempt.attempt_id=binding.attempt_id AND attempt.task_id=child.task_id
   JOIN task_plan_step_waits wait ON wait.attempt_id=attempt.attempt_id AND wait.task_id=child.task_id
    AND wait.child_session_id=child.session_id
   JOIN task_agent_tool_call_admissions admission ON admission.task_id=usage.task_id AND admission.owner_id=usage.owner_id
    AND admission.operation_key=usage.operation_key
   WHERE usage.state='reserved' AND usage.agent_session_id=wait.root_session_id
    AND usage.operation_key=('agent:'||encode(sha256(convert_to(child.spawn_key,'UTF8')),'hex'))
    AND usage.task_revision=$3 AND child.parent_session_id=wait.root_session_id AND child.is_background
    AND child.task_revision=$3 AND child.cancel_requested_at IS NULL AND attempt.state='running'
    AND attempt.task_revision=$3 AND attempt.plan_revision=$4 AND wait.task_revision=$3 AND wait.plan_revision=$4
    AND binding.task_revision=$3 AND binding.plan_revision=$4 AND binding.plan_step_id=wait.plan_step_id
    AND binding.call_id=child.spawn_key AND binding.authorization_version=wait.authorization_version
    AND attempt.plan_step_id=wait.plan_step_id AND attempt.authorization_version=wait.authorization_version
    AND wait.state IN ('active','ready') AND admission.root_session_id=wait.root_session_id
    AND admission.call_session_id=wait.root_session_id AND admission.agent_instance_id=wait.agent_instance_id
    AND admission.agent_generation=wait.agent_generation))
 OR EXISTS(SELECT 1 FROM task_operations op WHERE op.task_id=$1 AND op.status IN ('prepared','dispatched','unknown'))
 OR EXISTS(SELECT 1 FROM task_mcp_connector_operations op WHERE op.task_id=$1 AND op.status IN ('prepared','dispatched','unknown'))
 OR EXISTS(SELECT 1 FROM task_hub_operations op WHERE op.task_id=$1 AND op.status IN ('prepared','dispatched','unknown'))
 OR EXISTS(SELECT 1 FROM model_call_ledger model WHERE model.task_id=$1 AND model.state IN ('dispatched','unknown'))
 OR EXISTS(SELECT 1 FROM task_plan_node_attempts a WHERE a.task_id=$1 AND a.owner_id=$2 AND a.task_revision=$3 AND a.plan_revision=$4
  AND a.state IN ('prepared','running','unknown') AND NOT EXISTS (SELECT 1 FROM task_plan_step_waits w
   WHERE w.attempt_id=a.attempt_id AND w.state IN ('active','ready')))
 OR EXISTS(SELECT 1 FROM task_agent_sessions child JOIN task_steps step ON step.task_id=child.task_id AND step.id=child.step_id
  WHERE child.task_id=$1 AND child.parent_session_id IS NOT NULL AND step.status='running' AND NOT EXISTS (
   SELECT 1 FROM task_plan_step_waits w WHERE w.task_id=child.task_id AND w.child_session_id=child.session_id
    AND w.task_revision=$3 AND w.plan_revision=$4 AND w.state IN ('active','ready')))`,
		input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, plan.Revision).Scan(&unsafe)
	if err != nil {
		return fmt.Errorf("check work before releasing step waits: %w", err)
	}
	if unsafe {
		return domain.NewError(domain.CodeConflict, "Task still has active or unconfirmed work")
	}
	rows, err := tx.Query(ctx, `SELECT w.plan_step_id,w.wait_seq,w.state FROM task_plan_step_waits w
JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id AND a.task_id=w.task_id
JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.session_id=w.child_session_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.agent_session_id=child.session_id
 AND checkpoint.agent_root_session_id=w.root_session_id AND checkpoint.through_seq=w.checkpoint_through_sequence AND checkpoint.digest=w.checkpoint_digest
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.task_revision=$3 AND w.plan_revision=$4 AND w.state IN ('active','ready')
 AND w.authorization_version=$5 AND w.agent_instance_id=$6 AND w.agent_generation=$7 AND w.lease_owner=$8 AND w.lease_version=$9
 AND w.root_session_id=$10 AND a.state='running' AND child.cancel_requested_at IS NULL
 AND child.checkpoint_through_seq=w.checkpoint_through_sequence AND child.checkpoint_digest=w.checkpoint_digest
 AND (w.state='ready' OR w.expires_at>clock_timestamp())
 AND (w.business_deadline_at IS NULL OR w.business_deadline_at>clock_timestamp()) ORDER BY w.plan_step_id FOR UPDATE OF w`,
		input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, plan.Revision, input.Fence.AuthorizationVersion,
		input.Fence.AgentInstanceID, input.Fence.AgentGeneration, input.Fence.LeaseOwner, input.Fence.LeaseVersion, input.Fence.AgentSessionID)
	if err != nil {
		return err
	}
	type waitIdentity struct {
		step, state string
		sequence    int64
	}
	var waits []waitIdentity
	for rows.Next() {
		var w waitIdentity
		if err := rows.Scan(&w.step, &w.sequence, &w.state); err != nil {
			rows.Close()
			return err
		}
		waits = append(waits, w)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(waits) == 0 {
		return domain.NewError(domain.CodeConflict, "Task has no active step wait")
	}
	waiting := make(map[string]bool, len(waits))
	for _, w := range waits {
		if waiting[w.step] {
			return domain.NewError(domain.CodeConflict, "plan step has multiple active waits")
		}
		waiting[w.step] = true
		if w.state == "ready" {
			if err := lockCurrentTaskPlanStepWaitWakeSource(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID,
				input.TaskRevision, w.sequence, input.Fence.AuthorizationVersion, ""); err != nil {
				return err
			}
		} else {
			if err := lockTaskPlanStepWaitSources(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, w.sequence); err != nil {
				return err
			}
		}
	}
	fence := taskPlanStepBindingFence{ownerID: input.Fence.OwnerID, taskID: input.Fence.TaskID, taskRevision: input.TaskRevision,
		planRevision: plan.Revision, authorizationVersion: input.Fence.AuthorizationVersion, agentSessionID: input.Fence.AgentSessionID,
		agentInstanceID: input.Fence.AgentInstanceID, agentGeneration: input.Fence.AgentGeneration,
		leaseOwner: input.Fence.LeaseOwner, leaseVersion: input.Fence.LeaseVersion, dagContractVersion: 1, plan: plan}
	for _, step := range plan.Steps {
		if waiting[step.ID] {
			continue
		}
		var state string
		err := tx.QueryRow(ctx, `SELECT state FROM task_plan_node_attempts WHERE task_id=$1 AND owner_id=$2
 AND task_revision=$3 AND plan_revision=$4 AND plan_step_id=$5 ORDER BY attempt_no DESC LIMIT 1`,
			input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, plan.Revision, step.ID).Scan(&state)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			if state != "succeeded" {
				return domain.NewError(domain.CodeConflict, "plan step needs work or diagnosis")
			}
			verified, _, err := taskPlanCompletedNodeReadyInTx(ctx, tx, fence, step.ID)
			if err != nil {
				return err
			}
			if !verified {
				return domain.NewError(domain.CodeConflict, "completed plan step is not verified")
			}
			continue
		}
		if step.Status == task.PlanStepBlocked {
			return domain.NewError(domain.CodeConflict, "blocked step has no durable wait")
		}
		ready, _, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, step.ID)
		if err != nil {
			return err
		}
		if ready {
			return domain.NewError(domain.CodeConflict, "Task still has a runnable plan step")
		}
	}
	return nil
}
