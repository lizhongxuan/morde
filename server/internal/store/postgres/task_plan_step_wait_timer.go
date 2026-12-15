package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"

	"github.com/jackc/pgx/v5"
)

const stepWaitTimerSourceID = "internal-step-recheck"

// Timer grants are created only by the server along with the exact wait.
// Both events ask the child to recheck; neither asserts condition success.
func bindInternalStepWaitTimerInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string, revision, sequence int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO task_wait_event_sources(owner_id,source_kind,source_id,authorization_version,enabled)
VALUES($1,'timer',$2,1,true) ON CONFLICT (owner_id,source_kind,source_id) DO NOTHING`, ownerID, stepWaitTimerSourceID)
	if err != nil {
		return err
	}
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT enabled AND authorization_version=1 FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='timer' AND source_id=$2 FOR SHARE`, ownerID, stepWaitTimerSourceID).Scan(&enabled)
	if err != nil {
		return err
	}
	if !enabled {
		return domain.NewError(domain.CodeConflict, "step wait timer authorization changed")
	}
	for _, eventType := range []string{"recheck_due", "source_changed"} {
		_, err := tx.Exec(ctx, `INSERT INTO task_plan_step_wait_sources
(task_id,owner_id,task_revision,wait_seq,source_kind,source_id,source_authorization_version,event_type)
VALUES($1,$2,$3,$4,'timer',$5,1,$6) ON CONFLICT DO NOTHING`, taskID, ownerID, revision, sequence, stepWaitTimerSourceID, eventType)
		if err != nil {
			return err
		}
	}
	return nil
}

type stepWaitTimerCandidate struct {
	taskID, ownerID string
	revision, seq   int64
	recheckAt       time.Time
}

