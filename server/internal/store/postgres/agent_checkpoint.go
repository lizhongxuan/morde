package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func (s *Store) SaveAgentCheckpoint(ctx context.Context, value app.StoredAgentCheckpoint) (bool, error) {
	fence := value.Fence
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
		fence.AgentRootSessionID = rootSessionID
		value.Fence = fence
	}
	if !domain.ValidTaskID(fence.TaskID) || !domain.ValidUserID(fence.OwnerID) || !domain.ValidUserID(fence.InitiatorID) || fence.AgentInstanceID == "" ||
		fence.AgentSessionID == "" || fence.AgentRootSessionID == "" || fence.AgentGeneration < 1 || fence.AuthorizationVersion < 1 ||
		fence.LeaseOwner == "" || fence.LeaseVersion < 1 || fence.EngineVersion == "" || fence.ProfileVersion == "" ||
		value.From < 0 || value.Through < value.From || len(value.Digest) != 32 || len(value.Ciphertext) == 0 || len(value.Ciphertext) > (1<<20)+64 {
		return false, domain.InvalidArgument("checkpoint", "checkpoint fields are invalid")
	}
	if receipt := value.PlanChildWait; receipt != nil {
		current := receipt.Fence
		if current.Validate() != nil || fence.AgentSessionID == rootSessionID || receipt.ChildSessionID != fence.AgentSessionID ||
			current.TaskID != fence.TaskID || current.OwnerID != fence.OwnerID || current.InitiatorID != fence.InitiatorID ||
			current.AgentSessionID != rootSessionID || current.AgentInstanceID != fence.AgentInstanceID ||
			current.AgentGeneration != fence.AgentGeneration || current.AuthorizationVersion != fence.AuthorizationVersion ||
			current.LeaseOwner != fence.LeaseOwner || current.LeaseVersion != fence.LeaseVersion ||
			current.EngineVersion != fence.EngineVersion || current.ProfileVersion != fence.ProfileVersion ||
			receipt.CheckpointThrough != value.Through || !bytes.Equal(receipt.CheckpointDigest, value.Digest) {
			return false, domain.InvalidArgument("checkpoint", "child wait receipt does not match its checkpoint")
		}
	}
	var replayed bool
	var deliveryErr error
	// Lock authorization and the task with the checkpoint row in one transaction.
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if receipt := value.PlanChildWait; receipt != nil {
			// Match the wait/rebind order before taking the child lock: Workspace,
			// Task/current Agent, Attempt, then the wait and child checkpoint.
			if err := lockTaskPlanStepWaitFence(ctx, tx, receipt.Fence); err != nil {
				return err
			}
			var lockedAttempt string
			if err := tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_node_attempts
WHERE attempt_id=$1 AND task_id=$2 AND owner_id=$3 FOR UPDATE`, receipt.AttemptID,
				fence.TaskID, fence.OwnerID).Scan(&lockedAttempt); err != nil {
				return err
			}
		}
		current, err := lockAuthorizedAgentTask(ctx, tx, agentCheckpointInstanceFence(fence, rootSessionID))
		if err != nil {
			return err
		}
		if current.InstanceID != fence.AgentInstanceID || current.Generation != fence.AgentGeneration || current.SessionID != rootSessionID ||
			current.EngineVersion != fence.EngineVersion || current.ProfileVersion != fence.ProfileVersion {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint authorization is unavailable")
		}
		taskThrough, taskDigest := current.CheckpointThrough, current.CheckpointDigest
		if err := lockActiveAgentLease(ctx, tx, app.AgentInstanceFence{
			TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID, AgentInstanceID: fence.AgentInstanceID,
			AgentGeneration: fence.AgentGeneration, AgentSessionID: rootSessionID,
			LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion,
			AuthorizationVersion: fence.AuthorizationVersion, EngineVersion: fence.EngineVersion,
			ProfileVersion: fence.ProfileVersion,
		}); err != nil {
			return err
		}
		var parentSessionID string
		var sessionThrough int64
		var sessionDigest []byte
		err = tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,''),checkpoint_through_seq,checkpoint_digest
FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`,
			fence.TaskID, fence.OwnerID, fence.AgentSessionID).Scan(&parentSessionID, &sessionThrough, &sessionDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint session is unavailable")
		}
		if err != nil {
			return fmt.Errorf("lock checkpoint session: %w", err)
		}
		if fence.AgentSessionID == rootSessionID {
			if parentSessionID != "" || sessionThrough != taskThrough || !bytes.Equal(sessionDigest, taskDigest) {
				return domain.NewError(domain.CodeInvalidState, "root checkpoint head changed")
			}
		} else {
			underRoot, err := agentSessionDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, fence.AgentSessionID, rootSessionID)
			if err != nil {
				return fmt.Errorf("verify checkpoint session ancestry: %w", err)
			}
			if parentSessionID == "" || !underRoot {
				return domain.NewError(domain.CodeUnauthenticated, "checkpoint session is outside the active agent tree")
			}
		}
		if fence.AgentSessionID != rootSessionID {
			var stepStatus string
			if err := tx.QueryRow(ctx, `SELECT st.status FROM task_agent_sessions s JOIN task_steps st
ON st.task_id=s.task_id AND st.id=s.step_id WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3 FOR UPDATE OF st`,
				fence.TaskID, fence.OwnerID, fence.AgentSessionID).Scan(&stepStatus); err != nil {
				return fmt.Errorf("read child session TaskStep: %w", err)
			}
			if stepStatus != "running" {
				return domain.NewError(domain.CodeInvalidState, "child session is not running")
			}
		}
		var previousFrom, previousThrough int64
		var previousDigest []byte
		var previousEngine, previousProfile, previousRootSession string
		err = tx.QueryRow(ctx, `SELECT from_seq,through_seq,digest,engine_version,profile_version,agent_root_session_id FROM task_agent_checkpoints
WHERE task_id=$1 AND agent_session_id=$2 AND (from_seq=$3 OR through_seq=$4)`,
			fence.TaskID, fence.AgentSessionID, value.From, value.Through).Scan(&previousFrom, &previousThrough, &previousDigest,
			&previousEngine, &previousProfile, &previousRootSession)
		if err == nil {
			if previousFrom != value.From || previousThrough != value.Through || !bytes.Equal(previousDigest, value.Digest) ||
				previousEngine != fence.EngineVersion || previousProfile != fence.ProfileVersion || previousRootSession != rootSessionID {
				return domain.NewError(domain.CodeIdempotencyConflict, "checkpoint sequence was reused with different content")
			}
			replayed = true
			if value.PlanChildWait != nil {
				_, err := consumeTaskPlanStepWaitInTx(ctx, tx, *value.PlanChildWait)
				return err
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check existing checkpoint: %w", err)
		}
		if sessionThrough == int64(^uint64(0)>>1) || value.From != sessionThrough+1 {
			return domain.NewError(domain.CodeConflict, "checkpoint event sequence is not contiguous")
		}
		if fence.AgentSessionID == rootSessionID && (value.ConversationMessagesInvalid || value.InboxSplicesInvalid) {
			if err := markPendingConversationMessagesUnknown(ctx, tx, fence.TaskID, fence.OwnerID); err != nil {
				return err
			}
			deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint task message could not be matched safely")
			return nil
		}
		pendingMessageIDs := make([]string, 0, len(value.ConversationMessages))
		claimedSequences := make(map[string]int64, len(value.ConversationMessages))
		messageReceipts := make(map[string]agentMessageDeliveryReceipt, len(value.ConversationMessages))
		alreadyAppliedMessages := make(map[string]bool, len(value.ConversationMessages))
		splicedSequences := make(map[string]int64, len(value.InboxSplices))
		splicedMessageReceipts := make(map[string]agentMessageDeliveryReceipt, len(value.InboxSplices))
		if fence.AgentSessionID == rootSessionID {
			serviceInstanceID, err := serviceInstanceIDInTx(ctx, tx)
			if err != nil {
				return err
			}
			for _, splice := range value.InboxSplices {
				if splice.Sequence < value.From || splice.Sequence > value.Through ||
					(splice.Target != "next-step" && splice.Target != "next-turn") {
					if err := markPendingConversationMessagesUnknown(ctx, tx, fence.TaskID, fence.OwnerID); err != nil {
						return err
					}
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint inbox evidence is outside the committed segment")
					return nil
				}
				for _, message := range splice.Messages {
					if _, exists := splicedSequences[message.ID]; exists {
						if markErr := markConversationMessageUnknown(ctx, tx, fence.TaskID, fence.OwnerID, message.ID); markErr != nil {
							return markErr
						}
						deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint inbox message was inserted more than once")
						return nil
					}
					if message.Sequence != 0 || (splice.Target == "next-step" && message.Mode != app.AgentMessageDeliverySteer) ||
						(splice.Target == "next-turn" && message.Mode != app.AgentMessageDeliveryFollowup) {
						return domain.NewError(domain.CodeInvalidState, "checkpoint inbox delivery mode is invalid")
					}
					receipt, err := validateCheckpointTaskMessage(ctx, tx, serviceInstanceID, current.ProjectID, fence, message)
					if err != nil {
						if domain.CodeOf(err) != domain.CodeInvalidState && domain.CodeOf(err) != domain.CodeUnauthenticated {
							return err
						}
						if markErr := markConversationMessageUnknown(ctx, tx, fence.TaskID, fence.OwnerID, message.ID); markErr != nil {
							return markErr
						}
						deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint inbox message could not be matched safely")
						return nil
					}
					splicedMessageReceipts[message.ID] = receipt
					applyAgentMessageDeliveryReceipt(&message, receipt)
					enqueued, mismatched, err := bindTaskAgentMessageDelivery(ctx, tx, fence, message)
					if err != nil {
						return err
					}
					if mismatched || enqueued {
						if markErr := markConversationMessageUnknown(ctx, tx, fence.TaskID, fence.OwnerID, message.ID); markErr != nil {
							return markErr
						}
						deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint inbox message was already delivered or changed")
						return nil
					}
					splicedSequences[message.ID] = splice.Sequence
				}
			}
			for _, message := range value.ConversationMessages {
				var role, content, deliveryStatus, conversationID, mode string
				var sourceSequence, currentTaskRevision int64
				err := tx.QueryRow(ctx, `SELECT message.role,message.content,message.delivery_status,message.conversation_id,message.delivery_mode,
 message.sequence,task.current_revision FROM conversation_messages AS message JOIN tasks AS task
ON task.id=message.task_id AND task.owner_id=message.owner_id AND task.conversation_id=message.conversation_id
WHERE message.id=$1 AND message.owner_id=$2 AND message.task_id=$3 AND message.actor_id=task.initiator_id
 AND message.source_kind<>'task_result_review'
FOR UPDATE OF message`, message.ID, fence.OwnerID, fence.TaskID).Scan(&role, &content, &deliveryStatus, &conversationID, &mode,
					&sourceSequence, &currentTaskRevision)
				if errors.Is(err, pgx.ErrNoRows) {
					if err := markPendingConversationMessagesUnknown(ctx, tx, fence.TaskID, fence.OwnerID); err != nil {
						return err
					}
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint user message could not be matched safely")
					return nil
				}
				if err != nil {
					return fmt.Errorf("lock checkpoint user message: %w", err)
				}
				if message.Sequence < value.From || message.Sequence > value.Through {
					if deliveryStatus == "pending" {
						if err := markConversationMessageUnknown(ctx, tx, fence.TaskID, fence.OwnerID, message.ID); err != nil {
							return err
						}
					}
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint task message sequence is outside the committed segment")
					return nil
				}
				if role != "user" ||
					(mode != string(app.AgentMessageDeliverySteer) && mode != string(app.AgentMessageDeliveryFollowup)) {
					if err := markPendingConversationMessagesUnknown(ctx, tx, fence.TaskID, fence.OwnerID); err != nil {
						return err
					}
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint user message could not be matched safely")
					return nil
				}
				var storedAttachmentIDs []string
				if current.ProjectID != "" {
					storedAttachmentIDs, err = loadProjectCheckpointAttachmentIDs(ctx, tx, serviceInstanceID, current.ProjectID,
						fence.OwnerID, fence.InitiatorID, conversationID, message.ID)
				} else {
					storedAttachmentIDs, err = loadConversationMessageAttachmentIDs(ctx, tx, serviceInstanceID, fence.OwnerID, conversationID, message.ID)
				}
				if err != nil && domain.CodeOf(err) != domain.CodeInvalidState {
					return fmt.Errorf("load checkpoint user message attachments: %w", err)
				}
				if err != nil || !sameCheckpointPostgresAttachmentIDs(storedAttachmentIDs, message.AttachmentIDs) {
					if deliveryStatus == "pending" {
						if markErr := markPendingConversationMessagesUnknown(ctx, tx, fence.TaskID, fence.OwnerID); markErr != nil {
							return markErr
						}
					}
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint user message attachments could not be matched safely")
					return nil
				}
				message.Mode = app.AgentMessageDeliveryMode(mode)
				var sourceAgentGeneration pgtype.Int8
				err = tx.QueryRow(ctx, `SELECT receipt_agent_generation FROM task_agent_message_deliveries WHERE message_id=$1`, message.ID).
					Scan(&sourceAgentGeneration)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("read prior task message receipt generation: %w", err)
				}
				if sourceAgentGeneration.Valid {
					message.SourceAgentGeneration = sourceAgentGeneration.Int64
				}
				receipt, err := prepareAgentMessageDeliveryReceipt(fence, conversationID, message,
					sourceSequence, currentTaskRevision, storedAttachmentIDs, content)
				if err != nil {
					if deliveryStatus == "pending" {
						if markErr := markConversationMessageUnknown(ctx, tx, fence.TaskID, fence.OwnerID, message.ID); markErr != nil {
							return markErr
						}
					}
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint task message representation could not be matched safely")
					return nil
				}
				applyAgentMessageDeliveryReceipt(&message, receipt)
				if deliveryStatus == "applied" {
					var hasDelivery bool
					if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_message_deliveries WHERE message_id=$1)`, message.ID).Scan(&hasDelivery); err != nil {
						return fmt.Errorf("check checkpoint task message replay: %w", err)
					}
					if hasDelivery {
						deliveryErr = domain.NewError(domain.CodeIdempotencyConflict, "checkpoint repeated an already claimed task message")
						return nil
					}
					// The initial Task message is already marked applied by route
					// admission. Bind its first Agent receipt to this exact root
					// checkpoint instead of treating that status as proof of receipt.
					message.Mode = app.AgentMessageDeliveryMode(mode)
					enqueued, mismatched, err := bindTaskAgentMessageDelivery(ctx, tx, fence, message)
					if err != nil {
						return err
					}
					if mismatched || enqueued || message.Mode == app.AgentMessageDeliverySteer {
						deliveryErr = domain.NewError(domain.CodeInvalidState, "initial checkpoint message delivery identity changed")
						return nil
					}
					messageReceipts[message.ID] = receipt
					pendingMessageIDs = append(pendingMessageIDs, message.ID)
					claimedSequences[message.ID] = message.Sequence
					alreadyAppliedMessages[message.ID] = true
					continue
				}
				if deliveryStatus != "pending" {
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint task message delivery is unknown")
					return nil
				}
				enqueued, mismatched, err := bindTaskAgentMessageDelivery(ctx, tx, fence, message)
				if err != nil {
					return err
				}
				splicedSequence, splicedInSegment := splicedSequences[message.ID]
				if mismatched || splicedInSegment && splicedSequence >= message.Sequence ||
					message.Mode == app.AgentMessageDeliverySteer && !enqueued && !splicedInSegment {
					if markErr := markConversationMessageUnknown(ctx, tx, fence.TaskID, fence.OwnerID, message.ID); markErr != nil {
						return markErr
					}
					deliveryErr = domain.NewError(domain.CodeInvalidState, "checkpoint user message delivery evidence could not be matched safely")
					return nil
				}
				pendingMessageIDs = append(pendingMessageIDs, message.ID)
				claimedSequences[message.ID] = message.Sequence
				messageReceipts[message.ID] = receipt
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_agent_checkpoints
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,from_seq,through_seq,digest,ciphertext,
 engine_version,profile_version,auth_version,lease_version)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			fence.TaskID, fence.OwnerID, fence.AgentInstanceID, fence.AgentGeneration, fence.AgentSessionID, rootSessionID,
			value.From, value.Through, value.Digest, value.Ciphertext, fence.EngineVersion, fence.ProfileVersion,
			fence.AuthorizationVersion, fence.LeaseVersion)
		if err != nil {
			return fmt.Errorf("save agent checkpoint: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_agent_sessions SET checkpoint_through_seq=$4,checkpoint_digest=$5
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3`, fence.TaskID, fence.OwnerID, fence.AgentSessionID, value.Through, value.Digest); err != nil {
			return fmt.Errorf("advance agent session checkpoint: %w", err)
		}
		if value.PlanChildWait != nil {
			if _, err := consumeTaskPlanStepWaitInTx(ctx, tx, *value.PlanChildWait); err != nil {
				return err
			}
		}
		if fence.AgentSessionID == rootSessionID {
			if _, err := tx.Exec(ctx, `UPDATE tasks SET checkpoint_through_seq=$2,checkpoint_digest=$3,updated_at=clock_timestamp()
WHERE id=$1`, fence.TaskID, value.Through, value.Digest); err != nil {
				return fmt.Errorf("advance task checkpoint: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE task_model_recovery_schedules
SET state='completed',updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=(SELECT current_revision FROM tasks WHERE id=$1 AND owner_id=$2)
  AND task_revision=(SELECT desired_revision FROM tasks WHERE id=$1 AND owner_id=$2)
  AND authorization_version=$3 AND agent_instance_id=$4 AND agent_generation=$5 AND agent_session_id=$6
  AND engine_version=$7 AND profile_version=$8 AND state='attempting'
  AND checkpoint_through_seq < $9`, fence.TaskID, fence.OwnerID, fence.AuthorizationVersion, fence.AgentInstanceID,
				fence.AgentGeneration, fence.AgentSessionID, fence.EngineVersion, fence.ProfileVersion, value.Through); err != nil {
				return fmt.Errorf("complete Task model recovery after checkpoint: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE task_agent_sessions SET root_checkpoint_through_seq=$3,root_checkpoint_baseline_known=true
WHERE task_id=$1 AND owner_id=$2 AND session_id=$4 AND parent_session_id IS NULL`,
				fence.TaskID, fence.OwnerID, value.Through, rootSessionID); err != nil {
				return fmt.Errorf("advance root Agent Session checkpoint baseline: %w", err)
			}
			for _, messageID := range pendingMessageIDs {
				sequence, ok := claimedSequences[messageID]
				if !ok {
					return domain.NewError(domain.CodeInvalidState, "checkpoint user message sequence is unavailable")
				}
				receipt, ok := messageReceipts[messageID]
				if !ok {
					return domain.NewError(domain.CodeInvalidState, "checkpoint user message receipt is unavailable")
				}
				if err := persistAgentMessageDeliveryReceipt(ctx, tx, fence, app.AgentConversationMessage{ID: messageID,
					Mode: app.AgentMessageDeliveryMode(receipt.Source.Envelope.Mode)}, receipt, sequence, value.Through); err != nil {
					return err
				}
				if alreadyAppliedMessages[messageID] {
					continue
				}
				result, err := tx.Exec(ctx, `UPDATE conversation_messages SET delivery_status='applied'
WHERE id=$1 AND owner_id=$2 AND task_id=$3 AND role='user' AND delivery_status='pending'`,
					messageID, fence.OwnerID, fence.TaskID)
				if err != nil {
					return fmt.Errorf("apply checkpointed user message: %w", err)
				}
				if result.RowsAffected() != 1 {
					return domain.NewError(domain.CodeInvalidState, "checkpoint user message changed before commit")
				}
				if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: fence.OwnerID,
					ObjectType: "message", ObjectID: messageID, Operation: "upsert", MutationID: messageID}); err != nil {
					return err
				}
				if err := syncConversationDuplicateMessages(ctx, tx, messageID); err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `UPDATE conversation_message_routes SET state='routed',updated_at=clock_timestamp()
WHERE message_id=$1 AND owner_id=$2 AND state='waiting_adjustment' AND EXISTS (
 SELECT 1 FROM task_revision_intents revision WHERE revision.message_id=$1 AND revision.task_id=$3
 AND revision.owner_id=$2 AND revision.state='applied')`, messageID, fence.OwnerID, fence.TaskID)
				if err != nil {
					return fmt.Errorf("confirm checkpointed task revision: %w", err)
				}
			}
			for messageID, sequence := range splicedSequences {
				receipt, ok := splicedMessageReceipts[messageID]
				if !ok {
					return domain.NewError(domain.CodeInvalidState, "checkpoint inbox message receipt is unavailable")
				}
				if _, claimedInSegment := messageReceipts[messageID]; claimedInSegment {
					if err := recordAgentMessageEnqueueEvidence(ctx, tx, fence, messageID, sequence, value.Through); err != nil {
						return err
					}
					continue
				}
				if err := persistAgentMessageEnqueuedReceipt(ctx, tx, fence, app.AgentConversationMessage{
					ID: messageID, Mode: receipt.Source.Envelope.Mode,
				}, receipt, sequence, value.Through); err != nil {
					return err
				}
			}
			if value.RootTurnStarted {
				if err := s.recordTaskRevisionStartedInTx(ctx, tx, fence.TaskID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil && deliveryErr != nil {
		return false, deliveryErr
	}
	return replayed, err
}

func validateCheckpointTaskMessage(ctx context.Context, tx pgx.Tx, serviceInstanceID, projectID string,
	fence app.AgentCheckpointFence, message app.AgentConversationMessage) (agentMessageDeliveryReceipt, error) {
	var role, content, deliveryStatus, conversationID, actorID, mode string
	var sourceSequence, taskRevision int64
	err := tx.QueryRow(ctx, `SELECT message.role,message.content,message.delivery_status,message.conversation_id,message.actor_id,message.delivery_mode,
 message.sequence,task.current_revision
FROM conversation_messages message JOIN tasks task
ON task.id=message.task_id AND task.owner_id=message.owner_id AND task.conversation_id=message.conversation_id
WHERE message.id=$1 AND message.owner_id=$2 AND message.task_id=$3 AND message.actor_id=task.initiator_id
 AND message.source_kind<>'task_result_review' FOR UPDATE OF message`, message.ID, fence.OwnerID, fence.TaskID).
		Scan(&role, &content, &deliveryStatus, &conversationID, &actorID, &mode, &sourceSequence, &taskRevision)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return agentMessageDeliveryReceipt{}, domain.NewError(domain.CodeInvalidState, "checkpoint task message does not match its durable delivery")
		}
		return agentMessageDeliveryReceipt{}, fmt.Errorf("read checkpoint task message: %w", err)
	}
	if role != "user" || actorID != fence.InitiatorID || deliveryStatus != "pending" || mode != string(message.Mode) {
		return agentMessageDeliveryReceipt{}, domain.NewError(domain.CodeInvalidState, "checkpoint task message does not match its durable delivery")
	}
	var attachmentIDs []string
	if projectID != "" {
		attachmentIDs, err = loadProjectCheckpointAttachmentIDs(ctx, tx, serviceInstanceID, projectID,
			fence.OwnerID, fence.InitiatorID, conversationID, message.ID)
	} else {
		attachmentIDs, err = loadConversationMessageAttachmentIDs(ctx, tx, serviceInstanceID, fence.OwnerID, conversationID, message.ID)
	}
	if err != nil {
		return agentMessageDeliveryReceipt{}, err
	}
	if !sameCheckpointPostgresAttachmentIDs(attachmentIDs, message.AttachmentIDs) {
		return agentMessageDeliveryReceipt{}, domain.NewError(domain.CodeInvalidState, "checkpoint task message attachments changed")
	}
	receipt, err := prepareAgentMessageDeliveryReceipt(fence, conversationID, message, sourceSequence, taskRevision, attachmentIDs, content)
	if err != nil {
		return agentMessageDeliveryReceipt{}, domain.NewError(domain.CodeInvalidState, "checkpoint task message representation changed")
	}
	return receipt, nil
}

