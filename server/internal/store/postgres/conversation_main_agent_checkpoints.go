package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const maxConversationMainAgentCheckpointCiphertextBytes = 1_500_000

func (s *Store) SaveConversationMainAgentCheckpoint(ctx context.Context, claim app.ConversationRouteClaim,
	checkpoint app.StoredConversationMainAgentCheckpoint) (bool, error) {
	identity := checkpoint.Identity
	if ctx == nil || app.ValidateConversationMainAgentIdentity(claim, identity) != nil || checkpoint.From < 0 ||
		checkpoint.Through < checkpoint.From || checkpoint.Through > 1<<53-1 || len(checkpoint.Digest) != 32 ||
		len(checkpoint.Ciphertext) == 0 || len(checkpoint.Ciphertext) > maxConversationMainAgentCheckpointCiphertextBytes {
		return false, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint is invalid")
	}

	replayed := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_main_agent_checkpoint_heads
(service_instance_id,owner_id,actor_id,conversation_id,session_id,agent_id,generation)
VALUES ($1::uuid,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`, identity.ServiceInstanceID,
			identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID, identity.AgentID, identity.Generation)
		if err != nil {
			return fmt.Errorf("create main Agent checkpoint head: %w", err)
		}

		var agentID, sessionID string
		var generation, headThrough int64
		var headDigest []byte
		err = tx.QueryRow(ctx, `SELECT agent_id,generation,session_id,through_sequence,digest
FROM conversation_main_agent_checkpoint_heads
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
FOR UPDATE`, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID).
			Scan(&agentID, &generation, &sessionID, &headThrough, &headDigest)
		if err != nil {
			return fmt.Errorf("lock main Agent checkpoint head: %w", err)
		}
		if agentID != identity.AgentID || generation != identity.Generation || sessionID != identity.SessionID {
			return domain.NewError(domain.CodeConflict, "main Agent checkpoint identity changed")
		}

		var existingThrough int64
		var existingDigest []byte
		err = tx.QueryRow(ctx, `SELECT through_sequence,digest
FROM conversation_main_agent_checkpoint_pages
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
  AND from_sequence=$6`, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID,
			identity.SessionID, checkpoint.From).Scan(&existingThrough, &existingDigest)
		if err == nil {
			if existingThrough == checkpoint.Through && bytes.Equal(existingDigest, checkpoint.Digest) {
				if err := recordMainAgentCheckpointToolResults(ctx, tx, checkpoint); err != nil {
					return err
				}
				replayed = true
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "main Agent checkpoint sequence was saved differently")
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("find main Agent checkpoint page: %w", err)
		}
		if checkpoint.From != headThrough+1 {
			return domain.NewError(domain.CodeConflict, "main Agent checkpoint sequence is not contiguous")
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_main_agent_checkpoint_pages
(service_instance_id,owner_id,actor_id,conversation_id,session_id,from_sequence,through_sequence,digest,ciphertext)
VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9)`, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID,
			identity.ConversationID, identity.SessionID, checkpoint.From, checkpoint.Through, checkpoint.Digest, checkpoint.Ciphertext)
		if err != nil {
			return fmt.Errorf("insert main Agent checkpoint page: %w", err)
		}
		updated, err := tx.Exec(ctx, `UPDATE conversation_main_agent_checkpoint_heads
SET through_sequence=$6,digest=$7,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
  AND through_sequence=$8`, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID,
			identity.SessionID, checkpoint.Through, checkpoint.Digest, headThrough)
		if err != nil {
			return fmt.Errorf("advance main Agent checkpoint head: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "main Agent checkpoint head changed")
		}
		return recordMainAgentCheckpointToolResults(ctx, tx, checkpoint)
	})
	return replayed, err
}

