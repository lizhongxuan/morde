package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

func harnessWaitConflict(message string) error {
	return domain.NewError(domain.CodeConflict, message)
}

const taskHarnessWaitColumns = `task_id, task_owner_id, task_revision, wait_seq, reason, external_ref,
wake_event_kind, next_check_at, deadline_at, on_expiry, checkpoint_ref, binding_digest,
lease_owner, lease_version, state, consumed_via, consumed_event_id, consumed_at, created_at, updated_at`

func scanTaskHarnessWait(row pgx.Row) (app.TaskHarnessWait, error) {
	var wait app.TaskHarnessWait
	var deadlineAt, consumedAt pgtype.Timestamptz
	var bindingDigest []byte
	if err := row.Scan(
		&wait.TaskID, &wait.TaskOwnerID, &wait.TaskRevision, &wait.WaitSeq, &wait.Reason, &wait.ExternalRef,
		&wait.WakeEventKind, &wait.NextCheckAt, &deadlineAt, &wait.OnExpiry, &wait.CheckpointRef, &bindingDigest,
		&wait.LeaseOwner, &wait.LeaseVersion, &wait.State, &wait.ConsumedVia, &wait.ConsumedEventID,
		&consumedAt, &wait.CreatedAt, &wait.UpdatedAt,
	); err != nil {
		return app.TaskHarnessWait{}, err
	}
	if deadlineAt.Valid {
		deadline := deadlineAt.Time
		wait.DeadlineAt = &deadline
	}
	if len(bindingDigest) != 0 {
		wait.BindingDigest = append([]byte(nil), bindingDigest...)
	}
	if consumedAt.Valid {
		consumed := consumedAt.Time
		wait.ConsumedAt = &consumed
	}
	return wait, nil
}

func readTaskHarnessWaitInTx(ctx context.Context, tx pgx.Tx, taskID string, revision, waitSeq int64, forUpdate bool) (app.TaskHarnessWait, bool, error) {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	wait, err := scanTaskHarnessWait(tx.QueryRow(ctx, `SELECT `+taskHarnessWaitColumns+` FROM task_harness_waits
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`+lock, taskID, revision, waitSeq))
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskHarnessWait{}, false, nil
	}
	if err != nil {
		return app.TaskHarnessWait{}, false, fmt.Errorf("read harness wait: %w", err)
	}
	return wait, true, nil
}

