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
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
)

// Each transaction publishes at most one bounded message. There is no limit
// on the number of batches in a verified reply.
const mainAgentDeliveryChunksPerBatch = 32

func readMainAgentReplyStageIdentity(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	stageID string) (app.MainAgentReplyStage, error) {
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	var head app.ConversationMainAgentCheckpointHead
	var source app.MainAgentReplySource
	err := tx.QueryRow(ctx, `SELECT checkpoint_through,checkpoint_digest,source_bytes,source_digest
FROM main_agent_reply_stages WHERE stage_id=$1 AND service_instance_id=$2::uuid AND owner_id=$3 AND actor_id=$4
 AND conversation_id=$5 AND message_id=$6 AND session_id=$7 AND agent_id=$8 AND agent_generation=$9
 AND authorization_version=$10 AND project_id IS NOT DISTINCT FROM NULLIF($11,'')`,
		stageID, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID,
		claim.Message.ID, identity.SessionID, identity.AgentID, identity.Generation, claim.Authorization.Version,
		claim.Input.ProjectID).Scan(&head.Through, &head.Digest, &source.Bytes, &source.Digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.MainAgentReplyStage{}, domain.NewError(domain.CodeNotFound, "verified reply is unavailable")
	}
	if err != nil {
		return app.MainAgentReplyStage{}, fmt.Errorf("read reply stage identity: %w", err)
	}
	stage, err := app.NewMainAgentReplyStage(claim, identity, head, source)
	if err != nil || stage.ID != stageID {
		return app.MainAgentReplyStage{}, domain.NewError(domain.CodeConflict, "reply stage identity changed")
	}
	return stage, nil
}