// The page and these observations commit together. An observation is not an
// authorization to dispatch: consumers must compare its rendered digest with
// a settled call. A call may settle either before or after its checkpoint.
func recordMainAgentCheckpointToolResults(ctx context.Context, tx pgx.Tx, checkpoint app.StoredConversationMainAgentCheckpoint) error {
	identity := checkpoint.Identity
	for _, observation := range checkpoint.ToolResults {
		if !app.ValidDSHModelToolCallID(observation.CallID) || observation.EventSequence < checkpoint.From ||
			observation.EventSequence > checkpoint.Through || len(observation.ResultDigest) != 32 {
			return domain.InvalidArgument("main_agent_checkpoint", "tool result observation is invalid")
		}
		var messageID, state string
		var through int64
		var settledDigest []byte
		err := tx.QueryRow(ctx, `SELECT message_id,state,checkpoint_through_sequence,rendered_result_digest
FROM conversation_main_agent_tool_calls
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5 AND call_id=$6
FOR UPDATE`, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID,
			observation.CallID).Scan(&messageID, &state, &through, &settledDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			// Guard denials and legacy events need not have a dispatch receipt.
			continue
		}
		if err != nil {
			return fmt.Errorf("lock main Agent checkpoint tool call: %w", err)
		}
		if state == "prepared" || observation.EventSequence <= through {
			continue
		}
		if state == "settled" && !bytes.Equal(settledDigest, observation.ResultDigest) {
			return domain.NewError(domain.CodeConflict, "checkpoint tool result does not match its settlement")
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_main_agent_tool_checkpoint_results
(message_id,session_id,call_id,result_event_sequence,checkpoint_digest,rendered_result_digest)
VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, messageID, identity.SessionID, observation.CallID,
			observation.EventSequence, checkpoint.Digest, observation.ResultDigest)
		if err != nil {
			return fmt.Errorf("record main Agent checkpoint tool result: %w", err)
		}
		var priorSequence int64
		var priorPageDigest, priorResultDigest []byte
		if err := tx.QueryRow(ctx, `SELECT result_event_sequence,checkpoint_digest,rendered_result_digest
FROM conversation_main_agent_tool_checkpoint_results WHERE message_id=$1 AND session_id=$2 AND call_id=$3`,
			messageID, identity.SessionID, observation.CallID).Scan(&priorSequence, &priorPageDigest, &priorResultDigest); err != nil {
			return fmt.Errorf("read main Agent checkpoint tool result: %w", err)
		}
		if priorSequence != observation.EventSequence || !bytes.Equal(priorPageDigest, checkpoint.Digest) ||
			!bytes.Equal(priorResultDigest, observation.ResultDigest) {
			return domain.NewError(domain.CodeIdempotencyConflict, "checkpoint tool result was recorded differently")
		}
	}
	return nil
}

func (s *Store) ReadConversationMainAgentCheckpointHead(ctx context.Context, claim app.ConversationRouteClaim,
	identity app.ConversationMainAgentIdentity) (app.ConversationMainAgentCheckpointHead, error) {
	head := app.ConversationMainAgentCheckpointHead{Through: -1}
	if ctx == nil || app.ValidateConversationMainAgentIdentity(claim, identity) != nil {
		return head, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint identity is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		var agentID, sessionID string
		var generation int64
		err := tx.QueryRow(ctx, `SELECT agent_id,generation,session_id,through_sequence,digest
FROM conversation_main_agent_checkpoint_heads
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5`,
			identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID).
			Scan(&agentID, &generation, &sessionID, &head.Through, &head.Digest)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read main Agent checkpoint head: %w", err)
		}
		if agentID != identity.AgentID || generation != identity.Generation || sessionID != identity.SessionID {
			return domain.NewError(domain.CodeConflict, "main Agent checkpoint identity changed")
		}
		return nil
	})
	if err != nil {
		return app.ConversationMainAgentCheckpointHead{}, err
	}
	if head.Through < -1 || head.Through == -1 && len(head.Digest) != 0 ||
		head.Through >= 0 && len(head.Digest) != 32 {
		return app.ConversationMainAgentCheckpointHead{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint head is invalid")
	}
	head.Digest = append([]byte(nil), head.Digest...)
	return head, nil
}