func readLatestWaitingTaskHarnessWaitInTx(ctx context.Context, tx pgx.Tx, taskID string) (*app.TaskHarnessWait, error) {
	wait, err := scanTaskHarnessWait(tx.QueryRow(ctx, `SELECT `+taskHarnessWaitColumns+` FROM task_harness_waits
WHERE task_id=$1 AND state='waiting' ORDER BY task_revision DESC, wait_seq DESC LIMIT 1`, taskID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read latest waiting harness wait: %w", err)
	}
	return &wait, nil
}

func taskHarnessWaitOutcome(wait app.TaskHarnessWait) *app.TaskHarnessWaitOutcome {
	return &app.TaskHarnessWaitOutcome{
		TaskID: wait.TaskID, TaskRevision: wait.TaskRevision, WaitSeq: wait.WaitSeq,
		Reason: wait.Reason, ExternalRef: wait.ExternalRef, NextCheckAt: wait.NextCheckAt,
		DeadlineAt: wait.DeadlineAt, OnExpiry: wait.OnExpiry, State: wait.State,
	}
}

// RegisterTaskHarnessWait persists one wait generation for a running Task. The
// caller must hold the Task lease and have durably saved the checkpoint the
// spec names; the Task status itself does not change here. The release into
// the wait-constrained queue happens in CommitTaskProgress, which re-checks
// this record in the same transaction. Registering supersedes any earlier
// waiting generation of the same Task, so a stale generation can never be
// claimed after a newer wait replaces it.
func (s *Store) RegisterTaskHarnessWait(ctx context.Context, spec app.TaskHarnessWaitSpec) (app.TaskHarnessWait, error) {
	if ctx == nil || spec.Validate() != nil {
		return app.TaskHarnessWait{}, domain.InvalidArgument("harness_wait", "harness wait fields are invalid")
	}
	var registered app.TaskHarnessWait
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, initiatorID, status, leaseOwner string
		var leaseVersion, currentRevision, desiredRevision int64
		var leaseExpiresAt pgtype.Timestamptz
		err := tx.QueryRow(ctx, `SELECT owner_id, initiator_id, status, lease_owner, lease_version,
lease_expires_at, current_revision, desired_revision FROM tasks WHERE id=$1 FOR UPDATE`, spec.TaskID).
			Scan(&ownerID, &initiatorID, &status, &leaseOwner, &leaseVersion, &leaseExpiresAt, &currentRevision, &desiredRevision)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("lock task for harness wait: %w", err)
		}
		if ownerID != spec.OwnerID || initiatorID != spec.InitiatorID || status != string(task.StatusRunning) ||
			leaseOwner != spec.LeaseOwner || leaseVersion != spec.LeaseVersion ||
			!leaseExpiresAt.Valid || !leaseExpiresAt.Time.After(time.Now()) ||
			currentRevision != desiredRevision || currentRevision != spec.TaskRevision {
			return taskLeaseConflict()
		}
		// Read-only use of the S01 binding digest: when this revision has
		// a binding and the caller names one, they must agree. A missing
		// binding (or no digest in the spec) leaves the record unreferenced.
		var storedDigest []byte
		err = tx.QueryRow(ctx, `SELECT binding_digest FROM task_harness_bindings WHERE task_id=$1 AND task_revision=$2`,
			spec.TaskID, spec.TaskRevision).Scan(&storedDigest)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read harness binding digest for wait: %w", err)
		}
		if err == nil && len(spec.BindingDigest) != 0 && !bytes.Equal(storedDigest, spec.BindingDigest) {
			return harnessWaitConflict("harness wait binding digest does not match the revision binding")
		}
		if _, err := tx.Exec(ctx, `UPDATE task_harness_waits SET state='superseded', updated_at=clock_timestamp()
WHERE task_id=$1 AND state='waiting'`, spec.TaskID); err != nil {
			return fmt.Errorf("supersede previous harness wait: %w", err)
		}
		var waitSeq int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(wait_seq),0)+1 FROM task_harness_waits
WHERE task_id=$1 AND task_revision=$2`, spec.TaskID, spec.TaskRevision).Scan(&waitSeq); err != nil {
			return fmt.Errorf("allocate harness wait sequence: %w", err)
		}
		var deadlineAt pgtype.Timestamptz
		if spec.DeadlineAt != nil {
			deadlineAt = pgtype.Timestamptz{Time: *spec.DeadlineAt, Valid: true}
		}
		var bindingDigest []byte
		if len(spec.BindingDigest) == 32 {
			bindingDigest = spec.BindingDigest
		}
		var createdAt, updatedAt, storedNextCheckAt time.Time
		var storedDeadlineAt pgtype.Timestamptz
		if err := tx.QueryRow(ctx, `INSERT INTO task_harness_waits
(task_id, task_owner_id, task_revision, wait_seq, reason, external_ref, wake_event_kind,
 next_check_at, deadline_at, on_expiry, checkpoint_ref, binding_digest, lease_owner, lease_version, state)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'waiting')
