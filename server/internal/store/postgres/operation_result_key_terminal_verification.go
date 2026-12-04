package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// verifyHistoricalTerminalDeliveryKeys authenticates every retained outbox
// response without reading it into the conversation or changing its state.
// The caller must hold the first-key source locks, including outbox, task,
// event, and model ledger tables, until verification commits.
func (s *Store) verifyHistoricalTerminalDeliveryKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `SELECT `+taskTerminalDeliverySelectColumns+`,
t.id IS NOT NULL,COALESCE(t.owner_id,''),COALESCE(t.initiator_id,''),COALESCE(t.conversation_id,''),
e.task_id IS NOT NULL,COALESCE(e.event_type,''),e.task_revision,sha256(convert_to(e.payload::text,'UTF8')),e.result_content_sha256,
l.owner_id IS NOT NULL,COALESCE(l.state,''),COALESCE(l.task_id,''),COALESCE(l.terminal_delivery_id,-1),
COALESCE(l.terminal_delivery_claim_generation,-1),COALESCE(l.terminal_delivery_dispatch_started,false),
COALESCE(l.model_id,''),l.request_digest,COALESCE(l.reserved_tokens,-1),COALESCE(l.input_tokens,-1),COALESCE(l.output_tokens,-1)
FROM task_terminal_delivery_outbox delivery
LEFT JOIN tasks t ON t.id=delivery.task_id
LEFT JOIN task_events e ON e.task_id=delivery.task_id AND e.sequence=delivery.source_event_sequence
LEFT JOIN model_call_ledger l ON l.owner_id=delivery.initiator_id AND l.source='terminal_delivery' AND l.call_id=delivery.model_call_id
WHERE delivery.response_ciphertext IS NOT NULL
ORDER BY delivery.id`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical terminal delivery response encryption: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var claim TaskTerminalDeliveryClaim
		var validationGeneration, eventRevision pgtype.Int8
		var leaseExpiry pgtype.Timestamptz
		var taskExists, eventExists, ledgerExists, dispatched bool
		var taskOwner, taskInitiator, taskConversation, eventType, ledgerState, ledgerTask, modelID string
		var eventDigest, eventResultDigest, requestDigest []byte
		var ledgerDelivery, ledgerGeneration, reserved, input, output int64
		if err := rows.Scan(&claim.ID, &claim.TaskID, &claim.OwnerID, &claim.ConversationID, &claim.InitiatorID,
			&claim.TaskRevision, &claim.AuthorizationVersion, &claim.SourceKind, &claim.SourceEventSequence, &claim.SourceEventType,
			&claim.SourceSHA256, &claim.ResultSHA256, &validationGeneration, &claim.VerdictSHA256, &claim.State,
			&claim.ClaimGeneration, &claim.LeaseOwner, &leaseExpiry, &claim.ModelCallID, &claim.ResponseKind,
			&claim.ResponseCiphertext, &claim.ResponseSHA256, &claim.PublishedMessageID,
			&taskExists, &taskOwner, &taskInitiator, &taskConversation,
			&eventExists, &eventType, &eventRevision, &eventDigest, &eventResultDigest,
			&ledgerExists, &ledgerState, &ledgerTask, &ledgerDelivery, &ledgerGeneration, &dispatched,
			&modelID, &requestDigest, &reserved, &input, &output); err != nil {
			return 0, fmt.Errorf("read historical terminal delivery response identity: %w", err)
		}
		if validationGeneration.Valid {
			claim.ValidationClaimGeneration = &validationGeneration.Int64
		}
		if leaseExpiry.Valid {
			claim.LeaseExpiresAt = leaseExpiry.Time
		}
		if !taskExists || !eventExists || taskOwner != claim.OwnerID || taskInitiator != claim.InitiatorID ||
			taskConversation != claim.ConversationID || eventType != claim.SourceEventType ||
			(eventRevision.Valid && eventRevision.Int64 != claim.TaskRevision) || !bytes.Equal(eventDigest, claim.SourceSHA256) ||
			(claim.SourceKind == app.TaskTerminalDeliverySourceValidation && !bytes.Equal(eventResultDigest, claim.ResultSHA256)) {
			return 0, operationResultKeyUnverified()
		}
		var modelRecord *app.TaskTerminalDeliveryModelResponseRecord
		var usage app.ModelUsage
		if claim.ResponseKind == app.TaskTerminalDeliveryResponseModel || claim.ResponseKind == app.TaskTerminalDeliveryResponseLegacy {
			if !ledgerExists || ledgerState != "settled" || ledgerTask != claim.TaskID || ledgerDelivery != claim.ID ||
				ledgerGeneration < 1 || ledgerGeneration > claim.ClaimGeneration || !dispatched || !domain.ValidModelConnectionID(modelID) ||
				len(requestDigest) != sha256.Size || reserved < 1 || input < 0 || output < 0 || input > 1<<53-1 || output > 1<<53-1 {
				return 0, operationResultKeyUnverified()
			}
			modelRecord = &app.TaskTerminalDeliveryModelResponseRecord{ModelID: modelID, RequestDigest: requestDigest,
				Ciphertext: claim.ResponseCiphertext, CiphertextSHA256: claim.ResponseSHA256}
			usage = app.ModelUsage{Known: true, InputTokens: input, OutputTokens: output}
		}
		if err := app.VerifyHistoricalTaskTerminalDeliveryKey(s.operationResultSealer.Load(), appTaskTerminalDeliveryClaim(claim), modelRecord, usage); err != nil {
			return 0, operationResultKeyUnverified()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical terminal delivery response encryption: %w", err)
	}
	return count, nil
}
