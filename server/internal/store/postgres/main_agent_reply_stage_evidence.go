package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func (s *Store) verifyMainAgentReplyEvidenceInTx(ctx context.Context, tx pgx.Tx, stage app.MainAgentReplyStage,
	value app.ConversationRouteContext, evidence app.MainConversationModelSegmentEvidence) (app.MainAgentVerifiedReplySegment, error) {
	record, err := s.readMainConversationModelSegmentInTx(ctx, tx, stage.Claim, value, stage.Identity, evidence.CallID)
	if err != nil {
		return app.MainAgentVerifiedReplySegment{}, err
	}
	if record.ThroughSequence != evidence.ThroughSequence || !bytes.Equal(record.Digest, evidence.ResponseDigest) {
		return app.MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeConflict, "main Agent source model receipt changed")
	}
	stored := app.StoredConversationMainAgentCheckpoint{Identity: stage.Identity}
	err = tx.QueryRow(ctx, `SELECT from_sequence,through_sequence,digest,ciphertext
FROM conversation_main_agent_checkpoint_pages WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3
 AND conversation_id=$4 AND session_id=$5 AND digest=$6 AND $7 BETWEEN from_sequence AND through_sequence FOR SHARE`,
		stage.Identity.ServiceInstanceID, stage.Identity.OwnerID, stage.Identity.ActorID, stage.Identity.ConversationID,
		stage.Identity.SessionID, evidence.CheckpointDigest, evidence.EventSequence).
		Scan(&stored.From, &stored.Through, &stored.Digest, &stored.Ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeConflict, "main Agent source checkpoint is unavailable")
	}
	if err != nil {
		return app.MainAgentVerifiedReplySegment{}, fmt.Errorf("read main Agent source checkpoint: %w", err)
	}
	request := app.ConversationMainAgentCheckpointPageRequest{Claim: stage.Claim, Identity: stage.Identity,
		From: stored.From, Through: stage.Head.Through, ThroughDigest: stage.Head.Digest}
	page, err := app.OpenConversationMainAgentCheckpointPage(s.operationResultSealer.Load(), request, stored)
	if err != nil {
		return app.MainAgentVerifiedReplySegment{}, err
	}
	segment, err := app.VerifyMainAgentReplySegment(s.operationResultSealer.Load(), stage.Identity, stage.Claim.Message.ID,
		record.MainConversationModelRecord, page, evidence.EventSequence)
	if err != nil || segment.Evidence.CallID != evidence.CallID ||
		!bytes.Equal(segment.Evidence.ResponseDigest, evidence.ResponseDigest) ||
		!bytes.Equal(segment.Evidence.CheckpointDigest, evidence.CheckpointDigest) {
		return app.MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeConflict, "main Agent source observation cannot be verified")
	}
	return segment, nil
}

