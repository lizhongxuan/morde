package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

const taskPlanStepWaitColumns = `task_id,owner_id,task_revision,plan_revision,plan_step_id,attempt_id,child_session_id,
wait_seq,call_id,operation_key,authorization_version,checkpoint_through_sequence,checkpoint_digest,state,recheck_at,expires_at,business_deadline_at,ready_at`

// taskPlanStepWaitReadyClaimPredicate is only for a Task already released
// with waiting_reason='plan_step_waits'. A ready event alone is insufficient:
// root and child checkpoints, the original Attempt, current source grant,
// absence of unresolved child calls and the old process stop proof all count.
// Claiming does not consume the wait; MA07 must rebind the original Attempt.
const taskPlanStepWaitReadyClaimPredicate = `(t.waiting_reason='plan_step_waits' AND ` + taskRootDSHCheckpointClaimPredicate + ` AND EXISTS (
 SELECT 1 FROM task_plan_step_waits w
 JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id AND a.owner_id=w.owner_id AND a.task_id=w.task_id
 JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.owner_id=w.owner_id AND child.session_id=w.child_session_id
 JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
  AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=w.root_session_id
  AND checkpoint.through_seq=w.checkpoint_through_sequence AND checkpoint.digest=w.checkpoint_digest
 WHERE w.task_id=t.id AND w.owner_id=t.owner_id AND w.task_revision=t.current_revision AND w.task_revision=t.desired_revision
  AND w.state='ready' AND w.authorization_version=t.auth_version AND w.root_session_id=t.agent_session_id
  AND w.agent_instance_id=t.agent_instance_id AND w.agent_generation=t.agent_generation AND w.lease_version=t.lease_version
  AND (w.business_deadline_at IS NULL OR w.business_deadline_at>clock_timestamp())
  AND a.task_revision=w.task_revision AND a.plan_revision=w.plan_revision AND a.plan_step_id=w.plan_step_id
  AND a.state='running' AND a.authorization_version=w.authorization_version AND a.agent_session_id=w.root_session_id
  AND a.agent_instance_id=w.agent_instance_id AND a.agent_generation=w.agent_generation AND a.lease_version=w.lease_version
  AND child.parent_session_id=w.root_session_id AND child.task_revision=w.task_revision AND child.cancel_requested_at IS NULL
  AND child.checkpoint_through_seq=w.checkpoint_through_sequence AND child.checkpoint_digest=w.checkpoint_digest
  AND EXISTS (SELECT 1 FROM task_plan_step_wait_events event JOIN task_plan_step_wait_sources binding
    ON binding.task_id=event.task_id AND binding.owner_id=event.owner_id AND binding.task_revision=event.task_revision
     AND binding.wait_seq=event.wait_seq AND binding.source_kind=event.source_kind AND binding.source_id=event.source_id
     AND binding.source_authorization_version=event.source_authorization_version AND binding.event_type=event.event_type
   JOIN task_wait_event_sources source ON source.owner_id=event.owner_id AND source.source_kind=event.source_kind
     AND source.source_id=event.source_id AND source.authorization_version=event.source_authorization_version AND source.enabled
   WHERE event.task_id=w.task_id AND event.task_revision=w.task_revision AND event.wait_seq=w.wait_seq
     AND event.task_authorization_version=w.authorization_version
     AND (event.source_kind NOT IN ('webhook','monitor','schedule','timer')
       OR (event.source_kind='webhook' AND EXISTS (SELECT 1 FROM event_triggers trigger
         WHERE trigger.id=event.source_id AND trigger.owner_id=event.owner_id AND trigger.revision=event.source_authorization_version
           AND trigger.action='wake_wait' AND trigger.action_event_type=event.event_type
           AND trigger.target_conversation_id=t.conversation_id AND trigger.enabled AND trigger.deleted_at IS NULL
           AND (trigger.expires_at IS NULL OR trigger.expires_at>clock_timestamp())))
       OR (event.source_kind='monitor' AND EXISTS (SELECT 1 FROM monitor_action_outbox outbox JOIN monitors monitor
         ON monitor.id=outbox.monitor_id AND monitor.owner_id=outbox.owner_id
         WHERE outbox.id=event.event_id AND outbox.owner_id=event.owner_id AND outbox.monitor_id=event.source_id
           AND outbox.action_kind='resume_wait' AND outbox.generation=event.source_authorization_version
           AND outbox.target_task_id=event.task_id AND outbox.target_task_revision=event.task_revision
           AND outbox.target_wait_sequence=event.wait_seq AND outbox.target_event_type=event.event_type
           AND outbox.status IN ('pending','dispatched') AND monitor.generation=outbox.generation
           AND monitor.version=outbox.monitor_version AND monitor.authorization_version=outbox.authorization_version
           AND monitor.status IN ('enabled','satisfied')
           AND monitor.action_json->>'Kind'='resume_wait' AND monitor.action_json->>'TaskID'=outbox.target_task_id
           AND (monitor.action_json->>'TaskRevision')::bigint=outbox.target_task_revision
           AND (monitor.action_json->>'WaitSequence')::bigint=outbox.target_wait_sequence
           AND monitor.action_json->>'EventType'=outbox.target_event_type
           AND EXISTS (SELECT 1 FROM monitor_observations observation WHERE observation.monitor_id=outbox.monitor_id
             AND observation.owner_id=outbox.owner_id AND observation.generation=outbox.generation
             AND observation.lease_version=outbox.observation_lease AND observation.outcome='satisfied')
           AND NOT EXISTS (SELECT 1 FROM monitor_observations newer WHERE newer.monitor_id=outbox.monitor_id
             AND newer.owner_id=outbox.owner_id AND (newer.generation,newer.lease_version)>(outbox.generation,outbox.observation_lease))))
       OR (event.source_kind='schedule' AND EXISTS (SELECT 1 FROM schedule_followups followup
         JOIN schedule_followup_receipts receipt ON receipt.schedule_id=followup.schedule_id AND receipt.owner_id=followup.owner_id
         WHERE followup.schedule_id=event.source_id AND followup.owner_id=event.owner_id AND followup.task_id=event.task_id
           AND followup.task_revision=event.task_revision AND followup.wait_sequence=event.wait_seq AND followup.event_type=event.event_type
           AND followup.authorization_version=event.source_authorization_version AND receipt.id=event.event_id
           AND receipt.task_id=event.task_id AND receipt.task_revision=event.task_revision AND receipt.wait_sequence=event.wait_seq
           AND receipt.event_type=event.event_type AND receipt.source_authorization_version=event.source_authorization_version
           AND receipt.status IN ('pending','dispatched') AND (followup.enabled OR receipt.status='dispatched'))))
       OR (event.source_kind='timer' AND event.source_id='internal-step-recheck' AND event.source_authorization_version=1
         AND EXISTS (SELECT 1 FROM task_plan_step_wait_timer_receipts receipt
           WHERE receipt.task_id=event.task_id AND receipt.task_revision=event.task_revision AND receipt.wait_seq=event.wait_seq
             AND receipt.event_id=event.event_id AND receipt.event_type=event.event_type AND receipt.scheduled_at<=receipt.created_at)))
  AND NOT EXISTS (SELECT 1 FROM task_agent_tool_call_usage usage WHERE usage.task_id=w.task_id AND usage.owner_id=w.owner_id
   AND usage.agent_session_id=w.child_session_id AND usage.state IN ('reserved','dispatched','unknown')
   AND usage.operation_key<>('agent:'||encode(sha256(convert_to(w.call_id,'UTF8')),'hex')))
  AND EXISTS (SELECT 1 FROM task_agent_instances old_agent WHERE old_agent.task_id=w.task_id AND old_agent.owner_id=w.owner_id
   AND old_agent.agent_instance_id=w.agent_instance_id AND old_agent.agent_generation=w.agent_generation
   AND old_agent.agent_session_id=w.root_session_id AND old_agent.state='stopped'
   AND ((old_agent.stop_receipt IS NOT NULL AND old_agent.stop_receipt_digest=sha256(old_agent.stop_receipt))
     OR (old_agent.guardian_stop_attestation IS NOT NULL AND old_agent.guardian_stop_attestation_digest=sha256(old_agent.guardian_stop_attestation))))
))`

