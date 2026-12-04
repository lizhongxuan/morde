package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
)

// The caller must hold SHARE locks on heads, pages, compaction operations and
// model_call_ledger in the surrounding bootstrap transaction. These functions
// only authenticate historical data; they do not make it recoverable.
func (s *Store) verifyHistoricalConversationCoordinatorKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	// A completed head with all pages missing is invisible in a page-led
	// scan. An empty head at sequence -1 has no encrypted evidence to check.
	var orphanedHead bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM conversation_coordinator_checkpoint_heads h WHERE h.through_sequence>=0 AND NOT EXISTS (
  SELECT 1 FROM conversation_coordinator_checkpoint_pages p WHERE p.service_instance_id=h.service_instance_id
   AND p.owner_id=h.owner_id AND p.actor_id=h.actor_id AND p.conversation_id=h.conversation_id
   AND p.message_id=h.message_id AND p.session_id=h.session_id
 ))`).Scan(&orphanedHead); err != nil {
		return 0, fmt.Errorf("inspect historical coordinator checkpoint heads: %w", err)
	}
	if orphanedHead {
		return 0, operationResultKeyUnverified()
	}
	rows, err := tx.Query(ctx, `SELECT p.service_instance_id::text,p.owner_id,p.actor_id,p.conversation_id,p.message_id,p.session_id,
COALESCE(h.agent_id,''),COALESCE(h.generation,0),COALESCE(h.authorization_version,0),
p.from_sequence,p.through_sequence,p.digest,p.context_digest,p.ciphertext,
COALESCE(h.through_sequence,-1),h.digest,h.context_digest,
o.candidate_count,COALESCE(o.operation_id,''),COALESCE(o.matches_checkpoint,false)
FROM conversation_coordinator_checkpoint_pages p
LEFT JOIN conversation_coordinator_checkpoint_heads h ON h.service_instance_id=p.service_instance_id AND h.owner_id=p.owner_id
 AND h.actor_id=p.actor_id AND h.conversation_id=p.conversation_id AND h.message_id=p.message_id AND h.session_id=p.session_id
