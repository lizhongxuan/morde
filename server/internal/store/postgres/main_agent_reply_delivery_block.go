package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func conversationPrivacyContextBlockedInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) (bool, error) {
	if claim.ExecutionVersion == app.ConversationRouteExecutionVersionMainAgent {
		var blocked bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM main_agent_reply_stages s
JOIN service_identity i ON i.singleton=true AND i.instance_id=s.service_instance_id
WHERE s.message_id=$1 AND s.service_instance_id=$2::uuid AND s.owner_id=$3 AND s.actor_id=$4 AND s.conversation_id=$5
 AND s.state='blocked') OR EXISTS(SELECT 1 FROM main_agent_turn_privacy_fences f
JOIN service_identity i ON i.singleton=true AND i.instance_id=f.service_instance_id
WHERE f.message_id=$1 AND f.service_instance_id=$2::uuid AND f.owner_id=$3 AND f.actor_id=$4 AND f.conversation_id=$5
 AND f.state='blocked') OR EXISTS(SELECT 1 FROM main_agent_turn_privacy_revocations e
JOIN main_agent_turn_privacy_fences f ON f.message_id=e.message_id AND f.service_instance_id=e.service_instance_id
 AND f.owner_id=e.owner_id AND f.actor_id=e.actor_id AND f.conversation_id=e.conversation_id
 AND f.session_id=e.session_id AND f.authorization_version=e.authorization_version
 AND f.authorization_digest=e.authorization_digest
JOIN service_identity i ON i.singleton=true AND i.instance_id=e.service_instance_id
WHERE e.message_id=$1 AND e.service_instance_id=$2::uuid AND e.owner_id=$3 AND e.actor_id=$4
 AND e.conversation_id=$5 AND f.state IN ('active','blocked'))`, claim.Message.ID, claim.ServiceInstanceID,
			claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).Scan(&blocked)
		if err != nil {
			return false, fmt.Errorf("check interrupted main Agent turn privacy context: %w", err)
		}
		return blocked, nil
	}
	return conversationPrivacyContextBlockedForActorInTx(ctx, tx, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID)
}

// The caller must hold the conversation row lock so a block is serialized
// with a model/tool dispatch, Task snapshot, fork or delivery.
func conversationPrivacyContextBlockedForActorInTx(ctx context.Context, tx pgx.Tx, ownerID, actorID, conversationID string) (bool, error) {
	var blocked bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM main_agent_reply_stages s
JOIN service_identity i ON i.singleton=true AND i.instance_id=s.service_instance_id
WHERE s.owner_id=$1 AND s.actor_id=$2 AND s.conversation_id=$3 AND s.state='blocked') OR
EXISTS(SELECT 1 FROM main_agent_turn_privacy_fences f
JOIN service_identity i ON i.singleton=true AND i.instance_id=f.service_instance_id
WHERE f.owner_id=$1 AND f.actor_id=$2 AND f.conversation_id=$3 AND f.state='blocked') OR
EXISTS(SELECT 1 FROM main_agent_turn_privacy_revocations e JOIN main_agent_turn_privacy_fences f
 ON f.message_id=e.message_id AND f.service_instance_id=e.service_instance_id AND f.owner_id=e.owner_id
 AND f.actor_id=e.actor_id AND f.conversation_id=e.conversation_id AND f.session_id=e.session_id
 AND f.authorization_version=e.authorization_version AND f.authorization_digest=e.authorization_digest
JOIN service_identity i ON i.singleton=true AND i.instance_id=e.service_instance_id
WHERE e.owner_id=$1 AND e.actor_id=$2 AND e.conversation_id=$3 AND f.state IN ('active','blocked'))`,
		ownerID, actorID, conversationID).Scan(&blocked)
	if err != nil {
		return false, fmt.Errorf("check interrupted conversation privacy context: %w", err)
	}
	return blocked, nil
}

func mainAgentTurnPrivacyRevocationReasonInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) (app.MainAgentReplyBlockReason, bool, error) {
	var kind string
	err := tx.QueryRow(ctx, `SELECT e.kind FROM main_agent_turn_privacy_revocations e
JOIN main_agent_turn_privacy_fences f ON f.message_id=e.message_id AND f.service_instance_id=e.service_instance_id
 AND f.owner_id=e.owner_id AND f.actor_id=e.actor_id AND f.conversation_id=e.conversation_id AND f.session_id=e.session_id
 AND f.authorization_version=e.authorization_version AND f.authorization_digest=e.authorization_digest
WHERE e.message_id=$1 AND e.service_instance_id=$2::uuid AND e.owner_id=$3 AND e.actor_id=$4 AND e.conversation_id=$5
 AND f.state IN ('active','blocked') ORDER BY e.occurred_at,e.kind LIMIT 1`, claim.Message.ID,
		claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read main Agent privacy revocation: %w", err)
	}
	switch kind {
	case "preference_changed", "memory_setting_changed":
		return app.MainAgentReplyPrivacyChanged, true, nil
	case "token_authorization_changed", "project_membership_changed":
		return app.MainAgentReplyAuthorizationChanged, true, nil
	default:
		return "", false, domain.NewError(domain.CodeInvalidState, "main Agent privacy revocation is invalid")
	}
}