func scanTaskPlanStepWait(row pgx.Row) (app.TaskPlanStepWait, error) {
	var value app.TaskPlanStepWait
	var state string
	err := row.Scan(&value.TaskID, &value.OwnerID, &value.TaskRevision, &value.PlanRevision, &value.PlanStepID,
		&value.AttemptID, &value.ChildSessionID, &value.WaitSequence, &value.CallID, &value.OperationKey,
		&value.AuthorizationVersion, &value.CheckpointThroughSequence, &value.CheckpointDigest, &state,
		&value.RecheckAt, &value.ExpiresAt, &value.BusinessDeadline, &value.ReadyAt)
	value.State = task.WaitState(state)
	return value, err
}

func taskPlanStepWaitDigest(value app.TaskPlanStepWaitRegistration) ([32]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

func lockTaskPlanStepWaitHost(ctx context.Context, tx pgx.Tx, hostID, actorID string) error {
	if hostID == "" {
		return nil
	}
	if err := lockTaskTargetHost(ctx, tx, hostID, actorID); err != nil {
		return err
	}
	var ownerID string
	if err := tx.QueryRow(ctx, `SELECT owner_id FROM hosts WHERE id=$1`, hostID).Scan(&ownerID); err != nil {
		return err
	}
	if ownerID == actorID {
		return nil
	}
	var member string
	err := tx.QueryRow(ctx, `SELECT user_id FROM host_members WHERE host_id=$1 AND owner_id=$2 AND user_id=$3
 AND revoked_at IS NULL AND 'desktop:control'=ANY(permissions) FOR SHARE`, hostID, ownerID, actorID).Scan(&member)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "step wait Host authorization is unavailable")
	}
	return err
}

func lockTaskPlanStepWaitWorkspace(ctx context.Context, tx pgx.Tx, fence projectTaskWorkspaceFence) error {
	if fence.projectID == "" && fence.workspaceID != "" {
		return lockTaskWorkspaceForExecution(ctx, tx, fence.workspaceID, fence.actorID)
	}
	return nil
}

// lockTaskPlanStepWaitFence acquires project/Workspace fences before the Task,
// then checks the current trusted Agent lease and its persisted Workspace.
func lockTaskPlanStepWaitFence(ctx context.Context, tx pgx.Tx, fence app.AgentInstanceFence) error {
	workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, false)
	if err != nil {
		return err
	}
	if workspaceFence.actorID != fence.InitiatorID {
		return domain.NewError(domain.CodeForbidden, "Task wait actor changed")
	}
	if err := lockTaskPlanStepWaitHost(ctx, tx, workspaceFence.hostID, workspaceFence.actorID); err != nil {
		return err
	}
	if err := lockTaskPlanStepWaitWorkspace(ctx, tx, workspaceFence); err != nil {
		return err
	}
	if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
		return err
	}
	return verifyProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, workspaceFence)
}

// RegisterTaskPlanStepWait stages a single child's wait without releasing the
// Task or changing Attempt state. Task, Attempt, child checkpoint and tool
// admission are checked in one transaction before allocating the shared wait
// sequence. The trusted Worker must later activate the staged wait.
func (s *Store) RegisterTaskPlanStepWait(ctx context.Context, input app.TaskPlanStepWaitRegistration) (app.TaskPlanStepWait, error) {
	value, err := input.Normalize()
	if err != nil {
		return app.TaskPlanStepWait{}, err
	}
	digest, err := taskPlanStepWaitDigest(value)
	if err != nil {
		return app.TaskPlanStepWait{}, domain.InvalidArgument("task_step_wait", "step wait identity is invalid")
	}
	var result app.TaskPlanStepWait
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockTaskPlanStepWaitFence(ctx, tx, value.Fence); err != nil {
			return err
		}
		var currentRevision, desiredRevision int64
		if err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision FROM tasks WHERE id=$1 AND owner_id=$2`,
			value.Wait.TaskID, value.Wait.OwnerID).Scan(&currentRevision, &desiredRevision); err != nil {
			return err
		}
		if currentRevision != value.Wait.TaskRevision || desiredRevision != currentRevision {
			return domain.NewError(domain.CodeConflict, "Task revision changed before step wait")
		}
		plan, err := latestTaskPlan(ctx, tx, value.Wait.TaskID, currentRevision)
		if err != nil {
			return err
		}
		if plan == nil || plan.Revision != value.PlanRevision || !planHasStep(*plan, value.PlanStepID) {
			return domain.NewError(domain.CodeConflict, "Task plan changed before step wait")
		}
		var attemptState string
		err = tx.QueryRow(ctx, `SELECT a.state FROM task_plan_node_attempts a
JOIN task_plan_step_execution_bindings binding ON binding.attempt_id=a.attempt_id AND binding.task_id=a.task_id
JOIN task_agent_sessions child ON child.task_id=a.task_id AND child.owner_id=a.owner_id AND child.session_id=binding.execution_id
JOIN task_steps child_step ON child_step.task_id=child.task_id AND child_step.id=child.step_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
 AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=$8
 AND checkpoint.through_seq=child.checkpoint_through_seq AND checkpoint.digest=child.checkpoint_digest
WHERE a.attempt_id=$1 AND a.task_id=$2 AND a.owner_id=$3 AND a.task_revision=$4 AND a.plan_revision=$5 AND a.plan_step_id=$6
 AND a.authorization_version=$7 AND a.agent_session_id=$8 AND a.agent_instance_id=$9 AND a.agent_generation=$10
 AND a.lease_owner=$11 AND a.lease_version=$12 AND a.state IN ('prepared','running')
 AND binding.execution_kind='child_session' AND binding.execution_id=$13 AND child.parent_session_id=$8
 AND child.task_revision=$4 AND child.cancel_requested_at IS NULL AND child_step.status='running'
 AND child.allowed_tools ? $14 AND child.checkpoint_through_seq=$15 AND child.checkpoint_digest=$16
FOR UPDATE OF a,child,child_step`, value.AttemptID, value.Wait.TaskID, value.Wait.OwnerID, value.Wait.TaskRevision,
			value.PlanRevision, value.PlanStepID, value.Wait.AuthorizationVersion, value.Fence.AgentSessionID,
			value.Fence.AgentInstanceID, value.Fence.AgentGeneration, value.Fence.LeaseOwner, value.Fence.LeaseVersion,
			value.ChildSessionID, app.CloudDSHTaskWaitToolName, value.Wait.CheckpointThroughSequence, value.Wait.CheckpointDigest).Scan(&attemptState)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "delegated step or child checkpoint changed")
		}
		if err != nil {
			return fmt.Errorf("lock step wait Attempt: %w", err)
		}
		var admitted, outstanding bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_tool_call_admissions admission
JOIN task_agent_tool_call_usage usage ON usage.task_id=admission.task_id AND usage.owner_id=admission.owner_id
 AND usage.operation_key=admission.operation_key WHERE admission.task_id=$1 AND admission.owner_id=$2
 AND admission.operation_key=$3 AND admission.root_session_id=$4 AND admission.call_session_id=$5
 AND admission.agent_instance_id=$6 AND admission.agent_generation=$7 AND admission.through_sequence=$8
 AND usage.task_revision=$9 AND usage.request_digest=$10 AND usage.state IN ('reserved','dispatched')),
EXISTS(SELECT 1 FROM task_agent_tool_call_usage usage WHERE usage.task_id=$1 AND usage.owner_id=$2
 AND usage.agent_session_id=$5 AND usage.operation_key<>$3 AND usage.state IN ('reserved','dispatched','unknown'))`,
			value.Wait.TaskID, value.Wait.OwnerID, app.AgentOperationKey(value.Wait.CallID), value.Fence.AgentSessionID,
			value.ChildSessionID, value.Fence.AgentInstanceID, value.Fence.AgentGeneration,
			value.Wait.CheckpointThroughSequence, value.Wait.TaskRevision, value.AdmissionDigest).Scan(&admitted, &outstanding)
		if err != nil {
			return fmt.Errorf("verify step wait tool admission: %w", err)
		}
		if !admitted || outstanding {
			return domain.NewError(domain.CodeConflict, "step wait has unconfirmed child operations")
		}
		var existingDigest []byte
		err = tx.QueryRow(ctx, `SELECT request_digest FROM task_plan_step_waits
WHERE task_id=$1 AND child_session_id=$2 AND call_id=$3 FOR UPDATE`, value.Wait.TaskID, value.ChildSessionID, value.Wait.CallID).Scan(&existingDigest)
		if err == nil {
			if !bytes.Equal(existingDigest, digest[:]) {
				return domain.NewError(domain.CodeIdempotencyConflict, "step wait call was reused differently")
			}
			result, err = scanTaskPlanStepWait(tx.QueryRow(ctx, `SELECT `+taskPlanStepWaitColumns+` FROM task_plan_step_waits
WHERE task_id=$1 AND child_session_id=$2 AND call_id=$3`, value.Wait.TaskID, value.ChildSessionID, value.Wait.CallID))
			if err == nil && len(value.WakeSources) > 0 {
				err = lockTaskPlanStepWaitSources(ctx, tx, result.TaskID, result.OwnerID, result.TaskRevision, result.WaitSequence)
			}
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var validExpiry bool
		if err := tx.QueryRow(ctx, `SELECT $1::timestamptz>clock_timestamp() AND $1::timestamptz<=clock_timestamp()+interval '7 days'`, value.Wait.ExpiresAt).Scan(&validExpiry); err != nil {
			return err
		}
		if !validExpiry {
			return domain.InvalidArgument("task_step_wait.expires_at", "step wait expiry must be within seven days")
		}
		var sequence int64
		if err := tx.QueryRow(ctx, `SELECT GREATEST(
COALESCE((SELECT max(wait_seq) FROM task_external_waits WHERE task_id=$1 AND task_revision=$2),0),
COALESCE((SELECT max(wait_seq) FROM task_plan_step_waits WHERE task_id=$1 AND task_revision=$2),0))+1`,
			value.Wait.TaskID, value.Wait.TaskRevision).Scan(&sequence); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_plan_step_waits
(task_id,owner_id,task_revision,plan_revision,plan_step_id,attempt_id,child_session_id,wait_seq,call_id,operation_key,
request_digest,admission_digest,lease_owner,lease_version,authorization_version,agent_instance_id,agent_generation,root_session_id,
checkpoint_through_sequence,checkpoint_digest,blocked_requirement_ids,resource_ids,wake_event_types,recheck_at,expires_at,business_deadline_at,expiry_action,state)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,'prepared')`,
			value.Wait.TaskID, value.Wait.OwnerID, value.Wait.TaskRevision, value.PlanRevision, value.PlanStepID, value.AttemptID,
			value.ChildSessionID, sequence, value.Wait.CallID, value.Wait.OperationKey, digest[:], value.AdmissionDigest,
			value.Wait.LeaseOwner, value.Wait.LeaseVersion, value.Wait.AuthorizationVersion, value.Wait.AgentInstanceID,
			value.Wait.AgentGeneration, value.Fence.AgentSessionID, value.Wait.CheckpointThroughSequence, value.Wait.CheckpointDigest,
			value.Wait.BlockedRequirementIDs, value.Wait.ResourceIDs, value.Wait.WakeEventTypes, value.Wait.RecheckAt,
			value.Wait.ExpiresAt, value.BusinessDeadline, string(value.Wait.ExpiryAction))
		if err != nil {
			return fmt.Errorf("persist delegated step wait: %w", err)
		}
		if err := bindRequestedStepWaitSourcesInTx(ctx, tx, value, sequence); err != nil {
			return err
		}
		if len(value.WakeSources) > 0 || value.Wait.RecheckAt != nil {
			if err := bindInternalStepWaitTimerInTx(ctx, tx, value.Wait.TaskID, value.Wait.OwnerID, value.Wait.TaskRevision, sequence); err != nil {
				return err
			}
		}
		result, err = scanTaskPlanStepWait(tx.QueryRow(ctx, `SELECT `+taskPlanStepWaitColumns+` FROM task_plan_step_waits
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, value.Wait.TaskID, value.Wait.TaskRevision, sequence))
		return err
	})
	return result, err
}