func (s *Store) PendingMessages(ctx context.Context, fence app.AgentCheckpointFence) ([]app.AgentConversationMessage, error) {
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
		fence.AgentRootSessionID = rootSessionID
	}
	if !domain.ValidTaskID(fence.TaskID) || !domain.ValidUserID(fence.OwnerID) || !domain.ValidUserID(fence.InitiatorID) || fence.AgentInstanceID == "" ||
		fence.AgentSessionID == "" || fence.AgentSessionID != rootSessionID || fence.AgentGeneration < 1 || fence.AuthorizationVersion < 1 ||
		fence.LeaseOwner == "" || fence.LeaseVersion < 1 || fence.EngineVersion == "" || fence.ProfileVersion == "" {
		return nil, domain.InvalidArgument("checkpoint", "pending message identity is invalid")
	}
	messages := make([]app.AgentConversationMessage, 0, 128)
	var deliveryErr error
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := lockAuthorizedAgentTask(ctx, tx, agentCheckpointInstanceFence(fence, rootSessionID))
		if err != nil {
			return err
		}
		if current.InstanceID != fence.AgentInstanceID || current.Generation != fence.AgentGeneration || current.SessionID != rootSessionID ||
			current.EngineVersion != fence.EngineVersion || current.ProfileVersion != fence.ProfileVersion {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint authorization is unavailable")
		}
		taskThrough, taskDigest := current.CheckpointThrough, current.CheckpointDigest
		if err := lockActiveAgentLease(ctx, tx, agentCheckpointInstanceFence(fence, rootSessionID)); err != nil {
			return err
		}
		var parentSessionID string
		var sessionThrough int64
		var sessionDigest []byte
		if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,''),checkpoint_through_seq,checkpoint_digest
FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`,
			fence.TaskID, fence.OwnerID, rootSessionID).Scan(&parentSessionID, &sessionThrough, &sessionDigest); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock pending message checkpoint session: %w", err)
		}
		if parentSessionID != "" || sessionThrough != taskThrough || !bytes.Equal(sessionDigest, taskDigest) {
			return domain.NewError(domain.CodeInvalidState, "root checkpoint head changed")
		}
		serviceInstanceID, err := serviceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT message.id,message.content,message.conversation_id,message.actor_id,message.delivery_mode,
 (revision.message_id IS NULL AND EXISTS (SELECT 1 FROM conversation_message_routes route
   WHERE route.message_id=message.id AND route.state='routed')),
 (revision.message_id IS NOT NULL AND revision.state='applied')
 ,message.sequence,task.current_revision
FROM conversation_messages AS message
JOIN tasks task ON task.id=message.task_id AND task.owner_id=message.owner_id
LEFT JOIN task_revision_intents revision ON revision.message_id=message.id
 AND revision.task_id=message.task_id AND revision.owner_id=message.owner_id
WHERE message.task_id=$1 AND message.owner_id=$2 AND message.conversation_id=(SELECT conversation_id FROM tasks WHERE id=$1 AND owner_id=$2)
  AND message.role='user' AND message.source_kind<>'task_result_review' AND message.delivery_status='pending'
ORDER BY (revision.message_id IS NOT NULL),revision.expected_revision,message.sequence LIMIT 128 FOR UPDATE OF message`, fence.TaskID, fence.OwnerID)
		if err != nil {
			return fmt.Errorf("list pending task messages: %w", err)
		}
		defer rows.Close()
		messageIndexes := make(map[string]int)
		messageConversations := make(map[string]string)
		for rows.Next() {
			var message app.AgentConversationMessage
			var conversationID, actorID, mode string
			if err := rows.Scan(&message.ID, &message.Content, &conversationID, &actorID, &mode, &message.Initial, &message.RevisionUpdate,
				&message.SourceSequence, &message.TaskRevision); err != nil {
				return fmt.Errorf("scan pending task message: %w", err)
			}
			if actorID != fence.InitiatorID {
				return domain.NewError(domain.CodeUnauthenticated, "pending task message belongs to a different initiator")
			}
			message.Mode = app.AgentMessageDeliveryMode(mode)
			if message.Mode != app.AgentMessageDeliverySteer && message.Mode != app.AgentMessageDeliveryFollowup {
				return domain.NewError(domain.CodeInvalidState, "pending task message delivery mode is invalid")
			}
			messageIndexes[message.ID] = len(messages)
			messageConversations[message.ID] = conversationID
			messages = append(messages, message)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate pending task messages: %w", err)
		}
		rows.Close()
		if current.ProjectID != "" {
			for index := range messages {
				attachmentIDs, err := loadProjectCheckpointAttachmentIDs(ctx, tx, serviceInstanceID, current.ProjectID,
					fence.OwnerID, fence.InitiatorID, messageConversations[messages[index].ID], messages[index].ID)
				if err != nil {
					return err
				}
				messages[index].AttachmentIDs = attachmentIDs
			}
		} else if len(messages) != 0 {
			messageIDs := make([]string, 0, len(messages))
			for _, message := range messages {
				messageIDs = append(messageIDs, message.ID)
			}
			attachmentRows, err := tx.Query(ctx, `SELECT link.message_id,link.attachment_id,COALESCE(upload.state,'')
FROM conversation_message_attachments AS link
LEFT JOIN personal_attachment_uploads AS upload
  ON upload.service_instance_id=link.service_instance_id AND upload.owner_id=link.owner_id
 AND upload.upload_id=link.upload_id AND upload.attachment_id=link.attachment_id
WHERE link.service_instance_id=$1::uuid AND link.owner_id=$2 AND link.conversation_id=$3
  AND link.message_id=ANY($4::text[])
ORDER BY link.message_id,link.attachment_id`, serviceInstanceID, fence.OwnerID, messageConversations[messages[0].ID], messageIDs)
			if err != nil {
				return fmt.Errorf("list pending task message attachments: %w", err)
			}
			defer attachmentRows.Close()
			for attachmentRows.Next() {
				var messageID, attachmentID, state string
				if err := attachmentRows.Scan(&messageID, &attachmentID, &state); err != nil {
					return fmt.Errorf("scan pending task message attachment: %w", err)
				}
				index, exists := messageIndexes[messageID]
				if !exists || state != string(personal.AttachmentUploadCommitted) || !personal.ValidPersonalAttachmentID(attachmentID) {
					return domain.NewError(domain.CodeInvalidState, "pending conversation attachment is not committed and readable")
				}
				attachments := &messages[index].AttachmentIDs
				if len(*attachments) == conversation.MaxHistoryImportAttachments ||
					len(*attachments) > 0 && (*attachments)[len(*attachments)-1] >= attachmentID {
					return domain.NewError(domain.CodeInvalidState, "pending conversation message exceeds the attachment limit")
				}
				*attachments = append(*attachments, attachmentID)
			}
			if err := attachmentRows.Err(); err != nil {
				return fmt.Errorf("iterate pending task message attachments: %w", err)
			}
		}
		for index := range messages {
			message := &messages[index]
			envelope, _, err := buildAgentMessageReference(fence, messageConversations[message.ID], message.ID,
				message.SourceSequence, message.TaskRevision, message.Mode, message.AttachmentIDs, message.Content)
			if err != nil {
				return domain.NewError(domain.CodeInvalidState, "pending message source manifest is unavailable")
			}
			message.SourceContentBytes = envelope.ContentBytes
			message.SourceSHA256 = mustDecodeAgentMessageDigest(envelope.SourceSHA256)
			message.ManifestVersion = envelope.ManifestVersion
			message.ManifestSHA256 = mustDecodeAgentMessageDigest(envelope.ManifestSHA256)
			message.RepresentationVersion = app.AgentMessageReferenceEnvelopeVersion
			message.SourceAgentGeneration = envelope.AgentGeneration
			if envelope.ContentBytes > app.MaxConversationAgentInputBytes {
				message.RepresentationKind = "reference"
				representationDigest, err := app.ComputeAgentMessageReferenceRepresentationSHA256(envelope)
				if err != nil {
					return domain.NewError(domain.CodeInvalidState, "pending message representation is invalid")
				}
				envelope.RepresentationSHA256 = hex.EncodeToString(representationDigest)
				message.RepresentationSHA256 = append([]byte(nil), representationDigest...)
				message.Reference = &envelope
			} else {
				message.RepresentationKind = "inline"
				representationDigest, err := app.ComputeAgentMessageInlineRepresentationSHA256(envelope)
				if err != nil {
					return domain.NewError(domain.CodeInvalidState, "pending message representation is invalid")
				}
				message.RepresentationSHA256 = append([]byte(nil), representationDigest...)
			}
		}
		eligible := messages[:0]
		for _, message := range messages {
			enqueued, mismatched, err := bindTaskAgentMessageDelivery(ctx, tx, fence, message)
			if err != nil {
				return err
			}
			if mismatched {
				if err := markConversationMessageUnknown(ctx, tx, fence.TaskID, fence.OwnerID, message.ID); err != nil {
					return err
				}
				deliveryErr = domain.NewError(domain.CodeUnauthenticated, "pending task message delivery identity changed")
				continue
			}
			if !enqueued {
				eligible = append(eligible, message)
			}
		}
		messages = eligible
		return nil
	})
	if err == nil && deliveryErr != nil {
		return nil, deliveryErr
	}
	return messages, err
}