// The revocation itself was already appended atomically by the source
// mutation. Materialization changes only status, never reads staged content.
func materializeMainAgentTurnPrivacyRevocationInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim) (bool, error) {
	reason, found, err := mainAgentTurnPrivacyRevocationReasonInTx(ctx, tx, claim)
	if err != nil || !found {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE main_agent_turn_privacy_fences SET state='blocked',blocked_reason=$6,
blocked_at=clock_timestamp(),updated_at=clock_timestamp() WHERE message_id=$1 AND service_instance_id=$2::uuid
 AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5 AND state='active'`, claim.Message.ID, claim.ServiceInstanceID,
		claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, string(reason)); err != nil {
		return false, fmt.Errorf("record interrupted main Agent privacy fence: %w", err)
	}
	stages, err := tx.Exec(ctx, `UPDATE main_agent_reply_stages SET state='blocked',blocked_reason=$6,
blocked_at=clock_timestamp(),updated_at=clock_timestamp() WHERE message_id=$1 AND service_instance_id=$2::uuid
 AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5 AND state IN ('staging','verified','delivering')`,
		claim.Message.ID, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, string(reason))
	if err != nil {
		return false, fmt.Errorf("record interrupted staged reply: %w", err)
	}
	return stages.RowsAffected() > 0, nil
}

func (s *Store) FailPrivacyBlockedConversationTurn(ctx context.Context, claim app.ConversationRouteClaim) (bool, error) {
	if ctx == nil || !domain.ValidServiceInstanceID(claim.ServiceInstanceID) || !domain.ValidMessageID(claim.Message.ID) ||
		!domain.ValidUserID(claim.Message.OwnerID) || !domain.ValidUserID(claim.Message.ActorID) ||
		!domain.ValidConversationID(claim.Message.ConversationID) || claim.LeaseOwner == "" || claim.LeaseVersion < 1 {
		return false, domain.InvalidArgument("conversation_privacy", "conversation route identity is invalid")
	}
	var failed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := requireConversationServiceInstance(ctx, tx, claim.ServiceInstanceID); err != nil {
			return err
		}
		if claim.Input.ProjectID != "" {
			var projectID string
			if err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id=$1 FOR SHARE`, claim.Input.ProjectID).Scan(&projectID); err != nil {
				return domain.NewError(domain.CodeConflict, "conversation project is unavailable")
			}
		}
		var conversationID string
		if err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 AND owner_id=$2
 AND project_id IS NOT DISTINCT FROM NULLIF($3,'') FOR UPDATE`, claim.Message.ConversationID,
			claim.Message.OwnerID, claim.Input.ProjectID).Scan(&conversationID); err != nil {
			return domain.NewError(domain.CodeConflict, "conversation is unavailable")
		}
		var metadata, authorization []byte
		var attempt int64
		err := tx.QueryRow(ctx, `SELECT r.request_metadata,r.authorization_snapshot,r.route_attempt
FROM conversation_message_routes r JOIN conversation_messages m ON m.id=r.message_id AND m.owner_id=r.owner_id
 AND m.actor_id=r.actor_id AND m.conversation_id=r.conversation_id
WHERE r.service_instance_id=$1::uuid AND r.message_id=$2 AND r.owner_id=$3 AND r.actor_id=$4 AND r.conversation_id=$5
 AND r.state='processing' AND r.lease_owner=$6 AND r.lease_version=$7 AND r.lease_expires_at>clock_timestamp()
 AND m.role='user' FOR UPDATE OF r`, claim.ServiceInstanceID, claim.Message.ID,
			claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, claim.LeaseOwner, claim.LeaseVersion).
			Scan(&metadata, &authorization, &attempt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "conversation route lease is no longer current")
		}
		if err != nil {
			return fmt.Errorf("lock interrupted conversation route: %w", err)
		}
		var input app.ConversationRoutingInput
		var auth task.Authorization
		if json.Unmarshal(metadata, &input) != nil || json.Unmarshal(authorization, &auth) != nil ||
			!reflect.DeepEqual(input, claim.Input) || !reflect.DeepEqual(auth, claim.Authorization) || attempt != claim.RouteAttempt {
			return domain.NewError(domain.CodeConflict, "conversation route identity changed")
		}
		blocked, err := conversationPrivacyContextBlockedInTx(ctx, tx, claim)
		if err != nil || !blocked {
			return err
		}
		stageBlocked, err := materializeMainAgentTurnPrivacyRevocationInTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		failureReason := "privacy_context_reset_required"
		if stageBlocked {
			failureReason = "partial_reply_interrupted"
		}
		result, err := tx.Exec(ctx, `UPDATE conversation_message_routes SET state='failed',failure_reason=$5,