// A model-provided source is just a request. Only the server's live trigger
// grants its version and target; binding and wait registration share a commit.
// Project Tasks require an additional actor-scoped grant not yet provided by
// the webhook configuration, so they must not borrow the owner's trigger.
func bindRequestedStepWaitSourcesInTx(ctx context.Context, tx pgx.Tx, value app.TaskPlanStepWaitRegistration, sequence int64) error {
	if len(value.WakeSources) == 0 {
		return nil
	}
	var personal bool
	if err := tx.QueryRow(ctx, `SELECT project_id IS NULL AND COALESCE(initiator_id,owner_id)=owner_id
FROM tasks WHERE id=$1 AND owner_id=$2`, value.Wait.TaskID, value.Wait.OwnerID).Scan(&personal); err != nil {
		return err
	}
	if !personal || value.Fence.InitiatorID != value.Wait.OwnerID {
		return domain.NewError(domain.CodeForbidden, "step wait source requires actor-scoped authorization")
	}
	versions := make([]int64, len(value.WakeSources))
	// Acquire every trigger first in canonical source order. Configuration and
	// receipt writers lock the trigger before their shared source grant.
	for i, source := range value.WakeSources {
		if source.Kind != task.TaskWaitEventSourceWebhook {
			return domain.NewError(domain.CodeUnsupported, "this step wait source cannot be independently authorized")
		}
		err := tx.QueryRow(ctx, `SELECT revision FROM event_triggers WHERE id=$1 AND owner_id=$2 FOR SHARE`,
			source.ID, value.Wait.OwnerID).Scan(&versions[i])
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeForbidden, "step wait source is unavailable")
		}
		if err != nil {
			return err
		}
	}
	for i, source := range value.WakeSources {
		if err := bindTaskPlanStepWaitSourceInTx(ctx, tx, app.TaskPlanStepWaitSourceBinding{
			TaskID: value.Wait.TaskID, OwnerID: value.Wait.OwnerID, TaskRevision: value.Wait.TaskRevision,
			WaitSequence: sequence, SourceKind: source.Kind, SourceID: source.ID,
			SourceAuthorizationVersion: versions[i], EventType: source.EventType,
		}); err != nil {
			return err
		}
	}
	return nil
}

// ActivateTaskPlanStepWait is called only after the Worker verified the child
// suspended at this checkpoint. A matching early event is promoted atomically.
func (s *Store) ActivateTaskPlanStepWait(ctx context.Context, input app.TaskPlanStepWaitActivation) (app.TaskPlanStepWait, error) {
	if input.Fence.Validate() != nil || input.TaskRevision < 0 || input.AttemptID == "" || input.WaitSequence < 1 {
		return app.TaskPlanStepWait{}, domain.InvalidArgument("task_step_wait", "step wait activation is invalid")
	}
	var result app.TaskPlanStepWait
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockTaskPlanStepWaitFence(ctx, tx, input.Fence); err != nil {
			return err
		}
		var checkpointMatches bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_waits w
JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id AND a.task_id=w.task_id
JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.session_id=w.child_session_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.agent_session_id=child.session_id
 AND checkpoint.through_seq=w.checkpoint_through_sequence AND checkpoint.digest=w.checkpoint_digest
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.task_revision=$3 AND w.attempt_id=$4 AND w.wait_seq=$5
 AND w.authorization_version=$6 AND w.lease_owner=$7 AND w.lease_version=$8
 AND w.agent_instance_id=$9 AND w.agent_generation=$10 AND w.root_session_id=$11
 AND a.state IN ('prepared','running') AND child.checkpoint_through_seq=w.checkpoint_through_sequence
 AND child.checkpoint_digest=w.checkpoint_digest AND child.cancel_requested_at IS NULL)`,
			input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, input.AttemptID, input.WaitSequence,
			input.Fence.AuthorizationVersion, input.Fence.LeaseOwner, input.Fence.LeaseVersion,
			input.Fence.AgentInstanceID, input.Fence.AgentGeneration, input.Fence.AgentSessionID).Scan(&checkpointMatches)
		if err != nil {
			return err
		}
		if !checkpointMatches {
			return domain.NewError(domain.CodeConflict, "step wait checkpoint changed")
		}
		result, err = scanTaskPlanStepWait(tx.QueryRow(ctx, `UPDATE task_plan_step_waits w SET
state=CASE WHEN EXISTS(SELECT 1 FROM task_plan_step_wait_events event WHERE event.task_id=w.task_id
 AND event.task_revision=w.task_revision AND event.wait_seq=w.wait_seq) THEN 'ready' ELSE 'active' END,