func (s *Store) BeginMainAgentReplyDelivery(ctx context.Context, claim app.ConversationRouteClaim,
	snapshot app.ConversationRouteSnapshot, stageID string) error {
	if ctx == nil || claim.ProgressContractVersion != 1 || !claim.MainAgentToolsEnabled ||
		claim.Input.ResultReviewID != "" || claim.Input.ResponseMode == app.ConversationResponseLongForm {
		return domain.InvalidArgument("main_agent_reply", "reply delivery is unavailable for this conversation")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		if err := lockConversationRoutePersonalPreferences(ctx, tx, claim, snapshot); err != nil {
			return errors.Join(app.ErrMainAgentReplyPrivacyChanged, err)
		}
		if preferences := snapshot.Context.PersonalPreferences; preferences != nil && len(preferences.Items) > 0 {
			if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
				return err
			}
		}
		current, err := loadConversationRouteSnapshotInTx(ctx, tx, claim, true, s.operationResultSealer.Load())
		if err != nil {
			return err
		}
		snapshot.Context.ModelID = ""
		if !conversationRouteSnapshotsMatchAfterPersonalFence(claim, snapshot, current) || current.PreviousMissing || current.PreviousCycle ||
			current.AggregationUnresolved || current.ResultReviewSuperseded || current.Context.ResultReview != nil ||
			current.Context.ContentTruncated || current.Context.CurrentMessageHasAttachments || current.Context.FailureDiagnosis != nil {
			return errors.Join(app.ErrMainAgentReplySnapshotChanged,
				domain.NewError(domain.CodeConflict, "conversation changed before reply delivery"))
		}
		stage, err := readMainAgentReplyStageIdentity(ctx, tx, claim, stageID)
		if err != nil {
			return err
		}
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil {
			return err
		}
		if row.state != "verified" && row.state != "delivering" {
			return domain.NewError(domain.CodeConflict, "reply is not verified for delivery")
		}
		var receiptCipher []byte
		if err := tx.QueryRow(ctx, `SELECT verified_receipt FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).Scan(&receiptCipher); err != nil {
			return err
		}
		receipt, err := app.OpenMainAgentReplyVerification(s.operationResultSealer.Load(), stage, receiptCipher)
		if err != nil || !row.finalObserved || receipt.ChunkCount != row.nextChunk || receipt.TotalBytes != row.totalBytes ||
			receipt.EvidenceCount != row.nextEvidence || !bytes.Equal(receipt.ChunkChain, row.chain) {
			return domain.NewError(domain.CodeConflict, "verified reply evidence changed")
		}
		handoffTaskID, err := conversationTaskHandoffForTurnInTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		var messageTaskID, deliveryStatus string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(task_id,''),delivery_status FROM conversation_messages
WHERE id=$1 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND role='user' FOR UPDATE`,
			claim.Message.ID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).
			Scan(&messageTaskID, &deliveryStatus); err != nil || deliveryStatus != "pending" ||
			(messageTaskID != "" && messageTaskID != handoffTaskID) {
			return domain.NewError(domain.CodeConflict, "conversation message is no longer pending")
		}
		if row.state == "delivering" {
			var saved string
			var savedFence []byte
			if err := tx.QueryRow(ctx, `SELECT COALESCE(handoff_task_id,''),preference_fence_ciphertext
FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).Scan(&saved, &savedFence); err != nil || saved != handoffTaskID {
				return domain.NewError(domain.CodeConflict, "reply handoff changed")
			}
			expectedFence, err := sealMainAgentReplyPreferenceFence(s.operationResultSealer.Load(), stage.ID, snapshot.Context.PersonalPreferences)
			if err != nil {
				return err
			}
			savedPreferences, err := openMainAgentReplyPreferenceFence(s.operationResultSealer.Load(), stage.ID, claim, savedFence)
			if err != nil {
				return err
			}
			expectedPreferences, err := openMainAgentReplyPreferenceFence(s.operationResultSealer.Load(), stage.ID, claim, expectedFence)
			if err != nil || !reflect.DeepEqual(savedPreferences, expectedPreferences) {
				return domain.NewError(domain.CodeConflict, "reply preference fence changed")
			}
			return nil
		}
		preferenceFence, err := sealMainAgentReplyPreferenceFence(s.operationResultSealer.Load(), stage.ID, snapshot.Context.PersonalPreferences)
		if err != nil {
			return err
		}
		if err := recordConversationMessageAcknowledgementDecisionInTx(ctx, tx, claim, false); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `UPDATE main_agent_reply_stages SET state='delivering',handoff_task_id=NULLIF($2,''),
preference_fence_ciphertext=$3,updated_at=clock_timestamp() WHERE stage_id=$1 AND state='verified'`,
			stage.ID, handoffTaskID, preferenceFence)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "reply delivery could not be started")
		}
		return nil
	})
}

func (s *Store) DeliverNextMainAgentReply(ctx context.Context, claim app.ConversationRouteClaim) (bool, bool, error) {
	if ctx == nil || claim.ProgressContractVersion != 1 || !claim.MainAgentToolsEnabled ||
		claim.Input.ResultReviewID != "" || claim.Input.ResponseMode == app.ConversationResponseLongForm {
		return false, false, domain.InvalidArgument("main_agent_reply", "reply delivery is unavailable for this conversation")
	}
	var found, completed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		var stageID string
		err := tx.QueryRow(ctx, `SELECT stage_id FROM main_agent_reply_stages WHERE message_id=$1 AND state='delivering'`,
			claim.Message.ID).Scan(&stageID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("find active reply delivery: %w", err)
		}
		found = true
		stage, err := readMainAgentReplyStageIdentity(ctx, tx, claim, stageID)
		if err != nil {
			return err
		}
		var preferenceFence []byte
		if err := tx.QueryRow(ctx, `SELECT preference_fence_ciphertext FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).
			Scan(&preferenceFence); err != nil {
			return err
		}
		preferences, err := openMainAgentReplyPreferenceFence(s.operationResultSealer.Load(), stage.ID, claim, preferenceFence)
		if err != nil {
			return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, err)
		}
		if preferences != nil {
			if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
				return err
			}
			if err := lockConversationRoutePersonalPreferences(ctx, tx, claim,
				app.ConversationRouteSnapshot{Context: app.ConversationRouteContext{PersonalPreferences: preferences}}); err != nil {
				return errors.Join(app.ErrMainAgentReplyPrivacyChanged, err)
			}
		}
		if err := lockMainAgentReplyStageFence(ctx, tx, stage); err != nil {
			return err
		}
		row, err := lockMainAgentReplyStageRow(ctx, tx, stage)
		if err != nil || row.state != "delivering" {
			return domain.NewError(domain.CodeConflict, "active reply delivery changed")
		}
		var nextChunk, nextBatch, deliveredBytes int64
		var handoffTaskID string
		var receiptCipher []byte
		var lockedPreferenceFence []byte
		if err := tx.QueryRow(ctx, `SELECT next_delivery_chunk,next_delivery_batch,delivered_bytes,
COALESCE(handoff_task_id,''),verified_receipt,preference_fence_ciphertext FROM main_agent_reply_stages WHERE stage_id=$1`, stage.ID).
			Scan(&nextChunk, &nextBatch, &deliveredBytes, &handoffTaskID, &receiptCipher, &lockedPreferenceFence); err != nil {
			return err
		}
		if !bytes.Equal(preferenceFence, lockedPreferenceFence) {
			return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "reply preference fence changed"))
		}
		receipt, err := app.OpenMainAgentReplyVerification(s.operationResultSealer.Load(), stage, receiptCipher)
		if err != nil || !row.finalObserved || receipt.ChunkCount != row.nextChunk || receipt.TotalBytes != row.totalBytes ||
			receipt.EvidenceCount != row.nextEvidence || !bytes.Equal(receipt.ChunkChain, row.chain) ||
			nextChunk < 0 || nextChunk >= receipt.ChunkCount || nextBatch < 0 || nextBatch == math.MaxInt64 ||
			deliveredBytes < 0 || deliveredBytes >= receipt.TotalBytes {
			return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "verified reply delivery cursor is invalid"))
		}
		currentHandoff, err := conversationTaskHandoffForTurnInTx(ctx, tx, claim)
		if err != nil || currentHandoff != handoffTaskID {
			return errors.Join(app.ErrMainAgentReplySnapshotChanged, domain.NewError(domain.CodeConflict, "reply handoff changed"))
		}
		rows, err := tx.Query(ctx, `SELECT chunk_index,content_bytes,content_digest,ciphertext
FROM main_agent_reply_stage_chunks WHERE stage_id=$1 AND chunk_index >= $2 ORDER BY chunk_index LIMIT $3`,
			stage.ID, nextChunk, mainAgentDeliveryChunksPerBatch)
		if err != nil {
			return fmt.Errorf("read reply delivery chunks: %w", err)
		}
		var content bytes.Buffer
		index := nextChunk
		for rows.Next() {
			var chunk app.MainAgentReplyStageChunk
			if err := rows.Scan(&chunk.Index, &chunk.Bytes, &chunk.Digest, &chunk.Ciphertext); err != nil {
				rows.Close()
				return fmt.Errorf("scan reply delivery chunk: %w", err)
			}
			if chunk.Index != index || chunk.Index >= receipt.ChunkCount {
				rows.Close()
				return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "reply delivery chunks are not contiguous"))
			}
			plain, err := app.OpenMainAgentReplyStageChunk(s.operationResultSealer.Load(), stage, chunk)
			if err != nil {
				rows.Close()
				return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, err)
			}
			_, _ = content.Write(plain)
			index++
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil || index == nextChunk || content.Len() > 1<<20 ||
			deliveredBytes > math.MaxInt64-int64(content.Len()) || deliveredBytes+int64(content.Len()) > receipt.TotalBytes {
			return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "reply delivery batch is invalid"))
		}
		completed = index == receipt.ChunkCount
		if completed != (deliveredBytes+int64(content.Len()) == receipt.TotalBytes) {
			return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "reply delivery byte count changed"))
		}
		messageID, err := domain.NewMessageID()
		if err != nil {
			return err
		}
		groupID, version, action, operationID := claim.Input.VariantGroupID, claim.Input.VariantVersion,
			claim.Input.VariantAction, claim.Input.VariantOperationID
		if groupID == "" {
			groupID, version, action = claim.Message.ID, 1, "original"
		}
		if err := insertMessage(ctx, tx, conversation.Message{ID: messageID, OwnerID: claim.Message.OwnerID,
			ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID, Role: conversation.RoleAssistant,
			Content: content.String(), SourceKind: "conversation", DeliveryStatus: conversation.DeliveryApplied,
			VariantGroupID: groupID, VariantVersion: version, VariantAction: action, VariantOperationID: operationID}); err != nil {
			return err
		}
		digest := sha256.Sum256(content.Bytes())
		if _, err := tx.Exec(ctx, `INSERT INTO main_agent_reply_stage_deliveries
(stage_id,batch_index,first_chunk,next_chunk,content_bytes,content_digest,message_id)
VALUES($1,$2,$3,$4,$5,$6,$7)`, stage.ID, nextBatch, nextChunk, index, content.Len(), digest[:], messageID); err != nil {
			return fmt.Errorf("record reply delivery batch: %w", err)
		}
		state := "delivering"
		if completed {
			state = "delivered"
		}
		result, err := tx.Exec(ctx, `UPDATE main_agent_reply_stages SET state=$2,next_delivery_chunk=$3,
next_delivery_batch=next_delivery_batch+1,delivered_bytes=delivered_bytes+$4,updated_at=clock_timestamp()
WHERE stage_id=$1 AND state='delivering' AND next_delivery_chunk=$5 AND next_delivery_batch=$6 AND delivered_bytes=$7`,
			stage.ID, state, index, content.Len(), nextChunk, nextBatch, deliveredBytes)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "reply delivery cursor changed")
		}
		if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
			ObjectType: "message", ObjectID: messageID, Operation: "upsert", MutationID: claim.Message.ClientMessageID}); err != nil {
			return err
		}
		if !completed {
			return nil
		}
		result, err = tx.Exec(ctx, `UPDATE conversation_messages SET delivery_status='applied'
WHERE id=$1 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND role='user'
 AND (task_id IS NULL OR task_id=NULLIF($5,'')) AND delivery_status='pending'`,
			claim.Message.ID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, handoffTaskID)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "conversation message is no longer awaiting its reply")
		}
		if err := finishConversationRoute(ctx, tx, claim, "routed", "", handoffTaskID, true); err != nil {
			return err
		}
		if operationID != "" {
			result, err := tx.Exec(ctx, `UPDATE conversation_message_variants SET state='completed',assistant_message_id=$2,
updated_at=clock_timestamp() WHERE operation_id=$1 AND actor_id=$3 AND state IN ('accepted','running')`,
				operationID, messageID, claim.Message.ActorID)
			if err != nil || result.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "conversation variant changed during reply delivery")
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		if reason, shouldBlock := app.MainAgentReplyBlockReasonForError(err); shouldBlock {
			blocked, blockErr := s.BlockMainAgentReplyDelivery(ctx, claim, "", reason)
			if blocked && blockErr == nil {
				return true, false, app.ErrMainAgentReplyDeliveryInterrupted
			}
			if blockErr != nil {
				return found, false, errors.Join(err, blockErr)
			}
		}
	}
	return found, completed, err
}

var _ app.MainAgentReplyDelivery = (*Store)(nil)
