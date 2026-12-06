package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

var _ app.TaskExperienceShadowStore = (*Store)(nil)

// SaveTaskExperienceShadow persists a reference only, and independently
// checks the already-published task revision and its persisted validation
// claim in the write statement. Source-location mapping is derived by the
// permission-aware TaskService from same-revision step evidence before this
// call; it is not written back into the immutable task.result event.
// The catalogue is never wired into production search or context assembly.
func (s *Store) SaveTaskExperienceShadow(ctx context.Context, entry app.TaskExperienceRecord) (bool, error) {
	scope, evidence := entry.Scope, entry.Evidence
	const stmt = `
INSERT INTO task_experience_shadow (task_id,message_id,claim_id,task_revision,result_sequence,result_sha256,expires_at)
SELECT t.id,m.id,$6,$7,$8,$9,$10
FROM tasks t
JOIN conversations c ON c.id=t.conversation_id AND c.owner_id=t.owner_id
  AND c.project_id IS NOT DISTINCT FROM t.project_id AND c.archived_at IS NULL
JOIN conversation_messages m ON m.id=$5 AND m.owner_id=t.owner_id
  AND m.conversation_id=c.id AND m.actor_id=t.initiator_id AND m.role='assistant' AND m.delivery_status='applied'
JOIN task_events e ON e.task_id=t.id AND e.sequence=$8 AND e.task_revision=$7 AND e.event_type='task.result'
JOIN task_validation_reviews review ON review.task_id=t.id AND review.owner_id=t.owner_id
  AND review.task_revision=$7 AND review.result_event_sequence=$8 AND review.result_sha256=decode($9,'hex')
  AND review.state='reviewed' AND review.validation_state='PASS'
WHERE t.id=$4 AND t.owner_id=$1 AND t.initiator_id=$1 AND t.conversation_id=$3
  AND COALESCE(t.project_id,'')=$2
  AND (t.project_id IS NULL OR EXISTS (SELECT 1 FROM project_members p WHERE p.project_id=t.project_id AND p.user_id=$1))
  AND t.status='completed' AND t.current_revision=$7 AND t.desired_revision=$7
  AND e.result_content_sha256=decode($9,'hex')
  AND encode(e.result_content_sha256,'hex')=$9
  AND (
    (
      m.task_id=t.id
      AND ((m.output_status='completed' AND m.output_task_revision=$7 AND m.output_result_event_sequence=$8)
        OR (m.output_status IS NULL AND m.output_task_revision IS NULL AND m.output_result_event_sequence IS NULL))
      AND EXISTS (SELECT 1 FROM task_assistant_message_snapshots snap
        WHERE snap.task_id=t.id AND snap.message_id=m.id AND snap.status='completed'
          AND snap.task_revision=$7 AND snap.result_event_sequence=$8)
      AND e.result_content_sha256=sha256(convert_to(m.content,'UTF8'))
    )
    OR
    (
      m.task_id IS NULL
      AND EXISTS (SELECT 1 FROM task_outcome_publication_slots outcome
        WHERE outcome.task_id=t.id AND outcome.owner_id=t.owner_id AND outcome.conversation_id=t.conversation_id
          AND outcome.initiator_id=t.initiator_id AND outcome.task_revision=$7
          AND outcome.publication_kind='final' AND outcome.message_id=m.id
          AND outcome.content_sha256=sha256(convert_to(m.content,'UTF8')))
    )
  )
  AND EXISTS (
    SELECT 1 FROM jsonb_array_elements(CASE
      WHEN jsonb_typeof(e.payload->'validation_evidence'->'claims')='array'
        THEN e.payload->'validation_evidence'->'claims' ELSE '[]'::jsonb END) claim
    WHERE claim->>'claim_id'=$6
      AND jsonb_array_length(CASE WHEN jsonb_typeof(claim->'evidence_refs')='array' THEN claim->'evidence_refs' ELSE '[]'::jsonb END)>0
  )
  AND $10::timestamptz > clock_timestamp() AND $10::timestamptz <= t.finished_at + interval '720 hours'
ON CONFLICT (task_id,task_revision,result_sequence,claim_id) DO NOTHING`
	command, err := s.pool.Exec(ctx, stmt, scope.AccountID, scope.ProjectID, scope.ConversationID,
		evidence.TaskID, evidence.MessageID, evidence.ClaimID, evidence.TaskRevision, evidence.ResultSequence,
		evidence.ResultSHA256, entry.ExpiresAt)
	if err != nil {
		return false, fmt.Errorf("save task experience shadow reference: %w", err)
	}
	return command.RowsAffected() == 1, nil
}