ready_at=CASE WHEN EXISTS(SELECT 1 FROM task_plan_step_wait_events event WHERE event.task_id=w.task_id
 AND event.task_revision=w.task_revision AND event.wait_seq=w.wait_seq) THEN clock_timestamp() ELSE NULL END,
updated_at=clock_timestamp() WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND attempt_id=$4 AND wait_seq=$5
 AND state='prepared' AND (expires_at>clock_timestamp() OR EXISTS(SELECT 1 FROM task_plan_step_wait_events event
   WHERE event.task_id=w.task_id AND event.task_revision=w.task_revision AND event.wait_seq=w.wait_seq))
 AND (business_deadline_at IS NULL OR business_deadline_at>clock_timestamp()) RETURNING `+taskPlanStepWaitColumns,
			input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, input.AttemptID, input.WaitSequence))
		if errors.Is(err, pgx.ErrNoRows) {
			result, err = scanTaskPlanStepWait(tx.QueryRow(ctx, `SELECT `+taskPlanStepWaitColumns+` FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND attempt_id=$4 AND wait_seq=$5
 AND (state='ready' OR (state='active' AND expires_at>clock_timestamp()))
 AND (business_deadline_at IS NULL OR business_deadline_at>clock_timestamp())`,
				input.Fence.TaskID, input.Fence.OwnerID, input.TaskRevision, input.AttemptID, input.WaitSequence))
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "step wait cannot be activated")
			}
		}
		return err
	})
	return result, err
}

// RenewTaskPlanStepWait serializes against event recording on Task→Attempt→wait
// locks. Expired registrations require recovery and are never blindly renewed.
func (s *Store) RenewTaskPlanStepWait(ctx context.Context, input app.TaskPlanStepWaitRenewal) (app.TaskPlanStepWait, error) {
	if !domain.ValidTaskID(input.TaskID) || !domain.ValidUserID(input.OwnerID) || input.TaskRevision < 0 ||
		input.WaitSequence < 1 || input.ExpiresAt.IsZero() {
		return app.TaskPlanStepWait{}, domain.InvalidArgument("task_step_wait", "step wait renewal is invalid")
	}
	var result app.TaskPlanStepWait
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentTaskPlanStepWait(ctx, tx, input.TaskID, input.OwnerID, input.TaskRevision, input.WaitSequence); err != nil {
			return err
		}
		if err := lockTaskPlanStepWaitSources(ctx, tx, input.TaskID, input.OwnerID, input.TaskRevision, input.WaitSequence); err != nil {
			return err
		}
		var err error
		result, err = scanTaskPlanStepWait(tx.QueryRow(ctx, `UPDATE task_plan_step_waits SET expires_at=$4,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$5 AND state='active' AND expires_at>clock_timestamp()
 AND $4::timestamptz>expires_at AND $4::timestamptz<=clock_timestamp()+interval '7 days'
 AND (business_deadline_at IS NULL OR $4::timestamptz<=business_deadline_at)
RETURNING `+taskPlanStepWaitColumns, input.TaskID, input.OwnerID, input.TaskRevision, input.ExpiresAt.UTC(), input.WaitSequence))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "step wait requires recovery or is already ready")
		}
		return err
	})
	return result, err
}

// Renewal must retain the complete original source binding with current
// grants; it may not silently drop a revoked Monitor or switch a source.
func lockTaskPlanStepWaitSources(ctx context.Context, tx pgx.Tx, taskID, ownerID string, revision, sequence int64) error {
	// The caller holds the wait row, so its binding set cannot change. Read it
	// first without source locks: webhook configuration writers lock their trigger
	// before the source, and taking those locks in reverse order can deadlock.
	rows, err := tx.Query(ctx, `SELECT binding.source_kind,binding.source_id,binding.source_authorization_version,binding.event_type
FROM task_plan_step_wait_sources binding
WHERE binding.task_id=$1 AND binding.owner_id=$2 AND binding.task_revision=$3 AND binding.wait_seq=$4
ORDER BY binding.source_kind,binding.source_id,binding.event_type`, taskID, ownerID, revision, sequence)
	if err != nil {
		return err
	}
	type sourceBinding struct {
		kind, id, event string
		version         int64
	}
	var bindings []sourceBinding
	for rows.Next() {
		var b sourceBinding
		if err := rows.Scan(&b.kind, &b.id, &b.version, &b.event); err != nil {
			rows.Close()
			return err
		}
		bindings = append(bindings, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(bindings) == 0 {
		return domain.NewError(domain.CodeConflict, "step wait has no authorized source")
	}
	var conversationID string
	if err := tx.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).Scan(&conversationID); err != nil {
		return err
	}
	// Take every trigger lock in stable order before taking any source lock.
	for _, b := range bindings {
		if task.TaskWaitEventSourceKind(b.kind) == task.TaskWaitEventSourceWebhook {
			probe := task.TaskWaitEvent{TaskID: taskID, OwnerID: ownerID, TaskRevision: revision, WaitSequence: sequence,
				SourceKind: task.TaskWaitEventSourceWebhook, SourceID: b.id, SourceAuthorizationVersion: b.version, EventType: b.event}
			allowed, err := authorizeWebhookTaskWaitEventTx(ctx, tx, probe, conversationID)
			if err != nil {
				return err
			}
			if !allowed {
				return domain.NewError(domain.CodeConflict, "step wait webhook binding changed")
			}
		}
	}
	for _, b := range bindings {
		var current int64
		var enabled bool
		err := tx.QueryRow(ctx, `SELECT source.authorization_version,source.enabled FROM task_plan_step_wait_sources binding
JOIN task_wait_event_sources source ON source.owner_id=binding.owner_id AND source.source_kind=binding.source_kind AND source.source_id=binding.source_id
WHERE binding.task_id=$1 AND binding.owner_id=$2 AND binding.task_revision=$3 AND binding.wait_seq=$4
 AND binding.source_kind=$5 AND binding.source_id=$6 AND binding.source_authorization_version=$7 AND binding.event_type=$8
FOR SHARE OF source,binding`, taskID, ownerID, revision, sequence, b.kind, b.id, b.version, b.event).Scan(&current, &enabled)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "step wait source binding changed")
		}
		if err != nil {
			return err
		}
		if !enabled || b.version != current {
			return domain.NewError(domain.CodeConflict, "step wait source authorization changed")
		}
		if task.TaskWaitEventSourceKind(b.kind) == task.TaskWaitEventSourceSchedule {
			allowed, err := taskPlanStepWaitScheduleSourceCurrent(ctx, tx, taskID, ownerID, revision, sequence, b.id, b.version, b.event, "")
			if err != nil {
				return err
			}
			if !allowed {
				return domain.NewError(domain.CodeConflict, "step wait Schedule binding changed")
			}
		}
		if task.TaskWaitEventSourceKind(b.kind) == task.TaskWaitEventSourceMonitor {
			var allowed bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM monitors monitor WHERE monitor.id=$1 AND monitor.owner_id=$2
 AND monitor.generation=$3 AND monitor.status IN ('enabled','satisfied') AND monitor.expires_at>clock_timestamp()
 AND monitor.action_json->>'Kind'='resume_wait' AND monitor.action_json->>'TaskID'=$4
 AND (monitor.action_json->>'TaskRevision')::bigint=$5 AND (monitor.action_json->>'WaitSequence')::bigint=$6
 AND monitor.action_json->>'EventType'=$7)`, b.id, ownerID, b.version, taskID, revision, sequence, b.event).Scan(&allowed)
			if err != nil {
				return err
			}
			if !allowed {
				// Once an exact monitor result has been admitted, natural expiry
				// does not revoke that result. Explicit revocation still changes
				// monitor status/version and fails the receipt check below.
				var eventID string
				err := tx.QueryRow(ctx, `SELECT event_id FROM task_plan_step_wait_events
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND source_kind='monitor'
 AND source_id=$5 AND source_authorization_version=$6 AND event_type=$7 ORDER BY received_at,event_id LIMIT 1`,
					taskID, ownerID, revision, sequence, b.id, b.version, b.event).Scan(&eventID)
				if err == nil {
					allowed, err = taskPlanStepWaitMonitorEventCurrent(ctx, tx, task.TaskWaitEvent{TaskID: taskID, OwnerID: ownerID,
						TaskRevision: revision, WaitSequence: sequence, EventID: eventID, EventType: b.event,
						SourceKind: task.TaskWaitEventSourceMonitor, SourceID: b.id, SourceAuthorizationVersion: b.version})
				}
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			if !allowed {
				return domain.NewError(domain.CodeConflict, "step wait monitor binding changed")
			}
		}
	}
	return nil
}

