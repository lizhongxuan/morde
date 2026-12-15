package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const taskAssistantOutputStateSealed = "sealed_v2"
const taskAssistantOutputKindResult = "task_result"
const taskAssistantOutputKindMessage = "assistant_message"
const taskAssistantOutputKindSnapshot = "assistant_snapshot"

func taskAssistantOutputIdentity(kind, ownerID, taskID, conversationID, messageID, turnID string, revision int64) app.TaskAssistantOutputIdentity {
	return app.TaskAssistantOutputIdentity{Kind: kind, OwnerID: ownerID, TaskID: taskID,
		ConversationID: conversationID, MessageID: messageID, TurnID: turnID, TaskRevision: revision}
}

func (s *Store) sealTaskAssistantOutput(identity app.TaskAssistantOutputIdentity, plaintext string) (app.TaskAssistantOutputRecord, error) {
	sealer := s.operationResultSealer.Load()
	if sealer == nil {
		return app.TaskAssistantOutputRecord{}, domain.NewError(domain.CodeInvalidState, "Task assistant output protection is unavailable")
	}
	return app.SealTaskAssistantOutput(sealer, identity, plaintext)
}

func (s *Store) openTaskAssistantOutput(identity app.TaskAssistantOutputIdentity, record app.TaskAssistantOutputRecord) (string, error) {
	sealer := s.operationResultSealer.Load()
	if sealer == nil {
		return "", domain.NewError(domain.CodeInvalidState, "Task assistant output protection is unavailable")
	}
	return app.OpenTaskAssistantOutput(sealer, identity, record)
}

func (s *Store) saveTaskAssistantOutput(ctx context.Context, tx pgx.Tx, identity app.TaskAssistantOutputIdentity,
	record app.TaskAssistantOutputRecord) error {
	if _, err := s.openTaskAssistantOutput(identity, record); err != nil {
		return err
	}
	objectID := identity.MessageID
	if identity.Kind == taskAssistantOutputKindResult {
		objectID = ""
	}
	_, err := tx.Exec(ctx, `INSERT INTO task_assistant_output_records
(task_id,owner_id,conversation_id,output_kind,object_id,turn_id,task_revision,state,output_ciphertext,output_sha256,projection_sha256,cleanup_deferred)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,false)
ON CONFLICT (task_id,output_kind,object_id,task_revision) DO UPDATE SET
conversation_id=EXCLUDED.conversation_id,turn_id=EXCLUDED.turn_id,state=EXCLUDED.state,
output_ciphertext=EXCLUDED.output_ciphertext,output_sha256=EXCLUDED.output_sha256,projection_sha256=EXCLUDED.projection_sha256,
cleanup_deferred=false,updated_at=clock_timestamp()`,
		identity.TaskID, identity.OwnerID, identity.ConversationID, identity.Kind, objectID, identity.TurnID,
		identity.TaskRevision, taskAssistantOutputStateSealed, record.Ciphertext, record.SHA256, record.ProjectionSHA256)
	if err != nil {
		return fmt.Errorf("save protected Task assistant output: %w", err)
	}
	return nil
}

type taskAssistantOutputQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Store) readTaskAssistantOutput(ctx context.Context, queryer taskAssistantOutputQueryer, identity app.TaskAssistantOutputIdentity,
	projection string) (string, bool, error) {
	if !domain.ValidTaskID(identity.TaskID) || !domain.ValidUserID(identity.OwnerID) || identity.TaskRevision < 0 {
		return "", false, domain.InvalidArgument("task_assistant_output", "assistant output identity is invalid")
	}
	objectID := identity.MessageID
	if identity.Kind == taskAssistantOutputKindResult {
		objectID = ""
	}
	var state, conversationID, turnID string
	var ciphertext, digest, projectionDigest []byte
	err := queryer.QueryRow(ctx, `SELECT state,conversation_id,turn_id,output_ciphertext,output_sha256,projection_sha256 FROM task_assistant_output_records
WHERE task_id=$1 AND owner_id=$2 AND conversation_id=$3 AND output_kind=$4 AND object_id=$5 AND task_revision=$6`,
		identity.TaskID, identity.OwnerID, identity.ConversationID, identity.Kind, objectID, identity.TaskRevision).
		Scan(&state, &conversationID, &turnID, &ciphertext, &digest, &projectionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read protected Task assistant output: %w", err)
	}
	if state != taskAssistantOutputStateSealed {
		return "", true, domain.NewError(domain.CodeInvalidState, "Task assistant output has expired")
	}
	if conversationID != identity.ConversationID ||
		(identity.TurnID != "" && turnID != identity.TurnID) {
		return "", true, domain.NewError(domain.CodeInvalidState, "Task assistant output identity changed")
	}
	openedIdentity := identity
	if openedIdentity.Kind == taskAssistantOutputKindMessage && openedIdentity.TurnID == "" {
		openedIdentity.TurnID = turnID
	}
	plaintext, err := s.openTaskAssistantOutput(openedIdentity, app.TaskAssistantOutputRecord{
		Projection: projection, Ciphertext: ciphertext, SHA256: digest, ProjectionSHA256: projectionDigest})
	if err != nil {
		return "", true, err
	}
	return plaintext, true, nil
}

