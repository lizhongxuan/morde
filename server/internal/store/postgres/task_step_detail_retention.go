package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// This deliberately pins a whole Task when a historical validation result
// cites evidence. Unknown or active state, recent activity, and possible
// future candidate observations likewise prevent expiry.
const expiredTaskStepDetailPredicate = `
t.status IN ('completed','failed','cancelled') AND t.finished_at IS NOT NULL
AND t.current_revision=t.desired_revision AND t.finished_at < clock_timestamp()-interval '90 days'
AND t.updated_at < clock_timestamp()-interval '90 days'
AND st.detail_state='available' AND st.status IN ('succeeded','failed')
AND st.created_at < clock_timestamp()-interval '90 days'
AND d.updated_at < clock_timestamp()-interval '90 days'
AND (d.last_read_at IS NULL OR d.last_read_at < clock_timestamp()-interval '90 days')
AND (d.cleanup_deferred_until IS NULL OR d.cleanup_deferred_until <= clock_timestamp())
AND NOT EXISTS (SELECT 1 FROM audit_logs a WHERE a.target=t.id AND a.at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.created_at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_agent_checkpoints x WHERE x.task_id=t.id AND x.created_at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_steps x WHERE x.task_id=t.id AND (x.status IN ('queued','running','waiting_user','unknown','cancelled') OR x.retryable))
AND NOT EXISTS (SELECT 1 FROM task_agent_instances x WHERE x.task_id=t.id
  AND (x.state='active' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_operations x WHERE x.task_id=t.id
  AND (x.status IN ('prepared','dispatched','unknown','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_mcp_connector_operations x WHERE x.task_id=t.id
  AND (x.status IN ('prepared','dispatched','unknown','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_hub_operations x WHERE x.task_id=t.id
  AND (x.status IN ('prepared','dispatched','unknown') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_call_receipts x WHERE x.task_id=t.id
  AND (x.status IN ('prepared','dispatched','unknown') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_lifecycles x WHERE x.task_id=t.id
  AND (x.status<>'terminated' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_workspace_publish_receipts x WHERE x.task_id=t.id
  AND (x.state='pending' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_model_recovery_schedules x WHERE x.task_id=t.id
  AND (x.state IN ('retry_available','scheduled','attempting') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_step_retry_intents x WHERE x.task_id=t.id
  AND (x.state='pending' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_agent_request_reconciliations x WHERE x.task_id=t.id
  AND (x.state='pending' OR GREATEST(x.recorded_at,COALESCE(x.resolved_at,x.recorded_at)) >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_stop_requests x WHERE x.task_id=t.id
  AND (x.status='pending' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_pending_requests x WHERE x.task_id=t.id
  AND (x.status='pending' OR (x.wait_scope='step' AND x.resolution_ack_at IS NULL AND x.status IN ('approved','rejected','expired'))
    OR GREATEST(x.created_at,COALESCE(x.responded_at,x.created_at),COALESCE(x.resolution_ack_at,x.created_at)) >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_clarification_requests x WHERE x.task_id=t.id
  AND (x.status='pending' OR (x.wait_scope='step' AND x.resolution_ack_at IS NULL AND x.status='answered')
    OR GREATEST(x.created_at,COALESCE(x.responded_at,x.created_at),COALESCE(x.resolution_ack_at,x.created_at)) >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM model_call_ledger x WHERE x.task_id=t.id
  AND (x.state IN ('prepared','dispatched','unknown') OR COALESCE(x.settled_at,x.created_at) >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_terminal_delivery_outbox x WHERE x.task_id=t.id
  AND (x.state IN ('pending','claimed','reply_ready','unknown') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_validation_reviews x WHERE x.task_id=t.id
  AND (x.state IN ('pending','processing') OR x.updated_at >= clock_timestamp()-interval '90 days'
    OR (x.review_report IS NOT NULL AND jsonb_path_exists(x.review_report,'$.findings[*].evidence_refs[*]'))))
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.event_type='task.result' AND x.payload ? 'validation_evidence')
AND NOT EXISTS (SELECT 1 FROM task_candidate_observations x WHERE x.task_id=t.id
  AND (x.evidence_step_id=st.id OR x.observed_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_plan_step_execution_bindings x WHERE x.task_id=t.id
  AND (x.task_step_id=st.id OR x.child_step_id=st.id OR x.parent_step_id=st.id
    OR (x.task_revision=st.task_revision AND x.agent_session_id=st.agent_session_id AND x.call_id=st.tool_call_key)
    OR x.created_at >= clock_timestamp()-interval '90 days'))`

type taskStepDetailRetentionIdentity struct{ taskID, stepID string }