// lockCurrentTaskPlanStepWait locks the current Task, Attempt and wait while
// retaining authorization and revision checks. It never starts the child.
func lockCurrentTaskPlanStepWait(ctx context.Context, tx pgx.Tx, taskID, ownerID string, revision, sequence int64) error {
	workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, taskID, false)
	if err != nil {
		return err
	}
	if err := lockTaskPlanStepWaitHost(ctx, tx, workspaceFence.hostID, workspaceFence.actorID); err != nil {
		return err
	}
	if err := lockTaskPlanStepWaitWorkspace(ctx, tx, workspaceFence); err != nil {
		return err
	}
	var status string
	var currentRevision, desiredRevision, authVersion int64
	err = tx.QueryRow(ctx, `SELECT status,current_revision,desired_revision,auth_version FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, ownerID).
		Scan(&status, &currentRevision, &desiredRevision, &authVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return missingTaskError()
	}
	if err != nil {
		return err
	}
	if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, workspaceFence); err != nil {
		return err
	}
	if currentRevision != revision || desiredRevision != revision ||
		(status != string(task.StatusRunning) && status != string(task.StatusQueued) && status != string(task.StatusWaitingUser)) {
		return domain.NewError(domain.CodeConflict, "step wait Task is no longer current")
	}
	row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
	if err != nil {
		return err
	}
	authorized, err := requireCurrentTaskCredentialAuthorization(ctx, tx, row, true)
	if err != nil {
		return err
	}
	if !authorized {
		return domain.NewError(domain.CodeUnauthenticated, "step wait authorization is unavailable")
	}
	var planRevision, waitAuth int64
	var attemptState string
	var attemptID string
	err = tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4`, taskID, ownerID, revision, sequence).Scan(&attemptID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "step wait not found")
	}
	if err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT state FROM task_plan_node_attempts WHERE attempt_id=$1 AND task_id=$2 AND owner_id=$3 FOR UPDATE`,
		attemptID, taskID, ownerID).Scan(&attemptState); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `SELECT plan_revision,authorization_version FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND attempt_id=$5 FOR UPDATE`,
		taskID, ownerID, revision, sequence, attemptID).Scan(&planRevision, &waitAuth)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "step wait Attempt changed")
	}
	if err != nil {
		return err
	}
	plan, err := latestTaskPlan(ctx, tx, taskID, revision)
	if err != nil {
		return err
	}
	if plan == nil || plan.Revision != planRevision || waitAuth != authVersion || attemptState != "running" && attemptState != "prepared" {
		return domain.NewError(domain.CodeConflict, "step wait Attempt or authorization changed")
	}
	return nil
}

// authorizeTaskPlanStepWaitEvent is the read-only ingress precheck. The write
// transaction repeats all checks and locks the Task, Attempt and exact wait.
func (s *Store) authorizeTaskPlanStepWaitEvent(ctx context.Context, request app.TaskWaitEventIngressRequest, taskAuthorizationVersion int64) (int64, error) {
	var state, taskStatus, attemptState string
	var eventTypes []string
	var validTime bool
	var authorizationVersion int64
	err := s.pool.QueryRow(ctx, `SELECT w.state,w.wake_event_types,w.expires_at>clock_timestamp()
 AND (w.business_deadline_at IS NULL OR w.business_deadline_at>clock_timestamp()),w.authorization_version,t.status,a.state
FROM task_plan_step_waits w JOIN tasks t ON t.id=w.task_id AND t.owner_id=w.owner_id
JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id AND a.task_id=w.task_id
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.task_revision=$3 AND w.wait_seq=$4
	AND t.current_revision=$3 AND t.desired_revision=$3
 AND EXISTS (SELECT 1 FROM task_plan_step_wait_sources source WHERE source.task_id=w.task_id AND source.task_revision=w.task_revision
   AND source.wait_seq=w.wait_seq AND source.owner_id=w.owner_id AND source.source_kind=$5 AND source.source_id=$6
   AND source.source_authorization_version=$7 AND source.event_type=$8)`, request.TaskID, request.OwnerID, request.TaskRevision,
		request.WaitSequence, string(request.SourceKind), request.SourceID, request.SourceAuthorizationVersion, request.EventType).
		Scan(&state, &eventTypes, &validTime, &authorizationVersion, &taskStatus, &attemptState)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.NewError(domain.CodeConflict, "step wait is no longer active")
	}
	if err != nil {
		return 0, fmt.Errorf("read step wait event target: %w", err)
	}
	if authorizationVersion != taskAuthorizationVersion || !validTime ||
		(state != string(task.WaitStatePrepared) && state != string(task.WaitStateActive) && state != string(task.WaitStateReady)) ||
		!containsString(eventTypes, request.EventType) ||
		(taskStatus != string(task.StatusRunning) && taskStatus != string(task.StatusQueued) && taskStatus != string(task.StatusWaitingUser)) ||
		(attemptState != "prepared" && attemptState != "running") {
		return 0, domain.NewError(domain.CodeConflict, "step wait is no longer eligible for this event")
	}
	return authorizationVersion, nil
}

// BindTaskPlanStepWaitSource is called only by a trusted integration after it
// has configured the source for this wait. The source grant, target and event
// type are checked under the same Task/Attempt/wait transaction.
func (s *Store) BindTaskPlanStepWaitSource(ctx context.Context, binding app.TaskPlanStepWaitSourceBinding) error {
	if binding.SourceKind == task.TaskWaitEventSourceTimer {
		return domain.NewError(domain.CodeForbidden, "timer sources are managed by the server")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		return bindTaskPlanStepWaitSourceInTx(ctx, tx, binding)
	})
}

// Callers creating a Monitor or Schedule can bind its authenticated source
// in the same transaction that stores its configuration and source grant.
func bindTaskPlanStepWaitSourceInTx(ctx context.Context, tx pgx.Tx, binding app.TaskPlanStepWaitSourceBinding) error {
	probe := task.TaskWaitEvent{TaskID: binding.TaskID, OwnerID: binding.OwnerID, TaskRevision: binding.TaskRevision,
		TaskAuthorizationVersion: 1, WaitSequence: binding.WaitSequence, EventID: "o0000000", EventType: binding.EventType,
		SourceKind: binding.SourceKind, SourceID: binding.SourceID, SourceAuthorizationVersion: binding.SourceAuthorizationVersion}
	if err := probe.Validate(); err != nil {
		return domain.InvalidArgument("task_step_wait_source", "step wait source is invalid")
	}
	return func() error {
		if err := lockCurrentTaskPlanStepWait(ctx, tx, binding.TaskID, binding.OwnerID, binding.TaskRevision, binding.WaitSequence); err != nil {
			return err
		}
		var state string
		var types []string
		var unexpired bool
		var conversationID string
		if err := tx.QueryRow(ctx, `SELECT w.state,w.wake_event_types,w.expires_at>clock_timestamp(),t.conversation_id