func (s *Store) LoadTaskExperienceShadow(ctx context.Context, scope app.TaskExperienceScope,
	evidence app.TaskExperienceEvidence) (app.TaskExperienceRecord, bool, error) {
	const stmt = `
SELECT s.expires_at,s.version,s.state
FROM task_experience_shadow s
JOIN tasks t ON t.id=s.task_id
JOIN conversations c ON c.id=t.conversation_id AND c.owner_id=t.owner_id
  AND c.project_id IS NOT DISTINCT FROM t.project_id AND c.archived_at IS NULL
JOIN task_validation_reviews review ON review.task_id=t.id AND review.owner_id=t.owner_id
  AND review.task_revision=$7 AND review.result_event_sequence=$8 AND review.result_sha256=decode($9,'hex')
  AND review.state='reviewed' AND review.validation_state='PASS'
JOIN task_events e ON e.task_id=t.id AND e.sequence=$8 AND e.task_revision=$7 AND e.event_type='task.result'
  AND e.result_content_sha256=review.result_sha256
JOIN conversation_messages m ON m.id=s.message_id AND m.owner_id=t.owner_id
  AND m.conversation_id=t.conversation_id AND m.actor_id=t.initiator_id AND m.role='assistant' AND m.delivery_status='applied'
WHERE t.owner_id=$1 AND t.initiator_id=$1 AND t.conversation_id=$3 AND COALESCE(t.project_id,'')=$2
  AND (t.project_id IS NULL OR EXISTS (SELECT 1 FROM project_members p WHERE p.project_id=t.project_id AND p.user_id=$1))
  AND t.status='completed' AND t.current_revision=$7 AND t.desired_revision=$7
  AND (
    (
      m.task_id=t.id
      AND ((m.output_status='completed' AND m.output_task_revision=$7 AND m.output_result_event_sequence=$8)
        OR (m.output_status IS NULL AND m.output_task_revision IS NULL AND m.output_result_event_sequence IS NULL))
      AND EXISTS (SELECT 1 FROM task_assistant_message_snapshots snap
        WHERE snap.task_id=t.id AND snap.message_id=m.id AND snap.status='completed'
          AND snap.task_revision=$7 AND snap.result_event_sequence=$8)
      AND e.result_content_sha256=sha256(convert_to(m.content,'UTF8'))
    )
    OR
    (
      m.task_id IS NULL
      AND EXISTS (SELECT 1 FROM task_outcome_publication_slots outcome
        WHERE outcome.task_id=t.id AND outcome.owner_id=t.owner_id AND outcome.conversation_id=t.conversation_id
          AND outcome.initiator_id=t.initiator_id AND outcome.task_revision=$7
          AND outcome.publication_kind='final' AND outcome.message_id=m.id
          AND outcome.content_sha256=sha256(convert_to(m.content,'UTF8')))
    )
  )
  AND EXISTS (
    SELECT 1 FROM jsonb_array_elements(CASE
      WHEN jsonb_typeof(e.payload->'validation_evidence'->'claims')='array'
        THEN e.payload->'validation_evidence'->'claims' ELSE '[]'::jsonb END) claim
    WHERE claim->>'claim_id'=$6
      AND jsonb_array_length(CASE WHEN jsonb_typeof(claim->'evidence_refs')='array' THEN claim->'evidence_refs' ELSE '[]'::jsonb END)>0
  )
  AND s.task_id=$4 AND s.message_id=$5 AND s.claim_id=$6 AND s.task_revision=$7 AND s.result_sequence=$8
  AND s.result_sha256=$9 AND s.state='active' AND s.expires_at>clock_timestamp()`
	entry := app.TaskExperienceRecord{Scope: scope, Evidence: evidence}
	var state string
	err := s.pool.QueryRow(ctx, stmt, scope.AccountID, scope.ProjectID, scope.ConversationID,
		evidence.TaskID, evidence.MessageID, evidence.ClaimID, evidence.TaskRevision,
		evidence.ResultSequence, evidence.ResultSHA256).Scan(&entry.ExpiresAt, &entry.Version, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskExperienceRecord{}, false, nil
	}
	if err != nil {
		return app.TaskExperienceRecord{}, false, fmt.Errorf("load task experience shadow reference: %w", err)
	}
	if state != "active" || entry.Version != 1 {
		return app.TaskExperienceRecord{}, false, domain.NewError(domain.CodeInvalidState, "task experience shadow state is invalid")
	}
	entry.ExpiresAt = entry.ExpiresAt.UTC()
	return entry, true, nil
}

func (s *Store) RetireTaskExperienceShadow(ctx context.Context, scope app.TaskExperienceScope, evidence app.TaskExperienceEvidence,
	version int64, superseded bool) (bool, error) {
	state := "revoked"
	if superseded {
		state = "superseded"
	}
	const stmt = `
UPDATE task_experience_shadow s SET state=$10,version=s.version+1
FROM tasks t
WHERE t.id=s.task_id AND t.owner_id=$1 AND t.initiator_id=$1
  AND COALESCE(t.project_id,'')=$2 AND t.conversation_id=$3
  AND s.task_id=$4 AND s.message_id=$5 AND s.claim_id=$6 AND s.task_revision=$7 AND s.result_sequence=$8
  AND s.result_sha256=$9 AND s.version=$11 AND s.state='active'`
	command, err := s.pool.Exec(ctx, stmt, scope.AccountID, scope.ProjectID, scope.ConversationID,
		evidence.TaskID, evidence.MessageID, evidence.ClaimID, evidence.TaskRevision,
		evidence.ResultSequence, evidence.ResultSHA256, state, version)
	if err != nil {
		return false, fmt.Errorf("retire task experience shadow reference: %w", err)
	}
	return command.RowsAffected() == 1, nil
}