// AppendMainAgentReplyStageEvidence binds one model receipt to the exact
// authenticated DSH event. Each transaction touches one bounded checkpoint
// page and one model response; no aggregate reply is placed in a DB request.
func (s *Store) AppendMainAgentReplyStageEvidence(ctx context.Context, stage app.MainAgentReplyStage,
	value app.ConversationRouteContext, index int64, evidence app.MainConversationModelSegmentEvidence) (bool, error) {
	if ctx == nil || !app.ValidMainAgentReplyStageContext(stage, value) || index < 0 ||
		!app.ValidDSHModelToolCallID(evidence.CallID) ||
		evidence.ThroughSequence < 0 || evidence.EventSequence <= evidence.ThroughSequence ||
		evidence.EventSequence > stage.Head.Through || len(evidence.ResponseDigest) != sha256.Size ||
		len(evidence.CheckpointDigest) != sha256.Size {
		return false, domain.InvalidArgument("main_agent_reply", "reply source evidence is invalid")
	}
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil {
			return err
		}
		segment, err := s.verifyMainAgentReplyEvidenceInTx(ctx, tx, stage, value, evidence)
		if err != nil {
			return err
		}
		if index < row.nextEvidence {
			var prior app.MainConversationModelSegmentEvidence
			var kind string
			err := tx.QueryRow(ctx, `SELECT call_id,model_through,event_sequence,response_digest,checkpoint_digest,kind
FROM main_agent_reply_stage_evidence WHERE stage_id=$1 AND evidence_index=$2`, stage.ID, index).
				Scan(&prior.CallID, &prior.ThroughSequence, &prior.EventSequence, &prior.ResponseDigest, &prior.CheckpointDigest, &kind)
			if err != nil || prior.CallID != evidence.CallID || prior.ThroughSequence != evidence.ThroughSequence ||
				prior.EventSequence != evidence.EventSequence || !bytes.Equal(prior.ResponseDigest, evidence.ResponseDigest) ||
				!bytes.Equal(prior.CheckpointDigest, evidence.CheckpointDigest) || kind != segment.Kind {
				return domain.NewError(domain.CodeIdempotencyConflict, "main Agent source evidence was staged differently")
			}
			replayed = true
			return nil
		}
		if row.state != "staging" || row.finalObserved || index != row.nextEvidence || row.nextEvidence == math.MaxInt64 ||
			evidence.ThroughSequence < row.lastEvidenceEvent || evidence.EventSequence <= row.lastEvidenceEvent {
			return domain.NewError(domain.CodeConflict, "main Agent source evidence is out of order")
		}
		_, err = tx.Exec(ctx, `INSERT INTO main_agent_reply_stage_evidence
(stage_id,evidence_index,call_id,model_through,event_sequence,response_digest,checkpoint_digest,kind)
VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, stage.ID, index, evidence.CallID, evidence.ThroughSequence,
			evidence.EventSequence, evidence.ResponseDigest, evidence.CheckpointDigest, segment.Kind)
		if err != nil {
			return fmt.Errorf("stage main Agent source evidence: %w", err)
		}
		result, err := tx.Exec(ctx, `UPDATE main_agent_reply_stages SET next_evidence=next_evidence+1,
last_evidence_event=$2,final_observed=$3,updated_at=clock_timestamp()
WHERE stage_id=$1 AND state='staging' AND next_evidence=$4 AND last_evidence_event=$5 AND NOT final_observed`,
			stage.ID, evidence.EventSequence, segment.Kind == "final", row.nextEvidence, row.lastEvidenceEvent)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "main Agent source evidence changed")
		}
		return nil
	})
	return replayed, err
}

func (s *Store) ReadMainAgentReplyStageEvidence(ctx context.Context, stage app.MainAgentReplyStage,
	value app.ConversationRouteContext, index int64) (app.MainAgentVerifiedReplySegment, error) {
	var result app.MainAgentVerifiedReplySegment
	if ctx == nil || !app.ValidMainAgentReplyStageContext(stage, value) || index < 0 {
		return result, domain.InvalidArgument("main_agent_reply", "reply source read identity is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil {
			return err
		}
		if index >= row.nextEvidence {
			return domain.NewError(domain.CodeNotFound, "main Agent source evidence is unavailable")
		}
		var evidence app.MainConversationModelSegmentEvidence
		var kind string
		err = tx.QueryRow(ctx, `SELECT call_id,model_through,event_sequence,response_digest,checkpoint_digest,kind
FROM main_agent_reply_stage_evidence WHERE stage_id=$1 AND evidence_index=$2`, stage.ID, index).
			Scan(&evidence.CallID, &evidence.ThroughSequence, &evidence.EventSequence, &evidence.ResponseDigest, &evidence.CheckpointDigest, &kind)
		if err != nil {
			return domain.NewError(domain.CodeInvalidState, "main Agent source evidence is unavailable")
		}
		result, err = s.verifyMainAgentReplyEvidenceInTx(ctx, tx, stage, value, evidence)
		if err != nil || result.Kind != kind {
			return domain.NewError(domain.CodeConflict, "main Agent source evidence changed")
		}
		return nil
	})
	return result, err
}