RETURNING next_check_at, deadline_at, created_at, updated_at`,
			spec.TaskID, spec.OwnerID, spec.TaskRevision, waitSeq, spec.Reason, spec.ExternalRef, spec.WakeEventKind,
			spec.NextCheckAt, deadlineAt, string(spec.OnExpiry), spec.CheckpointRef, bindingDigest,
			spec.LeaseOwner, spec.LeaseVersion).Scan(&storedNextCheckAt, &storedDeadlineAt, &createdAt, &updatedAt); err != nil {
			return fmt.Errorf("insert harness wait: %w", err)
		}
		var storedDeadline *time.Time
		if storedDeadlineAt.Valid {
			storedDeadline = &storedDeadlineAt.Time
		}
		registered = app.TaskHarnessWait{
			TaskID: spec.TaskID, TaskOwnerID: spec.OwnerID, TaskRevision: spec.TaskRevision, WaitSeq: waitSeq,
			Reason: spec.Reason, ExternalRef: spec.ExternalRef, WakeEventKind: spec.WakeEventKind,
			// Return the durably stored times: PostgreSQL timestamptz keeps
			// microsecond precision, so the spec's nanoseconds are truncated
			// on write and must not leak back as a different instant.
			NextCheckAt: storedNextCheckAt, DeadlineAt: storedDeadline, OnExpiry: spec.OnExpiry,
			CheckpointRef: spec.CheckpointRef, BindingDigest: append([]byte(nil), bindingDigest...),
			LeaseOwner: spec.LeaseOwner, LeaseVersion: spec.LeaseVersion, State: app.TaskHarnessWaitStateWaiting,
			CreatedAt: createdAt, UpdatedAt: updatedAt,
		}
		return nil
	})
	return registered, err
}

// ClaimDueHarnessWait claims exactly one persistent wait, either the earliest due
// wait (no Event) or the wait a callback names (Event). The due scan orders
// by earliest wakeable time, so no client heartbeat is needed to wake a
// Task whose endpoint is off. A callback for an unknown or superseded
// generation conflicts; replaying the event that already consumed a wait
// reports AlreadyConsumed and claims nothing twice. The Task is re-read
// before the wait is consumed: revision, authorization and budget are
// re-verified, and unknown operations are adopted for reconciliation, so
// the resumed worker restarts from the same checkpoint on the original
// ledger. A resume past the wait deadline still claims, but flags
// PastDeadline so the worker applies the pre-stored expiry policy.
func (s *Store) ClaimDueHarnessWait(ctx context.Context, request app.TaskHarnessWaitClaimRequest) (app.TaskHarnessWaitClaim, bool, error) {
	if ctx == nil || request.Validate() != nil {
		return app.TaskHarnessWaitClaim{}, false, domain.InvalidArgument("harness_wait_claim", "harness wait claim fields are invalid")
	}
	leaseMillis := request.LeaseDuration.Milliseconds()
	if leaseMillis < 1 {
		leaseMillis = 1
	}
	var claim app.TaskHarnessWaitClaim
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return fmt.Errorf("read harness wait claim clock: %w", err)
		}
		var taskID string
		var revision, waitSeq int64
		var eventID string
		if request.Event != nil {
			taskID, revision, waitSeq, eventID = request.Event.TaskID, request.Event.TaskRevision, request.Event.WaitSeq, request.Event.EventID
		} else {
			err := tx.QueryRow(ctx, `SELECT task_id, task_revision, wait_seq FROM task_harness_waits