// PendingTaskGateResolutions returns decisions for the current root Agent
// session. These rows remain available until the runtime persists a checkpoint
// containing its followup and acknowledges that exact checkpoint.
func (s *Store) PendingTaskGateResolutions(ctx context.Context, fence app.AgentCheckpointFence) ([]app.AgentTaskGateResolution, error) {
	instanceFence, err := validateAgentTaskGateFence(fence)
	if err != nil {
		return nil, err
	}
	resolutions := make([]app.AgentTaskGateResolution, 0, 4)
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := lockAuthorizedAgentTask(ctx, tx, instanceFence)
		if err != nil {
			return err
		}
		if current.InstanceID != fence.AgentInstanceID || current.Generation != fence.AgentGeneration || current.SessionID != fence.AgentSessionID ||
			current.EngineVersion != fence.EngineVersion || current.ProfileVersion != fence.ProfileVersion {
			return domain.NewError(domain.CodeUnauthenticated, "task gate authorization is unavailable")
		}
		if err := lockActiveAgentLease(ctx, tx, instanceFence); err != nil {
			return err
		}
		if err := verifyRootAgentGateCheckpointHead(ctx, tx, fence, current.CheckpointThrough, current.CheckpointDigest); err != nil {
			return err
		}
		var taskRevision int64
		var revisionReady bool
		if err := tx.QueryRow(ctx, `SELECT current_revision, current_revision=desired_revision FROM tasks WHERE id=$1 AND owner_id=$2`,
			fence.TaskID, fence.OwnerID).Scan(&taskRevision, &revisionReady); err != nil {
			return fmt.Errorf("read task gate revision: %w", err)
		}
		if !revisionReady {
			return domain.NewError(domain.CodeConflict, "task revision changed while reading gate resolutions")
		}
		rows, err := tx.Query(ctx, `
SELECT p.task_id,t.owner_id,p.task_revision,t.auth_version,p.id,p.version,
       'approval'::text,latest.decision,p.blocked_step_id,p.call_id,p.blocked_step_tool_name,p.blocked_step_request_digest,p.operation_key,p.operation_id,
       ''::text,''::text,latest.responded_at
FROM task_pending_requests p JOIN tasks t ON t.id=p.task_id
JOIN LATERAL (
  SELECT next.status,next.decision,next.responded_at,next.resolution_ack_at
  FROM task_pending_requests next
  WHERE next.task_id=p.task_id AND next.task_revision=p.task_revision AND next.wait_scope='step'
    AND next.blocked_step_id=p.blocked_step_id AND next.call_id=p.call_id
    AND next.blocked_step_tool_name=p.blocked_step_tool_name AND next.blocked_step_request_digest=p.blocked_step_request_digest
    AND next.operation_key=p.operation_key AND next.operation_id=p.operation_id
  ORDER BY next.version DESC LIMIT 1
) latest ON true
WHERE p.task_id=$1 AND t.owner_id=$2 AND p.task_revision=$3 AND p.wait_scope='step'
  AND p.resolution_ack_at IS NULL AND latest.resolution_ack_at IS NULL
  AND latest.status IN ('approved','rejected','expired')
  AND NOT EXISTS (
    SELECT 1 FROM task_pending_requests prior
    WHERE prior.task_id=p.task_id AND prior.task_revision=p.task_revision AND prior.wait_scope='step'
      AND prior.blocked_step_id=p.blocked_step_id AND prior.call_id=p.call_id
      AND prior.blocked_step_tool_name=p.blocked_step_tool_name AND prior.blocked_step_request_digest=p.blocked_step_request_digest
      AND prior.operation_key=p.operation_key AND prior.operation_id=p.operation_id AND prior.version<p.version
  )
UNION ALL
SELECT c.task_id,t.owner_id,c.task_revision,t.auth_version,c.id,c.version,
       'clarification'::text,'answered'::text,c.blocked_step_id,c.call_id,c.tool_name,c.request_hash,c.operation_key,c.operation_id,
       c.answer,c.answer_format,c.responded_at
FROM task_clarification_requests c JOIN tasks t ON t.id=c.task_id
WHERE c.task_id=$1 AND t.owner_id=$2 AND c.task_revision=$3 AND c.wait_scope='step'
  AND c.status='answered' AND c.resolution_ack_at IS NULL
ORDER BY 3,7,8`, fence.TaskID, fence.OwnerID, taskRevision)
		if err != nil {
			return fmt.Errorf("list task gate resolution outbox: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var value app.AgentTaskGateResolution
			var requestHash []byte
			var answerFormat string
			var resolvedAt pgtype.Timestamptz
			if err := rows.Scan(&value.TaskID, &value.OwnerID, &value.TaskRevision, &value.AuthorizationVersion,
				&value.RequestID, &value.RequestVersion, &value.Kind, &value.Decision, &value.StepID,
				&value.CallID, &value.ToolName, &requestHash, &value.OperationKey, &value.OperationID, &value.Answer,
				&answerFormat, &resolvedAt); err != nil {
				return fmt.Errorf("scan task gate resolution: %w", err)
			}
			if value.TaskID != fence.TaskID || value.OwnerID != fence.OwnerID || value.TaskRevision != taskRevision ||
				value.Kind == "approval" && value.OperationID != "" && !domain.ValidOperationID(value.OperationID) ||
				len(requestHash) != sha256.Size || value.StepID == "" || value.CallID == "" || value.ToolName == "" ||
				value.OperationKey != app.AgentOperationKey(value.CallID) || !resolvedAt.Valid {
				return domain.NewError(domain.CodeInvalidState, "stored task gate resolution binding is invalid")
			}
			value.RequestHash = append([]byte(nil), requestHash...)
			if value.Kind == "clarification" && answerFormat == string(task.ClarificationAnswerStructured) {
				if !json.Valid([]byte(value.Answer)) {
					return domain.NewError(domain.CodeInvalidState, "stored structured task clarification answer is invalid")
				}
				value.StructuredAnswer = append(json.RawMessage(nil), []byte(value.Answer)...)
			}
			resolutions = append(resolutions, value)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate task gate resolution outbox: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resolutions, nil
}

// AcknowledgeTaskGateResolution removes a resolved step gate from the
// outbox only after the exact checkpoint receipt is already durable.
func (s *Store) AcknowledgeTaskGateResolution(ctx context.Context, fence app.AgentCheckpointFence,
	ack app.AgentTaskGateResolutionAck) error {
	instanceFence, err := validateAgentTaskGateFence(fence)
	if err != nil {
		return err
	}
	if ack.TaskID != fence.TaskID || !domain.ValidPendingRequestID(ack.RequestID) || ack.RequestVersion < 1 ||
		ack.TaskRevision < 0 || ack.CheckpointThrough < 0 || len(ack.CheckpointDigest) != sha256.Size {
		return domain.InvalidArgument("task_gate_ack", "task gate acknowledgement fields are invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := lockAuthorizedAgentTask(ctx, tx, instanceFence)
		if err != nil {
			return err
		}
		if current.InstanceID != fence.AgentInstanceID || current.Generation != fence.AgentGeneration || current.SessionID != fence.AgentSessionID ||
			current.EngineVersion != fence.EngineVersion || current.ProfileVersion != fence.ProfileVersion {
			return domain.NewError(domain.CodeUnauthenticated, "task gate authorization is unavailable")
		}
		if err := lockActiveAgentLease(ctx, tx, instanceFence); err != nil {
			return err
		}
		if err := verifyRootAgentGateCheckpointHead(ctx, tx, fence, current.CheckpointThrough, current.CheckpointDigest); err != nil {
			return err
		}
		var currentRevision int64
		var revisionReady bool
		if err := tx.QueryRow(ctx, `SELECT current_revision,current_revision=desired_revision FROM tasks WHERE id=$1 AND owner_id=$2`,
			fence.TaskID, fence.OwnerID).Scan(&currentRevision, &revisionReady); err != nil {
			return fmt.Errorf("read task revision for gate acknowledgement: %w", err)
		}
		if !revisionReady || currentRevision != ack.TaskRevision {
			return domain.NewError(domain.CodeConflict, "task gate acknowledgement revision is stale")
		}

		var approvalExists, clarificationExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_pending_requests WHERE task_id=$1 AND id=$2 AND version=$3),
EXISTS(SELECT 1 FROM task_clarification_requests WHERE task_id=$1 AND id=$2 AND version=$3)`,
			ack.TaskID, ack.RequestID, ack.RequestVersion).Scan(&approvalExists, &clarificationExists); err != nil {
			return fmt.Errorf("find task gate acknowledgement target: %w", err)
		}
		if approvalExists == clarificationExists {
			return domain.NewError(domain.CodeConflict, "task gate acknowledgement target is missing or ambiguous")
		}
		if approvalExists {
			return acknowledgePendingTaskGateTx(ctx, tx, fence, ack)
		}
		return acknowledgeClarificationTaskGateTx(ctx, tx, fence, ack)
	})
}

func validateAgentTaskGateFence(fence app.AgentCheckpointFence) (app.AgentInstanceFence, error) {
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
		fence.AgentRootSessionID = rootSessionID
	}
	if !validStoreAgentTaskGateFence(fence) || rootSessionID != fence.AgentSessionID {
		return app.AgentInstanceFence{}, domain.InvalidArgument("checkpoint", "task gate Agent fence is invalid")
	}
	return agentCheckpointInstanceFence(fence, rootSessionID), nil
}

func validStoreAgentTaskGateFence(fence app.AgentCheckpointFence) bool {
	validLabel := func(value string, max int) bool {
		if value == "" || len(value) > max {
			return false
		}
		for _, char := range value {
			if char < 0x20 || char == 0x7f {
				return false
			}
		}
		return true
	}
	return domain.ValidTaskID(fence.TaskID) && domain.ValidUserID(fence.OwnerID) && domain.ValidUserID(fence.InitiatorID) &&
		agentToolAdmissionIdentifier(fence.AgentInstanceID) && agentToolAdmissionIdentifier(fence.AgentSessionID) &&
		(fence.AgentRootSessionID == "" || agentToolAdmissionIdentifier(fence.AgentRootSessionID)) &&
		fence.AgentGeneration >= 1 && fence.AuthorizationVersion >= 1 && fence.LeaseVersion >= 1 &&
		validLabel(fence.LeaseOwner, 255) && validLabel(fence.EngineVersion, 128) && validLabel(fence.ProfileVersion, 128)
}

func verifyRootAgentGateCheckpointHead(ctx context.Context, tx pgx.Tx, fence app.AgentCheckpointFence,
	through int64, digest []byte) error {
	var parentSessionID string
	var sessionThrough int64
	var sessionDigest []byte
	if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,''),checkpoint_through_seq,checkpoint_digest
FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`,
		fence.TaskID, fence.OwnerID, fence.AgentSessionID).Scan(&parentSessionID, &sessionThrough, &sessionDigest); errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeUnauthenticated, "task gate checkpoint session is unavailable")
	} else if err != nil {
		return fmt.Errorf("lock task gate checkpoint session: %w", err)
	}
	if parentSessionID != "" || sessionThrough != through || !bytes.Equal(sessionDigest, digest) {
		return domain.NewError(domain.CodeInvalidState, "task gate checkpoint head changed")
	}
	return nil
}

