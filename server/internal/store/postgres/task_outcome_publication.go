package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type taskOutcomePublicationKind string

const (
	taskOutcomePublicationStage taskOutcomePublicationKind = "stage"
	taskOutcomePublicationFinal taskOutcomePublicationKind = "final"
)

type taskOutcomePublicationDisposition string

const (
	taskOutcomePublicationClaimed    taskOutcomePublicationDisposition = "claimed"
	taskOutcomePublicationReplay     taskOutcomePublicationDisposition = "same_source_replay"
	taskOutcomePublicationSuperseded taskOutcomePublicationDisposition = "existing_final_supersedes_incoming_stage"
)

type taskOutcomePublicationResult struct {
	Disposition taskOutcomePublicationDisposition
	MessageID   string
}

// claimTaskOutcomePublicationSlotInTx claims the unique formal outcome
// position for one Task revision. Call it in the same transaction that inserts
// the assistant message and updates its source publisher. The message foreign
// key is deferred so the slot can be written before the message row.
func claimTaskOutcomePublicationSlotInTx(ctx context.Context, tx pgx.Tx, ownerID, taskID string,
	taskRevision int64, publicationKind taskOutcomePublicationKind, sourceType, sourceKey,
	messageID, content string) (taskOutcomePublicationResult, error) {
	if ctx == nil || tx == nil || !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) || taskRevision < 0 ||
		(publicationKind != taskOutcomePublicationStage && publicationKind != taskOutcomePublicationFinal) ||
		!validTaskOutcomePublicationSource(sourceType, 64) || !validTaskOutcomePublicationSource(sourceKey, 256) ||
		!domain.ValidMessageID(messageID) || content == "" || len(content) > app.MaxAssistantMessageBytes ||
		!utf8.ValidString(content) || strings.ContainsRune(content, '\x00') {
		return taskOutcomePublicationResult{}, domain.InvalidArgument("task_outcome_publication", "Task outcome publication identity or content is invalid")
	}
	var conversationID, initiatorID string
	err := tx.QueryRow(ctx, `SELECT conversation_id,initiator_id FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).
		Scan(&conversationID, &initiatorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskOutcomePublicationResult{}, domain.NewError(domain.CodeNotFound, "Task outcome publication Task not found")
	}
	if err != nil {
		return taskOutcomePublicationResult{}, fmt.Errorf("read Task outcome publication identity: %w", err)
	}
	contentDigest := sha256.Sum256([]byte(content))
	inserted, err := tx.Exec(ctx, `INSERT INTO task_outcome_publication_slots
(task_id,owner_id,conversation_id,initiator_id,task_revision,publication_kind,source_type,source_key,message_id,content_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (task_id,task_revision) DO NOTHING`, taskID, ownerID, conversationID, initiatorID,
		taskRevision, string(publicationKind), sourceType, sourceKey, messageID, contentDigest[:])
	if err != nil {
		return taskOutcomePublicationResult{}, fmt.Errorf("claim Task outcome publication slot: %w", err)
	}
	if inserted.RowsAffected() == 1 {
		return taskOutcomePublicationResult{Disposition: taskOutcomePublicationClaimed, MessageID: messageID}, nil
	}
	var storedKind, storedSourceType, storedSourceKey, storedMessageID string
	var storedDigest []byte
	err = tx.QueryRow(ctx, `SELECT publication_kind,source_type,source_key,message_id,content_sha256
FROM task_outcome_publication_slots WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 FOR UPDATE`,
		taskID, ownerID, taskRevision).Scan(&storedKind, &storedSourceType, &storedSourceKey, &storedMessageID, &storedDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskOutcomePublicationResult{}, domain.NewError(domain.CodeConflict, "Task outcome publication slot changed while being claimed")
	}
	if err != nil {
		return taskOutcomePublicationResult{}, fmt.Errorf("read claimed Task outcome publication slot: %w", err)
	}
	if storedKind != string(taskOutcomePublicationStage) && storedKind != string(taskOutcomePublicationFinal) {
		return taskOutcomePublicationResult{}, domain.NewError(domain.CodeInvalidState, "stored Task outcome publication kind is invalid")
	}
	if storedSourceType == sourceType && storedSourceKey == sourceKey {
		if storedMessageID != messageID || !equalDigest(storedDigest, contentDigest[:]) {
			return taskOutcomePublicationResult{}, domain.NewError(domain.CodeIdempotencyConflict,
				"Task outcome publication source was retried with another message or content")
		}
		if storedKind == string(publicationKind) {
			return taskOutcomePublicationResult{Disposition: taskOutcomePublicationReplay, MessageID: storedMessageID}, nil
		}
		if storedKind == string(taskOutcomePublicationStage) && publicationKind == taskOutcomePublicationFinal {
			if err := updateTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, taskRevision,
				conversationID, initiatorID, publicationKind, sourceType, sourceKey, messageID, contentDigest[:]); err != nil {
				return taskOutcomePublicationResult{}, err
			}
			return taskOutcomePublicationResult{Disposition: taskOutcomePublicationClaimed, MessageID: messageID}, nil
		}
		return taskOutcomePublicationResult{Disposition: taskOutcomePublicationSuperseded, MessageID: storedMessageID}, nil
	}
	if storedKind == string(taskOutcomePublicationStage) && publicationKind == taskOutcomePublicationFinal {
		if err := updateTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, taskRevision,
			conversationID, initiatorID, publicationKind, sourceType, sourceKey, messageID, contentDigest[:]); err != nil {
			return taskOutcomePublicationResult{}, err
		}
		return taskOutcomePublicationResult{Disposition: taskOutcomePublicationClaimed, MessageID: messageID}, nil
	}
	if storedKind == string(taskOutcomePublicationFinal) && publicationKind == taskOutcomePublicationStage {
		return taskOutcomePublicationResult{Disposition: taskOutcomePublicationSuperseded, MessageID: storedMessageID}, nil
	}
	return taskOutcomePublicationResult{}, domain.NewError(domain.CodeConflict,
		"another Task outcome source already owns this publication slot")
}

func updateTaskOutcomePublicationSlotInTx(ctx context.Context, tx pgx.Tx, ownerID, taskID string,
	taskRevision int64, conversationID, initiatorID string, publicationKind taskOutcomePublicationKind,
	sourceType, sourceKey, messageID string, contentDigest []byte) error {
	result, err := tx.Exec(ctx, `UPDATE task_outcome_publication_slots
SET conversation_id=$4,initiator_id=$5,publication_kind=$6,source_type=$7,source_key=$8,
    message_id=$9,content_sha256=$10,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3`, taskID, ownerID, taskRevision,
		conversationID, initiatorID, string(publicationKind), sourceType, sourceKey, messageID, contentDigest)
	if err != nil {
		return fmt.Errorf("upgrade Task outcome publication slot: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "Task outcome publication slot changed before upgrade")
	}
	return nil
}

func validTaskOutcomePublicationSource(value string, maxBytes int) bool {
	return value != "" && strings.TrimSpace(value) == value && len(value) <= maxBytes &&
		utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func equalDigest(first, second []byte) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}
