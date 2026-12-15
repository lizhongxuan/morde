package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

const (
	defaultTaskPlanWakeupLimit = 32
	maxTaskPlanWakeupLimit     = 256
)

// ClaimPendingTaskPlanWakeups reads pending Attempt settlement wakeups in FIFO
// order without marking them delivered yet. Leaving rows pending until
// MarkTaskPlanWakeupDelivered ensures a Worker crash never loses wakeups.
func (s *Store) ClaimPendingTaskPlanWakeups(ctx context.Context, limit int) ([]app.TaskPlanAttemptWakeup, error) {
	if ctx == nil {
		return nil, domain.InvalidArgument("task_plan_wakeup", "context is required")
	}
	if limit <= 0 {
		limit = defaultTaskPlanWakeupLimit
	}
	if limit > maxTaskPlanWakeupLimit {
		limit = maxTaskPlanWakeupLimit
	}
	wakeups := make([]app.TaskPlanAttemptWakeup, 0)
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT w.attempt_id,a.owner_id,a.task_id,a.task_revision,a.plan_revision,
a.plan_step_id,a.state,a.ready_step_ids,t.status,t.current_revision,t.desired_revision,
COALESCE((SELECT MAX((e.payload #>> '{plan,revision}')::bigint) FROM task_events e
 WHERE e.task_id=a.task_id AND e.event_type='task.plan'
  AND e.payload #>> '{plan,task_revision}'=t.current_revision::text),0),
w.created_at
FROM task_plan_node_attempt_wakeups w
JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id
JOIN tasks t ON t.id=a.task_id AND t.owner_id=a.owner_id
WHERE w.state='pending'
ORDER BY w.created_at ASC, w.attempt_id ASC
LIMIT $1`, limit)
		if err != nil {
			return fmt.Errorf("claim pending task plan wakeups: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var item app.TaskPlanAttemptWakeup
			var attemptState, taskStatus string
			var currentRevision, desiredRevision, latestPlanRevision int64
			if err := rows.Scan(&item.AttemptID, &item.OwnerID, &item.TaskID, &item.TaskRevision,
				&item.PlanRevision, &item.PlanStepID, &attemptState, &item.ReadySteps,
				&taskStatus, &currentRevision, &desiredRevision, &latestPlanRevision, &item.CreatedAt); err != nil {
				return fmt.Errorf("scan pending task plan wakeup: %w", err)
			}
			item.AttemptState = app.TaskPlanAttemptState(attemptState)
			item.TaskStatus = task.Status(taskStatus)
			item.ReadySteps = nonNilStrings(item.ReadySteps)
			terminal := item.TaskStatus == task.StatusCompleted || item.TaskStatus == task.StatusFailed ||
				item.TaskStatus == task.StatusCancelled
			item.Stale = terminal || item.TaskRevision != currentRevision || desiredRevision != currentRevision ||
				latestPlanRevision != item.PlanRevision
			wakeups = append(wakeups, item)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate pending task plan wakeups: %w", err)
		}
		return nil
	})
	return wakeups, err
}

// MarkTaskPlanWakeupDelivered atomically marks a pending Attempt wakeup as
// delivered and, if the parent Task is still at the matching revision/plan and
// parked in plan_step_waits with newly ready or failed/cancelled work, re-queues
// it for immediate Worker evaluation. Idempotent if already delivered.
func (s *Store) MarkTaskPlanWakeupDelivered(ctx context.Context, attemptID string) error {
	if ctx == nil || !app.ValidTaskPlanAttemptID(attemptID) {
		return domain.InvalidArgument("task_plan_wakeup", "attempt wakeup ID is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, taskID string
		err := tx.QueryRow(ctx, `SELECT owner_id,task_id FROM task_plan_node_attempts WHERE attempt_id=$1`,
			attemptID).Scan(&ownerID, &taskID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "task plan attempt wakeup not found")
		}
		if err != nil {
			return fmt.Errorf("locate task for attempt wakeup: %w", err)
		}

		// Lock Task -> Attempt -> Wakeup in deterministic order.
		var taskStatus, waitingReason, conversationID string
		var currentRevision, desiredRevision, authVersion int64
		err = tx.QueryRow(ctx, `SELECT status,waiting_reason,conversation_id,current_revision,desired_revision,auth_version
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, ownerID).Scan(
			&taskStatus, &waitingReason, &conversationID, &currentRevision, &desiredRevision, &authVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("lock task for attempt wakeup delivery: %w", err)
		}

		var attemptTaskRev, attemptPlanRev, attemptAuthVer int64
		var attemptStepID, attemptState string
		var readySteps []string
		err = tx.QueryRow(ctx, `SELECT task_revision,plan_revision,plan_step_id,state,authorization_version,ready_step_ids
FROM task_plan_node_attempts WHERE attempt_id=$1 AND task_id=$2 AND owner_id=$3 FOR SHARE`,
			attemptID, taskID, ownerID).Scan(&attemptTaskRev, &attemptPlanRev, &attemptStepID,
			&attemptState, &attemptAuthVer, &readySteps)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "task plan attempt wakeup not found")
		}
		if err != nil {
			return fmt.Errorf("read attempt for wakeup delivery: %w", err)
		}

		var wakeupState string
		err = tx.QueryRow(ctx, `SELECT state FROM task_plan_node_attempt_wakeups WHERE attempt_id=$1 FOR UPDATE`,
			attemptID).Scan(&wakeupState)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "task plan attempt wakeup not found")
		}
		if err != nil {
			return fmt.Errorf("lock task plan attempt wakeup: %w", err)
		}
		if wakeupState == "delivered" {
			return nil
		}

		var latestPlanRevision int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX((payload #>> '{plan,revision}')::bigint),0)
FROM task_events WHERE task_id=$1 AND event_type='task.plan' AND payload #>> '{plan,task_revision}'=$2`,
			taskID, fmt.Sprint(currentRevision)).Scan(&latestPlanRevision); err != nil {
			return fmt.Errorf("read latest plan revision for wakeup delivery: %w", err)
		}
		isCurrent := currentRevision == attemptTaskRev && desiredRevision == attemptTaskRev &&
			authVersion == attemptAuthVer && latestPlanRevision == attemptPlanRev
		hasActionableWork := len(readySteps) > 0 || attemptState == string(app.TaskPlanAttemptFailed) ||
			attemptState == string(app.TaskPlanAttemptCancelled)

		if isCurrent && hasActionableWork && taskStatus == string(task.StatusQueued) &&
			waitingReason == task.WaitingReasonPlanStepWaits {
			var eventSeq int64
			err = tx.QueryRow(ctx, `UPDATE tasks SET waiting_reason='',event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='queued' AND waiting_reason=$3
 AND current_revision=$4 AND desired_revision=$4 AND auth_version=$5 RETURNING event_seq`,
				taskID, ownerID, task.WaitingReasonPlanStepWaits, currentRevision, authVersion).Scan(&eventSeq)
			if err != nil {
				return fmt.Errorf("requeue parked task on plan wakeup: %w", err)
			}
			payload, err := json.Marshal(map[string]any{
				"status":        "queued",
				"reason":        "plan_attempt_wakeup",
				"attempt_id":    attemptID,
				"plan_revision": attemptPlanRev,
				"plan_step_id":  attemptStepID,
				"attempt_state": attemptState,
				"ready_steps":   nonNilStrings(readySteps),
			})
			if err != nil {
				return fmt.Errorf("encode plan wakeup task status event: %w", err)
			}
			if err := insertTaskEvent(ctx, tx, task.Event{
				TaskID: taskID, Sequence: eventSeq, Type: "task.status", Payload: payload,
			}); err != nil {
				return err
			}
			if err := recordAccountObjectChanges(ctx, tx,
				accountObjectChange{OwnerID: ownerID, ObjectType: "task", ObjectID: taskID, Operation: "upsert"},
				accountObjectChange{OwnerID: ownerID, ObjectType: "conversation", ObjectID: conversationID, Operation: "upsert"}); err != nil {
				return err
			}
		} else if isCurrent && (taskStatus == string(task.StatusQueued) || taskStatus == string(task.StatusRunning)) {
			if _, err := tx.Exec(ctx, `UPDATE tasks SET updated_at=clock_timestamp() WHERE id=$1 AND owner_id=$2`,
				taskID, ownerID); err != nil {
				return fmt.Errorf("touch task timestamp for plan wakeup: %w", err)
			}
		}

		if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempt_wakeups
SET state='delivered', delivered_at=clock_timestamp()
WHERE attempt_id=$1 AND state='pending'`, attemptID); err != nil {
			return fmt.Errorf("mark task plan attempt wakeup delivered: %w", err)
		}
		return nil
	})
}

var _ app.TaskPlanWakeupStore = (*Store)(nil)