func (s *Store) ReadConversationMainAgentCheckpointPage(ctx context.Context, claim app.ConversationRouteClaim,
	identity app.ConversationMainAgentIdentity, from, through int64, throughDigest []byte) (app.StoredConversationMainAgentCheckpoint, error) {
	var stored app.StoredConversationMainAgentCheckpoint
	if ctx == nil || app.ValidateConversationMainAgentIdentity(claim, identity) != nil || from < 0 || through < from ||
		through > 1<<53-1 || len(throughDigest) != 32 {
		return stored, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint page request is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		var agentID, sessionID string
		var generation, headThrough int64
		var headDigest []byte
		err := tx.QueryRow(ctx, `SELECT agent_id,generation,session_id,through_sequence,digest
FROM conversation_main_agent_checkpoint_heads
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5`,
			identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID).
			Scan(&agentID, &generation, &sessionID, &headThrough, &headDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeInvalidState, "main Agent checkpoint head is unavailable")
		}
		if err != nil {
			return fmt.Errorf("read main Agent checkpoint head for page: %w", err)
		}
		if agentID != identity.AgentID || generation != identity.Generation || sessionID != identity.SessionID ||
			headThrough != through || !bytes.Equal(headDigest, throughDigest) {
			return domain.NewError(domain.CodeInvalidState, "main Agent checkpoint head is unavailable")
		}

		stored.Identity = identity
		err = tx.QueryRow(ctx, `SELECT from_sequence,through_sequence,digest,ciphertext
FROM conversation_main_agent_checkpoint_pages
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
  AND from_sequence=$6 AND through_sequence<=$7`, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID,
			identity.ConversationID, identity.SessionID, from, through).
			Scan(&stored.From, &stored.Through, &stored.Digest, &stored.Ciphertext)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeInvalidState, "main Agent checkpoint page is unavailable")
		}
		if err != nil {
			return fmt.Errorf("read main Agent checkpoint page: %w", err)
		}
		return nil
	})
	if err != nil {
		return app.StoredConversationMainAgentCheckpoint{}, err
	}
	if stored.From != from || stored.Through < stored.From || stored.Through > through || len(stored.Digest) != 32 ||
		len(stored.Ciphertext) == 0 || len(stored.Ciphertext) > maxConversationMainAgentCheckpointCiphertextBytes {
		return app.StoredConversationMainAgentCheckpoint{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint page is invalid")
	}
	stored.Digest = append([]byte(nil), stored.Digest...)
	stored.Ciphertext = append([]byte(nil), stored.Ciphertext...)
	return stored, nil
}

// lockMainAgentCheckpointClaim binds checkpoint access to both the accepted
// message's route lease and the currently active conversation-session lease.
func lockMainAgentCheckpointClaim(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) error {
	if err := lockMainAgentCheckpointClaimWithoutPrivacyFence(ctx, tx, claim); err != nil {
		return err
	}
	return lockMainAgentTurnPrivacyFenceInTx(ctx, tx, claim)
}

func lockMainAgentCheckpointClaimWithoutPrivacyFence(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) error {
	if err := lockConversationRouteClaim(ctx, tx, claim); err != nil {
		if domain.CodeOf(err) == domain.CodeUnauthenticated || domain.CodeOf(err) == domain.CodeForbidden {
			return errors.Join(app.ErrMainAgentReplyAuthorizationChanged, err)
		}
		return err
	}
	// Checkpoint access is independently bound to the route's privacy epoch,
	// even when this Turn has no personal-preference privacy fence.
	if err := lockMainAgentSessionGenerationInTx(ctx, tx, claim); err != nil {
		return err
	}
	var executionVersion, progressContractVersion int16
	err := tx.QueryRow(ctx, `SELECT execution_version,progress_contract_version FROM conversation_message_routes
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND message_id=$5
  AND state='processing' AND lease_owner=$6 AND lease_version=$7 AND lease_expires_at>clock_timestamp()`,
		claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
		claim.Message.ID, claim.LeaseOwner, claim.LeaseVersion).Scan(&executionVersion, &progressContractVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "conversation route execution version is no longer current")
	}
	if err != nil {
		return fmt.Errorf("read conversation route execution version: %w", err)
	}
	if executionVersion != app.ConversationRouteExecutionVersionMainAgent || executionVersion != claim.ExecutionVersion ||
		progressContractVersion != claim.ProgressContractVersion || progressContractVersion < 0 || progressContractVersion > 1 {
		return domain.NewError(domain.CodeConflict, "conversation route execution version changed")
	}

	var activeMessageID, leaseOwner string
	var leaseVersion int64
	var leaseActive bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(active_message_id,''),lease_owner,lease_version,
COALESCE(lease_expires_at>clock_timestamp(),false)
FROM conversation_main_agent_session_leases
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4
FOR UPDATE`, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).
		Scan(&activeMessageID, &leaseOwner, &leaseVersion, &leaseActive)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "main Agent session lease is no longer current")
	}
	if err != nil {
		return fmt.Errorf("lock main Agent session lease: %w", err)
	}
	if activeMessageID != claim.Message.ID || leaseOwner != claim.LeaseOwner || leaseVersion != claim.MainAgentSessionLeaseVersion ||
		!leaseActive {
		return domain.NewError(domain.CodeConflict, "main Agent session lease is no longer current")
	}
	return nil
}