LEFT JOIN LATERAL (
 SELECT count(*) AS candidate_count,min(c.operation_id) AS operation_id,
 bool_and(c.authorization_version=h.authorization_version AND c.checkpoint_through_sequence<=h.through_sequence AND EXISTS (
   SELECT 1 FROM conversation_coordinator_checkpoint_pages q WHERE q.service_instance_id=p.service_instance_id
   AND q.owner_id=p.owner_id AND q.actor_id=p.actor_id AND q.conversation_id=p.conversation_id AND q.message_id=p.message_id
   AND q.session_id=p.session_id AND q.through_sequence=c.checkpoint_through_sequence AND q.digest=c.checkpoint_digest
 )) AS matches_checkpoint
 FROM conversation_compaction_operations c WHERE c.service_instance_id=p.service_instance_id AND c.owner_id=p.owner_id
 AND c.actor_id=p.actor_id AND c.conversation_id=p.conversation_id AND c.checkpoint_session_id=p.session_id
) o ON true
ORDER BY p.service_instance_id,p.owner_id,p.actor_id,p.conversation_id,p.message_id,p.session_id,p.from_sequence`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical coordinator checkpoints: %w", err)
	}
	defer rows.Close()
	var lastKey string
	var nextFrom int64
	var lastDigest, expectedDigest []byte
	var expectedThrough int64
	count := 0
	for rows.Next() {
		var page app.StoredConversationCoordinatorCheckpoint
		i := &page.Identity
		var headThrough, candidates int64
		var headDigest, headContext []byte
		var operationID string
		var operationMatches bool
		if err := rows.Scan(&i.ServiceInstanceID, &i.OwnerID, &i.ActorID, &i.ConversationID, &i.MessageID, &i.SessionID,
			&i.AgentID, &i.Generation, &i.AuthorizationVersion, &page.From, &page.Through, &page.Digest,
			&page.ContextDigest, &page.Ciphertext, &headThrough, &headDigest, &headContext,
			&candidates, &operationID, &operationMatches); err != nil {
			return 0, fmt.Errorf("read historical coordinator checkpoint identity: %w", err)
		}
		key := strings.Join([]string{i.ServiceInstanceID, i.OwnerID, i.ActorID, i.ConversationID, i.MessageID, i.SessionID}, "\x00")
		if key != lastKey {
			if count > 0 && (nextFrom != expectedThrough+1 || !bytes.Equal(lastDigest, expectedDigest)) {
				return 0, operationResultKeyUnverified()
			}
			lastKey, nextFrom = key, 0
			expectedThrough, expectedDigest = headThrough, append([]byte(nil), headDigest...)
		}
		if page.From != nextFrom || headThrough != expectedThrough || !bytes.Equal(headDigest, expectedDigest) ||
			len(headDigest) != sha256.Size || len(headContext) != sha256.Size || !bytes.Equal(headContext, page.ContextDigest) ||
			i.Generation != 1 {
			return 0, operationResultKeyUnverified()
		}
		if strings.HasPrefix(i.SessionID, "coord_session_") {
			suffix := strings.TrimPrefix(i.SessionID, "coord_session_")
			_, decodeErr := hex.DecodeString(suffix)
			if len(suffix) != 40 || decodeErr != nil || strings.ToLower(suffix) != suffix || i.AgentID != "coord_"+suffix[:32] || candidates != 0 {
				return 0, operationResultKeyUnverified()
			}
			i.Purpose = "conversation"
		} else if strings.HasPrefix(i.SessionID, "summary_session_") {
			hash := sha256.Sum256([]byte("morde-dsh-summary-session-v1\n" + i.ConversationID + "\n" + operationID))
			encoded := hex.EncodeToString(hash[:])
			if candidates != 1 || !operationMatches || i.SessionID != "summary_session_"+encoded[:40] || i.AgentID != "summary_"+encoded[:32] {
				return 0, operationResultKeyUnverified()
			}
			i.Purpose, i.OperationID = "compaction", operationID
		} else {
			return 0, operationResultKeyUnverified()
		}
		if err := app.VerifyHistoricalConversationCoordinatorCheckpointKey(s.operationResultSealer.Load(), page); err != nil {
			return 0, operationResultKeyUnverified()
		}
		nextFrom, lastDigest = page.Through+1, append([]byte(nil), page.Digest...)
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical coordinator checkpoints: %w", err)
	}
	if count > 0 && (nextFrom != expectedThrough+1 || !bytes.Equal(lastDigest, expectedDigest)) {
		return 0, operationResultKeyUnverified()
	}
	return count, nil
}

func (s *Store) verifyHistoricalConversationCompactionKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `SELECT c.service_instance_id::text,c.owner_id,c.actor_id,c.conversation_id,c.scope_kind,c.scope_id,
c.authorization_version,c.scope_version,c.operation_id,c.model_call_id,c.model_id,c.provider_model,c.connection_version IS NOT NULL,
c.model_request_digest,c.state,c.response_ciphertext,c.response_digest,
l.owner_id IS NOT NULL,COALESCE(l.state,''),COALESCE(l.model_id,''),COALESCE(l.provider_model,''),l.request_digest,
COALESCE(l.input_tokens,-1),COALESCE(l.output_tokens,-1)
FROM conversation_compaction_operations c LEFT JOIN model_call_ledger l
 ON l.owner_id=c.actor_id AND l.source='compaction' AND l.call_id=c.model_call_id
WHERE octet_length(c.response_ciphertext)>0
ORDER BY c.service_instance_id,c.owner_id,c.actor_id,c.conversation_id,c.scope_kind,c.scope_id,c.operation_id`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical compaction results: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var i app.ConversationSummaryIdentity
		var operationID, callID, modelID, providerModel, state string
		var hasConnection, hasLedger bool
		var requestDigest, ciphertext, digest, ledgerDigest []byte
		var ledgerState, ledgerModel, ledgerProvider string
		var input, output int64
		if err := rows.Scan(&i.ServiceInstanceID, &i.OwnerID, &i.ActorID, &i.ConversationID, &i.ScopeKind, &i.ScopeID,
			&i.AuthorizationVersion, &i.ScopeVersion, &operationID, &callID, &modelID, &providerModel, &hasConnection,
			&requestDigest, &state, &ciphertext, &digest, &hasLedger, &ledgerState, &ledgerModel, &ledgerProvider,
			&ledgerDigest, &input, &output); err != nil {
			return 0, fmt.Errorf("read historical compaction result identity: %w", err)
		}
		if !hasLedger || state != "checkpointed" || ledgerState != "settled" || !hasConnection || providerModel == "" ||
			ledgerModel != modelID || ledgerProvider != providerModel || len(requestDigest) != sha256.Size ||
			!bytes.Equal(requestDigest, ledgerDigest) || input < 0 || output < 0 {
			return 0, operationResultKeyUnverified()
		}
		usage := app.ModelUsage{Known: true, InputTokens: input, OutputTokens: output}
		if err := app.VerifyConversationSummaryModelOutputKey(s.operationResultSealer.Load(), ciphertext, digest,
			i, operationID, callID, modelID, usage); err != nil {
			return 0, operationResultKeyUnverified()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical compaction results: %w", err)
	}
	return count, nil
}