// ClaimDuePlanStepWait processes at most one durable timer/renewal per call.
// Stale or revoked Task credentials are skipped; unrelated waits continue.
// Selection is only a hint: all mutable facts are rechecked under the normal
// Workspace -> Task -> Attempt -> wait -> source lock order before writing.
func (s *Store) ClaimDuePlanStepWait(ctx context.Context) (bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT w.task_id,w.owner_id,w.task_revision,w.wait_seq,
COALESCE(w.recheck_at,w.expires_at) AS due
FROM task_plan_step_waits w JOIN tasks t ON t.id=w.task_id AND t.owner_id=w.owner_id
WHERE w.state IN ('prepared','active','ready')
 AND EXISTS (SELECT 1 FROM task_plan_step_wait_sources timer WHERE timer.task_id=w.task_id AND timer.owner_id=w.owner_id
  AND timer.task_revision=w.task_revision AND timer.wait_seq=w.wait_seq AND timer.source_kind='timer'
  AND timer.source_id=$1 AND timer.event_type='source_changed')
 AND ((w.business_deadline_at IS NOT NULL AND w.business_deadline_at<=clock_timestamp() AND NOT EXISTS (
    SELECT 1 FROM task_plan_step_wait_issues issue WHERE issue.task_id=w.task_id AND issue.task_revision=w.task_revision
     AND issue.wait_seq=w.wait_seq AND issue.reason='step_wait_deadline_reached'))
  OR (NOT EXISTS (SELECT 1 FROM task_plan_step_wait_issues issue
    WHERE issue.task_id=w.task_id AND issue.task_revision=w.task_revision AND issue.wait_seq=w.wait_seq
     AND issue.reason='step_wait_authorization_changed') AND (
    NOT EXISTS (SELECT 1 FROM users usr WHERE usr.id=t.initiator_id AND usr.status='approved')
    OR (t.auth_kind<>'schedule_task' AND NOT EXISTS (SELECT 1 FROM tokens token
      WHERE token.id=t.auth_token_id AND token.owner_id=t.initiator_id AND token.kind=t.auth_kind
       AND token.expires_at>clock_timestamp() AND (t.auth_expires_at IS NULL OR t.auth_expires_at>clock_timestamp())
       AND (token.revoked_at IS NULL OR (token.client_installation_id IS NOT NULL AND t.created_at<token.revoked_at))
       AND ((token.client_installation_id IS NULL AND t.auth_client_installation_id IS NULL AND token.kind<>'client')
         OR (token.client_installation_id=t.auth_client_installation_id AND EXISTS (
           SELECT 1 FROM client_installations installation WHERE installation.id=token.client_installation_id
             AND installation.owner_id=t.initiator_id AND installation.revoked_at IS NULL AND installation.expires_at>clock_timestamp())))))))
  OR (w.state IN ('prepared','active') AND
   ((w.recheck_at IS NOT NULL AND w.recheck_at<=clock_timestamp() AND NOT EXISTS (
      SELECT 1 FROM task_plan_step_wait_timer_receipts receipt WHERE receipt.task_id=w.task_id
       AND receipt.task_revision=w.task_revision AND receipt.wait_seq=w.wait_seq AND receipt.event_type='recheck_due'))
    OR w.expires_at<=clock_timestamp()))
  OR (NOT EXISTS (SELECT 1 FROM task_plan_step_wait_timer_receipts receipt WHERE receipt.task_id=w.task_id
      AND receipt.task_revision=w.task_revision AND receipt.wait_seq=w.wait_seq AND receipt.event_type='source_changed') AND EXISTS (
  SELECT 1 FROM task_plan_step_wait_sources binding LEFT JOIN task_wait_event_sources source
   ON source.owner_id=binding.owner_id AND source.source_kind=binding.source_kind AND source.source_id=binding.source_id
  WHERE binding.task_id=w.task_id AND binding.owner_id=w.owner_id AND binding.task_revision=w.task_revision
   AND binding.wait_seq=w.wait_seq AND binding.source_kind<>'timer' AND (
    source.owner_id IS NULL OR NOT source.enabled OR source.authorization_version<>binding.source_authorization_version
    OR (binding.source_kind='webhook' AND NOT EXISTS (SELECT 1 FROM event_triggers trigger
      WHERE trigger.id=binding.source_id AND trigger.owner_id=binding.owner_id AND trigger.enabled AND trigger.deleted_at IS NULL
       AND (trigger.expires_at IS NULL OR trigger.expires_at>clock_timestamp()) AND trigger.action='wake_wait'
       AND trigger.revision=binding.source_authorization_version AND trigger.action_event_type=binding.event_type
       AND trigger.target_conversation_id=t.conversation_id))
    OR (binding.source_kind='monitor' AND NOT EXISTS (SELECT 1 FROM monitors monitor
      WHERE monitor.id=binding.source_id AND monitor.owner_id=binding.owner_id AND monitor.generation=binding.source_authorization_version
       AND monitor.status IN ('enabled','satisfied') AND monitor.expires_at>clock_timestamp()
       AND monitor.action_json->>'Kind'='resume_wait' AND monitor.action_json->>'TaskID'=binding.task_id
       AND (monitor.action_json->>'TaskRevision')::bigint=binding.task_revision
       AND (monitor.action_json->>'WaitSequence')::bigint=binding.wait_seq AND monitor.action_json->>'EventType'=binding.event_type))
    OR (binding.source_kind='schedule' AND NOT EXISTS (SELECT 1 FROM schedule_followups followup
      WHERE followup.schedule_id=binding.source_id AND followup.owner_id=binding.owner_id AND followup.enabled
       AND followup.task_id=binding.task_id AND followup.task_revision=binding.task_revision AND followup.wait_sequence=binding.wait_seq
       AND followup.event_type=binding.event_type AND followup.authorization_version=binding.source_authorization_version))))))
ORDER BY due,w.task_id,w.task_revision,w.wait_seq`, stepWaitTimerSourceID)
	if err != nil {
		return false, fmt.Errorf("select due step wait timers: %w", err)
	}
	var candidates []stepWaitTimerCandidate
	for rows.Next() {
		var candidate stepWaitTimerCandidate
		if err := rows.Scan(&candidate.taskID, &candidate.ownerID, &candidate.revision, &candidate.seq, &candidate.recheckAt); err != nil {
			rows.Close()
			return false, err
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	for _, candidate := range candidates {
		handled, err := s.advanceStepWaitTimer(ctx, candidate)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeUnauthenticated {
				handled, issueErr := s.recordStepWaitAuthorizationIssue(ctx, candidate)
				if issueErr != nil {
					return false, issueErr
				}
				if handled {
					return true, nil
				}
			}
			switch domain.CodeOf(err) {
			case domain.CodeConflict, domain.CodeForbidden, domain.CodeUnauthenticated, domain.CodeNotFound:
				continue
			default:
				return false, err
			}
		}
		if handled {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) advanceStepWaitTimer(ctx context.Context, candidate stepWaitTimerCandidate) (bool, error) {
	var handled bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentTaskPlanStepWait(ctx, tx, candidate.taskID, candidate.ownerID, candidate.revision, candidate.seq); err != nil {
			return err
		}
		var state string
		var authVersion int64
		var recheckAt, deadline *time.Time
		var expiresAt, now time.Time
		var recordedRecheck, recordedChange bool
		err := tx.QueryRow(ctx, `SELECT state,authorization_version,recheck_at,expires_at,business_deadline_at,clock_timestamp(),
EXISTS(SELECT 1 FROM task_plan_step_wait_timer_receipts receipt WHERE receipt.task_id=w.task_id
 AND receipt.task_revision=w.task_revision AND receipt.wait_seq=w.wait_seq AND receipt.event_type='recheck_due'),
EXISTS(SELECT 1 FROM task_plan_step_wait_timer_receipts receipt WHERE receipt.task_id=w.task_id
 AND receipt.task_revision=w.task_revision AND receipt.wait_seq=w.wait_seq AND receipt.event_type='source_changed')
FROM task_plan_step_waits w WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4`,
			candidate.taskID, candidate.ownerID, candidate.revision, candidate.seq).
			Scan(&state, &authVersion, &recheckAt, &expiresAt, &deadline, &now, &recordedRecheck, &recordedChange)
		if err != nil {
			return err
		}
		if state != "prepared" && state != "active" && state != "ready" {
			return nil
		}
		if deadline != nil && !deadline.After(now) {
			handled, err = recordStepWaitIssueInTx(ctx, tx, candidate, "step_wait_deadline_reached")
			return err
		}
		sourceErr := lockTaskPlanStepWaitSources(ctx, tx, candidate.taskID, candidate.ownerID, candidate.revision, candidate.seq)
		if sourceErr != nil && domain.CodeOf(sourceErr) != domain.CodeConflict && domain.CodeOf(sourceErr) != domain.CodeForbidden {
			return sourceErr
		}
		if sourceErr != nil && recordedChange || sourceErr == nil && state == "ready" {
			return nil
		}
		isDue := recheckAt != nil && !recheckAt.After(now)
		if recordedRecheck {
			isDue = false
		}
		isExpired := !expiresAt.After(now)
		if sourceErr == nil && !isDue && !isExpired {
			return nil
		}
		if isExpired {
			// This is an internal lease renewal, not an extension of a user
			// business deadline. A lost source remains revoked.
			extended := now.Add(7 * 24 * time.Hour)
			if deadline != nil && deadline.Before(extended) {
				extended = *deadline
			}
			if _, err := tx.Exec(ctx, `UPDATE task_plan_step_waits SET expires_at=$5,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4`, candidate.taskID, candidate.ownerID,
				candidate.revision, candidate.seq, extended); err != nil {
				return err
			}
		}
		if sourceErr == nil && !isDue {
			handled = isExpired
			return nil
		}
		eventType, scheduledAt := "recheck_due", now
		if sourceErr != nil {
			eventType = "source_changed"
		} else {
			scheduledAt = *recheckAt
		}
		var eventID string
		for attempt := 0; attempt < 8; attempt++ {
			eventID, err = domain.NewOperationID()
			if err != nil {
				return err
			}
			var used bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_events WHERE task_id=$1 AND event_id=$2)
OR EXISTS(SELECT 1 FROM task_external_wait_events WHERE task_id=$1 AND event_id=$2)`, candidate.taskID, eventID).Scan(&used)
			if err != nil {
				return err
			}
			if !used {
				break
			}
			eventID = ""
		}
		if eventID == "" {
			return domain.ErrIDAttemptsExhausted
		}
		event := task.TaskWaitEvent{TaskID: candidate.taskID, OwnerID: candidate.ownerID, TaskRevision: candidate.revision,
			TaskAuthorizationVersion: authVersion, WaitSequence: candidate.seq, EventID: eventID, EventType: eventType,
			SourceKind: task.TaskWaitEventSourceTimer, SourceID: stepWaitTimerSourceID, SourceAuthorizationVersion: 1}
		accepted, err := recordTaskPlanStepWaitEventInTx(ctx, tx, event)
		if err != nil || !accepted {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_plan_step_wait_timer_receipts
(task_id,task_revision,wait_seq,event_id,event_type,scheduled_at) VALUES($1,$2,$3,$4,$5,$6)`, candidate.taskID,
			candidate.revision, candidate.seq, eventID, eventType, scheduledAt)
		if err != nil {
			return err
		}
		if eventType == "source_changed" {
			if _, err := recordStepWaitIssueInTx(ctx, tx, candidate, "step_wait_source_changed"); err != nil {
				return err
			}
		}
		handled = true
		return nil
	})
	return handled, err
}

// A revoked execution credential cannot run an Agent, but the server can
// still publish a non-actionable fact to the already authorized Task viewer.
func (s *Store) recordStepWaitAuthorizationIssue(ctx context.Context, candidate stepWaitTimerCandidate) (bool, error) {
	var handled bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var status string
		var current, desired int64
		err := tx.QueryRow(ctx, `SELECT status,current_revision,desired_revision FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`,
			candidate.taskID, candidate.ownerID).Scan(&status, &current, &desired)
		if err != nil {
			return err
		}
		if current != candidate.revision || desired != current ||
			(status != string(task.StatusRunning) && status != string(task.StatusQueued) && status != string(task.StatusWaitingUser)) {
			return nil
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: candidate.taskID, OwnerID: candidate.ownerID})
		if err != nil {
			return err
		}
		authorized, err := requireCurrentTaskCredentialAuthorization(ctx, tx, row, true)
		if err != nil || authorized {
			return err
		}
		var attemptID, attemptState, waitState, planStepID string
		var planRevision, waitAuth int64
		err = tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4`,
			candidate.taskID, candidate.ownerID, candidate.revision, candidate.seq).Scan(&attemptID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT state FROM task_plan_node_attempts WHERE attempt_id=$1 AND task_id=$2 AND owner_id=$3 FOR UPDATE`,
			attemptID, candidate.taskID, candidate.ownerID).Scan(&attemptState)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT state,plan_revision,plan_step_id,authorization_version FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND attempt_id=$5 FOR UPDATE`,
			candidate.taskID, candidate.ownerID, candidate.revision, candidate.seq, attemptID).
			Scan(&waitState, &planRevision, &planStepID, &waitAuth)
		if err != nil {
			return err
		}
		plan, err := latestTaskPlan(ctx, tx, candidate.taskID, candidate.revision)
		if err != nil {
			return err
		}
		if (waitState != "prepared" && waitState != "active" && waitState != "ready") ||
			(attemptState != "prepared" && attemptState != "running") || waitAuth != row.AuthVersion ||
			plan == nil || plan.Revision != planRevision || !planHasStep(*plan, planStepID) {
			return nil
		}
		handled, err = recordStepWaitIssueInTx(ctx, tx, candidate, "step_wait_authorization_changed")
		return err
	})
	return handled, err
}

