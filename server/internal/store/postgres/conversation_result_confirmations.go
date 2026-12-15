package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func (s *Store) RecordConversationResultConfirmation(ctx context.Context, actorID string,
	value app.ConversationResultConfirmation) (matched, recorded bool, err error) {
	if ctx == nil || !domain.ValidUserID(actorID) || !value.Valid() {
		return false, false, domain.InvalidArgument("confirmation", "invalid conversation result confirmation")
	}
	var anchorMessageID string
	var anchorDigest []byte
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		// Lock the Task and conversation first; the exact current final outcome
		// cannot change while the initiator's explicit receipt is being recorded.
		var ownerID, projectID string
		var currentRevision, desiredRevision int64
		var status string
		err := tx.QueryRow(ctx, `SELECT task.owner_id,COALESCE(conversation.project_id,''),task.current_revision,
task.desired_revision,task.status
FROM tasks task JOIN conversations conversation ON conversation.id=task.conversation_id AND conversation.owner_id=task.owner_id
 AND conversation.project_id IS NOT DISTINCT FROM task.project_id
WHERE task.id=$2 AND task.initiator_id=$1 AND conversation.id=$3
FOR SHARE OF task,conversation`, actorID, value.TaskID, value.ConversationID).
			Scan(&ownerID, &projectID, &currentRevision, &desiredRevision, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock Task result confirmation scope: %w", err)
		}
		if currentRevision != desiredRevision || currentRevision != *value.TaskRevision ||
			(status != "completed" && status != "failed" && status != "cancelled") {
			return nil
		}
		if projectID == "" {
			if ownerID != actorID {
				return nil
			}
		} else {
			var memberProjectID string
			err := tx.QueryRow(ctx, `SELECT project_id FROM project_members WHERE project_id=$1 AND user_id=$2 FOR SHARE`,
				projectID, actorID).Scan(&memberProjectID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock project membership for Task result confirmation: %w", err)
			}
		}

		err = tx.QueryRow(ctx, `SELECT slot.message_id,slot.content_sha256
FROM task_outcome_publication_slots slot
JOIN conversation_messages message ON message.id=slot.message_id AND message.owner_id=slot.owner_id
 AND message.conversation_id=slot.conversation_id AND message.actor_id=slot.initiator_id
WHERE slot.task_id=$1 AND slot.owner_id=$2 AND slot.conversation_id=$3 AND slot.initiator_id=$4
 AND slot.task_revision=$5 AND slot.publication_kind='final'
 AND message.role='assistant' AND message.delivery_status='applied'
 AND slot.content_sha256=sha256(convert_to(message.content,'UTF8'))
FOR SHARE OF slot,message`, value.TaskID, ownerID, value.ConversationID, actorID, *value.TaskRevision).
			Scan(&anchorMessageID, &anchorDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("verify published Task result confirmation anchor: %w", err)
		}
		matched = true
		if anchorMessageID != value.MessageID {
			var existingMessageID string
			lookupErr := tx.QueryRow(ctx, `SELECT message_id FROM conversation_result_confirmations
WHERE actor_id=$1 AND task_id=$2 AND task_revision=$3 FOR SHARE`, actorID, value.TaskID, *value.TaskRevision).
				Scan(&existingMessageID)
			if errors.Is(lookupErr, pgx.ErrNoRows) {
				matched = false
				return nil
			}
			if lookupErr != nil {
				return fmt.Errorf("read existing Task result confirmation anchor: %w", lookupErr)
			}
			return domain.NewError(domain.CodeIdempotencyConflict,
				"Task result confirmation was retried with another published message anchor")
		}

		inserted, err := tx.Exec(ctx, `INSERT INTO conversation_result_confirmations
(actor_id,owner_id,task_id,conversation_id,task_revision,publication_kind,message_id,content_sha256)
SELECT $1,task.owner_id,task.id,task.conversation_id,slot.task_revision,slot.publication_kind,slot.message_id,slot.content_sha256
FROM tasks task JOIN task_outcome_publication_slots slot ON slot.task_id=task.id AND slot.task_revision=$3
WHERE task.id=$2 AND task.initiator_id=$1 AND task.conversation_id=$4
 AND task.current_revision=task.desired_revision AND task.current_revision=$3
 AND task.status IN ('completed','failed','cancelled')
 AND slot.publication_kind='final' AND slot.message_id=$5 AND slot.content_sha256=$6
ON CONFLICT (actor_id,task_id,task_revision) DO NOTHING`, actorID, value.TaskID, *value.TaskRevision,
			value.ConversationID, anchorMessageID, anchorDigest)
		if err != nil {
			return fmt.Errorf("insert Task result confirmation: %w", err)
		}
		if inserted.RowsAffected() == 1 {
			recorded = true
			return nil
		}
		var existingMessageID string
		var existingDigest []byte
		err = tx.QueryRow(ctx, `SELECT message_id,content_sha256 FROM conversation_result_confirmations
WHERE actor_id=$1 AND task_id=$2 AND task_revision=$3 FOR SHARE`, actorID, value.TaskID, *value.TaskRevision).
			Scan(&existingMessageID, &existingDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "Task result confirmation changed while being recorded")
		}
		if err != nil {
			return fmt.Errorf("read existing Task result confirmation: %w", err)
		}
		if existingMessageID != anchorMessageID || !equalDigest(existingDigest, anchorDigest) {
			return domain.NewError(domain.CodeIdempotencyConflict,
				"Task result confirmation was retried with another published message anchor")
		}
		return nil
	})
	if err != nil {
		return false, false, err
	}
	return matched, recorded, nil
}