lease_owner='',lease_expires_at=NULL,updated_at=clock_timestamp() WHERE service_instance_id=$1::uuid AND message_id=$2
 AND state='processing' AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at>clock_timestamp()`,
			claim.ServiceInstanceID, claim.Message.ID, claim.LeaseOwner, claim.LeaseVersion, failureReason)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "interrupted conversation status changed")
		}
		if err := releaseConversationMainAgentSessionLeaseInTx(ctx, tx, claim); err != nil {
			return err
		}
		if claim.Input.ResultReviewID != "" {
			if _, err := tx.Exec(ctx, `UPDATE conversation_result_batches SET state='failed',updated_at=clock_timestamp()
WHERE message_id=$1 AND trigger_message_id=$2 AND state='processing'`, claim.Input.ResultReviewID, claim.Message.ID); err != nil {
				return fmt.Errorf("fail interrupted result review: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE conversation_messages SET delivery_status='applied' WHERE id=$1`, claim.Message.ID); err != nil {
				return fmt.Errorf("close interrupted result review trigger: %w", err)
			}
		}
		if claim.Input.VariantOperationID != "" {
			if _, err := tx.Exec(ctx, `UPDATE conversation_message_variants SET state='failed',updated_at=clock_timestamp()
WHERE operation_id=$1 AND actor_id=$2 AND state IN ('accepted','running')`, claim.Input.VariantOperationID, claim.Message.ActorID); err != nil {
				return fmt.Errorf("fail interrupted conversation variant: %w", err)
			}
		}
		if err := syncConversationDuplicateMessages(ctx, tx, claim.Message.ID); err != nil {
			return err
		}
		if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
			ObjectType: "message", ObjectID: claim.Message.ID, Operation: "upsert", MutationID: claim.Message.ClientMessageID}); err != nil {
			return err
		}
		failed = true
		return nil
	})
	return failed, err
}

var _ app.ConversationPrivacyBlocker = (*Store)(nil)

// BlockMainAgentReplyDelivery records only a failure fact after a privacy or
// authorization fence fails. It never opens or returns staged content. The
// current route/session leases and the already admitted stage remain mandatory
// even when the original credential or project membership has been revoked.
func (s *Store) BlockMainAgentReplyDelivery(ctx context.Context, claim app.ConversationRouteClaim, stageID string,
	reason app.MainAgentReplyBlockReason) (bool, error) {
	if ctx == nil || claim.ExecutionVersion != app.ConversationRouteExecutionVersionMainAgent ||
		claim.ProgressContractVersion != 1 || !claim.MainAgentToolsEnabled ||
		!domain.ValidServiceInstanceID(claim.ServiceInstanceID) || !domain.ValidMessageID(claim.Message.ID) ||
		!domain.ValidUserID(claim.Message.OwnerID) || !domain.ValidUserID(claim.Message.ActorID) ||
		!domain.ValidConversationID(claim.Message.ConversationID) || claim.LeaseOwner == "" ||
		claim.LeaseVersion < 1 || claim.MainAgentSessionLeaseVersion < 1 || !reason.Valid() {
		return false, domain.InvalidArgument("main_agent_reply", "reply block identity is invalid")
	}
	var blocked bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := requireConversationServiceInstance(ctx, tx, claim.ServiceInstanceID); err != nil {
			return err
		}
		if claim.Input.ProjectID != "" {
			var projectID string
			if err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id=$1 FOR SHARE`, claim.Input.ProjectID).Scan(&projectID); err != nil {
				return domain.NewError(domain.CodeConflict, "reply project is unavailable")
			}
		}
		var conversationID string
		if err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 AND owner_id=$2
 AND project_id IS NOT DISTINCT FROM NULLIF($3,'') FOR UPDATE`, claim.Message.ConversationID,
			claim.Message.OwnerID, claim.Input.ProjectID).Scan(&conversationID); err != nil {
			return domain.NewError(domain.CodeConflict, "reply conversation is unavailable")
		}
		var metadata, authorization []byte
		var attempt int64
		err := tx.QueryRow(ctx, `SELECT r.request_metadata,r.authorization_snapshot,r.route_attempt
FROM conversation_message_routes r JOIN conversation_messages m ON m.id=r.message_id AND m.owner_id=r.owner_id
 AND m.actor_id=r.actor_id AND m.conversation_id=r.conversation_id
WHERE r.service_instance_id=$1::uuid AND r.message_id=$2 AND r.owner_id=$3 AND r.actor_id=$4 AND r.conversation_id=$5
 AND r.state='processing' AND r.lease_owner=$6 AND r.lease_version=$7 AND r.lease_expires_at>clock_timestamp()
 AND r.execution_version=2 AND r.main_agent_tools_enabled AND r.progress_contract_version=1
 AND m.role='user' AND m.delivery_status='pending' FOR UPDATE OF r`, claim.ServiceInstanceID, claim.Message.ID,
			claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, claim.LeaseOwner, claim.LeaseVersion).
			Scan(&metadata, &authorization, &attempt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "reply route lease is no longer current")
		}
		if err != nil {
			return fmt.Errorf("lock reply route failure fact: %w", err)
		}
		var input app.ConversationRoutingInput
		var auth task.Authorization
		if json.Unmarshal(metadata, &input) != nil || json.Unmarshal(authorization, &auth) != nil ||
			!reflect.DeepEqual(input, claim.Input) || !reflect.DeepEqual(auth, claim.Authorization) || attempt != claim.RouteAttempt {
			return domain.NewError(domain.CodeConflict, "reply route identity changed")
		}
		var activeMessageID, owner string
		var version int64
		var active bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(active_message_id,''),lease_owner,lease_version,