FROM task_plan_step_waits w JOIN tasks t ON t.id=w.task_id AND t.owner_id=w.owner_id
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.task_revision=$3 AND w.wait_seq=$4`, binding.TaskID, binding.OwnerID,
			binding.TaskRevision, binding.WaitSequence).Scan(&state, &types, &unexpired, &conversationID); err != nil {
			return err
		}
		if (state != string(task.WaitStatePrepared) && state != string(task.WaitStateActive)) || !unexpired || !containsString(types, binding.EventType) {
			return domain.NewError(domain.CodeConflict, "step wait cannot bind this source")
		}
		if binding.SourceKind == task.TaskWaitEventSourceWebhook {
			allowed, err := authorizeWebhookTaskWaitEventTx(ctx, tx, probe, conversationID)
			if err != nil {
				return err
			}
			if !allowed {
				return domain.NewError(domain.CodeForbidden, "step wait source is unavailable")
			}
		}
		var version int64
		err := tx.QueryRow(ctx, `SELECT authorization_version FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind=$2 AND source_id=$3 AND enabled FOR SHARE`,
			binding.OwnerID, string(binding.SourceKind), binding.SourceID).Scan(&version)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && version != binding.SourceAuthorizationVersion {
			return domain.NewError(domain.CodeForbidden, "step wait source is unavailable")
		}
		if err != nil {
			return err
		}
		if binding.SourceKind == task.TaskWaitEventSourceMonitor {
			var current bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM monitors monitor WHERE monitor.id=$1 AND monitor.owner_id=$2
 AND monitor.generation=$3 AND monitor.status IN ('enabled','satisfied') AND monitor.expires_at>clock_timestamp()
 AND monitor.action_json->>'Kind'='resume_wait' AND monitor.action_json->>'TaskID'=$4
 AND (monitor.action_json->>'TaskRevision')::bigint=$5 AND (monitor.action_json->>'WaitSequence')::bigint=$6
 AND monitor.action_json->>'EventType'=$7)`, binding.SourceID, binding.OwnerID, binding.SourceAuthorizationVersion,
				binding.TaskID, binding.TaskRevision, binding.WaitSequence, binding.EventType).Scan(&current)
			if err != nil {
				return err
			}
			if !current {
				return domain.NewError(domain.CodeConflict, "monitor does not target this step wait")
			}
		}
		var priorVersion int64
		err = tx.QueryRow(ctx, `SELECT source_authorization_version FROM task_plan_step_wait_sources
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND source_kind=$4 AND source_id=$5 AND event_type=$6`,
			binding.TaskID, binding.TaskRevision, binding.WaitSequence, string(binding.SourceKind), binding.SourceID, binding.EventType).Scan(&priorVersion)
		if err == nil {
			if priorVersion != binding.SourceAuthorizationVersion {
				return domain.NewError(domain.CodeConflict, "step wait source version changed")
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_plan_step_wait_sources
(task_id,owner_id,task_revision,wait_seq,source_kind,source_id,source_authorization_version,event_type)
VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, binding.TaskID, binding.OwnerID, binding.TaskRevision, binding.WaitSequence,
			string(binding.SourceKind), binding.SourceID, binding.SourceAuthorizationVersion, binding.EventType)
		return err
	}()
}

// RecordTaskPlanStepWaitEvent admits only the targeted Step wait, source and
// event type. Event insertion and active→ready are one transaction; other
// steps and the Task's execution status remain untouched.
func (s *Store) RecordTaskPlanStepWaitEvent(ctx context.Context, event task.TaskWaitEvent) (bool, error) {
	if err := event.Validate(); err != nil {
		return false, domain.InvalidArgument("task_step_wait_event", "step wait event is invalid")
	}
	if event.SourceKind == task.TaskWaitEventSourceWebhook || event.SourceKind == task.TaskWaitEventSourceTimer {
		// A webhook body cannot nominate a Step. Only the server-side receipt
		// fan-out may resolve a bound wait and insert its event in one transaction.
		return false, domain.NewError(domain.CodeForbidden, "step wait event requires a server-issued receipt")
	}
	var accepted bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		accepted, err = recordTaskPlanStepWaitEventInTx(ctx, tx, event)
		return err
	})
	return accepted, err
}

func recordTaskPlanStepWaitEventInTx(ctx context.Context, tx pgx.Tx, event task.TaskWaitEvent) (bool, error) {
	var accepted bool
	err := func() error {
		if err := lockCurrentTaskPlanStepWait(ctx, tx, event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence); err != nil {
			return err
		}
		var priorOwner, priorType, priorKind, priorSource string
		var priorRevision, priorSequence, priorAuth, priorSourceAuth int64
		err := tx.QueryRow(ctx, `SELECT owner_id,task_revision,task_authorization_version,wait_seq,event_type,source_kind,source_id,source_authorization_version
FROM task_plan_step_wait_events WHERE task_id=$1 AND event_id=$2`, event.TaskID, event.EventID).
			Scan(&priorOwner, &priorRevision, &priorAuth, &priorSequence, &priorType, &priorKind, &priorSource, &priorSourceAuth)
		if err == nil {
			if priorOwner != event.OwnerID || priorRevision != event.TaskRevision || priorAuth != event.TaskAuthorizationVersion ||
				priorSequence != event.WaitSequence || priorType != event.EventType || priorKind != string(event.SourceKind) ||
				priorSource != event.SourceID || priorSourceAuth != event.SourceAuthorizationVersion {
				return domain.NewError(domain.CodeIdempotencyConflict, "step wait event was reused for a different target")
			}
			accepted = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var usedByTaskWait bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_external_wait_events WHERE task_id=$1 AND event_id=$2)`,
			event.TaskID, event.EventID).Scan(&usedByTaskWait); err != nil {
			return err
		}
		if usedByTaskWait {
			return domain.NewError(domain.CodeIdempotencyConflict, "wait event already belongs to a whole Task")
		}
		var state string
		var eventTypes []string
		var validTime bool
		var authorizationVersion int64
		err = tx.QueryRow(ctx, `SELECT state,wake_event_types,expires_at>clock_timestamp()
 AND (business_deadline_at IS NULL OR business_deadline_at>clock_timestamp()),authorization_version
FROM task_plan_step_waits WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 FOR UPDATE`,
			event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence).Scan(&state, &eventTypes, &validTime, &authorizationVersion)
		if err != nil {
			return err
		}
		isTimer := event.SourceKind == task.TaskWaitEventSourceTimer && event.SourceID == stepWaitTimerSourceID &&
			event.SourceAuthorizationVersion == 1 && (event.EventType == "recheck_due" || event.EventType == "source_changed")
		if authorizationVersion != event.TaskAuthorizationVersion || !validTime || (event.SourceKind == task.TaskWaitEventSourceTimer && !isTimer) ||
			(state != string(task.WaitStatePrepared) && state != string(task.WaitStateActive) && state != string(task.WaitStateReady)) ||
			(!isTimer && !containsString(eventTypes, event.EventType)) {
			return nil
		}
		var conversationID string
		if err := tx.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1 AND owner_id=$2`, event.TaskID, event.OwnerID).Scan(&conversationID); err != nil {
			return err
		}
		if event.SourceKind == task.TaskWaitEventSourceWebhook {
			allowed, err := authorizeWebhookTaskWaitEventTx(ctx, tx, event, conversationID)
			if err != nil {
				return err
			}
			if !allowed {
				return nil
			}
		}
		var sourceVersion int64
		err = tx.QueryRow(ctx, `SELECT authorization_version FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind=$2 AND source_id=$3 AND enabled FOR SHARE`,
			event.OwnerID, string(event.SourceKind), event.SourceID).Scan(&sourceVersion)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && sourceVersion != event.SourceAuthorizationVersion {
			return nil
		}
		if err != nil {
			return err
		}
		var bound bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_sources source
WHERE source.task_id=$1 AND source.owner_id=$2 AND source.task_revision=$3 AND source.wait_seq=$4
 AND source.source_kind=$5 AND source.source_id=$6 AND source.source_authorization_version=$7 AND source.event_type=$8)`,
			event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence, string(event.SourceKind), event.SourceID,
			event.SourceAuthorizationVersion, event.EventType).Scan(&bound)
		if err != nil {
			return err
		}
		if !bound {
			return nil
		}
		if event.SourceKind == task.TaskWaitEventSourceSchedule {
			current, err := taskPlanStepWaitScheduleSourceCurrent(ctx, tx, event.TaskID, event.OwnerID, event.TaskRevision,
				event.WaitSequence, event.SourceID, event.SourceAuthorizationVersion, event.EventType, event.EventID)
			if err != nil {
				return err
			}
			if !current {
				return nil
			}
		}
		if event.SourceKind == task.TaskWaitEventSourceMonitor {
			var current bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM monitor_action_outbox outbox JOIN monitors monitor
 ON monitor.id=outbox.monitor_id AND monitor.owner_id=outbox.owner_id
WHERE outbox.id=$1 AND outbox.owner_id=$2 AND outbox.monitor_id=$3 AND outbox.action_kind='resume_wait'
 AND outbox.generation=$4 AND outbox.target_task_id=$5 AND outbox.target_task_revision=$6
 AND outbox.target_wait_sequence=$7 AND outbox.target_event_type=$8
 AND outbox.status IN ('pending','dispatched') AND monitor.generation=outbox.generation
 AND monitor.version=outbox.monitor_version AND monitor.authorization_version=outbox.authorization_version
 AND monitor.status IN ('enabled','satisfied') AND monitor.expires_at>clock_timestamp()
 AND monitor.action_json->>'Kind'='resume_wait' AND monitor.action_json->>'TaskID'=outbox.target_task_id
 AND (monitor.action_json->>'TaskRevision')::bigint=outbox.target_task_revision
 AND (monitor.action_json->>'WaitSequence')::bigint=outbox.target_wait_sequence
 AND monitor.action_json->>'EventType'=outbox.target_event_type
 AND EXISTS (SELECT 1 FROM monitor_observations observation WHERE observation.monitor_id=outbox.monitor_id
   AND observation.owner_id=outbox.owner_id AND observation.generation=outbox.generation
   AND observation.lease_version=outbox.observation_lease AND observation.outcome='satisfied')
 AND NOT EXISTS (SELECT 1 FROM monitor_observations newer WHERE newer.monitor_id=outbox.monitor_id
   AND newer.owner_id=outbox.owner_id AND (newer.generation,newer.lease_version)>(outbox.generation,outbox.observation_lease)))`, event.EventID, event.OwnerID,
				event.SourceID, event.SourceAuthorizationVersion, event.TaskID, event.TaskRevision, event.WaitSequence, event.EventType).Scan(&current)
			if err != nil {
				return fmt.Errorf("verify step wait monitor event: %w", err)
			}
			if !current {
				return nil
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_plan_step_wait_events
(task_id,owner_id,task_revision,wait_seq,event_id,event_type,task_authorization_version,source_kind,source_id,source_authorization_version)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence,
			event.EventID, event.EventType, event.TaskAuthorizationVersion, string(event.SourceKind), event.SourceID, event.SourceAuthorizationVersion)
		if err != nil {
			return fmt.Errorf("persist step wait event: %w", err)
		}
		if state == string(task.WaitStateActive) {
			if _, err := tx.Exec(ctx, `UPDATE task_plan_step_waits SET state='ready',ready_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND state='active'`,
				event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence); err != nil {
				return err
			}
		}
		accepted = true
		return nil
	}()
	return accepted, err
}