func acknowledgePendingTaskGateTx(ctx context.Context, tx pgx.Tx, fence app.AgentCheckpointFence,
	ack app.AgentTaskGateResolutionAck) error {
	var revision int64
	var blockedStepID, callID, toolName, stepToolName, operationKey, operationID, status string
	var requestHash, stepDigest, ackDigest []byte
	var ackAt pgtype.Timestamptz
	var ackThrough pgtype.Int8
	var respondedAt pgtype.Timestamptz
	err := tx.QueryRow(ctx, `SELECT task_revision,blocked_step_id,call_id,tool_name,operation_key,operation_id,request_hash,status,
resolution_ack_at,resolution_checkpoint_through,resolution_checkpoint_digest,responded_at,blocked_step_tool_name,blocked_step_request_digest
FROM task_pending_requests WHERE task_id=$1 AND id=$2 AND version=$3 AND wait_scope='step' FOR UPDATE`,
		ack.TaskID, ack.RequestID, ack.RequestVersion).Scan(&revision, &blockedStepID, &callID, &toolName, &operationKey,
		&operationID, &requestHash, &status, &ackAt, &ackThrough, &ackDigest, &respondedAt, &stepToolName, &stepDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "task approval gate is no longer available")
	}
	if err != nil {
		return fmt.Errorf("lock task approval gate for acknowledgement: %w", err)
	}
	if revision != ack.TaskRevision || blockedStepID == "" || callID == "" || toolName == "" || stepToolName == "" ||
		operationKey != app.AgentOperationKey(callID) || len(requestHash) != sha256.Size || len(stepDigest) != sha256.Size ||
		(status != string(task.PendingRequestApproved) && status != string(task.PendingRequestRejected) && status != string(task.PendingRequestExpired)) ||
		!respondedAt.Valid {
		return domain.NewError(domain.CodeConflict, "task approval gate changed before acknowledgement")
	}
	if ackAt.Valid {
		if ackThrough.Valid && ackThrough.Int64 == ack.CheckpointThrough && bytes.Equal(ackDigest, ack.CheckpointDigest) {
			return nil
		}
		return domain.NewError(domain.CodeConflict, "task approval gate was acknowledged by a different checkpoint")
	}
	var latestVersion int64
	var latestStatus string
	var latestRespondedAt pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `SELECT version,status,responded_at FROM task_pending_requests
WHERE task_id=$1 AND task_revision=$2 AND wait_scope='step' AND blocked_step_id=$3 AND call_id=$4
  AND blocked_step_tool_name=$5 AND blocked_step_request_digest=$6 AND operation_key=$7 AND operation_id=$8
ORDER BY version DESC LIMIT 1 FOR UPDATE`, ack.TaskID, revision, blockedStepID, callID, stepToolName, stepDigest,
		operationKey, operationID).Scan(&latestVersion, &latestStatus, &latestRespondedAt); err != nil {
		return fmt.Errorf("lock current Task approval before acknowledgement: %w", err)
	}
	if (latestStatus != string(task.PendingRequestApproved) && latestStatus != string(task.PendingRequestRejected) &&
		latestStatus != string(task.PendingRequestExpired)) || !latestRespondedAt.Valid {
		return domain.NewError(domain.CodeConflict, "renewed task approval is not resolved")
	}
	if err := verifyTaskGateResolutionCheckpoint(ctx, tx, fence, ack, latestRespondedAt.Time); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx, `UPDATE task_pending_requests SET resolution_ack_at=clock_timestamp(),
resolution_checkpoint_through=$4,resolution_checkpoint_digest=$5
WHERE task_id=$1 AND task_revision=$2 AND version<=$3 AND wait_scope='step' AND resolution_ack_at IS NULL
  AND status IN ('approved','rejected','expired') AND blocked_step_id=$6 AND call_id=$7
  AND blocked_step_tool_name=$8 AND blocked_step_request_digest=$9 AND operation_key=$10 AND operation_id=$11`,
		ack.TaskID, ack.TaskRevision, latestVersion, ack.CheckpointThrough, ack.CheckpointDigest, blockedStepID, callID,
		stepToolName, stepDigest, operationKey, operationID)
	if err != nil {
		return fmt.Errorf("acknowledge task approval gate: %w", err)
	}
	if updated.RowsAffected() < 1 {
		return domain.NewError(domain.CodeConflict, "task approval gate changed before acknowledgement")
	}
	return nil
}