WHERE state='waiting' AND (next_check_at <= clock_timestamp() OR (deadline_at IS NOT NULL AND deadline_at <= clock_timestamp()))
ORDER BY LEAST(next_check_at, COALESCE(deadline_at, next_check_at)), task_id, task_revision, wait_seq LIMIT 1`).
				Scan(&taskID, &revision, &waitSeq)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("scan due harness waits: %w", err)
			}
		}
		// Lock the Task before the wait row (task -> wait order everywhere)
		// so RegisterTaskHarnessWait and the release predicate cannot deadlock
		// against a concurrent claim.
		var taskOwnerID string
		err := tx.QueryRow(ctx, `SELECT id, owner_id FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&taskID, &taskOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return harnessWaitConflict("harness wait task is gone")
		}
		if err != nil {
			return fmt.Errorf("lock harness wait task: %w", err)
		}
		wait, exists, err := readTaskHarnessWaitInTx(ctx, tx, taskID, revision, waitSeq, true)
		if err != nil {
			return err
		}
		if !exists {
			return harnessWaitConflict("harness wait generation is unknown")
		}
		if wait.State == app.TaskHarnessWaitStateConsumed && request.Event != nil &&
			wait.ConsumedVia == "event" && wait.ConsumedEventID == eventID {
			claim = app.TaskHarnessWaitClaim{Wait: wait, AlreadyConsumed: true}
			return nil
		}
		if wait.State != app.TaskHarnessWaitStateWaiting {
			if request.Event == nil {
				// Due scan lost the race: another worker consumed this
				// generation between the scan and the lock. That is a
				// normal loss, not an error — the caller falls through
				// to the generic claim.
				return nil
			}
			return harnessWaitConflict("harness wait generation is no longer waiting")
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: taskOwnerID})
		if err != nil {
			return fmt.Errorf("read harness wait task: %w", err)
		}
		if taskRow.Status != string(task.StatusQueued) || taskRow.WaitingReason != task.WaitingReasonHarnessWait ||
			taskRow.CurrentRevision != revision || taskRow.DesiredRevision != revision {
			if request.Event == nil {
				// The wait outlived its Task state (cancelled, revised, or
				// re-queued elsewhere). Retire it so the due scan does not
				// spin on it forever.
				if _, err := tx.Exec(ctx, `UPDATE task_harness_waits SET state='superseded', updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='waiting'`, taskID, revision, waitSeq); err != nil {
					return fmt.Errorf("retire stale harness wait: %w", err)
				}
				return nil
			}
			return harnessWaitConflict("harness wait task has not released into its wait yet")
		}
		if request.Event == nil && wait.NextCheckAt.After(now) &&
			(wait.DeadlineAt == nil || wait.DeadlineAt.After(now)) {
			return nil
		}
		epoch := taskRow.ExecutionEpoch
		if _, err := requireOwnerExecutionEnabled(ctx, tx, taskRow.InitiatorID, &epoch); err != nil {
			if domain.CodeOf(err) == domain.CodeConflict {
				return nil
			}
			return err
		}
		if !taskRow.ProjectID.Valid || taskRow.CheckpointThroughSeq < 0 {
			authorized, err := requireCurrentTaskAuthorization(ctx, tx, taskRow)
			if err != nil {
				return err
			}
			if !authorized {
				if err := requestTaskCancellationForAuthorization(ctx, tx, taskID, taskOwnerID); err != nil {
					return err
				}
				return nil
			}
		}
		if taskRow.UsageActiveSeconds >= int64(taskRow.BudgetActiveSeconds) {
			if _, err := tx.Exec(ctx, `UPDATE task_harness_waits SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='waiting'`, taskID, revision, waitSeq); err != nil {
				return fmt.Errorf("supersede exhausted harness wait: %w", err)
			}
			return parkTaskForActiveTimeBudget(ctx, tx, taskRow, taskRow.UsageActiveSeconds)
		}
		if taskRow.UsageToolCalls >= int64(taskRow.BudgetToolCalls) {
			return domain.NewError(domain.CodeQuotaExceeded, "task tool-call budget exhausted before harness wait resume")
		}
		var conversationContext *task.ConversationContext
		if taskRow.CheckpointThroughSeq < 0 || (!taskRow.ProjectID.Valid && taskRow.InitiatorID == taskRow.OwnerID) {
			conversationContext, err = readTaskConversationContext(ctx, tx, rowTaskDomain(taskRow), s.operationResultSealer.Load())
			if errors.Is(err, errTaskContextSnapshotUnavailable) {
				const explanation = "此任务的历史上下文无法恢复，请重新发送消息。"
				resultProjection, protectErr := s.appendTaskAssistantResultInTx(ctx, tx, taskOwnerID, taskRow.ID,
					taskRow.ConversationID, taskRow.CurrentRevision, taskRow.CurrentStep, taskRow.Result, explanation)
				if protectErr != nil {
					return fmt.Errorf("protect unavailable conversation snapshot result: %w", protectErr)
				}
				if _, err := tx.Exec(ctx, `UPDATE tasks SET result=$3
WHERE id=$1 AND owner_id=$2`, taskID, taskOwnerID, resultProjection); err != nil {
					return fmt.Errorf("record unavailable conversation snapshot: %w", err)
				}
				if err := requestTaskCancellationForAuthorization(ctx, tx, taskID, taskOwnerID); err != nil {
					return err
				}
				if err := markPendingTaskConversationMessagesUnknown(ctx, tx, taskID, taskOwnerID, ""); err != nil {
					return fmt.Errorf("mark unresolved task messages unknown during snapshot recovery: %w", err)
				}
				sequence, err := incrementTaskEventSequence(ctx, tx, taskID)
				if err != nil {
					return err
				}
				payload, err := json.Marshal(map[string]string{"status": "cancelling", "reason": "conversation_snapshot_unavailable", "message": explanation})
				if err != nil {
					return fmt.Errorf("encode unavailable conversation snapshot event: %w", err)
				}
				return insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.status", Payload: payload})
			}
			if err != nil {
				return err
			}
		}
		dependencyResults, err := loadTaskDependencyResultsInTx(ctx, tx, taskID, taskOwnerID)
		if err != nil {
			return err
		}
		pastDeadline := wait.DeadlineAt != nil && !wait.DeadlineAt.After(now)
		consumedVia := "due"
		if request.Event != nil {
			consumedVia = "event"
		}
		consumed, err := tx.Exec(ctx, `UPDATE task_harness_waits SET state='consumed', consumed_via=$4, consumed_event_id=$5,
consumed_at=clock_timestamp(), updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='waiting'`, taskID, revision, waitSeq, consumedVia, eventID)
		if err != nil {
			return fmt.Errorf("consume harness wait: %w", err)
		}
		if consumed.RowsAffected() != 1 {
			if request.Event == nil {
				// Same race as above, at the consume step.
				return nil
			}
			return harnessWaitConflict("harness wait generation was claimed concurrently")
		}
		wait.State = app.TaskHarnessWaitStateConsumed
		wait.ConsumedVia = consumedVia
		wait.ConsumedEventID = eventID
		wait.ConsumedAt = &now
		oldVersion := taskRow.LeaseVersion
		if oldVersion == int64(^uint64(0)>>1) {
			return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
		}
		newVersion := oldVersion + 1
		if _, err := tx.Exec(ctx, `UPDATE task_operations SET status='unknown', lease_version=$2, updated_at=clock_timestamp() WHERE task_id=$1 AND status='dispatched'`, taskID, newVersion); err != nil {
			return fmt.Errorf("mark prior dispatched operations unknown: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_operations SET lease_version=$2, updated_at=clock_timestamp() WHERE task_id=$1 AND status='unknown'`, taskID, newVersion); err != nil {
			return fmt.Errorf("adopt unknown operations: %w", err)
		}
		if oldVersion > 0 {
			if err := interruptAssistantMessageSnapshot(ctx, tx, taskID, "", true); err != nil {
				return err
			}
		}
		if err := closeTaskActiveTimeIntervalInTx(ctx, tx, taskID, nil); err != nil {
			return err
		}
		var operationKeys []string
		rows, err := tx.Query(ctx, `SELECT operation_key FROM task_operations WHERE task_id=$1 AND status='unknown' AND lease_version=$2 ORDER BY operation_key`, taskID, newVersion)
		if err != nil {
			return fmt.Errorf("list outstanding unknown operations: %w", err)
		}
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return fmt.Errorf("read recovered operation: %w", err)
			}
			operationKeys = append(operationKeys, key)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("read recovered operations: %w", err)
		}
		rows.Close()
		remainingSeconds := int64(taskRow.BudgetActiveSeconds) - taskRow.UsageActiveSeconds
		claimLeaseMillis := leaseMillis
		if remainingMillis := remainingSeconds * 1000; remainingMillis < claimLeaseMillis {
			claimLeaseMillis = remainingMillis
		}
		var eventSequence int64
		err = tx.QueryRow(ctx, `UPDATE tasks SET status='running', waiting_reason='', lease_owner=$2, lease_version=$3,
 active_time_accounted_until=$5, active_time_attempt_started_at=NULL, lease_expires_at=$5::timestamptz+($4::bigint * interval '1 millisecond'),
runtime_lease_safe_after=GREATEST(COALESCE(runtime_lease_safe_after, '-infinity'::timestamptz), $5::timestamptz+($4::bigint * interval '1 millisecond')),
updated_at=$5,
event_seq=event_seq+1
WHERE id=$1 AND current_revision=desired_revision RETURNING event_seq`, taskID, request.Worker, newVersion, claimLeaseMillis, now).Scan(&eventSequence)
		if err != nil {
			return fmt.Errorf("set task lease for harness wait resume: %w", err)
		}
		statusPayload, err := json.Marshal(map[string]any{"status": string(task.StatusRunning), "lease_version": newVersion})
		if err != nil {
			return fmt.Errorf("encode task claim event: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: eventSequence, Type: "task.status", Payload: statusPayload}); err != nil {
			return err
		}
		waitPayload, err := json.Marshal(map[string]any{
			"wait_seq": waitSeq, "task_revision": revision, "consumed_via": consumedVia,
			"consumed_event_id": eventID, "past_deadline": pastDeadline, "on_expiry": string(wait.OnExpiry),
		})
		if err != nil {
			return fmt.Errorf("encode harness wait claim event: %w", err)
		}
		eventSequence, err = incrementTaskEventSequence(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: eventSequence, Type: "task.wait", Payload: waitPayload}); err != nil {
			return err
		}
		if len(operationKeys) > 0 {
			payload, err := json.Marshal(map[string]any{"status": "unknown", "operation_keys": operationKeys, "requires_reconciliation": true})
			if err != nil {
				return fmt.Errorf("encode operation recovery event: %w", err)
			}
			eventSequence, err = incrementTaskEventSequence(ctx, tx, taskID)
			if err != nil {
				return err
			}
			if err := insertTaskEvent(ctx, tx, task.Event{
				TaskID: taskID, Sequence: eventSequence, Type: "task.operation", Payload: payload,
			}); err != nil {
				return err
			}
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: taskOwnerID})
		if err != nil {
			return fmt.Errorf("read claimed task: %w", err)
		}
		claimed := rowTaskDomain(row)
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls WHERE task_id=$1 AND owner_id=$2)`,
			claimed.ID, claimed.OwnerID).Scan(&claimed.InternalTool); err != nil {
			return fmt.Errorf("read internal route tool claim type: %w", err)
		}
		claimed.QueueEnteredAt = wait.CreatedAt
		if _, err := tx.Exec(ctx, `UPDATE conversation_message_variants SET state='running',updated_at=clock_timestamp()
