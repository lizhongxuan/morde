package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

// LookupTaskPlanStepWait recovers the existing wait identity before a Worker
// prepares or rebinds a child call. It never consumes or replays an operation.
func (s *Store) LookupTaskPlanStepWait(ctx context.Context, input app.TaskPlanStepWaitLookup) (app.TaskPlanStepWaitLookupResult, bool, error) {
	if ctx == nil || input.Fence.Validate() != nil || !app.ValidDSHModelToolCallID(input.ChildSessionID) ||
		input.ChildSessionID == input.Fence.AgentSessionID || !app.ValidDSHModelToolCallID(input.CallID) {
		return app.TaskPlanStepWaitLookupResult{}, false, domain.InvalidArgument("task_step_wait", "step wait lookup identity is invalid")
	}
	var result app.TaskPlanStepWaitLookupResult
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockTaskPlanStepWaitFence(ctx, tx, input.Fence); err != nil {
			return err
		}
		var attemptID string
		err := tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND child_session_id=$3 AND call_id=$4`,
			input.Fence.TaskID, input.Fence.OwnerID, input.ChildSessionID, input.CallID).Scan(&attemptID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("find child step wait: %w", err)
		}
		var lockedAttempt string
		if err := tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_node_attempts WHERE attempt_id=$1 AND task_id=$2 AND owner_id=$3 FOR UPDATE`,
			attemptID, input.Fence.TaskID, input.Fence.OwnerID).Scan(&lockedAttempt); err != nil {
			return fmt.Errorf("lock child step wait Attempt: %w", err)
		}
		result.Wait, err = scanTaskPlanStepWait(tx.QueryRow(ctx, `SELECT `+taskPlanStepWaitColumns+` FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND child_session_id=$3 AND call_id=$4 AND attempt_id=$5 FOR UPDATE`,
			input.Fence.TaskID, input.Fence.OwnerID, input.ChildSessionID, input.CallID, attemptID))
		if err != nil {
			return fmt.Errorf("lock child step wait: %w", err)
		}
		var currentRevision, desiredRevision, oldGeneration, oldLeaseVersion int64
		var oldInstanceID, oldLeaseOwner, rootSessionID string
		var valid, registrationCurrent bool
		err = tx.QueryRow(ctx, `SELECT t.current_revision,t.desired_revision,w.agent_instance_id,w.agent_generation,w.lease_owner,w.lease_version,
w.root_session_id,w.request_digest,w.admission_digest,
(w.state='ready' OR w.state='consumed' OR w.expires_at>clock_timestamp())
 AND (w.state='consumed' OR w.business_deadline_at IS NULL OR w.business_deadline_at>clock_timestamp()),
EXISTS(SELECT 1 FROM task_plan_node_attempts a JOIN task_plan_step_execution_bindings binding
 ON binding.attempt_id=a.attempt_id AND binding.task_id=a.task_id AND binding.execution_kind='child_session' AND binding.execution_id=w.child_session_id
 JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.owner_id=w.owner_id AND child.session_id=w.child_session_id
 WHERE a.attempt_id=w.attempt_id AND a.task_id=w.task_id AND a.owner_id=w.owner_id AND a.task_revision=w.task_revision
  AND a.plan_revision=w.plan_revision AND a.plan_step_id=w.plan_step_id AND a.state='running'
  AND a.authorization_version=w.authorization_version AND a.agent_session_id=w.root_session_id
  AND a.agent_instance_id=w.agent_instance_id AND a.agent_generation=w.agent_generation
  AND a.lease_owner=w.lease_owner AND a.lease_version=w.lease_version
  AND child.parent_session_id=w.root_session_id AND child.task_revision=w.task_revision AND child.cancel_requested_at IS NULL
  AND ((w.state<>'consumed' AND child.checkpoint_through_seq=w.checkpoint_through_sequence AND child.checkpoint_digest=w.checkpoint_digest
     AND EXISTS(SELECT 1 FROM task_agent_checkpoints checkpoint WHERE checkpoint.task_id=w.task_id AND checkpoint.owner_id=w.owner_id
       AND checkpoint.agent_session_id=w.child_session_id AND checkpoint.agent_root_session_id=w.root_session_id
       AND checkpoint.through_seq=w.checkpoint_through_sequence AND checkpoint.digest=w.checkpoint_digest))
   OR (w.state='consumed' AND child.checkpoint_through_seq>=w.consumed_checkpoint_through
     AND EXISTS(SELECT 1 FROM task_agent_checkpoints checkpoint WHERE checkpoint.task_id=w.task_id AND checkpoint.owner_id=w.owner_id
       AND checkpoint.agent_session_id=w.child_session_id AND checkpoint.agent_root_session_id=w.root_session_id
       AND checkpoint.through_seq=w.consumed_checkpoint_through AND checkpoint.digest=w.consumed_checkpoint_digest))))
FROM task_plan_step_waits w JOIN tasks t ON t.id=w.task_id AND t.owner_id=w.owner_id
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.attempt_id=$3 AND w.wait_seq=$4`, input.Fence.TaskID,
			input.Fence.OwnerID, attemptID, result.Wait.WaitSequence).Scan(&currentRevision, &desiredRevision, &oldInstanceID,
			&oldGeneration, &oldLeaseOwner, &oldLeaseVersion, &rootSessionID, &result.RequestDigest, &result.AdmissionDigest,
			&registrationCurrent, &valid)
		if err != nil {
			return fmt.Errorf("verify child step wait: %w", err)
		}
		if !valid || currentRevision != result.Wait.TaskRevision || desiredRevision != currentRevision ||
			result.Wait.AuthorizationVersion != input.Fence.AuthorizationVersion || rootSessionID != input.Fence.AgentSessionID {
			return domain.NewError(domain.CodeConflict, "child step wait identity changed")
		}
		if !registrationCurrent {
			return domain.NewError(domain.CodeConflict, "expired step wait requires condition recovery")
		}
		if result.Wait.State != task.WaitStatePrepared && result.Wait.State != task.WaitStateActive &&
			result.Wait.State != task.WaitStateReady && result.Wait.State != task.WaitStateConsumed {
			return domain.NewError(domain.CodeConflict, "child step wait is no longer recoverable")
		}
		plan, err := latestTaskPlan(ctx, tx, input.Fence.TaskID, currentRevision)
		if err != nil {
			return err
		}
		if plan == nil || plan.Revision != result.Wait.PlanRevision || !planHasStep(*plan, result.Wait.PlanStepID) {
			return domain.NewError(domain.CodeConflict, "child step wait plan changed")
		}
		sameFence := oldInstanceID == input.Fence.AgentInstanceID && oldGeneration == input.Fence.AgentGeneration &&
			oldLeaseOwner == input.Fence.LeaseOwner && oldLeaseVersion == input.Fence.LeaseVersion
		if !sameFence {
			if oldGeneration >= input.Fence.AgentGeneration {
				return domain.NewError(domain.CodeConflict, "old step wait Agent was not replaced")
			}
			old, err := lockAgentInstance(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID, oldGeneration)
			if err != nil {
				return err
			}
			if old.State != "stopped" || !validAgentStopEvidence(old) || old.Fence.AgentInstanceID != oldInstanceID ||
				old.Fence.AgentSessionID != rootSessionID || old.Fence.LeaseOwner != oldLeaseOwner || old.Fence.LeaseVersion != oldLeaseVersion ||
				old.Fence.AuthorizationVersion != result.Wait.AuthorizationVersion || old.Fence.EngineVersion != input.Fence.EngineVersion ||
				old.Fence.ProfileVersion != input.Fence.ProfileVersion {
				return domain.NewError(domain.CodeConflict, "old step wait Agent stop is unconfirmed")
			}
		}
		rows, err := tx.Query(ctx, `SELECT source_kind,source_id,source_authorization_version,event_type FROM task_plan_step_wait_sources
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 ORDER BY source_kind,source_id,event_type`,
			input.Fence.TaskID, input.Fence.OwnerID, currentRevision, result.Wait.WaitSequence)
		if err != nil {
			return err
		}
		result.Sources = []app.TaskPlanStepWaitSourceBinding{}
		for rows.Next() {
			binding := app.TaskPlanStepWaitSourceBinding{TaskID: input.Fence.TaskID, OwnerID: input.Fence.OwnerID,
				TaskRevision: currentRevision, WaitSequence: result.Wait.WaitSequence}
			if err := rows.Scan(&binding.SourceKind, &binding.SourceID, &binding.SourceAuthorizationVersion, &binding.EventType); err != nil {
				rows.Close()
				return err
			}
			result.Sources = append(result.Sources, binding)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if (result.Wait.State == task.WaitStatePrepared || result.Wait.State == task.WaitStateActive) && len(result.Sources) > 0 {
			if err := lockTaskPlanStepWaitSources(ctx, tx, input.Fence.TaskID, input.Fence.OwnerID, currentRevision, result.Wait.WaitSequence); err != nil {
				return err
			}
		} else if result.Wait.State == task.WaitStateReady && len(result.Sources) == 0 {
			return domain.NewError(domain.CodeConflict, "step wait source is unavailable")
		}
		if result.Wait.State == task.WaitStateReady {
			var event task.TaskWaitEvent
			err := tx.QueryRow(ctx, `SELECT event_id,event_type,source_kind,source_id,source_authorization_version
FROM task_plan_step_wait_events WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4
 AND task_authorization_version=$5
ORDER BY CASE WHEN source_kind='timer' AND event_type='source_changed' THEN 0 ELSE 1 END,received_at,event_id LIMIT 1`, input.Fence.TaskID, input.Fence.OwnerID,
				currentRevision, result.Wait.WaitSequence, input.Fence.AuthorizationVersion).
				Scan(&event.EventID, &event.EventType, &event.SourceKind, &event.SourceID, &event.SourceAuthorizationVersion)
			if err != nil {
				return domain.NewError(domain.CodeConflict, "step wait wake event is unavailable")
			}
			event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence = input.Fence.TaskID, input.Fence.OwnerID, currentRevision, result.Wait.WaitSequence
			event.TaskAuthorizationVersion = input.Fence.AuthorizationVersion
			if err := lockCurrentTaskPlanStepWaitWakeSource(ctx, tx, event.TaskID, event.OwnerID, event.TaskRevision,
				event.WaitSequence, event.TaskAuthorizationVersion, event.EventID); err != nil {
				return err
			}
			result.ReadyEvent = &event
		}
		if len(result.RequestDigest) != 32 || len(result.AdmissionDigest) != 32 || bytes.Equal(result.AdmissionDigest, make([]byte, 32)) {
			return domain.NewError(domain.CodeConflict, "step wait request proof is unavailable")
		}
		found = true
		return nil
	})
	return result, found, err
}