// The MA07 rebind transaction owns Workspace→Task→Attempt locks, verifies the
// old process stop receipt and reconciles all side effects before calling this
// helper. It preserves the original prepared/active/ready state until the
// Worker has revalidated or consumed the corresponding checkpoint.
func validateTaskPlanStepWaitRebindInTx(ctx context.Context, tx pgx.Tx, fence app.AgentInstanceFence, attemptID string, waitSeq int64) error {
	if tx == nil || fence.Validate() != nil || attemptID == "" || waitSeq < 1 {
		return domain.InvalidArgument("task_step_wait", "step wait rebind identity is invalid")
	}
	var taskRevision, planRevision int64
	var state string
	err := tx.QueryRow(ctx, `SELECT w.task_revision,w.plan_revision,w.state FROM task_plan_step_waits w
JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id AND a.task_id=w.task_id AND a.owner_id=w.owner_id
JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.owner_id=w.owner_id AND child.session_id=w.child_session_id
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
 AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=w.root_session_id
 AND checkpoint.through_seq=w.checkpoint_through_sequence AND checkpoint.digest=w.checkpoint_digest
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.attempt_id=$3 AND w.wait_seq=$4 AND w.state IN ('prepared','active','ready')
 AND (w.state='ready' OR w.expires_at>clock_timestamp())
 AND w.authorization_version=$5 AND w.root_session_id=$6 AND (w.business_deadline_at IS NULL OR w.business_deadline_at>clock_timestamp())
 AND child.parent_session_id=w.root_session_id AND child.task_revision=w.task_revision AND child.cancel_requested_at IS NULL
 AND child.checkpoint_through_seq=w.checkpoint_through_sequence AND child.checkpoint_digest=w.checkpoint_digest
 AND a.task_revision=w.task_revision AND a.plan_revision=w.plan_revision AND a.plan_step_id=w.plan_step_id
 AND a.state='running' AND a.authorization_version=w.authorization_version AND a.agent_session_id=w.root_session_id
 AND a.agent_instance_id=w.agent_instance_id AND a.agent_generation=w.agent_generation
 AND a.lease_owner=w.lease_owner AND a.lease_version=w.lease_version FOR UPDATE OF w`,
		fence.TaskID, fence.OwnerID, attemptID, waitSeq, fence.AuthorizationVersion, fence.AgentSessionID).
		Scan(&taskRevision, &planRevision, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "step wait is not ready for rebind")
	}
	if err != nil {
		return fmt.Errorf("lock step wait for rebind: %w", err)
	}
	plan, err := latestTaskPlan(ctx, tx, fence.TaskID, taskRevision)
	if err != nil {
		return err
	}
	if plan == nil || plan.Revision != planRevision {
		return domain.NewError(domain.CodeConflict, "step wait plan changed")
	}
	switch task.WaitState(state) {
	case task.WaitStatePrepared:
		// Prepared waits are not yet listening. Their trusted source binding
		// will be checked separately before activation or a wake is consumed.
		return nil
	case task.WaitStateActive:
		var bound bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_sources
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4)`,
			fence.TaskID, fence.OwnerID, taskRevision, waitSeq).Scan(&bound); err != nil {
			return err
		}
		if !bound {
			// Registration can precede the trusted integration's source binding.
			// It remains blocked and is not eligible for release or wake.
			return nil
		}
		return lockTaskPlanStepWaitSources(ctx, tx, fence.TaskID, fence.OwnerID, taskRevision, waitSeq)
	case task.WaitStateReady:
		return lockCurrentTaskPlanStepWaitWakeSource(ctx, tx, fence.TaskID, fence.OwnerID, taskRevision, waitSeq, fence.AuthorizationVersion, "")
	default:
		return domain.NewError(domain.CodeConflict, "step wait is not recoverable")
	}
}

// A wake receipt is immutable, but the source grant can later be revoked.
// Keep the current source grant locked through rebind and recheck source
// configuration; a historical event alone never authorizes a new execution.
func lockCurrentTaskPlanStepWaitWakeSource(ctx context.Context, tx pgx.Tx, taskID, ownerID string, revision, sequence, authVersion int64, wantedEventID string) error {
	var event task.TaskWaitEvent
	var kind string
	err := tx.QueryRow(ctx, `SELECT event.event_id,event.event_type,event.source_kind,event.source_id,event.source_authorization_version
FROM task_plan_step_wait_events event JOIN task_plan_step_wait_sources binding
 ON binding.task_id=event.task_id AND binding.owner_id=event.owner_id AND binding.task_revision=event.task_revision
 AND binding.wait_seq=event.wait_seq AND binding.source_kind=event.source_kind AND binding.source_id=event.source_id
 AND binding.source_authorization_version=event.source_authorization_version AND binding.event_type=event.event_type
JOIN task_wait_event_sources source ON source.owner_id=event.owner_id AND source.source_kind=event.source_kind
 AND source.source_id=event.source_id AND source.authorization_version=event.source_authorization_version AND source.enabled
WHERE event.task_id=$1 AND event.owner_id=$2 AND event.task_revision=$3 AND event.wait_seq=$4 AND event.task_authorization_version=$5
 AND ($6::text='' OR event.event_id=$6)
ORDER BY CASE WHEN event.source_kind='timer' AND event.event_type='source_changed' THEN 0 ELSE 1 END,event.received_at,event.event_id LIMIT 1`, taskID, ownerID, revision, sequence, authVersion, wantedEventID).
		Scan(&event.EventID, &event.EventType, &kind, &event.SourceID, &event.SourceAuthorizationVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "step wait wake authorization is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock step wait wake source: %w", err)
	}
	event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence = taskID, ownerID, revision, sequence
	event.TaskAuthorizationVersion, event.SourceKind = authVersion, task.TaskWaitEventSourceKind(kind)
	if event.SourceKind == task.TaskWaitEventSourceWebhook {
		var conversationID string
		if err := tx.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).Scan(&conversationID); err != nil {
			return err
		}
		allowed, err := authorizeWebhookTaskWaitEventTx(ctx, tx, event, conversationID)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.NewError(domain.CodeConflict, "step wait webhook authorization changed")
		}
	}
	// Lock the source only after the webhook trigger; then repeat the complete
	// event/binding check so a concurrent revocation cannot be hidden by the
	// preliminary, unlocked lookup above.
	var current int64
	err = tx.QueryRow(ctx, `SELECT source.authorization_version FROM task_plan_step_wait_events event