WHERE task_id=$1 AND state IN ('accepted','unknown')`, claimed.ID); err != nil {
			return fmt.Errorf("start accepted conversation variant operation: %w", err)
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_message_variants
WHERE task_id=$1 AND action='regenerate_text' AND state IN ('accepted','running','unknown'))`, claimed.ID).Scan(&claimed.ToolsDisabled); err != nil {
			return fmt.Errorf("read Task text-only variant policy: %w", err)
		}
		claimed.ConversationContext = conversationContext
		claimed.DependencyResults = dependencyResults
		stepRetry, err := loadClaimedStepRetryIntent(ctx, tx, claimed.ID, claimed.CurrentRevision)
		if err != nil {
			return err
		}
		claimed.StepRetry = stepRetry
		claimed.HarnessWaitResume = &task.HarnessWaitResume{
			TaskRevision: revision, WaitSeq: waitSeq, Reason: wait.Reason, ExternalRef: wait.ExternalRef,
			NextCheckAt: wait.NextCheckAt, DeadlineAt: wait.DeadlineAt, OnExpiry: string(wait.OnExpiry),
			PastDeadline: pastDeadline, ConsumedVia: consumedVia, ConsumedEventID: eventID,
		}
		claim = app.TaskHarnessWaitClaim{Wait: wait, Task: claimed, PastDeadline: pastDeadline}
		found = true
		return nil
	})
	return claim, found, err
}
