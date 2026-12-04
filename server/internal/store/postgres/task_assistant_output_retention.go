package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const taskAssistantOutputCleanupLimit = 128

// A checkpoint can contain opaque recovery references, so output records are
// pinned while any checkpoint remains. Review and execution references that
// can be identified relationally are checked below under the Task lock.
const expiredTaskAssistantOutputPredicate = `
t.status IN ('completed','failed','cancelled') AND t.finished_at IS NOT NULL
AND t.current_revision=t.desired_revision
AND t.finished_at < clock_timestamp()-interval '90 days'
AND t.updated_at < clock_timestamp()-interval '90 days'
AND r.state='sealed_v2' AND NOT r.cleanup_deferred
AND r.created_at < clock_timestamp()-interval '90 days'
AND r.updated_at < clock_timestamp()-interval '90 days'
AND NOT EXISTS (SELECT 1 FROM audit_logs x WHERE x.target=t.id AND x.at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.created_at >= clock_timestamp()-interval '90 days')
AND NOT EXISTS (SELECT 1 FROM task_agent_checkpoints x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_batch_items x WHERE x.task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_validation_reviews x WHERE x.task_id=t.id
  AND (x.state IN ('pending','processing') OR (x.review_report IS NOT NULL AND jsonb_path_exists(x.review_report,'$.findings[*].evidence_refs[*]'))))
AND NOT EXISTS (SELECT 1 FROM task_events x WHERE x.task_id=t.id AND x.event_type='task.result' AND x.payload ? 'validation_evidence')
AND NOT EXISTS (SELECT 1 FROM conversation_result_sources x JOIN conversation_result_batches b ON b.message_id=x.batch_message_id
  WHERE x.task_id=t.id AND (x.state='pending' OR b.state IN ('pending','processing')))
AND NOT EXISTS (SELECT 1 FROM task_dependencies x WHERE x.task_id=t.id OR x.dependency_task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_followup_links x WHERE x.previous_task_id=t.id OR x.followup_task_id=t.id)
AND NOT EXISTS (SELECT 1 FROM task_model_recovery_schedules x WHERE x.task_id=t.id
  AND x.state IN ('retry_available','scheduled','attempting'))
AND NOT EXISTS (SELECT 1 FROM task_step_retry_intents x WHERE x.task_id=t.id AND x.state='pending')
AND NOT EXISTS (SELECT 1 FROM task_agent_request_reconciliations x WHERE x.task_id=t.id AND x.state='pending')
AND NOT EXISTS (SELECT 1 FROM task_pending_requests x WHERE x.task_id=t.id
  AND (x.status='pending' OR (x.wait_scope='step' AND x.resolution_ack_at IS NULL AND x.status IN ('approved','rejected','expired'))))
AND NOT EXISTS (SELECT 1 FROM task_clarification_requests x WHERE x.task_id=t.id
  AND (x.status='pending' OR (x.wait_scope='step' AND x.resolution_ack_at IS NULL AND x.status='answered')))
AND NOT EXISTS (SELECT 1 FROM task_harness_waits x WHERE x.task_id=t.id AND x.state='waiting')
AND NOT EXISTS (SELECT 1 FROM task_agent_instances x WHERE x.task_id=t.id
  AND (x.state='active' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_steps x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.retryable OR x.detail_state='available'))
AND NOT EXISTS (SELECT 1 FROM task_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_mcp_connector_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_hub_operations x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_call_receipts x WHERE x.task_id=t.id
  AND (x.status NOT IN ('succeeded','failed','cancelled') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_sandbox_lifecycles x WHERE x.task_id=t.id
  AND (x.status<>'terminated' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_workspace_publish_receipts x WHERE x.task_id=t.id
  AND (x.state='pending' OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM model_call_ledger x WHERE x.task_id=t.id
  AND (x.state IN ('prepared','dispatched','unknown') OR COALESCE(x.settled_at,x.created_at) >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_terminal_delivery_outbox x WHERE x.task_id=t.id
  AND (x.state IN ('pending','claimed','reply_ready','unknown') OR x.updated_at >= clock_timestamp()-interval '90 days'))
AND NOT EXISTS (SELECT 1 FROM task_outcome_publication_slots x WHERE x.task_id=t.id
  AND x.updated_at >= clock_timestamp()-interval '90 days')`

type taskAssistantOutputCleanupCandidate struct {
	taskID, kind, objectID string
	revision               int64
}