func acknowledgeClarificationTaskGateTx(ctx context.Context, tx pgx.Tx, fence app.AgentCheckpointFence,
	ack app.AgentTaskGateResolutionAck) error {
	var revision int64
	var blockedStepID, callID, toolName, operationKey, operationID, status string
	var requestHash, ackDigest []byte
	var ackAt pgtype.Timestamptz
	var ackThrough pgtype.Int8
	var respondedAt pgtype.Timestamptz
	err := tx.QueryRow(ctx, `SELECT task_revision,blocked_step_id,call_id,tool_name,operation_key,operation_id,request_hash,status,
resolution_ack_at,resolution_checkpoint_through,resolution_checkpoint_digest,responded_at
FROM task_clarification_requests WHERE task_id=$1 AND id=$2 AND version=$3 AND wait_scope='step' FOR UPDATE`,
		ack.TaskID, ack.RequestID, ack.RequestVersion).Scan(&revision, &blockedStepID, &callID, &toolName, &operationKey,
		&operationID, &requestHash, &status, &ackAt, &ackThrough, &ackDigest, &respondedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "task clarification gate is no longer available")
	}
	if err != nil {
		return fmt.Errorf("lock task clarification gate for acknowledgement: %w", err)
	}
	if revision != ack.TaskRevision || blockedStepID == "" || callID == "" || toolName == "" ||
		operationKey != app.AgentOperationKey(callID) || len(requestHash) != sha256.Size || status != string(task.ClarificationAnswered) ||
		!respondedAt.Valid {
		return domain.NewError(domain.CodeConflict, "task clarification gate changed before acknowledgement")
	}
	if ackAt.Valid {
		if ackThrough.Valid && ackThrough.Int64 == ack.CheckpointThrough && bytes.Equal(ackDigest, ack.CheckpointDigest) {
			return nil
		}
		return domain.NewError(domain.CodeConflict, "task clarification gate was acknowledged by a different checkpoint")
	}
	if err := verifyTaskGateResolutionCheckpoint(ctx, tx, fence, ack, respondedAt.Time); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx, `UPDATE task_clarification_requests SET resolution_ack_at=clock_timestamp(),
resolution_checkpoint_through=$4,resolution_checkpoint_digest=$5
WHERE task_id=$1 AND id=$2 AND version=$3 AND wait_scope='step' AND resolution_ack_at IS NULL
  AND status='answered' AND task_revision=$6 AND blocked_step_id=$7 AND request_hash=$8`,
		ack.TaskID, ack.RequestID, ack.RequestVersion, ack.CheckpointThrough, ack.CheckpointDigest, ack.TaskRevision,
		blockedStepID, requestHash)
	if err != nil {
		return fmt.Errorf("acknowledge task clarification gate: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "task clarification gate changed before acknowledgement")
	}
	_ = operationID
	return nil
}

func verifyTaskGateResolutionCheckpoint(ctx context.Context, tx pgx.Tx, fence app.AgentCheckpointFence,
	ack app.AgentTaskGateResolutionAck, resolvedAt time.Time) error {
	var checkpointMatches bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_checkpoints c
WHERE c.task_id=$1 AND c.owner_id=$2 AND c.agent_instance_id=$3 AND c.agent_generation=$4
  AND c.agent_session_id=$5 AND c.agent_root_session_id=$5 AND c.auth_version=$6 AND c.lease_version=$7
  AND c.through_seq=$8 AND c.digest=$9 AND c.created_at >= $10
)`, ack.TaskID, fence.OwnerID, fence.AgentInstanceID, fence.AgentGeneration, fence.AgentSessionID,
		fence.AuthorizationVersion, fence.LeaseVersion, ack.CheckpointThrough, ack.CheckpointDigest, resolvedAt).Scan(&checkpointMatches); err != nil {
		return fmt.Errorf("verify persisted task gate resolution checkpoint: %w", err)
	}
	if !checkpointMatches {
		return domain.NewError(domain.CodeConflict, "task gate acknowledgement checkpoint is not persisted after its resolution")
	}
	return nil
}

func bindTaskAgentMessageDelivery(ctx context.Context, tx pgx.Tx, fence app.AgentCheckpointFence,
	message app.AgentConversationMessage) (enqueued, mismatched bool, err error) {
	if message.Mode != app.AgentMessageDeliverySteer && message.Mode != app.AgentMessageDeliveryFollowup {
		return false, false, domain.NewError(domain.CodeInvalidState, "task message delivery mode is invalid")
	}
	_, err = tx.Exec(ctx, `INSERT INTO task_agent_message_deliveries
(message_id,task_id,owner_id,initiator_id,agent_instance_id,agent_generation,authorization_version,session_id,mode)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (message_id) DO NOTHING`,
		message.ID, fence.TaskID, fence.OwnerID, fence.InitiatorID, fence.AgentInstanceID, fence.AgentGeneration,
		fence.AuthorizationVersion, fence.AgentSessionID, string(message.Mode))
	if err != nil {
		return false, false, fmt.Errorf("bind task message delivery identity: %w", err)
	}
	var taskID, ownerID, initiatorID, agentID, sessionID, mode string
	var generation, authorizationVersion int64
	var conversationID, representationKind pgtype.Text
	var sourceContentBytes, receiptTaskRevision pgtype.Int8
	var manifestVersion pgtype.Int4
	var sourceSHA256, manifestSHA256, representationSHA256 []byte
	var attachmentIDsSHA256 []byte
	var enqueuedThrough, claimedThrough pgtype.Int8
	var receiptGeneration, appliedAgentGeneration, enqueuedCheckpoint, claimedCheckpoint, appliedCheckpoint pgtype.Int8
	var representationVersion pgtype.Int4
	err = tx.QueryRow(ctx, `SELECT task_id,owner_id,initiator_id,agent_instance_id,agent_generation,authorization_version,
