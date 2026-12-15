package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const taskAssistantOutputBackfillBatchSize = 64

type taskAssistantOutputBackfillRow struct {
	identity app.TaskAssistantOutputIdentity
	content  string
}

// BackfillTaskAssistantOutputs encrypts legacy task results and assistant
// message/snapshot bodies before the service begins serving requests. Each
// source row is updated only in the transaction that successfully stores and
// verifies its identity-bound ciphertext.
func (s *Store) BackfillTaskAssistantOutputs(ctx context.Context) error {
	if s == nil || s.pool == nil || s.operationResultSealer.Load() == nil {
		return domain.NewError(domain.CodeInvalidState, "Task assistant output protection is unavailable")
	}
	for _, kind := range []string{appTaskAssistantOutputKindResult, appTaskAssistantOutputKindMessage,
		"conversation_result_source", appTaskAssistantOutputKindSnapshot, "task_message_event"} {
		for {
			processed, err := s.backfillTaskAssistantOutputBatch(ctx, kind)
			if err != nil {
				return err
			}
			if processed == 0 {
				break
			}
		}
	}
	return nil
}

const (
	appTaskAssistantOutputKindResult   = "task_result"
	appTaskAssistantOutputKindMessage  = "assistant_message"
	appTaskAssistantOutputKindSnapshot = "assistant_snapshot"
)

func (s *Store) backfillTaskAssistantOutputBatch(ctx context.Context, kind string) (int, error) {
	if kind == "task_message_event" {
		return s.backfillTaskAssistantMessageEvents(ctx)
	}
	if kind == "conversation_result_source" {
		return s.backfillConversationResultSources(ctx)
	}
	processed := 0
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := selectTaskAssistantOutputBackfillRows(ctx, tx, kind)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !validTaskAssistantOutputBackfillIdentity(kind, row.identity) {
				return domain.NewError(domain.CodeInvalidState, "legacy Task assistant output has no trustworthy identity")
			}
			record, err := s.sealTaskAssistantOutput(row.identity, row.content)
			if err != nil {
				return fmt.Errorf("seal legacy Task assistant output: %w", err)
			}
			if err := s.saveTaskAssistantOutputIfAbsent(ctx, tx, row.identity, row.content, record); err != nil {
				return fmt.Errorf("backfill output kind=%s task=%s message=%s revision=%d: %w",
					row.identity.Kind, row.identity.TaskID, row.identity.MessageID, row.identity.TaskRevision, err)
			}
			if err := replaceTaskAssistantOutputWithProjection(ctx, tx, kind, row.identity, row.content, record.Projection); err != nil {
				return err
			}
			processed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return processed, nil
}

