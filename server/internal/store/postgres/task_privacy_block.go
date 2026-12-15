package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// The caller holds the authorized conversation lock. Acquire the Task lock
// without waiting in reverse order, then commit its marker, event and account
// change together. Repeating the operation cannot emit a second event.
func markTaskConversationDeliveryBlockedInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string) (bool, error) {
	var status, reason string
	var previousSequence int64
	err := tx.QueryRow(ctx, `SELECT status,COALESCE(conversation_delivery_blocked_reason,''),event_seq
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE NOWAIT`, taskID, ownerID).Scan(&status, &reason, &previousSequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, domain.NewError(domain.CodeNotFound, "Task is unavailable")
	}
	if err != nil {
		return false, fmt.Errorf("lock Task before blocking conversation delivery: %w", err)
	}
	if reason != "" {
		return false, nil
	}
	if previousSequence < 0 || previousSequence == int64(^uint64(0)>>1) {
		return false, domain.NewError(domain.CodeInvalidState, "privacy-blocked Task event sequence is unavailable")
	}
	tag, err := tx.Exec(ctx, `UPDATE tasks SET conversation_delivery_blocked_reason='privacy_context_blocked',
event_seq=event_seq+1,updated_at=clock_timestamp() WHERE id=$1 AND owner_id=$2
 AND conversation_delivery_blocked_reason IS NULL AND event_seq=$3 AND status=$4`, taskID, ownerID, previousSequence, status)
	if err != nil || tag.RowsAffected() != 1 {
		return false, domain.NewError(domain.CodeConflict, "Task changed before its conversation delivery was blocked")
	}
	payload, err := json.Marshal(struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}{Status: status, Reason: "privacy_context_blocked"})
	if err != nil {
		return false, err
	}
	if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: previousSequence + 1, Type: "task.status", Payload: payload}); err != nil {
		return false, fmt.Errorf("record privacy-blocked Task event: %w", err)
	}
	if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: ownerID, ObjectType: "task", ObjectID: taskID, Operation: "upsert"}); err != nil {
		return false, fmt.Errorf("publish privacy-blocked Task change: %w", err)
	}
	return true, nil
}