session_id,mode,enqueued_through_seq,claimed_through_seq,receipt_agent_generation,enqueued_checkpoint_through_seq,
claimed_checkpoint_through_seq,applied_checkpoint_through_seq,applied_agent_generation,COALESCE(conversation_id,''),COALESCE(task_revision,0),
COALESCE(source_content_bytes,0),COALESCE(source_sha256,''::bytea),COALESCE(manifest_version,0),
COALESCE(manifest_sha256,''::bytea),COALESCE(representation_kind,''),COALESCE(representation_version,0),
COALESCE(representation_sha256,''::bytea),COALESCE(attachment_ids_sha256,''::bytea)
FROM task_agent_message_deliveries WHERE message_id=$1 FOR UPDATE`, message.ID).Scan(
		&taskID, &ownerID, &initiatorID, &agentID, &generation, &authorizationVersion, &sessionID, &mode,
		&enqueuedThrough, &claimedThrough, &receiptGeneration, &enqueuedCheckpoint, &claimedCheckpoint, &appliedCheckpoint,
		&appliedAgentGeneration, &conversationID, &receiptTaskRevision, &sourceContentBytes, &sourceSHA256, &manifestVersion,
		&manifestSHA256, &representationKind, &representationVersion, &representationSHA256, &attachmentIDsSHA256)
	if err != nil {
		return false, false, fmt.Errorf("read task message delivery identity: %w", err)
	}
	if taskID != fence.TaskID || ownerID != fence.OwnerID || initiatorID != fence.InitiatorID ||
		authorizationVersion != fence.AuthorizationVersion || sessionID != fence.AgentSessionID ||
		mode != string(message.Mode) || claimedThrough.Valid {
		return false, true, nil
	}
	receiptProof := false
	if (agentID != fence.AgentInstanceID || generation != fence.AgentGeneration) && enqueuedThrough.Valid && len(sourceSHA256) == 32 {
		if !receiptGeneration.Valid || receiptGeneration.Int64 > generation || !appliedCheckpoint.Valid || appliedCheckpoint.Int64 < 0 ||
			(!enqueuedCheckpoint.Valid || enqueuedCheckpoint.Int64 != appliedCheckpoint.Int64) &&
				(!claimedCheckpoint.Valid || claimedCheckpoint.Int64 != appliedCheckpoint.Int64) ||
			!appliedAgentGeneration.Valid || appliedAgentGeneration.Int64 != receiptGeneration.Int64 ||
			!conversationID.Valid || !sourceContentBytes.Valid || !receiptTaskRevision.Valid || !manifestVersion.Valid ||
			!representationKind.Valid || !representationVersion.Valid {
			return false, true, nil
		}
		historicalFence := fence
		historicalFence.AgentGeneration = receiptGeneration.Int64
		expected, attachmentDigest, err := buildAgentMessageReference(historicalFence, conversationID.String, message.ID,
			message.SourceSequence, message.TaskRevision, message.Mode, message.AttachmentIDs, message.Content)
		if err != nil || expected.ContentBytes != sourceContentBytes.Int64 || expected.TaskRevision != receiptTaskRevision.Int64 ||
			expected.ManifestVersion != int(manifestVersion.Int32) ||
			!bytes.Equal(mustDecodeAgentMessageDigest(expected.SourceSHA256), sourceSHA256) ||
			!bytes.Equal(mustDecodeAgentMessageDigest(expected.ManifestSHA256), manifestSHA256) ||
			!bytes.Equal(attachmentDigest, attachmentIDsSHA256) {
			return false, true, nil
		}
		var expectedRepresentation []byte
		switch representationKind.String {
		case "inline":
			expectedRepresentation, err = app.ComputeAgentMessageInlineRepresentationSHA256(expected)
		case "reference":
			expectedRepresentation, err = app.ComputeAgentMessageReferenceRepresentationSHA256(expected)
		default:
			return false, true, nil
		}
		if err != nil || int(representationVersion.Int32) != app.AgentMessageReferenceEnvelopeVersion ||
			!bytes.Equal(expectedRepresentation, representationSHA256) {
			return false, true, nil
		}
		proofEventSequence := int64(-1)
		if enqueuedCheckpoint.Valid && enqueuedCheckpoint.Int64 == appliedCheckpoint.Int64 && enqueuedThrough.Valid {
			proofEventSequence = enqueuedThrough.Int64
		} else if claimedCheckpoint.Valid && claimedCheckpoint.Int64 == appliedCheckpoint.Int64 && claimedThrough.Valid {
			proofEventSequence = claimedThrough.Int64
		}
		var checkpointed bool
		if proofEventSequence < 0 || tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_checkpoints
WHERE task_id=$1 AND owner_id=$2 AND agent_session_id=$3 AND agent_root_session_id=$3
 AND agent_generation=$4 AND auth_version=$5 AND from_seq<=$6 AND through_seq=$7 AND through_seq>=$6)`,
			fence.TaskID, fence.OwnerID, fence.AgentRootSessionID, appliedAgentGeneration.Int64,
			authorizationVersion, proofEventSequence, appliedCheckpoint.Int64).Scan(&checkpointed) != nil || !checkpointed {
			return false, true, nil
		}
		receiptProof = true
	}
	if agentID != fence.AgentInstanceID || generation != fence.AgentGeneration {
		if generation >= fence.AgentGeneration || !enqueuedThrough.Valid && !message.Initial {
			return false, true, nil
		}
		if enqueuedThrough.Valid {
			var checkpointed bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_checkpoints
WHERE task_id=$1 AND owner_id=$2 AND agent_session_id=$3 AND agent_root_session_id=$3
 AND agent_generation=$4 AND auth_version=$5 AND from_seq<=$6 AND through_seq>=$6)`,
				fence.TaskID, fence.OwnerID, fence.AgentSessionID, generation, authorizationVersion, enqueuedThrough.Int64).Scan(&checkpointed); err != nil {
				return false, false, fmt.Errorf("verify recovered task message enqueue checkpoint: %w", err)
			}
			if !checkpointed {
				return false, true, nil
			}
			if !message.CheckpointEvidence && !receiptProof {
				return true, false, nil
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE task_agent_message_deliveries SET agent_instance_id=$2,agent_generation=$3,updated_at=clock_timestamp()
WHERE message_id=$1`, message.ID, fence.AgentInstanceID, fence.AgentGeneration); err != nil {
			return false, false, fmt.Errorf("rebind recovered task message delivery: %w", err)
		}
	}
	return enqueuedThrough.Valid, false, nil
}

func markConversationMessageUnknown(ctx context.Context, tx pgx.Tx, taskID, ownerID, messageID string) error {
	result, err := tx.Exec(ctx, `UPDATE conversation_messages SET delivery_status='unknown'
WHERE id=$1 AND task_id=$2 AND owner_id=$3 AND role='user' AND delivery_status='pending'`, messageID, taskID, ownerID)
	if err != nil {
		return fmt.Errorf("mark task message delivery unknown: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeInvalidState, "task message delivery changed before reconciliation")
	}
	if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: ownerID,
		ObjectType: "message", ObjectID: messageID, Operation: "upsert", MutationID: messageID}); err != nil {
		return err
	}
	return syncConversationDuplicateMessages(ctx, tx, messageID)
}

func loadConversationMessageAttachmentIDs(ctx context.Context, tx pgx.Tx, serviceInstanceID, ownerID, conversationID, messageID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT link.attachment_id,COALESCE(upload.state,'')
FROM conversation_message_attachments AS link
LEFT JOIN personal_attachment_uploads AS upload
  ON upload.service_instance_id=link.service_instance_id AND upload.owner_id=link.owner_id
 AND upload.upload_id=link.upload_id AND upload.attachment_id=link.attachment_id
WHERE link.service_instance_id=$1::uuid AND link.owner_id=$2 AND link.conversation_id=$3
 AND (link.message_id=$4 OR link.message_id=(SELECT attachment_source_message_id
      FROM conversation_message_variants WHERE user_message_id=$4 AND attachment_source_message_id IS NOT NULL))
ORDER BY link.attachment_id`, serviceInstanceID, ownerID, conversationID, messageID)
	if err != nil {
		return nil, fmt.Errorf("query conversation message attachments: %w", err)
	}
	defer rows.Close()
	var attachmentIDs []string
	for rows.Next() {
		var attachmentID, state string
		if err := rows.Scan(&attachmentID, &state); err != nil {
			return nil, fmt.Errorf("scan conversation message attachment: %w", err)
		}
		if !personal.ValidPersonalAttachmentID(attachmentID) || state != string(personal.AttachmentUploadCommitted) ||
			len(attachmentIDs) == conversation.MaxHistoryImportAttachments || len(attachmentIDs) > 0 && attachmentIDs[len(attachmentIDs)-1] >= attachmentID {
			return nil, domain.NewError(domain.CodeInvalidState, "conversation attachment is not committed or exceeds its limit")
		}
		attachmentIDs = append(attachmentIDs, attachmentID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conversation message attachments: %w", err)
	}
	return attachmentIDs, nil
}

func sameCheckpointPostgresAttachmentIDs(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func agentCheckpointInstanceFence(fence app.AgentCheckpointFence, rootSessionID string) app.AgentInstanceFence {
	return app.AgentInstanceFence{
		TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID, AgentInstanceID: fence.AgentInstanceID,
		AgentGeneration: fence.AgentGeneration, AgentSessionID: rootSessionID,
		LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion,
		AuthorizationVersion: fence.AuthorizationVersion, EngineVersion: fence.EngineVersion, ProfileVersion: fence.ProfileVersion,
	}
}

func markPendingConversationMessagesUnknown(ctx context.Context, tx pgx.Tx, taskID, ownerID string) error {
	return markPendingTaskConversationMessagesUnknown(ctx, tx, taskID, ownerID, "")
}

var _ app.AgentTaskGateResolutionStore = (*Store)(nil)

func (s *Store) ReadAgentCheckpointPage(ctx context.Context, request app.AgentCheckpointPageRequest) (app.StoredAgentCheckpoint, error) {
	fence := request.Fence
	if request.SessionID == "" {
		request.SessionID = fence.AgentSessionID
	}
	if err := fence.Validate(); err != nil || request.SessionID == "" || request.From < 0 || request.Through < request.From || len(request.ThroughDigest) != 32 {
		return app.StoredAgentCheckpoint{}, domain.InvalidArgument("checkpoint_page", "checkpoint page request is invalid")
	}
	var result app.StoredAgentCheckpoint
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := lockAuthorizedAgentTask(ctx, tx, fence)
		if err != nil {
			return err
		}
		if current.InstanceID != fence.AgentInstanceID || current.Generation != fence.AgentGeneration || current.SessionID != fence.AgentSessionID ||
			current.EngineVersion != fence.EngineVersion || current.ProfileVersion != fence.ProfileVersion {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint page authorization is unavailable")
		}
		instance, err := lockAgentInstance(ctx, tx, fence.TaskID, fence.OwnerID, fence.AgentGeneration)
		if err != nil {
			return err
		}
		if instance.Fence != fence || instance.State != "active" {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint page authorization is unavailable")
		}
		if err := lockActiveAgentLease(ctx, tx, fence); err != nil {
			return err
		}
		var parentSessionID string
		var sessionThrough int64
		var sessionDigest []byte
		if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,''),checkpoint_through_seq,checkpoint_digest
FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`,
			fence.TaskID, fence.OwnerID, request.SessionID).Scan(&parentSessionID, &sessionThrough, &sessionDigest); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock checkpoint session for read: %w", err)
		}
		if request.SessionID == fence.AgentSessionID {
			if parentSessionID != "" || sessionThrough != current.CheckpointThrough || !bytes.Equal(sessionDigest, current.CheckpointDigest) {
				return domain.NewError(domain.CodeInvalidState, "root checkpoint head changed")
			}
		} else {
			underRoot, err := agentSessionDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, request.SessionID, fence.AgentSessionID)
			if err != nil {
				return fmt.Errorf("verify checkpoint session ancestry: %w", err)
			}
			if parentSessionID == "" || !underRoot {
				return domain.NewError(domain.CodeUnauthenticated, "checkpoint session is outside the active agent tree")
			}
		}
		if request.Through > sessionThrough || request.Through == sessionThrough && !bytes.Equal(sessionDigest, request.ThroughDigest) {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint page is outside the pinned session history")
		}
		// A current root may inspect its directly delegated child's persisted
		// checkpoint. Its own active checkpoint and other session branches are
		// never opened through this recovery-oriented reader. The Task, active
		// Agent lease and pinned child head have already been locked above.
		currentDirectChild := request.SessionID != fence.AgentSessionID && parentSessionID == fence.AgentSessionID
		var pinned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM task_agent_checkpoints c
 JOIN task_agent_instances i ON i.task_id=c.task_id AND i.owner_id=c.owner_id
  AND i.agent_generation=c.agent_generation AND i.agent_instance_id=c.agent_instance_id
  AND i.agent_session_id=c.agent_root_session_id AND i.engine_version=c.engine_version
  AND i.profile_version=c.profile_version AND i.auth_version=c.auth_version AND i.lease_version=c.lease_version
	 JOIN task_agent_sessions s ON s.task_id=c.task_id AND s.owner_id=c.owner_id AND s.session_id=c.agent_session_id
 WHERE c.task_id=$1 AND c.owner_id=$2 AND c.agent_session_id=$3 AND c.agent_root_session_id=$4
  AND c.through_seq=$5 AND c.digest=$6 AND c.auth_version=$7 AND c.engine_version=$8 AND c.profile_version=$9
  AND ((c.agent_generation<$10 AND i.state='stopped'
    AND (i.stop_receipt IS NOT NULL OR i.guardian_stop_attestation IS NOT NULL)
    AND (i.stop_receipt IS NULL OR i.stop_receipt_digest=sha256(i.stop_receipt))
    AND (i.guardian_stop_attestation IS NULL OR i.guardian_stop_attestation_digest=sha256(i.guardian_stop_attestation)))
   OR ($11::boolean AND c.agent_generation=$10 AND i.state='active' AND i.agent_instance_id=$12
    AND i.lease_owner=$13 AND i.lease_version=$14))
)`, fence.TaskID, fence.OwnerID, request.SessionID, fence.AgentSessionID, request.Through, request.ThroughDigest,
			fence.AuthorizationVersion, fence.EngineVersion, fence.ProfileVersion, fence.AgentGeneration,
			currentDirectChild, fence.AgentInstanceID, fence.LeaseOwner, fence.LeaseVersion).Scan(&pinned); err != nil {
			return fmt.Errorf("verify pinned checkpoint history: %w", err)
		}
		if !pinned {
			return domain.NewError(domain.CodeInvalidState, "pinned checkpoint history is unavailable")
		}
		err = tx.QueryRow(ctx, `SELECT c.agent_instance_id,c.agent_generation,c.agent_session_id,c.agent_root_session_id,c.from_seq,c.through_seq,c.digest,c.ciphertext,
 c.engine_version,c.profile_version,c.auth_version,c.lease_version,i.lease_owner