JOIN task_plan_step_wait_sources binding ON binding.task_id=event.task_id AND binding.owner_id=event.owner_id
 AND binding.task_revision=event.task_revision AND binding.wait_seq=event.wait_seq AND binding.source_kind=event.source_kind
 AND binding.source_id=event.source_id AND binding.source_authorization_version=event.source_authorization_version AND binding.event_type=event.event_type
JOIN task_wait_event_sources source ON source.owner_id=event.owner_id AND source.source_kind=event.source_kind
 AND source.source_id=event.source_id AND source.authorization_version=event.source_authorization_version AND source.enabled
WHERE event.task_id=$1 AND event.owner_id=$2 AND event.task_revision=$3 AND event.wait_seq=$4
 AND event.task_authorization_version=$5 AND event.event_id=$6 AND event.event_type=$7 AND event.source_kind=$8
 AND event.source_id=$9 AND event.source_authorization_version=$10 FOR SHARE OF source,binding`,
		taskID, ownerID, revision, sequence, authVersion, event.EventID, event.EventType, string(event.SourceKind),
		event.SourceID, event.SourceAuthorizationVersion).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "step wait wake authorization changed")
	}
	if err != nil {
		return fmt.Errorf("lock step wait wake source: %w", err)
	}
	if event.SourceKind == task.TaskWaitEventSourceMonitor {
		allowed, err := taskPlanStepWaitMonitorEventCurrent(ctx, tx, event)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.NewError(domain.CodeConflict, "step wait monitor authorization changed")
		}
	}
	if event.SourceKind == task.TaskWaitEventSourceSchedule {
		allowed, err := taskPlanStepWaitScheduleSourceCurrent(ctx, tx, taskID, ownerID, revision, sequence,
			event.SourceID, event.SourceAuthorizationVersion, event.EventType, event.EventID)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.NewError(domain.CodeConflict, "step wait Schedule authorization changed")
		}
	}
	if event.SourceKind == task.TaskWaitEventSourceTimer {
		var valid bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_timer_receipts receipt
WHERE receipt.task_id=$1 AND receipt.task_revision=$2 AND receipt.wait_seq=$3 AND receipt.event_id=$4
 AND receipt.event_type=$5 AND receipt.scheduled_at<=receipt.created_at)`, taskID, revision, sequence, event.EventID, event.EventType).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid || event.SourceID != stepWaitTimerSourceID || event.SourceAuthorizationVersion != 1 {
			return domain.NewError(domain.CodeConflict, "step wait timer receipt is unavailable")
		}
	}
	return nil
}

// A Schedule event is evidence only when it is the durable one-shot receipt
// for this exact wait. A completed delivery retains its source grant until the
// child consumes the event; explicit revocation invalidates the source version.
func taskPlanStepWaitScheduleSourceCurrent(ctx context.Context, tx pgx.Tx, taskID, ownerID string,
	revision, sequence int64, sourceID string, sourceVersion int64, eventType, eventID string) (bool, error) {
	var valid bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schedule_followups followup
WHERE followup.schedule_id=$1 AND followup.owner_id=$2 AND followup.task_id=$3 AND followup.task_revision=$4
 AND followup.wait_sequence=$5 AND followup.event_type=$6 AND followup.authorization_version=$7
 AND (($8::text='' AND followup.enabled) OR EXISTS (SELECT 1 FROM schedule_followup_receipts receipt
   WHERE receipt.schedule_id=followup.schedule_id AND receipt.owner_id=followup.owner_id
    AND receipt.task_id=$3 AND receipt.task_revision=$4 AND receipt.wait_sequence=$5 AND receipt.event_type=$6
    AND receipt.source_authorization_version=$7 AND ($8::text='' OR receipt.id=$8)
    AND receipt.status IN ('pending','dispatched') AND (followup.enabled OR receipt.status='dispatched')
    AND ($8::text<>'' OR EXISTS (SELECT 1 FROM task_plan_step_wait_events event WHERE event.event_id=receipt.id
      AND event.task_id=$3 AND event.owner_id=$2 AND event.task_revision=$4 AND event.wait_seq=$5
      AND event.source_kind='schedule' AND event.source_id=$1 AND event.source_authorization_version=$7 AND event.event_type=$6)))))`,
		sourceID, ownerID, taskID, revision, sequence, eventType, sourceVersion, eventID).Scan(&valid)
	return valid, err
}

func taskPlanStepWaitMonitorEventCurrent(ctx context.Context, tx pgx.Tx, event task.TaskWaitEvent) (bool, error) {
	var current bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM monitor_action_outbox outbox JOIN monitors monitor
 ON monitor.id=outbox.monitor_id AND monitor.owner_id=outbox.owner_id
WHERE outbox.id=$1 AND outbox.owner_id=$2 AND outbox.monitor_id=$3 AND outbox.action_kind='resume_wait'
 AND outbox.generation=$4 AND outbox.target_task_id=$5 AND outbox.target_task_revision=$6
 AND outbox.target_wait_sequence=$7 AND outbox.target_event_type=$8
 AND outbox.status IN ('pending','dispatched') AND monitor.generation=outbox.generation
 AND monitor.version=outbox.monitor_version AND monitor.authorization_version=outbox.authorization_version
 AND monitor.status IN ('enabled','satisfied')
 AND monitor.action_json->>'Kind'='resume_wait' AND monitor.action_json->>'TaskID'=outbox.target_task_id
 AND (monitor.action_json->>'TaskRevision')::bigint=outbox.target_task_revision
 AND (monitor.action_json->>'WaitSequence')::bigint=outbox.target_wait_sequence
 AND monitor.action_json->>'EventType'=outbox.target_event_type
 AND EXISTS (SELECT 1 FROM monitor_observations observation WHERE observation.monitor_id=outbox.monitor_id
   AND observation.owner_id=outbox.owner_id AND observation.generation=outbox.generation
   AND observation.lease_version=outbox.observation_lease AND observation.outcome='satisfied')
 AND NOT EXISTS (SELECT 1 FROM monitor_observations newer WHERE newer.monitor_id=outbox.monitor_id
   AND newer.owner_id=outbox.owner_id AND (newer.generation,newer.lease_version)>(outbox.generation,outbox.observation_lease)))`,
		event.EventID, event.OwnerID, event.SourceID, event.SourceAuthorizationVersion, event.TaskID, event.TaskRevision,
		event.WaitSequence, event.EventType).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("verify step wait monitor event: %w", err)
	}
	return current, nil
}

func markTaskPlanStepWaitReboundInTx(ctx context.Context, tx pgx.Tx, fence app.AgentInstanceFence, attemptID string, waitSeq int64) error {
	if tx == nil || fence.Validate() != nil || attemptID == "" || waitSeq < 1 {
		return domain.InvalidArgument("task_step_wait", "step wait rebind identity is invalid")
	}
	result, err := tx.Exec(ctx, `UPDATE task_plan_step_waits w SET
agent_instance_id=$5,agent_generation=$6,lease_owner=$7,lease_version=$8,
resumed_lease_owner=$7,resumed_lease_version=$8,updated_at=clock_timestamp()
FROM task_plan_node_attempts a WHERE w.task_id=$1 AND w.owner_id=$2 AND w.attempt_id=$3 AND w.wait_seq=$4
 AND w.state IN ('prepared','active','ready') AND w.authorization_version=$9 AND w.root_session_id=$10
 AND a.attempt_id=w.attempt_id AND a.task_id=w.task_id AND a.owner_id=w.owner_id AND a.state='running'
 AND a.agent_instance_id=$5 AND a.agent_generation=$6 AND a.lease_owner=$7 AND a.lease_version=$8
 AND a.authorization_version=$9 AND a.agent_session_id=$10`, fence.TaskID, fence.OwnerID, attemptID, waitSeq,
		fence.AgentInstanceID, fence.AgentGeneration, fence.LeaseOwner, fence.LeaseVersion,
		fence.AuthorizationVersion, fence.AgentSessionID)
	if err != nil {
		return fmt.Errorf("record step wait rebound lease: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "step wait rebind fence changed")
	}
	return nil
}