// ExpireTaskAssistantOutputs removes exact Task output bodies only after 90
// quiet days and only when execution, recovery, review, or opaque checkpoint
// references no longer require them. The redacted projection, identity, and
// source digest remain available; expired outputs cannot be reopened.
func (s *Store) ExpireTaskAssistantOutputs(ctx context.Context, limit int32) (int32, error) {
	if s == nil || s.pool == nil || ctx == nil || limit < 1 || limit > taskAssistantOutputCleanupLimit {
		return 0, domain.InvalidArgument("task_assistant_output_retention", "Task assistant output cleanup limit is invalid")
	}
	sealer := s.operationResultSealer.Load()
	if sealer == nil {
		return 0, domain.NewError(domain.CodeInvalidState, "Task assistant output protection is unavailable")
	}
	if err := s.EnsureOperationResultSealerIdentity(ctx); err != nil {
		return 0, err
	}
	rows, err := s.pool.Query(ctx, `SELECT r.task_id,r.output_kind,r.object_id,r.task_revision
FROM task_assistant_output_records r JOIN tasks t ON t.id=r.task_id
WHERE `+expiredTaskAssistantOutputPredicate+`
ORDER BY r.updated_at,r.task_id,r.output_kind,r.object_id,r.task_revision LIMIT $1`, limit)
	if err != nil {
		return 0, fmt.Errorf("find expired Task assistant outputs: %w", err)
	}
	var candidates []taskAssistantOutputCleanupCandidate
	for rows.Next() {
		var candidate taskAssistantOutputCleanupCandidate
		if err := rows.Scan(&candidate.taskID, &candidate.kind, &candidate.objectID, &candidate.revision); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read expired Task assistant output identity: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate expired Task assistant outputs: %w", err)
	}
	rows.Close()

	var expired, deferred int32
	for _, candidate := range candidates {
		var didExpire, didDefer bool
		err := s.WithTx(ctx, func(tx pgx.Tx) error {
			var taskID string
			err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE SKIP LOCKED`, candidate.taskID).Scan(&taskID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock Task for assistant output cleanup: %w", err)
			}
			var identity app.TaskAssistantOutputIdentity
			var ciphertext, digest, projectionDigest []byte
			err = tx.QueryRow(ctx, `SELECT r.owner_id,r.task_id,r.conversation_id,r.output_kind,r.object_id,r.turn_id,
r.task_revision,r.output_ciphertext,r.output_sha256,r.projection_sha256
FROM task_assistant_output_records r JOIN tasks t ON t.id=r.task_id
WHERE r.task_id=$1 AND r.output_kind=$2 AND r.object_id=$3 AND r.task_revision=$4 AND `+expiredTaskAssistantOutputPredicate+`
FOR UPDATE OF r`, candidate.taskID, candidate.kind, candidate.objectID, candidate.revision).
				Scan(&identity.OwnerID, &identity.TaskID, &identity.ConversationID, &identity.Kind, &identity.MessageID,
					&identity.TurnID, &identity.TaskRevision, &ciphertext, &digest, &projectionDigest)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock expired Task assistant output: %w", err)
			}
			if identity.Kind == taskAssistantOutputKindResult {
				identity.MessageID = ""
			}
			if err := app.VerifyTaskAssistantOutputCiphertext(sealer, identity, ciphertext, digest, projectionDigest); err != nil {
				marked, markErr := tx.Exec(ctx, `UPDATE task_assistant_output_records SET cleanup_deferred=true,updated_at=clock_timestamp()
WHERE task_id=$1 AND output_kind=$2 AND object_id=$3 AND task_revision=$4 AND state='sealed_v2' AND NOT cleanup_deferred`,
					candidate.taskID, candidate.kind, candidate.objectID, candidate.revision)
				if markErr != nil {
					return fmt.Errorf("defer unreadable Task assistant output cleanup: %w", markErr)
				}
				if marked.RowsAffected() != 1 {
					return domain.NewError(domain.CodeConflict, "Task assistant output changed before cleanup deferral")
				}
				didDefer = true
				return nil
			}
			expiryProof, err := app.SealTaskAssistantOutputExpiryProof(sealer, identity, digest, projectionDigest)
			if err != nil {
				return fmt.Errorf("seal expired Task assistant output proof: %w", err)
			}
			updated, err := tx.Exec(ctx, `UPDATE task_assistant_output_records
SET state='expired_v1',output_ciphertext=$5,cleanup_deferred=false
WHERE task_id=$1 AND output_kind=$2 AND object_id=$3 AND task_revision=$4 AND state='sealed_v2'
  AND output_sha256=$6 AND projection_sha256=$7`,
				candidate.taskID, candidate.kind, candidate.objectID, candidate.revision, expiryProof, digest, projectionDigest)
			if err != nil {
				return fmt.Errorf("expire Task assistant output: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "Task assistant output changed during cleanup")
			}
			didExpire = true
			return nil
		})
		if err != nil {
			return expired, err
		}
		if didExpire {
			expired++
		}
		if didDefer {
			deferred++
		}
	}
	if deferred > 0 {
		err := domain.NewError(domain.CodeInvalidState, "unreadable Task assistant outputs were deferred during cleanup")
		err.Details["reason"] = "task_assistant_output_cleanup_deferred"
		err.Details["records"] = deferred
		return expired, err
	}
	return expired, nil
}
