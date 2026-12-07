package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// AuthorizeTaskWaitEvent resolves the current Task authorization only when
// the source grant and exact wait are both current. RecordTaskWaitEvent repeats
// the mutable checks in its write transaction to close the read/write race.
func (s *Store) AuthorizeTaskWaitEvent(ctx context.Context, request app.TaskWaitEventIngressRequest) (int64, error) {
	event := task.TaskWaitEvent{
		TaskID: request.TaskID, OwnerID: request.OwnerID, TaskRevision: request.TaskRevision,
		TaskAuthorizationVersion: 1, WaitSequence: request.WaitSequence, EventID: request.EventID,
		EventType: request.EventType, SourceKind: request.SourceKind, SourceID: request.SourceID,
		SourceAuthorizationVersion: request.SourceAuthorizationVersion,
	}
	if err := event.Validate(); err != nil {
		return 0, domain.InvalidArgument("task_wait_event", "Task wait event is invalid")
	}
	var taskAuthorizationVersion, sourceAuthorizationVersion int64
	var status, waitingReason string
	var currentRevision, desiredRevision pgtype.Int8
	err := s.pool.QueryRow(ctx, `SELECT t.auth_version,t.status,COALESCE(t.waiting_reason,''),
t.current_revision,t.desired_revision,source.authorization_version
FROM tasks t
JOIN task_wait_event_sources source ON source.owner_id=t.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.current_revision=$3 AND t.desired_revision=$3
	  AND source.source_kind=$4 AND source.source_id=$5 AND source.authorization_version=$6 AND source.enabled`,
		request.TaskID, request.OwnerID, request.TaskRevision, string(request.SourceKind), request.SourceID,
		request.SourceAuthorizationVersion).Scan(&taskAuthorizationVersion, &status, &waitingReason,
		&currentRevision, &desiredRevision, &sourceAuthorizationVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.NewError(domain.CodeForbidden, "task wait event source is not authorized")
	}
	if err != nil {
		return 0, fmt.Errorf("read Task wait event source and Task authorization: %w", err)
	}
	if !currentRevision.Valid || !desiredRevision.Valid || currentRevision.Int64 != request.TaskRevision ||
		desiredRevision.Int64 != request.TaskRevision || taskAuthorizationVersion < 1 ||
		sourceAuthorizationVersion != request.SourceAuthorizationVersion {
		return 0, domain.NewError(domain.CodeConflict, "task wait authorization changed")
	}
	var state task.WaitState
	var allowedEventTypes []string
	var expiresAt time.Time
	var leaseOwner string
	var leaseVersion, waitAuthorizationVersion int64
	err = s.pool.QueryRow(ctx, `SELECT state,wake_event_types,expires_at,lease_owner,lease_version,authorization_version
FROM task_external_waits WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4`,
		request.TaskID, request.OwnerID, request.TaskRevision, request.WaitSequence).Scan(&state,
		&allowedEventTypes, &expiresAt, &leaseOwner, &leaseVersion, &waitAuthorizationVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.NewError(domain.CodeConflict, "task wait is no longer active")
	}
	if err != nil {
		return 0, fmt.Errorf("read Task wait event target: %w", err)
	}
	if waitAuthorizationVersion != taskAuthorizationVersion ||
		(state != task.WaitStatePrepared && state != task.WaitStateActive && state != task.WaitStateReady) ||
		!expiresAt.After(time.Now()) || !containsString(allowedEventTypes, request.EventType) {
		return 0, domain.NewError(domain.CodeConflict, "task wait is no longer eligible for this event")
	}
	if state == task.WaitStatePrepared {
		if status != string(task.StatusRunning) || leaseOwner == "" || leaseVersion < 1 {
			return 0, domain.NewError(domain.CodeConflict, "task wait is not committed")
		}
	} else if status != string(task.StatusQueued) || waitingReason != task.WaitingReasonExternalConditions {
		return 0, domain.NewError(domain.CodeConflict, "task wait is no longer queued")
	}
	return taskAuthorizationVersion, nil
}

// authorizeWebhookTaskWaitEventTx locks the trigger before the shared source
// grant. Configuration writes use the same lock order, so a concurrent revoke
// or rotation is linearized before or after this event rather than racing it.
func authorizeWebhookTaskWaitEventTx(ctx context.Context, tx pgx.Tx, event task.TaskWaitEvent, taskConversationID string) (bool, error) {
	var action, targetConversationID, actionEventType string
	var revision int64
	var enabled, notDeleted, notExpired bool
	err := tx.QueryRow(ctx, `SELECT action,COALESCE(target_conversation_id,''),COALESCE(action_event_type,''),revision,
enabled,deleted_at IS NULL,(expires_at IS NULL OR expires_at > clock_timestamp())
FROM event_triggers WHERE id=$1 AND owner_id=$2 FOR SHARE`, event.SourceID, event.OwnerID).
		Scan(&action, &targetConversationID, &actionEventType, &revision, &enabled, &notDeleted, &notExpired)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read webhook Task wait event configuration: %w", err)
	}
	if action != "wake_wait" || !enabled || !notDeleted || !notExpired || revision != event.SourceAuthorizationVersion ||
		targetConversationID == "" || targetConversationID != taskConversationID || actionEventType != event.EventType {
		return false, nil
	}
	return true, nil
}
