package postgres

import (
	"context"
	"fmt"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func (s *Store) RecordConversationDeliveryReceipt(ctx context.Context, actorID string, value app.ConversationDeliveryReceipt) (bool, bool, error) {
	if ctx == nil || !domain.ValidUserID(actorID) || !value.Valid() {
		return false, false, domain.InvalidArgument("receipt", "invalid conversation delivery receipt")
	}
	// The initiator can acknowledge a result in their own personal or still
	// accessible project conversation. Match actual publication, not an
	// arbitrary assistant message or a partially persisted stream.
	const statement = `WITH candidate AS MATERIALIZED (
 SELECT t.id AS task_id, m.id AS message_id
 FROM tasks t
 JOIN conversations c ON c.id=t.conversation_id AND c.owner_id=t.owner_id
   AND c.project_id IS NOT DISTINCT FROM t.project_id
 JOIN conversation_messages m ON m.id=$5 AND m.conversation_id=c.id AND m.owner_id=c.owner_id AND m.actor_id=t.initiator_id
 WHERE t.id=$3 AND t.initiator_id=$1 AND c.id=$2 AND t.current_revision=$4 AND t.desired_revision=$4
   AND ((c.project_id IS NULL AND c.owner_id=$1) OR EXISTS (
     SELECT 1 FROM project_members pm WHERE pm.project_id=c.project_id AND pm.user_id=$1
   ))
   AND (m.task_id IS DISTINCT FROM t.id OR m.output_task_revision IS NULL OR m.output_task_revision=$4)
   AND m.role='assistant' AND m.delivery_status='applied' AND COALESCE(m.output_status,'completed')='completed'
   AND (
     (m.task_id=t.id AND EXISTS (
       SELECT 1 FROM task_assistant_message_snapshots snap
       WHERE snap.task_id=t.id AND snap.message_id=m.id AND snap.task_revision=$4
         AND snap.status='completed' AND snap.result_event_sequence IS NOT NULL
     )) OR (m.task_id=t.id AND m.output_status='completed' AND m.output_task_revision=$4 AND EXISTS (
       SELECT 1 FROM task_events e WHERE e.task_id=t.id AND e.sequence=m.output_result_event_sequence
         AND e.task_revision=$4 AND e.event_type='task.result'
         AND e.result_content_sha256=sha256(convert_to(m.content,'UTF8'))
     )) OR (m.task_id=t.id AND EXISTS (
       SELECT 1 FROM task_terminal_delivery_outbox outbox
       WHERE outbox.task_id=t.id AND outbox.task_revision=$4 AND outbox.state='published'
         AND outbox.published_message_id=m.id AND outbox.conversation_id=c.id AND outbox.owner_id=t.owner_id
     )) OR EXISTS (
       SELECT 1 FROM conversation_result_sources rs
       JOIN conversation_result_batches batch ON batch.message_id=rs.batch_message_id AND batch.state='published'
         AND batch.published_message_id=m.id AND batch.owner_id=c.owner_id AND batch.conversation_id=c.id
       JOIN service_identity instance ON instance.singleton=true AND instance.instance_id=batch.service_instance_id
       WHERE rs.task_id=t.id AND rs.task_revision=$4 AND rs.state='published'
         AND rs.owner_id=c.owner_id AND rs.conversation_id=c.id AND rs.actor_id=t.initiator_id
     )
   )
 FOR SHARE OF t,m
), inserted AS (
 INSERT INTO conversation_delivery_receipts (task_id,surface,task_revision,message_id)
 SELECT task_id,$6,$4,message_id FROM candidate
 ON CONFLICT (task_id,surface) DO UPDATE SET task_revision=excluded.task_revision,message_id=excluded.message_id,
  applied_at=clock_timestamp()
 WHERE conversation_delivery_receipts.task_revision < excluded.task_revision
 RETURNING TRUE
)
SELECT EXISTS (SELECT 1 FROM candidate), EXISTS (SELECT 1 FROM inserted)`
	var matched, recorded bool
	err := s.pool.QueryRow(ctx, statement, actorID, value.ConversationID, value.TaskID, *value.TaskRevision,
		value.MessageID, value.Surface).Scan(&matched, &recorded)
	if err != nil {
		return false, false, fmt.Errorf("record conversation delivery receipt: %w", err)
	}
	return matched, recorded, nil
}