func (s *Store) readTaskAssistantOutputProjection(ctx context.Context, queryer taskAssistantOutputQueryer,
	identity app.TaskAssistantOutputIdentity, projection string) (string, bool, error) {
	if !domain.ValidTaskID(identity.TaskID) || !domain.ValidUserID(identity.OwnerID) || identity.TaskRevision < 0 {
		return "", false, domain.InvalidArgument("task_assistant_output", "assistant output identity is invalid")
	}
	objectID := identity.MessageID
	if identity.Kind == taskAssistantOutputKindResult {
		objectID = ""
	}
	var state, conversationID, turnID string
	var ciphertext, digest, projectionDigest []byte
	err := queryer.QueryRow(ctx, `SELECT state,conversation_id,turn_id,output_ciphertext,output_sha256,projection_sha256
FROM task_assistant_output_records
WHERE task_id=$1 AND owner_id=$2 AND conversation_id=$3 AND output_kind=$4 AND object_id=$5 AND task_revision=$6`,
		identity.TaskID, identity.OwnerID, identity.ConversationID, identity.Kind, objectID, identity.TaskRevision).
		Scan(&state, &conversationID, &turnID, &ciphertext, &digest, &projectionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read protected Task assistant output projection: %w", err)
	}
	if conversationID != identity.ConversationID || (identity.TurnID != "" && turnID != identity.TurnID) {
		return "", true, domain.NewError(domain.CodeInvalidState, "Task assistant output identity changed")
	}
	openedIdentity := identity
	if openedIdentity.Kind == taskAssistantOutputKindMessage && openedIdentity.TurnID == "" {
		openedIdentity.TurnID = turnID
	}
	sealer := s.operationResultSealer.Load()
	switch state {
	case taskAssistantOutputStateSealed:
		plaintext, err := app.OpenTaskAssistantOutput(sealer, openedIdentity, app.TaskAssistantOutputRecord{
			Projection: projection, Ciphertext: ciphertext, SHA256: digest, ProjectionSHA256: projectionDigest,
		})
		return plaintext, true, err
	case "expired_v1":
		if err := app.VerifyTaskAssistantOutputExpiryProof(sealer, openedIdentity, ciphertext, digest, projectionDigest); err != nil {
			return "", true, err
		}
		projectionHash := sha256.Sum256([]byte(projection))
		if !bytes.Equal(projectionHash[:], projectionDigest) {
			return "", true, domain.NewError(domain.CodeInvalidState, "stored assistant output projection changed")
		}
		return projection, true, nil
	default:
		return "", true, domain.NewError(domain.CodeInvalidState, "Task assistant output state is invalid")
	}
}

func validateTaskAssistantOutputRecord(record app.TaskAssistantOutputRecord) error {
	if len(record.Ciphertext) < 28+36 || len(record.Ciphertext) > app.MaxAssistantReplyBytes+28+36 ||
		len(record.SHA256) != sha256.Size || len(record.ProjectionSHA256) != sha256.Size {
		return domain.InvalidArgument("task_assistant_output", "assistant output record is invalid")
	}
	return nil
}

func (s *Store) appendTaskAssistantResultInTx(ctx context.Context, tx pgx.Tx, ownerID, taskID, conversationID string,
	revision int64, turnID, projection, addition string) (string, error) {
	identity := taskAssistantOutputIdentity(taskAssistantOutputKindResult, ownerID, taskID, conversationID, "", turnID, revision)
	previous := ""
	if projection != "" {
		opened, found, err := s.readTaskAssistantOutput(ctx, tx, identity, projection)
		if err != nil {
			return "", err
		}
		if !found {
			return "", domain.NewError(domain.CodeInvalidState, "protected Task result is unavailable")
		}
		previous = opened
	}
	result := addition
	if previous != "" {
		result = previous + "\n\n" + addition
	}
	record, err := s.sealTaskAssistantOutput(identity, result)
	if err != nil {
		return "", err
	}
	if err := s.saveTaskAssistantOutput(ctx, tx, identity, record); err != nil {
		return "", err
	}
	return record.Projection, nil
}
