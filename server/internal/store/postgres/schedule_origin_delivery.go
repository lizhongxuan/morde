package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/schedule"
)

// Require actual, durable delivery in the run conversation. A result event,
// notification, partial stream, or previous revision is not sufficient.
// Keep regular scheduled replies unchanged. A bound field watch uses the
// persisted observation state, not the model's wording, to decide delivery.
const scheduleOriginResultSources = `
FROM schedule_runs r
JOIN schedules s ON s.id=r.schedule_id AND s.owner_id=r.owner_id
JOIN tasks t ON t.id=r.task_id AND t.owner_id=r.owner_id AND t.initiator_id=r.owner_id
JOIN LATERAL (
  SELECT snap.message_id,e.result_content_sha256 AS content_hash
  FROM task_assistant_message_snapshots snap
  JOIN task_events e ON e.task_id=snap.task_id AND e.sequence=snap.result_event_sequence
      AND e.event_type='task.result' AND e.task_revision=t.current_revision AND e.result_content_sha256 IS NOT NULL
  WHERE t.status='completed' AND (
      (r.observation_spec IS NULL AND 'completed'=ANY(r.notification_events))
      OR (r.observation_outcome='changed' AND 'completed'=ANY(r.notification_events))
      OR (r.observation_spec IS NOT NULL AND r.observation_outcome='unknown' AND 'failed'=ANY(r.notification_events))
    )
    AND snap.task_id=t.id AND snap.status='completed' AND snap.task_revision=t.current_revision
  UNION ALL
  SELECT o.published_message_id,NULL::bytea AS content_hash
  FROM task_terminal_delivery_outbox o
  WHERE t.status='failed' AND 'failed'=ANY(r.notification_events)
    AND o.task_id=t.id AND o.owner_id=r.owner_id AND o.conversation_id=t.conversation_id
    AND o.source_kind='terminal_failure' AND o.state='published' AND o.task_revision=t.current_revision
) final ON true
JOIN conversation_messages m ON m.id=final.message_id
   AND m.owner_id=r.owner_id AND m.conversation_id=t.conversation_id AND m.task_id=t.id
   AND m.role='assistant' AND m.delivery_status='applied' AND COALESCE(m.output_status,'completed')='completed'
   AND (final.content_hash IS NULL OR final.content_hash=sha256(convert_to(m.content,'UTF8')))
WHERE s.origin_conversation_id<>'' AND s.origin_conversation_id<>t.conversation_id
  AND t.execution_location='server' AND t.project_id IS NULL
  AND (
    (r.observation_spec IS NULL AND s.observation_spec IS NULL)
    OR (r.observation_spec IS NOT NULL AND r.observation_config_hash=s.observation_config_hash
        AND (t.host_id IS NOT DISTINCT FROM s.host_id)
        AND (r.schedule_version=s.version OR (s.status='completed' AND s.timing->>'kind'='once' AND r.schedule_version=s.version-1)))
  )
  AND btrim(m.content)<>''
  AND NOT EXISTS (SELECT 1 FROM schedule_origin_delivery_receipts d WHERE d.run_id=r.id)
  AND (
    r.observation_spec IS NULL OR r.observation_outcome<>'unknown'
    OR NOT EXISTS (
      SELECT 1 FROM schedule_origin_delivery_receipts reported
      JOIN schedule_runs prior ON prior.id=reported.run_id
      WHERE reported.origin_message_id IS NOT NULL
        AND prior.schedule_id=r.schedule_id AND prior.owner_id=r.owner_id
        AND prior.observation_config_hash=r.observation_config_hash AND prior.schedule_version=r.schedule_version
        AND prior.scheduled_at<r.scheduled_at AND prior.observation_outcome='unknown'
        AND NOT EXISTS (
          SELECT 1 FROM schedule_runs recovered
          WHERE recovered.schedule_id=r.schedule_id AND recovered.owner_id=r.owner_id
            AND recovered.observation_config_hash=r.observation_config_hash AND recovered.schedule_version=r.schedule_version
            AND recovered.scheduled_at>prior.scheduled_at AND recovered.scheduled_at<r.scheduled_at
            AND recovered.observation_outcome IN ('baseline','no_change','changed')
        )
    )
  )
`

type scheduleOriginCandidate struct {
	runID, scheduleID, ownerID, originID string
}