// ValidateMonitorStepWaitTarget is the authorization service's read-side
// check; Monitor creation repeats it inside its own transaction before binding.
func (s *Store) ValidateMonitorStepWaitTarget(ctx context.Context, ownerID, conversationID string, action monitor.Action) (bool, error) {
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		found, err = validateMonitorStepWaitTargetInTx(ctx, tx, ownerID, conversationID, action, false)
		return err
	})
	return found, err
}

func validateMonitorStepWaitTargetInTx(ctx context.Context, tx pgx.Tx, ownerID, conversationID string, action monitor.Action, binding bool) (bool, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidConversationID(conversationID) || action.Kind != monitor.ActionResume || action.Validate() != nil {
		return false, domain.InvalidArgument("task_step_wait", "monitor step wait identity is invalid")
	}
	var found bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4)`, action.TaskID, ownerID, action.TaskRevision, action.WaitSequence).Scan(&found); err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if err := lockCurrentTaskPlanStepWait(ctx, tx, action.TaskID, ownerID, action.TaskRevision, action.WaitSequence); err != nil {
		return false, err
	}
	var storedConversation, state string
	var eventTypes []string
	var current bool
	err := tx.QueryRow(ctx, `SELECT t.conversation_id,w.state,w.wake_event_types,w.expires_at>clock_timestamp()
AND (w.business_deadline_at IS NULL OR w.business_deadline_at>clock_timestamp())
FROM task_plan_step_waits w JOIN tasks t ON t.id=w.task_id AND t.owner_id=w.owner_id
WHERE w.task_id=$1 AND w.owner_id=$2 AND w.task_revision=$3 AND w.wait_seq=$4`, action.TaskID, ownerID,
		action.TaskRevision, action.WaitSequence).Scan(&storedConversation, &state, &eventTypes, &current)
	if err != nil {
		return false, fmt.Errorf("read monitor step wait target: %w", err)
	}
	allowedState := state == string(task.WaitStatePrepared) || state == string(task.WaitStateActive) ||
		(!binding && state == string(task.WaitStateReady))
	if storedConversation != conversationID || !current || !allowedState || !containsString(eventTypes, action.EventType) {
		return false, domain.NewError(domain.CodeConflict, "monitor step wait target changed")
	}
	return true, nil
}
