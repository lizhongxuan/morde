package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type mainAgentReplyStageRow struct {
	state             string
	nextChunk         int64
	totalBytes        int64
	chain             []byte
	nextEvidence      int64
	lastEvidenceEvent int64
	finalObserved     bool
}

func lockMainAgentReplyStageFence(ctx context.Context, tx pgx.Tx, stage app.MainAgentReplyStage) error {
	if app.ValidateMainAgentReplyStage(stage) != nil {
		return domain.InvalidArgument("main_agent_reply", "reply staging identity is invalid")
	}
	if err := lockMainAgentCheckpointClaim(ctx, tx, stage.Claim); err != nil {
		return err
	}
	var toolsEnabled bool
	if err := tx.QueryRow(ctx, `SELECT main_agent_tools_enabled FROM conversation_message_routes
WHERE message_id=$1 AND service_instance_id=$2::uuid AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5`,
		stage.Claim.Message.ID, stage.Identity.ServiceInstanceID, stage.Identity.OwnerID, stage.Identity.ActorID,
		stage.Identity.ConversationID).Scan(&toolsEnabled); err != nil || !toolsEnabled {
		return domain.NewError(domain.CodeConflict, "main Agent reply contract changed")
	}
	var through int64
	var digest []byte
	err := tx.QueryRow(ctx, `SELECT through_sequence,digest FROM conversation_main_agent_checkpoint_heads
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
 AND agent_id=$6 AND generation=$7 FOR SHARE`, stage.Identity.ServiceInstanceID, stage.Identity.OwnerID,
		stage.Identity.ActorID, stage.Identity.ConversationID, stage.Identity.SessionID, stage.Identity.AgentID,
		stage.Identity.Generation).Scan(&through, &digest)
	if err != nil || through != stage.Head.Through || !bytes.Equal(digest, stage.Head.Digest) {
		return domain.NewError(domain.CodeConflict, "main Agent reply checkpoint changed")
	}
	return nil
}

func lockMainAgentReplyStageRow(ctx context.Context, tx pgx.Tx, stage app.MainAgentReplyStage) (mainAgentReplyStageRow, error) {
	var row mainAgentReplyStageRow
	err := tx.QueryRow(ctx, `SELECT state,next_chunk,total_bytes,chain_digest,next_evidence,last_evidence_event,final_observed FROM main_agent_reply_stages
WHERE stage_id=$1 AND service_instance_id=$2::uuid AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5
 AND message_id=$6 AND session_id=$7 AND agent_id=$8 AND agent_generation=$9 AND authorization_version=$10
 AND project_id IS NOT DISTINCT FROM NULLIF($11,'') AND checkpoint_through=$12 AND checkpoint_digest=$13
 AND source_bytes=$14 AND source_digest=$15
FOR UPDATE`, stage.ID, stage.Identity.ServiceInstanceID, stage.Identity.OwnerID, stage.Identity.ActorID,
		stage.Identity.ConversationID, stage.Claim.Message.ID, stage.Identity.SessionID, stage.Identity.AgentID,
		stage.Identity.Generation, stage.Claim.Authorization.Version, stage.Claim.Input.ProjectID,
		stage.Head.Through, stage.Head.Digest, stage.Source.Bytes, stage.Source.Digest).
		Scan(&row.state, &row.nextChunk, &row.totalBytes, &row.chain, &row.nextEvidence, &row.lastEvidenceEvent, &row.finalObserved)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, domain.NewError(domain.CodeConflict, "main Agent reply stage is unavailable")
	}
	if err != nil {
		return row, fmt.Errorf("lock main Agent reply stage: %w", err)
	}
	if row.nextChunk < 0 || row.totalBytes < 0 || len(row.chain) != sha256.Size || row.nextEvidence < 0 || row.lastEvidenceEvent < -1 {
		return row, domain.NewError(domain.CodeInvalidState, "main Agent reply stage is invalid")
	}
	return row, nil
}