COALESCE(lease_expires_at>clock_timestamp(),false) FROM conversation_main_agent_session_leases
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 FOR UPDATE`,
			claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).
			Scan(&activeMessageID, &owner, &version, &active); err != nil || activeMessageID != claim.Message.ID ||
			owner != claim.LeaseOwner || version != claim.MainAgentSessionLeaseVersion || !active {
			return domain.NewError(domain.CodeConflict, "reply session lease is no longer current")
		}
		identity := app.ConversationMainAgentIdentityForClaim(claim)
		fence, err := tx.Exec(ctx, `UPDATE main_agent_turn_privacy_fences SET state='blocked',blocked_reason=$10,
blocked_at=clock_timestamp(),updated_at=clock_timestamp() WHERE message_id=$1 AND service_instance_id=$2::uuid
 AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5 AND session_id=$6 AND agent_id=$7 AND agent_generation=$8
 AND project_id IS NOT DISTINCT FROM NULLIF($9,'') AND state='active'`, claim.Message.ID, identity.ServiceInstanceID,
			identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID, identity.AgentID,
			identity.Generation, claim.Input.ProjectID, string(reason))
		if err != nil {
			return fmt.Errorf("block interrupted main Agent privacy fence: %w", err)
		}
		var blockedStageID string
		err = tx.QueryRow(ctx, `UPDATE main_agent_reply_stages SET state='blocked',blocked_reason=$12,blocked_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND message_id=$5
 AND session_id=$6 AND agent_id=$7 AND agent_generation=$8 AND authorization_version=$9
 AND project_id IS NOT DISTINCT FROM NULLIF($10,'')
 AND (($11='' AND state IN ('staging','verified','delivering')) OR (stage_id=$11 AND state IN ('staging','verified','delivering'))) RETURNING stage_id`,
			identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, claim.Message.ID,
			identity.SessionID, identity.AgentID, identity.Generation, claim.Authorization.Version, claim.Input.ProjectID, stageID, string(reason)).Scan(&blockedStageID)
		if errors.Is(err, pgx.ErrNoRows) && fence.RowsAffected() == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("block interrupted reply: %w", err)
		}
		failureReason := "privacy_context_reset_required"
		if blockedStageID != "" {
			failureReason = "partial_reply_interrupted"
		}
		result, err := tx.Exec(ctx, `UPDATE conversation_message_routes SET state='failed',failure_reason=$5,
lease_owner='',lease_expires_at=NULL,updated_at=clock_timestamp() WHERE service_instance_id=$1::uuid AND message_id=$2
 AND state='processing' AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at>clock_timestamp()`,
			claim.ServiceInstanceID, claim.Message.ID, claim.LeaseOwner, claim.LeaseVersion, failureReason)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "reply failure fact changed")
		}
		if err := releaseConversationMainAgentSessionLeaseInTx(ctx, tx, claim); err != nil {
			return err
		}
		if err := syncConversationDuplicateMessages(ctx, tx, claim.Message.ID); err != nil {
			return err
		}
		if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
			ObjectType: "message", ObjectID: claim.Message.ID, Operation: "upsert", MutationID: claim.Message.ClientMessageID}); err != nil {
			return err
		}
		blocked = true
		return nil
	})
	return blocked, err
}
