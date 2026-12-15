package postgres

import (
	"bytes"
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func (s *Store) BindConversationMainAgentTurnInput(ctx context.Context, claim app.ConversationRouteClaim,
	candidate app.StoredConversationMainAgentTurnInput) (app.StoredConversationMainAgentTurnInput, error) {
	var result app.StoredConversationMainAgentTurnInput
	identity := candidate.Identity
	if ctx == nil || !claim.MainAgentToolsEnabled || app.ValidateConversationMainAgentIdentity(claim, identity) != nil ||
		candidate.MessageID != claim.Message.ID || len(candidate.InputDigest) != 32 || len(candidate.AuthorizationDigest) != 32 ||
		len(candidate.EnvelopeDigest) != 32 || len(candidate.Ciphertext) == 0 || len(candidate.Ciphertext) > 1_500_000 {
		return result, domain.InvalidArgument("main_agent_input", "main Agent Turn input identity is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT main_agent_tools_enabled FROM conversation_message_routes WHERE message_id=$1`, claim.Message.ID).Scan(&enabled); err != nil || !enabled {
			return domain.NewError(domain.CodeConflict, "main Agent Turn input contract is unavailable")
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_main_agent_turn_inputs
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,input_digest,authorization_digest,envelope_digest,envelope_ciphertext)
VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT (message_id) DO NOTHING`,
			candidate.MessageID, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID,
			candidate.InputDigest, candidate.AuthorizationDigest, candidate.EnvelopeDigest, candidate.Ciphertext)
		if err != nil {
			return fmt.Errorf("persist main Agent Turn input: %w", err)
		}
		var service, owner, actor, conversation, session string
		err = tx.QueryRow(ctx, `SELECT service_instance_id::text,owner_id,actor_id,conversation_id,session_id,input_digest,authorization_digest,envelope_digest,envelope_ciphertext
FROM conversation_main_agent_turn_inputs WHERE message_id=$1 FOR UPDATE`, claim.Message.ID).
			Scan(&service, &owner, &actor, &conversation, &session, &result.InputDigest, &result.AuthorizationDigest, &result.EnvelopeDigest, &result.Ciphertext)
		if err != nil {
			return fmt.Errorf("read main Agent Turn input: %w", err)
		}
		if service != identity.ServiceInstanceID || owner != identity.OwnerID || actor != identity.ActorID || conversation != identity.ConversationID ||
			session != identity.SessionID || !bytes.Equal(result.InputDigest, candidate.InputDigest) || !bytes.Equal(result.AuthorizationDigest, candidate.AuthorizationDigest) {
			return domain.NewError(domain.CodeIdempotencyConflict, "main Agent Turn input or authorization changed")
		}
		result.Identity = identity
		result.MessageID = claim.Message.ID
		return nil
	})
	return result, err
}