FROM task_agent_checkpoints c
JOIN task_agent_instances i ON i.task_id=c.task_id AND i.owner_id=c.owner_id
 AND i.agent_generation=c.agent_generation AND i.agent_instance_id=c.agent_instance_id
 AND i.agent_session_id=c.agent_root_session_id AND i.engine_version=c.engine_version
 AND i.profile_version=c.profile_version AND i.auth_version=c.auth_version AND i.lease_version=c.lease_version
WHERE c.task_id=$1 AND c.owner_id=$2 AND c.agent_session_id=$3 AND c.agent_root_session_id=$4 AND c.from_seq=$5
 AND c.through_seq<=$6 AND c.auth_version=$7 AND c.engine_version=$8 AND c.profile_version=$9
 AND ((c.agent_generation<$10 AND i.state='stopped'
   AND (i.stop_receipt IS NOT NULL OR i.guardian_stop_attestation IS NOT NULL)
   AND (i.stop_receipt IS NULL OR i.stop_receipt_digest=sha256(i.stop_receipt))
   AND (i.guardian_stop_attestation IS NULL OR i.guardian_stop_attestation_digest=sha256(i.guardian_stop_attestation)))
  OR ($11::boolean AND c.agent_generation=$10 AND i.state='active' AND i.agent_instance_id=$12
   AND i.lease_owner=$13 AND i.lease_version=$14))`, fence.TaskID, fence.OwnerID, request.SessionID, fence.AgentSessionID,
			request.From, request.Through, fence.AuthorizationVersion, fence.EngineVersion, fence.ProfileVersion, fence.AgentGeneration,
			currentDirectChild, fence.AgentInstanceID, fence.LeaseOwner, fence.LeaseVersion).
			Scan(&result.Fence.AgentInstanceID, &result.Fence.AgentGeneration, &result.Fence.AgentSessionID, &result.Fence.AgentRootSessionID,
				&result.From, &result.Through, &result.Digest, &result.Ciphertext,
				&result.Fence.EngineVersion, &result.Fence.ProfileVersion, &result.Fence.AuthorizationVersion,
				&result.Fence.LeaseVersion, &result.Fence.LeaseOwner)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeInvalidState, "checkpoint page is unavailable")
		}
		if err != nil {
			return fmt.Errorf("read checkpoint page: %w", err)
		}
		result.Fence.TaskID, result.Fence.OwnerID, result.Fence.InitiatorID = fence.TaskID, fence.OwnerID, fence.InitiatorID
		return nil
	})
	return result, err
}

func agentSessionDescendsFrom(ctx context.Context, tx pgx.Tx, taskID, ownerID, sessionID, rootSessionID string) (bool, error) {
	var belongs bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE lineage(session_id,parent_session_id,path) AS (
 SELECT session_id,parent_session_id,ARRAY[session_id] FROM task_agent_sessions
 WHERE task_id=$1 AND owner_id=$2 AND session_id=$3
 UNION ALL
 SELECT p.session_id,p.parent_session_id,l.path || p.session_id
 FROM task_agent_sessions p JOIN lineage l ON p.session_id=l.parent_session_id
 WHERE p.task_id=$1 AND p.owner_id=$2 AND NOT p.session_id=ANY(l.path)
)
SELECT EXISTS(SELECT 1 FROM lineage WHERE session_id=$4 AND parent_session_id IS NULL)`,
		taskID, ownerID, sessionID, rootSessionID).Scan(&belongs)
	if err != nil {
		return false, fmt.Errorf("read Agent Session ancestry: %w", err)
	}
	return belongs, nil
}

func checkAgentCheckpointAuthorization(ctx context.Context, tx pgx.Tx, ownerID, taskID, kind, tokenID string, scopes []string, installationID string) error {
	lock := " FOR SHARE"
	if permit := projectWorkspaceTaskPermit(ctx, taskID, ownerID); permit != nil {
		if permit.authorization.Kind != kind || permit.authorization.TokenID != tokenID ||
			permit.authorization.ClientInstallationID != installationID || !sameStringSlices(permit.authorization.Scopes, scopes) {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint authorization changed")
		}
		lock = ""
	}
	if kind == string(identity.KindScheduleTask) {
		if !scheduleTaskScopeStringsValid(scopes) || !schedule.ValidRunID(tokenID) || installationID != "" {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint authorization is unavailable")
		}
		var scheduleHostID, taskHostID pgtype.Text
		var taskScopes []string
		var taskAuthKind, taskAuthTokenID string
		err := tx.QueryRow(ctx, `SELECT s.host_id,t.host_id,t.auth_scopes,t.auth_kind,t.auth_token_id
FROM schedule_runs r
JOIN schedules s ON s.id=r.schedule_id AND s.owner_id=r.owner_id
JOIN tasks t ON t.id=r.task_id AND t.owner_id=r.owner_id AND t.initiator_id=r.owner_id
WHERE r.id=$1 AND r.owner_id=$2 AND r.task_id=$3 AND t.execution_location='server'`, tokenID, ownerID, taskID).
			Scan(&scheduleHostID, &taskHostID, &taskScopes, &taskAuthKind, &taskAuthTokenID)
		if err != nil || scheduleHostID.Valid != taskHostID.Valid ||
			scheduleHostID.Valid && scheduleHostID.String != taskHostID.String ||
			!scheduleTaskScopeStringsValidForHost(taskScopes, taskHostID.Valid) || !sameStringSlices(taskScopes, scopes) ||
			taskAuthKind != string(identity.KindScheduleTask) || taskAuthTokenID != tokenID {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint authorization is unavailable")
		}
		return nil
	}
	if kind == string(identity.KindClient) {
		if !domain.ValidClientInstallationID(installationID) {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint installation is unavailable")
		}
	} else if kind == string(identity.KindSession) || kind == string(identity.KindAPIKey) {
		var active bool
		query := `SELECT revoked_at IS NULL AND kind=$3 FROM tokens WHERE id=$1 AND owner_id=$2` + lock
		if kind == string(identity.KindAPIKey) {
			query = `SELECT revoked_at IS NULL AND expires_at>clock_timestamp() AND kind=$3 FROM tokens WHERE id=$1 AND owner_id=$2` + lock
		}
		err := tx.QueryRow(ctx, query, tokenID, ownerID, kind).Scan(&active)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !active {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint credential is unavailable")
		}
		if err != nil {
			return fmt.Errorf("lock checkpoint credential: %w", err)
		}
	} else {
		return domain.NewError(domain.CodeUnauthenticated, "checkpoint authorization is unavailable")
	}
	if installationID != "" {
		var active bool
		err := tx.QueryRow(ctx, `SELECT revoked_at IS NULL AND expires_at>clock_timestamp()
FROM client_installations WHERE id=$1 AND owner_id=$2`+lock, installationID, ownerID).Scan(&active)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !active {
			return domain.NewError(domain.CodeUnauthenticated, "checkpoint installation is unavailable")
		}
		if err != nil {
			return fmt.Errorf("lock checkpoint installation: %w", err)
		}
	}
	return nil
}