// ExpireTaskStepDetails holds the Task and Step locks from the final eligibility
// check through the local authenticated rewrite and state update. Each row has
// its own transaction; a corrupt or unreadable legacy payload is deferred, not
// deleted, and does not prevent other rows from being processed.
func (s *Store) ExpireTaskStepDetails(ctx context.Context, limit int32,
	rewrite func(app.TaskStepDetailRecord) (app.TaskStepDetailRetentionPayload, error)) (app.TaskStepDetailRetentionResult, error) {
	var result app.TaskStepDetailRetentionResult
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > app.TaskStepDetailCleanupBatch || rewrite == nil {
		return result, domain.InvalidArgument("task_step_detail_retention", "task step detail cleanup is invalid")
	}
	rows, err := s.pool.Query(ctx, `SELECT t.id,st.id FROM tasks t
JOIN task_steps st ON st.task_id=t.id JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id
WHERE `+expiredTaskStepDetailPredicate+` ORDER BY d.updated_at,t.id,st.id LIMIT $1`, limit)
	if err != nil {
		return result, fmt.Errorf("find expired task step details: %w", err)
	}
	var candidates []taskStepDetailRetentionIdentity
	for rows.Next() {
		var candidate taskStepDetailRetentionIdentity
		if err := rows.Scan(&candidate.taskID, &candidate.stepID); err != nil {
			rows.Close()
			return result, fmt.Errorf("scan expired task step detail: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return result, fmt.Errorf("iterate expired task step details: %w", err)
	}
	rows.Close()
	for _, candidate := range candidates {
		var expired, skipped bool
		err := s.WithTx(ctx, func(tx pgx.Tx) error {
			var lockedID string
			err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE SKIP LOCKED`, candidate.taskID).Scan(&lockedID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock task for step detail cleanup: %w", err)
			}
			var record app.TaskStepDetailRecord
			err = tx.QueryRow(ctx, `SELECT t.id,t.owner_id,st.id,d.task_revision,t.event_seq,d.payload_ciphertext,d.payload_sha256,
d.content_evidence_sha256,d.payload_size_bytes,d.truncated,COALESCE(st.tool_name,''),COALESCE(st.tool_call_key,''),COALESCE(t.workspace_id,'')
FROM tasks t JOIN task_steps st ON st.task_id=t.id JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id
WHERE t.id=$1 AND st.id=$2 AND `+expiredTaskStepDetailPredicate+` FOR UPDATE OF st,d`, candidate.taskID, candidate.stepID).
				Scan(&record.TaskID, &record.OwnerID, &record.StepID, &record.TaskRevision, &record.EventSequence,
					&record.Ciphertext, &record.SHA256, &record.ContentEvidenceSHA256, &record.SizeBytes, &record.Truncated,
					&record.ToolName, &record.ToolCallKey, &record.TaskWorkspaceID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock expired task step detail: %w", err)
			}
			payload, rewriteErr := rewrite(record)
			if rewriteErr != nil || len(payload.Ciphertext) < 29 || len(payload.Ciphertext) > app.MaxTaskStepDetailCiphertextBytes ||
				len(payload.SHA256) != sha256.Size || payload.SizeBytes < 1 || payload.SizeBytes > app.MaxTaskStepDetailPayloadBytes {
				if _, err := tx.Exec(ctx, `UPDATE task_step_details SET cleanup_deferred_until=clock_timestamp()+interval '1 hour'
WHERE task_id=$1 AND step_id=$2`, record.TaskID, record.StepID); err != nil {
					return fmt.Errorf("defer unreadable task step detail: %w", err)
				}
				skipped = true
				return nil
			}
			updated, err := tx.Exec(ctx, `UPDATE task_step_details SET payload_ciphertext=$3,payload_sha256=$4,payload_size_bytes=$5,
updated_at=clock_timestamp(),cleanup_deferred_until=NULL WHERE task_id=$1 AND step_id=$2 AND payload_sha256=$6`,
				record.TaskID, record.StepID, payload.Ciphertext, payload.SHA256, payload.SizeBytes, record.SHA256)
			if err != nil {
				return fmt.Errorf("replace expired task step detail: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "task step detail changed during cleanup")
			}
			updated, err = tx.Exec(ctx, `UPDATE task_steps SET detail_state='expired' WHERE task_id=$1 AND id=$2 AND detail_state='available'`,
				record.TaskID, record.StepID)
			if err != nil {
				return fmt.Errorf("expire task step detail state: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "task step detail state changed during cleanup")
			}
			expired = true
			return nil
		})
		if err != nil {
			return result, err
		}
		if expired {
			result.Expired++
		}
		if skipped {
			result.Skipped++
		}
	}
	return result, nil
}
