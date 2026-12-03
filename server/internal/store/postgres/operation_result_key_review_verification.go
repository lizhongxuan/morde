package postgres

import (
	"bytes"
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
)

// verifyHistoricalReviewModelResponseKeys authenticates every retained review
// response using its original claim and model identity. The caller must hold
// the first-key source locks, including tasks, task_events, review claims,
// model ledgers, and review response rows, until the verification is committed.
func (s *Store) verifyHistoricalReviewModelResponseKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `SELECT
r.owner_id,r.source,r.call_id,r.task_id,r.task_revision,r.result_event_sequence,r.result_sha256,
r.claim_generation,r.lease_owner,r.session_id,r.through_sequence,r.model_id,r.provider_model,
COALESCE(r.provider_endpoint,''),r.provider_reported_model,r.connection_version,r.project_id,r.personal_model,
r.request_digest,r.response_ciphertext,r.response_digest,r.response_text_sha256,
t.id IS NOT NULL,COALESCE(t.owner_id,''),COALESCE(t.initiator_id,''),COALESCE(t.conversation_id,''),COALESCE(t.project_id,''),
v.task_id IS NOT NULL,COALESCE(v.owner_id,''),COALESCE(v.result_event_sequence,-1),v.result_sha256,
e.task_id IS NOT NULL,COALESCE(e.event_type,''),e.result_content_sha256,
l.owner_id IS NOT NULL,COALESCE(l.state,''),COALESCE(l.task_id,''),COALESCE(l.model_id,''),
COALESCE(l.provider_model,''),l.request_digest,COALESCE(l.personal_model,false),
COALESCE(l.review_task_revision,-1),COALESCE(l.review_result_event_sequence,-1),l.review_result_sha256,
COALESCE(l.review_claim_generation,-1),COALESCE(l.reserved_tokens,-1),COALESCE(l.input_tokens,-1),COALESCE(l.output_tokens,-1)
FROM task_validation_review_model_responses r
LEFT JOIN tasks t ON t.id=r.task_id
LEFT JOIN task_validation_reviews v ON v.task_id=r.task_id AND v.task_revision=r.task_revision
LEFT JOIN task_events e ON e.task_id=r.task_id AND e.sequence=r.result_event_sequence AND e.task_revision=r.task_revision
LEFT JOIN model_call_ledger l ON l.owner_id=r.owner_id AND l.source=r.source AND l.call_id=r.call_id
ORDER BY r.owner_id,r.source,r.call_id`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical review model response encryption: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var reservation app.ModelCallReservation
		var fence app.TaskValidationReviewModelFence
		var record app.TaskValidationReviewModelResponseRecord
		var source string
		var reported pgtype.Text
		var taskExists, reviewExists, eventExists, ledgerExists bool
		var taskOwner, taskInitiator, conversationID, taskProject, reviewOwner string
		var reviewSequence int64
		var reviewDigest, eventDigest []byte
		var eventType, ledgerState, ledgerTask, ledgerModel, ledgerProvider string
		var ledgerDigest, ledgerReviewDigest []byte
		var ledgerPersonal bool
		var ledgerRevision, ledgerSequence, ledgerGeneration, reserved, input, output int64
		claim := &fence.Claim
		if err := rows.Scan(&reservation.OwnerID, &source, &reservation.CallID, &claim.TaskID, &claim.TaskRevision,
			&claim.ResultEventSequence, &claim.ResultSHA256, &claim.ClaimGeneration, &claim.LeaseOwner,
			&fence.SessionID, &fence.ThroughSequence, &reservation.ModelID, &reservation.ProviderModel,
			&reservation.ProviderEndpoint, &reported, &reservation.ConnectionVersion, &reservation.ProjectID, &reservation.PersonalModel,
			&reservation.RequestDigest, &record.Ciphertext, &record.Digest, &record.TextDigest,
			&taskExists, &taskOwner, &taskInitiator, &conversationID, &taskProject,
			&reviewExists, &reviewOwner, &reviewSequence, &reviewDigest,
			&eventExists, &eventType, &eventDigest,
			&ledgerExists, &ledgerState, &ledgerTask, &ledgerModel, &ledgerProvider, &ledgerDigest, &ledgerPersonal,
			&ledgerRevision, &ledgerSequence, &ledgerReviewDigest, &ledgerGeneration, &reserved, &input, &output); err != nil {
			return 0, fmt.Errorf("read historical review model response identity: %w", err)
		}
		if source != string(app.ModelCallReview) || !taskExists || !reviewExists || !eventExists || !ledgerExists ||
			reservation.OwnerID != taskInitiator || taskOwner != reviewOwner || reservation.ProjectID != taskProject ||
			reviewSequence != claim.ResultEventSequence || !bytes.Equal(reviewDigest, claim.ResultSHA256) ||
			eventType != "task.result" || !bytes.Equal(eventDigest, claim.ResultSHA256) || ledgerState != "settled" ||
			ledgerTask != claim.TaskID || ledgerModel != reservation.ModelID || ledgerProvider != reservation.ProviderModel ||
			!bytes.Equal(ledgerDigest, reservation.RequestDigest) || ledgerPersonal != reservation.PersonalModel ||
			ledgerRevision != claim.TaskRevision || ledgerSequence != claim.ResultEventSequence ||
			!bytes.Equal(ledgerReviewDigest, claim.ResultSHA256) || ledgerGeneration != claim.ClaimGeneration ||
			reserved < 1 || input < 0 || output < 0 {
			return 0, operationResultKeyUnverified()
		}
		claim.OwnerID, claim.InitiatorID, claim.ConversationID = taskOwner, taskInitiator, conversationID
		fence.InitiatorID = taskInitiator
		reservation.Source, reservation.Review = app.ModelCallReview, &fence
		response, err := app.OpenTaskValidationReviewModelResponse(s.operationResultSealer.Load(), record, reservation)
		if err != nil || !response.Usage.Known || response.Usage.InputTokens != input || response.Usage.OutputTokens != output ||
			(reported.Valid && reported.String != response.ProviderReportedModel) {
			return 0, operationResultKeyUnverified()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical review model response encryption: %w", err)
	}
	return count, nil
}