func (s *Store) BeginMainAgentReplyStage(ctx context.Context, stage app.MainAgentReplyStage) error {
	if ctx == nil || app.ValidateMainAgentReplyStage(stage) != nil {
		return domain.InvalidArgument("main_agent_reply", "reply staging identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO main_agent_reply_stages
(stage_id,service_instance_id,owner_id,actor_id,conversation_id,message_id,session_id,agent_id,agent_generation,
 authorization_version,project_id,checkpoint_through,checkpoint_digest,source_bytes,source_digest,chain_digest)
VALUES($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''),$12,$13,$14,$15,$16)
ON CONFLICT(stage_id) DO NOTHING`, stage.ID, stage.Identity.ServiceInstanceID, stage.Identity.OwnerID,
			stage.Identity.ActorID, stage.Identity.ConversationID, stage.Claim.Message.ID, stage.Identity.SessionID,
			stage.Identity.AgentID, stage.Identity.Generation, stage.Claim.Authorization.Version, stage.Claim.Input.ProjectID,
			stage.Head.Through, stage.Head.Digest, stage.Source.Bytes, stage.Source.Digest, make([]byte, sha256.Size))
		if err != nil {
			return fmt.Errorf("create main Agent reply stage: %w", err)
		}
		_, err = lockMainAgentReplyStageRow(ctx, tx, stage)
		return err
	})
}

func (s *Store) AppendMainAgentReplyStageChunk(ctx context.Context, stage app.MainAgentReplyStage,
	chunk app.MainAgentReplyStageChunk) (bool, error) {
	if ctx == nil || app.ValidateMainAgentReplyStage(stage) != nil {
		return false, domain.InvalidArgument("main_agent_reply", "reply chunk identity is invalid")
	}
	sealer := s.operationResultSealer.Load()
	plain, err := app.OpenMainAgentReplyStageChunk(sealer, stage, chunk)
	if err != nil {
		return false, err
	}
	var replayed bool
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil {
			return err
		}
		if chunk.Index < row.nextChunk {
			var prior app.MainAgentReplyStageChunk
			prior.Index = chunk.Index
			err := tx.QueryRow(ctx, `SELECT content_bytes,content_digest,ciphertext FROM main_agent_reply_stage_chunks
WHERE stage_id=$1 AND chunk_index=$2`, stage.ID, chunk.Index).Scan(&prior.Bytes, &prior.Digest, &prior.Ciphertext)
			if err != nil {
				return domain.NewError(domain.CodeInvalidState, "stored reply chunk is unavailable")
			}
			previous, err := app.OpenMainAgentReplyStageChunk(sealer, stage, prior)
			if err != nil || !bytes.Equal(previous, plain) || !bytes.Equal(prior.Digest, chunk.Digest) {
				return domain.NewError(domain.CodeIdempotencyConflict, "reply chunk was staged differently")
			}
			replayed = true
			return nil
		}
		if row.state != "staging" || chunk.Index != row.nextChunk || row.nextChunk == math.MaxInt64 ||
			row.totalBytes > math.MaxInt64-int64(chunk.Bytes) {
			return domain.NewError(domain.CodeConflict, "reply chunk cannot be appended")
		}
		_, err = tx.Exec(ctx, `INSERT INTO main_agent_reply_stage_chunks
(stage_id,chunk_index,content_bytes,content_digest,ciphertext) VALUES($1,$2,$3,$4,$5)`,
			stage.ID, chunk.Index, chunk.Bytes, chunk.Digest, chunk.Ciphertext)
		if err != nil {
			return fmt.Errorf("stage main Agent reply chunk: %w", err)
		}
		chain, err := app.MainAgentReplyChunkChain(row.chain, chunk.Index, chunk.Bytes, chunk.Digest)
		if err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `UPDATE main_agent_reply_stages SET next_chunk=next_chunk+1,
total_bytes=total_bytes+$2,chain_digest=$3,updated_at=clock_timestamp()
WHERE stage_id=$1 AND state='staging' AND next_chunk=$4 AND total_bytes=$5`, stage.ID,
			chunk.Bytes, chain[:], row.nextChunk, row.totalBytes)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "reply stage changed during append")
		}
		return nil
	})
	return replayed, err
}

func (s *Store) ReadMainAgentReplyStageChunk(ctx context.Context, stage app.MainAgentReplyStage,
	index int64) (app.MainAgentReplyStageChunk, error) {
	var chunk app.MainAgentReplyStageChunk
	if ctx == nil || app.ValidateMainAgentReplyStage(stage) != nil || index < 0 {
		return chunk, domain.InvalidArgument("main_agent_reply", "reply chunk read identity is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil {
			return err
		}
		if index >= row.nextChunk {
			return domain.NewError(domain.CodeNotFound, "reply chunk is unavailable")
		}
		chunk.Index = index
		err = tx.QueryRow(ctx, `SELECT content_bytes,content_digest,ciphertext FROM main_agent_reply_stage_chunks
WHERE stage_id=$1 AND chunk_index=$2`, stage.ID, index).Scan(&chunk.Bytes, &chunk.Digest, &chunk.Ciphertext)
		if err != nil {
			return domain.NewError(domain.CodeNotFound, "reply chunk is unavailable")
		}
		_, err = app.OpenMainAgentReplyStageChunk(s.operationResultSealer.Load(), stage, chunk)
		return err
	})
	return chunk, err
}

func (s *Store) ReadMainAgentReplyStageState(ctx context.Context, stage app.MainAgentReplyStage) (app.MainAgentReplyStageState, error) {
	var result app.MainAgentReplyStageState
	if ctx == nil || app.ValidateMainAgentReplyStage(stage) != nil {
		return result, domain.InvalidArgument("main_agent_reply", "reply stage read identity is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil {
			return err
		}
		result = app.MainAgentReplyStageState{State: row.state, NextChunk: row.nextChunk, TotalBytes: row.totalBytes,
			ChunkChain: append([]byte(nil), row.chain...), NextEvidence: row.nextEvidence, FinalObserved: row.finalObserved}
		return nil
	})
	return result, err
}

func (s *Store) CommitMainAgentReplyVerification(ctx context.Context, stage app.MainAgentReplyStage,
	receipt app.MainAgentReplyVerification, ciphertext []byte) error {
	if ctx == nil || app.ValidateMainAgentReplyStage(stage) != nil {
		return domain.InvalidArgument("main_agent_reply", "reply verification identity is invalid")
	}
	opened, err := app.OpenMainAgentReplyVerification(s.operationResultSealer.Load(), stage, ciphertext)
	if err != nil || !reflect.DeepEqual(opened, receipt) {
		return domain.NewError(domain.CodeInvalidState, "reply verification receipt cannot be confirmed")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil {
			return err
		}
		if !row.finalObserved || row.nextChunk != receipt.ChunkCount || row.totalBytes != receipt.TotalBytes ||
			row.nextEvidence != receipt.EvidenceCount || !bytes.Equal(row.chain, receipt.ChunkChain) {
			return domain.NewError(domain.CodeConflict, "reply stage changed during verification")
		}
		if row.state == "verified" || row.state == "delivering" || row.state == "delivered" {
			var prior []byte
			if err := tx.QueryRow(ctx, `SELECT verified_receipt FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).Scan(&prior); err != nil {
				return err
			}
			value, err := app.OpenMainAgentReplyVerification(s.operationResultSealer.Load(), stage, prior)
			if err != nil || !reflect.DeepEqual(value, receipt) {
				return domain.NewError(domain.CodeIdempotencyConflict, "reply verification changed")
			}
			return nil
		}
		if row.state != "staging" {
			return domain.NewError(domain.CodeConflict, "reply stage cannot be verified")
		}
		result, err := tx.Exec(ctx, `UPDATE main_agent_reply_stages SET state='verified',verified_receipt=$2,
updated_at=clock_timestamp() WHERE stage_id=$1 AND state='staging'`, stage.ID, ciphertext)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "reply stage changed before verification")
		}
		return nil
	})
}

var _ app.MainAgentReplyStageStore = (*Store)(nil)