func (s *Store) backfillConversationResultSources(ctx context.Context) (int, error) {
	processed := 0
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT source.batch_message_id,source.user_message_id,source.task_id,source.owner_id,
source.conversation_id,source.task_revision,source.event_sequence,source.turn_id,source.content,source.payload_sha256,
event.result_content_sha256
FROM conversation_result_sources source
JOIN tasks task ON task.id=source.task_id AND task.owner_id=source.owner_id AND task.conversation_id=source.conversation_id
JOIN task_events event ON event.task_id=source.task_id AND event.sequence=source.event_sequence
 AND event.event_type='task.result' AND event.task_revision=source.task_revision
WHERE source.content_protected=false
ORDER BY source.task_id,source.task_revision,source.batch_message_id
LIMIT $1 FOR UPDATE OF source`, taskAssistantOutputBackfillBatchSize)
		if err != nil {
			return fmt.Errorf("select legacy conversation result sources: %w", err)
		}
		type resultSource struct {
			batchMessageID, userMessageID, taskID, ownerID, conversationID string
			revision, eventSequence                                        int64
			turnID, content                                                string
			payloadDigest, eventDigest                                     []byte
		}
		values := make([]resultSource, 0, taskAssistantOutputBackfillBatchSize)
		for rows.Next() {
			var value resultSource
			if err := rows.Scan(&value.batchMessageID, &value.userMessageID, &value.taskID, &value.ownerID,
				&value.conversationID, &value.revision, &value.eventSequence, &value.turnID, &value.content,
				&value.payloadDigest, &value.eventDigest); err != nil {
				rows.Close()
				return fmt.Errorf("scan legacy conversation result source: %w", err)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate legacy conversation result sources: %w", err)
		}
		rows.Close()
		for _, value := range values {
			if !domain.ValidMessageID(value.batchMessageID) || !domain.ValidMessageID(value.userMessageID) ||
				!domain.ValidTaskID(value.taskID) || !domain.ValidUserID(value.ownerID) ||
				!domain.ValidConversationID(value.conversationID) || !domain.ValidStepID(value.turnID) ||
				value.revision < 0 || value.eventSequence < 1 || value.content == "" || len(value.payloadDigest) != sha256.Size ||
				len(value.eventDigest) != sha256.Size {
				return domain.NewError(domain.CodeInvalidState, "legacy conversation result source identity is invalid")
			}
			digest := sha256.Sum256([]byte(value.content))
			if !bytes.Equal(digest[:], value.payloadDigest) || !bytes.Equal(digest[:], value.eventDigest) {
				return domain.NewError(domain.CodeInvalidState, "legacy conversation result source does not match its Task result event")
			}
			identity := taskAssistantOutputIdentity(appTaskAssistantOutputKindResult, value.ownerID, value.taskID,
				value.conversationID, "", value.turnID, value.revision)
			record, err := s.sealTaskAssistantOutput(identity, value.content)
			if err != nil {
				return fmt.Errorf("seal legacy conversation result source: %w", err)
			}
			if err := s.saveTaskAssistantOutputIfAbsent(ctx, tx, identity, value.content, record); err != nil {
				return err
			}
			updated, err := tx.Exec(ctx, `UPDATE conversation_result_sources
SET content=$1,content_protected=true
WHERE batch_message_id=$2 AND task_id=$3 AND task_revision=$4 AND content=$5 AND payload_sha256=$6 AND content_protected=false`,
				record.Projection, value.batchMessageID, value.taskID, value.revision, value.content, value.payloadDigest)
			if err != nil {
				return fmt.Errorf("replace legacy conversation result source with projection: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeInvalidState, "legacy conversation result source changed during protection")
			}
			processed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return processed, nil
}

func (s *Store) backfillTaskAssistantMessageEvents(ctx context.Context) (int, error) {
	processed := 0
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT e.task_id,e.sequence,e.payload::text
FROM task_events e
WHERE e.event_type='task.message' AND (
  jsonb_typeof(e.payload)<>'object'
  OR e.payload ? 'delta' OR e.payload ? 'content'
  OR (e.payload - 'role' - 'message_id' - 'turn_id' - 'task_revision' - 'done')<>'{}'::jsonb
)
ORDER BY e.task_id,e.sequence LIMIT $1 FOR UPDATE OF e`, taskAssistantOutputBackfillBatchSize)
		if err != nil {
			return fmt.Errorf("select legacy assistant message events: %w", err)
		}
		type eventRow struct {
			taskID   string
			sequence int64
			payload  string
		}
		values := make([]eventRow, 0, taskAssistantOutputBackfillBatchSize)
		for rows.Next() {
			var value eventRow
			if err := rows.Scan(&value.taskID, &value.sequence, &value.payload); err != nil {
				rows.Close()
				return fmt.Errorf("scan legacy assistant message event: %w", err)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate legacy assistant message events: %w", err)
		}
		rows.Close()
		for _, value := range values {
			payload, err := sanitizeLegacyTaskAssistantMessageEvent(value.taskID, value.payload)
			if err != nil {
				return err
			}
			updated, err := tx.Exec(ctx, `UPDATE task_events SET payload=$1::jsonb
WHERE task_id=$2 AND sequence=$3 AND event_type='task.message' AND payload=$4::jsonb`,
				payload, value.taskID, value.sequence, value.payload)
			if err != nil {
				return fmt.Errorf("sanitize legacy assistant message event: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeInvalidState, "legacy assistant message event changed during protection")
			}
			processed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return processed, nil
}

func sanitizeLegacyTaskAssistantMessageEvent(taskID, encoded string) ([]byte, error) {
	if !domain.ValidTaskID(taskID) {
		return nil, domain.NewError(domain.CodeInvalidState, "legacy assistant message event has no trustworthy Task identity")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(encoded), &fields); err != nil || fields == nil {
		return nil, domain.NewError(domain.CodeInvalidState, "legacy assistant message event payload is invalid")
	}
	var role, messageID, turnID string
	if json.Unmarshal(fields["role"], &role) != nil || role != "assistant" ||
		json.Unmarshal(fields["message_id"], &messageID) != nil || !domain.ValidMessageID(messageID) ||
		json.Unmarshal(fields["turn_id"], &turnID) != nil || !domain.ValidStepID(turnID) {
		return nil, domain.NewError(domain.CodeInvalidState, "legacy assistant message event identity is invalid")
	}
	clean := map[string]any{"role": role, "message_id": messageID, "turn_id": turnID}
	if raw, ok := fields["task_revision"]; ok {
		var revision int64
		if err := json.Unmarshal(raw, &revision); err != nil || revision < 0 {
			return nil, domain.NewError(domain.CodeInvalidState, "legacy assistant message event revision is invalid")
		}
		clean["task_revision"] = revision
	}
	if raw, ok := fields["done"]; ok {
		var done bool
		if err := json.Unmarshal(raw, &done); err != nil {
			return nil, domain.NewError(domain.CodeInvalidState, "legacy assistant message event completion marker is invalid")
		}
		clean["done"] = done
	}
	result, err := json.Marshal(clean)
	if err != nil {
		return nil, fmt.Errorf("encode protected assistant message event metadata: %w", err)
	}
	return result, nil
}

func selectTaskAssistantOutputBackfillRows(ctx context.Context, tx pgx.Tx, kind string) ([]taskAssistantOutputBackfillRow, error) {
	var query string
	switch kind {
	case appTaskAssistantOutputKindResult:
		query = `SELECT t.owner_id,t.id,t.conversation_id,''::text,COALESCE(t.current_step,''),t.current_revision,t.result
FROM tasks t
WHERE t.result<>'' AND NOT EXISTS (SELECT 1 FROM task_assistant_output_records r
 WHERE r.task_id=t.id AND r.output_kind='task_result' AND r.object_id='' AND r.task_revision=t.current_revision)
ORDER BY t.id LIMIT $1 FOR UPDATE OF t`
	case appTaskAssistantOutputKindMessage:
		query = `SELECT m.owner_id,m.task_id,m.conversation_id,m.id,''::text,
COALESCE(m.output_task_revision,t.current_revision),m.content
FROM conversation_messages m JOIN tasks t ON t.id=m.task_id AND t.owner_id=m.owner_id AND t.conversation_id=m.conversation_id
WHERE m.role='assistant' AND m.task_id IS NOT NULL AND m.content<>''
AND NOT EXISTS (SELECT 1 FROM task_assistant_output_records r
 WHERE r.task_id=m.task_id AND r.output_kind='assistant_message' AND r.object_id=m.id
 AND r.task_revision=COALESCE(m.output_task_revision,t.current_revision))
ORDER BY m.id LIMIT $1 FOR UPDATE OF m`
	case appTaskAssistantOutputKindSnapshot:
		query = `SELECT t.owner_id,t.id,t.conversation_id,s.message_id,s.turn_id,
COALESCE(s.task_revision,t.current_revision),s.content
FROM task_assistant_message_snapshots s JOIN tasks t ON t.id=s.task_id
WHERE s.content<>'' AND NOT EXISTS (SELECT 1 FROM task_assistant_output_records r
 WHERE r.task_id=s.task_id AND r.output_kind='assistant_snapshot' AND r.object_id=s.message_id
 AND r.task_revision=COALESCE(s.task_revision,t.current_revision))
ORDER BY s.task_id LIMIT $1 FOR UPDATE OF s`
	default:
		return nil, domain.InvalidArgument("output_kind", "Task assistant output kind is invalid")
	}
	rows, err := tx.Query(ctx, query, taskAssistantOutputBackfillBatchSize)
	if err != nil {
		return nil, fmt.Errorf("select legacy Task assistant outputs: %w", err)
	}
	defer rows.Close()
	values := make([]taskAssistantOutputBackfillRow, 0, taskAssistantOutputBackfillBatchSize)
	for rows.Next() {
		var value taskAssistantOutputBackfillRow
		value.identity.Kind = kind
		if err := rows.Scan(&value.identity.OwnerID, &value.identity.TaskID, &value.identity.ConversationID,
			&value.identity.MessageID, &value.identity.TurnID, &value.identity.TaskRevision, &value.content); err != nil {
			return nil, fmt.Errorf("scan legacy Task assistant output: %w", err)
		}
		if kind == appTaskAssistantOutputKindResult {
			value.identity.MessageID = ""
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate legacy Task assistant outputs: %w", err)
	}
	return values, nil
}

func validTaskAssistantOutputBackfillIdentity(kind string, identity app.TaskAssistantOutputIdentity) bool {
	if !domain.ValidUserID(identity.OwnerID) || !domain.ValidTaskID(identity.TaskID) ||
		!domain.ValidConversationID(identity.ConversationID) || identity.TaskRevision < 0 {
		return false
	}
	switch kind {
	case appTaskAssistantOutputKindResult:
		return identity.MessageID == "" && (identity.TurnID == "" || domain.ValidStepID(identity.TurnID))
	case appTaskAssistantOutputKindMessage:
		return domain.ValidMessageID(identity.MessageID) && identity.TurnID == ""
	case appTaskAssistantOutputKindSnapshot:
		return domain.ValidMessageID(identity.MessageID) && domain.ValidStepID(identity.TurnID)
	default:
		return false
	}
}

func (s *Store) saveTaskAssistantOutputIfAbsent(ctx context.Context, tx pgx.Tx, identity app.TaskAssistantOutputIdentity,
	plaintext string, record app.TaskAssistantOutputRecord) error {
	if err := validateTaskAssistantOutputRecord(record); err != nil {
		return err
	}
	if _, err := s.openTaskAssistantOutput(identity, record); err != nil {
		return err
	}
	objectID := identity.MessageID
	if identity.Kind == appTaskAssistantOutputKindResult {
		objectID = ""
	}
	tag, err := tx.Exec(ctx, `INSERT INTO task_assistant_output_records
(task_id,owner_id,conversation_id,output_kind,object_id,turn_id,task_revision,state,output_ciphertext,output_sha256,projection_sha256,cleanup_deferred)
VALUES ($1,$2,$3,$4,$5,$6,$7,'sealed_v2',$8,$9,$10,false)
ON CONFLICT (task_id,output_kind,object_id,task_revision) DO NOTHING`, identity.TaskID, identity.OwnerID,
		identity.ConversationID, identity.Kind, objectID, identity.TurnID, identity.TaskRevision, record.Ciphertext, record.SHA256, record.ProjectionSHA256)
	if err != nil {
		return fmt.Errorf("backfill protected Task assistant output kind=%s object=%q: %w", identity.Kind, objectID, err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	prior, found, err := s.readTaskAssistantOutput(ctx, tx, identity, record.Projection)
	if err != nil {
		return err
	}
	if !found || prior != plaintext {
		return domain.NewError(domain.CodeInvalidState, "legacy Task assistant output conflicts with its protected identity")
	}
	return nil
}

func replaceTaskAssistantOutputWithProjection(ctx context.Context, tx pgx.Tx, kind string,
	identity app.TaskAssistantOutputIdentity, source, projection string) error {
	var query string
	var args []any
	switch kind {
	case appTaskAssistantOutputKindResult:
		query = `UPDATE tasks SET result=$1,updated_at=clock_timestamp()
WHERE id=$2 AND owner_id=$3 AND conversation_id=$4 AND current_revision=$5 AND result=$6`
		args = []any{projection, identity.TaskID, identity.OwnerID, identity.ConversationID, identity.TaskRevision, source}
	case appTaskAssistantOutputKindMessage:
		query = `UPDATE conversation_messages SET content=$1
WHERE id=$2 AND task_id=$3 AND owner_id=$4 AND conversation_id=$5 AND role='assistant' AND content=$6
AND COALESCE(output_task_revision,$7)=$7`
		args = []any{projection, identity.MessageID, identity.TaskID, identity.OwnerID, identity.ConversationID, source, identity.TaskRevision}
	case appTaskAssistantOutputKindSnapshot:
		query = `UPDATE task_assistant_message_snapshots SET content=$1,updated_at=clock_timestamp()
WHERE task_id=$2 AND message_id=$3 AND turn_id=$4 AND COALESCE(task_revision,$5)=$5 AND content=$6`
		args = []any{projection, identity.TaskID, identity.MessageID, identity.TurnID, identity.TaskRevision, source}
	default:
		return domain.InvalidArgument("output_kind", "Task assistant output kind is invalid")
	}
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("replace legacy Task assistant output with projection: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return domain.NewError(domain.CodeInvalidState, "legacy Task assistant output changed during protection")
	}
	return nil
}