// The caller holds the Task row. A stable issue and its task.wait event are
// committed together so retries do not create duplicate notifications.
func recordStepWaitIssueInTx(ctx context.Context, tx pgx.Tx, candidate stepWaitTimerCandidate, reason string) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_issues
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND reason=$4)`,
		candidate.taskID, candidate.revision, candidate.seq, reason).Scan(&exists)
	if err != nil || exists {
		return false, err
	}
	var sequence int64
	err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND current_revision=$3 AND desired_revision=$3 RETURNING event_seq`,
		candidate.taskID, candidate.ownerID, candidate.revision).Scan(&sequence)
	if err != nil {
		return false, err
	}
	payload, err := json.Marshal(map[string]any{"reason": reason})
	if err != nil {
		return false, err
	}
	if err := insertTaskEvent(ctx, tx, task.Event{TaskID: candidate.taskID, Sequence: sequence, Type: "task.wait", Payload: payload}); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO task_plan_step_wait_issues(task_id,owner_id,task_revision,wait_seq,reason,event_sequence)
VALUES($1,$2,$3,$4,$5,$6)`, candidate.taskID, candidate.ownerID, candidate.revision, candidate.seq, reason, sequence)
	return err == nil, err
}

func publishStepWaitIssueResolutionInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string, revision, sequence int64) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_issues
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4)`, taskID, ownerID, revision, sequence).Scan(&exists); err != nil || !exists {
		return err
	}
	var eventSequence int64
	if err := tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND current_revision=$3 AND desired_revision=$3 RETURNING event_seq`, taskID, ownerID, revision).Scan(&eventSequence); err != nil {
		return err
	}
	return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: eventSequence, Type: "task.wait",
		Payload: []byte(`{"reason":"step_wait_recheck_received"}`)})
}

// ReadTaskPlanStepWaitIssue is called after TaskService authorizes the viewer.
// The event sequence, Task revision and authorization version must still match
// that response, so an old issue cannot be attached to a different execution.
func (s *Store) ReadTaskPlanStepWaitIssue(ctx context.Context, taskID, ownerID string, revision, authVersion, eventSequence int64) (string, error) {
	if !domain.ValidTaskID(taskID) || !domain.ValidUserID(ownerID) || revision < 0 || authVersion < 1 || eventSequence < 0 {
		return "", domain.InvalidArgument("task_step_wait", "step wait issue identity is invalid")
	}
	var reason string
	err := s.pool.QueryRow(ctx, `SELECT issue.reason FROM task_plan_step_wait_issues issue
JOIN task_plan_step_waits wait ON wait.task_id=issue.task_id AND wait.owner_id=issue.owner_id
 AND wait.task_revision=issue.task_revision AND wait.wait_seq=issue.wait_seq
JOIN tasks t ON t.id=issue.task_id AND t.owner_id=issue.owner_id
WHERE issue.task_id=$1 AND issue.owner_id=$2 AND issue.task_revision=$3 AND t.current_revision=$3 AND t.desired_revision=$3
 AND t.auth_version=$4 AND wait.authorization_version=$4 AND t.event_seq=$5
 AND t.status IN ('queued','running','waiting_user','paused') AND wait.state IN ('prepared','active','ready')
ORDER BY CASE issue.reason WHEN 'step_wait_authorization_changed' THEN 0 WHEN 'step_wait_deadline_reached' THEN 1 ELSE 2 END,
 issue.created_at DESC LIMIT 1`, taskID, ownerID, revision, authVersion, eventSequence).Scan(&reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return reason, err
}