// DeliverScheduleOriginResults is called by the existing scheduler worker.
// Each run commits the projected reply and a single durable receipt together.
func (s *Store) DeliverScheduleOriginResults(ctx context.Context, limit int32) error {
	if ctx == nil || limit < 1 || limit > 100 {
		return domain.InvalidArgument("limit", "schedule result delivery batch size is invalid")
	}
	rows, err := s.pool.Query(ctx, `SELECT r.id,r.schedule_id,r.owner_id,s.origin_conversation_id `+
		scheduleOriginResultSources+` ORDER BY r.created_at,r.id,m.sequence DESC LIMIT $1`, limit)
	if err != nil {
		return fmt.Errorf("list ready schedule results: %w", err)
	}
	pending := make([]scheduleOriginCandidate, 0, limit)
	for rows.Next() {
		var candidate scheduleOriginCandidate
		if err := rows.Scan(&candidate.runID, &candidate.scheduleID, &candidate.ownerID, &candidate.originID); err != nil {
			rows.Close()
			return fmt.Errorf("scan ready schedule result: %w", err)
		}
		pending = append(pending, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate ready schedule results: %w", err)
	}
	var deliveryErrors []error
	for _, candidate := range pending {
		if err := s.deliverScheduleOriginResult(ctx, candidate); err != nil {
			deliveryErrors = append(deliveryErrors, err)
		}
	}
	return errors.Join(deliveryErrors...)
}

func (s *Store) deliverScheduleOriginResult(ctx context.Context, candidate scheduleOriginCandidate) error {
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		// Lock the destination first, as the normal terminal publisher does.
		// Never change it to a main chat, a current UI selection, or a project.
		var origin string
		err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 AND owner_id=$2 AND project_id IS NULL FOR UPDATE`,
			candidate.originID, candidate.ownerID).Scan(&origin)
		originExists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock schedule delivery conversation: %w", err)
		}

		value, err := scanSchedule(tx.QueryRow(ctx, `SELECT `+scheduleColumns+
			` FROM schedules WHERE id=$1 AND owner_id=$2 FOR SHARE`, candidate.scheduleID, candidate.ownerID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock schedule origin setting: %w", err)
		}
		if value.OriginConversationID != candidate.originID {
			return nil
		}
		authorized := false
		if originExists && value.Status != schedule.StatusDisabled {
			authorized, err = validateScheduleAuthorizationInTx(ctx, tx, value.OwnerID, value.Authorization)
			if err != nil {
				return err
			}
		}
		// Re-read after taking the locks. A replay, missing terminal
		// message, or current revision change must not publish anything.
		var sourceMessageID, content, previousISODate, isoDate string
		var changedObservation, unverifiedObservation bool
		err = tx.QueryRow(ctx, `SELECT m.id,m.content,
 (r.observation_spec IS NOT NULL AND r.observation_outcome='changed' AND t.status='completed'),
 (r.observation_spec IS NOT NULL AND r.observation_outcome='unknown'), r.observation_previous_iso_date,r.observation_iso_date `+scheduleOriginResultSources+
			` AND r.id=$1 AND r.owner_id=$2 AND r.schedule_id=$3 ORDER BY m.sequence DESC LIMIT 1 FOR SHARE OF t,m`,
			candidate.runID, candidate.ownerID, candidate.scheduleID).Scan(&sourceMessageID, &content, &changedObservation, &unverifiedObservation, &previousISODate, &isoDate)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("confirm ready schedule result: %w", err)
		}
		if !authorized || !domain.ValidMessageID(sourceMessageID) ||
			!utf8.ValidString(content) || strings.ContainsRune(content, '\x00') || len(content) > app.MaxAssistantMessageBytes {
			_, err := tx.Exec(ctx, `INSERT INTO schedule_origin_delivery_receipts (run_id)
VALUES ($1) ON CONFLICT (run_id) DO NOTHING`, candidate.runID)
			return err
		}

		if changedObservation {
			// Only the typed, independently verified observation can supply
			// previous/current dates. Isolated model prose is never copied.
			content = "定时检查确认所跟踪的字段有变化。可在定时任务的执行记录中查看这次检查。"
			if value.Observation != nil && value.Observation.Field == schedule.ObservationISODate &&
				schedule.ValidObservationISODate(previousISODate) && schedule.ValidObservationISODate(isoDate) && previousISODate != isoDate {
				if origin := schedule.ObservationHTTPSOrigin(value.Observation.URL); origin != "" {
					content = fmt.Sprintf("定时检查确认日期从 %s 改为 %s。核实来源：%s", previousISODate, isoDate, origin)
				}
			}
		} else if unverifiedObservation {
			// A task may have produced prose even though its independent
			// observation failed. Do not repeat an unverified change claim.
			content = "这次定时检查未能核实所跟踪的字段，暂时无法判断是否有变化。上次核实的基线没有更新。"
		}

		if changedObservation || unverifiedObservation {
			if details := app.ScheduleDetailPath(value.ID); details != "" {
				content += "\n\n[查看定时计划](" + details + ")"
			}
		}

		messageID, err := domain.NewMessageID()
		if err != nil {
			return err
		}
		receipt, err := tx.Exec(ctx, `INSERT INTO schedule_origin_delivery_receipts (run_id,origin_message_id)
VALUES ($1,$2) ON CONFLICT (run_id) DO NOTHING`, candidate.runID, messageID)
		if err != nil || receipt.RowsAffected() != 1 {
			return err
		}
		// Deliberately not a Task message: its Task association would pull
		// the run's variant lineage and workspace into the receiving chat.
		if err := insertMessage(ctx, tx, conversation.Message{ID: messageID, OwnerID: value.OwnerID,
			ActorID: value.OwnerID, ConversationID: origin, Role: conversation.RoleAssistant,
			Content: content, SourceKind: "conversation", DeliveryStatus: conversation.DeliveryApplied}); err != nil {
			return err
		}
		return recordAccountObjectChanges(ctx, tx,
			accountObjectChange{OwnerID: value.OwnerID, ObjectType: "conversation", ObjectID: origin, Operation: "upsert"},
			accountObjectChange{OwnerID: value.OwnerID, ObjectType: "message", ObjectID: messageID, Operation: "upsert"})
	})
}
