package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

// The first bounded set of same-scope receipts defines a root's collection
// window. A pending child may still resolve as independent work or a reply.
const conversationRouteAggregationProgressSQL = `SELECT count(*) AS candidate_count,
count(*) FILTER (WHERE (candidate.state IN ('pending','processing','failed') AND candidate.aggregation_state='open')
 OR candidate.state='waiting_user') AS unresolved_count,
count(*) FILTER (WHERE (candidate.state='failed' AND candidate.aggregation_state='open')
 OR candidate.state='waiting_user') AS attention_count,
count(*) FILTER (WHERE candidate.state='waiting_user') AS clarification_count
FROM (
 SELECT child.state,child.aggregation_state FROM conversation_message_routes child
 JOIN conversation_messages message ON message.id=child.message_id AND message.owner_id=child.owner_id
  AND message.actor_id=child.actor_id AND message.conversation_id=child.conversation_id
 WHERE child.service_instance_id=r.service_instance_id AND child.owner_id=r.owner_id AND child.actor_id=r.actor_id
  AND child.conversation_id=r.conversation_id AND message.sequence>m.sequence
  AND child.aggregation_started_at>=r.aggregation_started_at AND child.aggregation_started_at<=r.aggregation_deadline
  AND (child.request_metadata-'previous_client_message_id')=(r.request_metadata-'previous_client_message_id')
  AND child.authorization_snapshot=r.authorization_snapshot
 ORDER BY message.sequence LIMIT $1
) candidate`

type conversationAggregationProgress struct {
	candidates, unresolved, attention, clarification int64
	deadlinePassed, waitExpired                      bool
}

func conversationRouteAggregationProgress(ctx context.Context, tx pgx.Tx, messageID string) (conversationAggregationProgress, error) {
	var result conversationAggregationProgress
	err := tx.QueryRow(ctx, `SELECT progress.candidate_count,progress.unresolved_count,progress.attention_count,progress.clarification_count,
r.aggregation_deadline<=clock_timestamp(),r.aggregation_deadline+($3::bigint*interval '1 second')<=clock_timestamp()
FROM conversation_message_routes r
JOIN conversation_messages m ON m.id=r.message_id
JOIN LATERAL (`+conversationRouteAggregationProgressSQL+`) progress ON true WHERE r.message_id=$2`,
		app.MaxConversationRouteAggregateMessages, messageID, int64(app.ConversationRouteAggregationMaxWait/time.Second)).
		Scan(&result.candidates, &result.unresolved, &result.attention, &result.clarification, &result.deadlinePassed, &result.waitExpired)
	if err != nil {
		return conversationAggregationProgress{}, fmt.Errorf("read conversation aggregation progress: %w", err)
	}
	return result, nil
}

// ClaimConversationRoute locks and leases one pending or expired routing row.
func (s *Store) ClaimConversationRoute(ctx context.Context, workerID string, duration time.Duration) (app.ConversationRouteClaim, bool, error) {
	if strings.TrimSpace(workerID) != workerID || workerID == "" || len(workerID) > 128 ||
		duration < time.Second || duration > 5*time.Minute || duration%time.Second != 0 {
		return app.ConversationRouteClaim{}, false, domain.InvalidArgument("route_lease", "routing lease is invalid")
	}
	var claim app.ConversationRouteClaim
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var metadata, authorization []byte
		var role, delivery, sourceKind string
		err := tx.QueryRow(ctx, `SELECT m.id,m.conversation_id,m.owner_id,m.actor_id,m.role,m.content,
COALESCE(m.task_id,''),m.model_id,m.sequence,m.delivery_status,m.created_at,
m.source_kind,r.service_instance_id::text,r.client_message_id,r.request_metadata,r.authorization_snapshot,
r.execution_version,r.main_agent_tools_enabled,r.progress_contract_version,r.route_attempt,
r.aggregation_started_at,r.aggregation_deadline,r.aggregation_state
FROM conversation_message_routes r
JOIN service_identity i ON i.instance_id=r.service_instance_id AND i.singleton=true
JOIN conversation_messages m ON m.id=r.message_id AND m.owner_id=r.owner_id AND m.conversation_id=r.conversation_id
LEFT JOIN LATERAL (`+conversationRouteAggregationProgressSQL+`) progress ON r.aggregation_state='waiting'
WHERE (r.state='pending' OR (r.state='processing' AND r.lease_expires_at<=clock_timestamp()))
  AND r.available_after<=clock_timestamp()
  AND (r.aggregation_state<>'waiting' OR (
    (r.aggregation_deadline<=clock_timestamp() OR progress.candidate_count>=$1)
    AND (progress.unresolved_count=0 OR progress.attention_count>0
      OR r.aggregation_deadline+($2::bigint*interval '1 second')<=clock_timestamp())
  ))
  AND NOT EXISTS (
    SELECT 1 FROM jsonb_array_elements_text(COALESCE(r.request_metadata->'client_attachment_ids','[]'::jsonb)) AS expected(client_id)
    WHERE NOT (
      (COALESCE(r.request_metadata->>'project_id','')='' AND EXISTS (
        SELECT 1 FROM conversation_attachment_slots slot
        WHERE slot.message_id=r.message_id AND slot.client_attachment_id=expected.client_id
          AND slot.service_instance_id=r.service_instance_id AND slot.owner_id=r.owner_id
      )) OR
      (COALESCE(r.request_metadata->>'project_id','')<>'' AND EXISTS (
        SELECT 1 FROM project_conversation_attachments attachment
        WHERE attachment.message_id=r.message_id AND attachment.client_attachment_id=expected.client_id
          AND attachment.service_instance_id=r.service_instance_id AND attachment.project_id=r.request_metadata->>'project_id'
          AND attachment.owner_id=r.owner_id AND attachment.actor_id=r.actor_id
          AND attachment.conversation_id=r.conversation_id AND attachment.state='committed'
          AND attachment.derivative_state IN ('none','completed','skipped')
      ))
    )
  )
  AND NOT EXISTS (
    SELECT 1 FROM conversation_main_agent_session_leases session_lease
    WHERE session_lease.service_instance_id=r.service_instance_id AND session_lease.owner_id=r.owner_id
      AND session_lease.actor_id=r.actor_id AND session_lease.conversation_id=r.conversation_id
      AND r.execution_version=2
      AND session_lease.lease_expires_at>clock_timestamp()
  )
ORDER BY r.created_at,r.message_id FOR UPDATE OF r SKIP LOCKED LIMIT 1`,
			app.MaxConversationRouteAggregateMessages, int64(app.ConversationRouteAggregationMaxWait/time.Second)).Scan(
			&claim.Message.ID, &claim.Message.ConversationID, &claim.Message.OwnerID, &claim.Message.ActorID, &role,
			&claim.Message.Content, &claim.Message.TaskID, &claim.Message.ModelID, &claim.Message.Sequence,
			&delivery, &claim.Message.CreatedAt, &sourceKind, &claim.ServiceInstanceID, &claim.Message.ClientMessageID, &metadata, &authorization,
			&claim.ExecutionVersion, &claim.MainAgentToolsEnabled, &claim.ProgressContractVersion, &claim.RouteAttempt, &claim.AggregationStartedAt, &claim.AggregationDeadline, &claim.AggregationState)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim conversation route: %w", err)
		}
		if err := json.Unmarshal(metadata, &claim.Input); err != nil {
			return fmt.Errorf("decode conversation routing input: %w", err)
		}
		if err := json.Unmarshal(authorization, &claim.Authorization); err != nil {
			return fmt.Errorf("decode conversation routing authorization: %w", err)
		}
		blocked, err := conversationPrivacyContextBlockedInTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		if blocked {
			// Selection already holds the route row. NOWAIT avoids reversing the
			// normal project/conversation-to-route lock order under contention.
			if claim.Input.ProjectID != "" {
				var projectID string
				if err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id=$1 FOR SHARE NOWAIT`, claim.Input.ProjectID).Scan(&projectID); err != nil {
					return fmt.Errorf("lock interrupted conversation project: %w", err)
				}
			}
			var conversationID string
			if err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 AND owner_id=$2 FOR UPDATE NOWAIT`,
				claim.Message.ConversationID, claim.Message.OwnerID).Scan(&conversationID); err != nil {
				return fmt.Errorf("lock interrupted conversation: %w", err)
			}
			stageBlocked, err := materializeMainAgentTurnPrivacyRevocationInTx(ctx, tx, claim)
			if err != nil {
				return err
			}
			failureReason := "privacy_context_reset_required"
			if stageBlocked {
				failureReason = "partial_reply_interrupted"
			}
			result, err := tx.Exec(ctx, `UPDATE conversation_message_routes SET state='failed',
failure_reason=$6,lease_owner='',lease_expires_at=NULL,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND message_id=$2 AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5
 AND (state='pending' OR (state='processing' AND lease_expires_at<=clock_timestamp()))`, claim.ServiceInstanceID,
				claim.Message.ID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, failureReason)
			if err != nil || result.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "interrupted conversation route changed")
			}
			if _, err := tx.Exec(ctx, `UPDATE conversation_main_agent_session_leases SET active_message_id=NULL,
lease_owner='',lease_expires_at=NULL,updated_at=clock_timestamp() WHERE service_instance_id=$1::uuid
 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND active_message_id=$5
 AND lease_expires_at<=clock_timestamp()`, claim.ServiceInstanceID, claim.Message.OwnerID,
				claim.Message.ActorID, claim.Message.ConversationID, claim.Message.ID); err != nil {
				return fmt.Errorf("release interrupted conversation session lease: %w", err)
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
			return recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
				ObjectType: "message", ObjectID: claim.Message.ID, Operation: "upsert", MutationID: claim.Message.ClientMessageID})
		}
		leaseSeconds := int64(duration / time.Second)
		if claim.Input.ResponseMode == app.ConversationResponseLongForm && leaseSeconds < int64((app.ConversationLongReplyTimeout+time.Minute)/time.Second) {
			leaseSeconds = int64((app.ConversationLongReplyTimeout + time.Minute) / time.Second)
		}
		if claim.ExecutionVersion == app.ConversationRouteExecutionVersionMainAgent {
			_, err = tx.Exec(ctx, `INSERT INTO conversation_main_agent_session_leases
(service_instance_id,owner_id,actor_id,conversation_id)
VALUES ($1::uuid,$2,$3,$4) ON CONFLICT DO NOTHING`, claim.ServiceInstanceID, claim.Message.OwnerID,
				claim.Message.ActorID, claim.Message.ConversationID)
			if err != nil {
				return fmt.Errorf("create main Agent session lease: %w", err)
			}
			var activeMessageID string
			var activeLease bool
			var sessionGeneration int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(active_message_id,''),COALESCE(lease_expires_at>clock_timestamp(),false),session_generation
FROM conversation_main_agent_session_leases
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4
FOR UPDATE`, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).
				Scan(&activeMessageID, &activeLease, &sessionGeneration); err != nil {
				return fmt.Errorf("lock main Agent session lease: %w", err)
			}
			if sessionGeneration < 1 {
				return domain.NewError(domain.CodeInvalidState, "main Agent session generation is invalid")
			}
			claim.MainAgentSessionGeneration = sessionGeneration
			if activeMessageID != "" && activeLease {
				return nil
			}
		}
		err = tx.QueryRow(ctx, `UPDATE conversation_message_routes
SET state='processing',lease_owner=$2,lease_version=lease_version+1,
    lease_expires_at=clock_timestamp()+($3::bigint * interval '1 second'),updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND message_id=$4 RETURNING lease_version,lease_expires_at`,
			claim.ServiceInstanceID, workerID, leaseSeconds, claim.Message.ID).
			Scan(&claim.LeaseVersion, &claim.LeaseExpiresAt)
		if err != nil {
			return fmt.Errorf("lease conversation route: %w", err)
		}
		claim.LeaseOwner = workerID
		if claim.ExecutionVersion == app.ConversationRouteExecutionVersionMainAgent {
			if err := tx.QueryRow(ctx, `UPDATE conversation_main_agent_session_leases
SET active_message_id=$5,lease_owner=$6,lease_version=lease_version+1,lease_expires_at=$7,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4
RETURNING lease_version`, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID,
				claim.Message.ConversationID, claim.Message.ID, workerID, claim.LeaseExpiresAt).Scan(&claim.MainAgentSessionLeaseVersion); err != nil {
				return fmt.Errorf("lease main Agent conversation session: %w", err)
			}
		}
		claim.Message.Role = conversation.Role(role)
		claim.Message.SourceKind = sourceKind
		claim.Message.DeliveryStatus = conversation.DeliveryStatus(delivery)
		claim.Message.RoutingStatus = conversation.RoutingProcessing
		if err := syncConversationDuplicateMessages(ctx, tx, claim.Message.ID); err != nil {
			return err
		}
		if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
			ObjectType: "message", ObjectID: claim.Message.ID, Operation: "upsert", MutationID: claim.Message.ClientMessageID}); err != nil {
			return err
		}
		found = true
		return nil
	})
	return claim, found, err
}

// ReleaseConversationRoute cannot release a lease that another worker claimed.
func (s *Store) ReleaseConversationRoute(ctx context.Context, claim app.ConversationRouteClaim) error {
	if !domain.ValidMessageID(claim.Message.ID) || !domain.ValidServiceInstanceID(claim.ServiceInstanceID) ||
		claim.LeaseOwner == "" || claim.LeaseVersion < 1 {
		return domain.InvalidArgument("route_lease", "routing lease is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		result, err := tx.Exec(ctx, `UPDATE conversation_message_routes
SET state='pending',lease_owner='',lease_expires_at=NULL,available_after=clock_timestamp(),updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND message_id=$2 AND state='processing'
  AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at>clock_timestamp()
  AND owner_id=$5 AND actor_id=$6 AND conversation_id=$7
  AND EXISTS (SELECT 1 FROM service_identity i WHERE i.singleton=true AND i.instance_id=service_instance_id)`,
			claim.ServiceInstanceID, claim.Message.ID, claim.LeaseOwner, claim.LeaseVersion,
			claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID)
		if err != nil {
			return fmt.Errorf("release conversation route: %w", err)
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "routing lease is no longer current")
		}
		if err := releaseConversationMainAgentSessionLeaseInTx(ctx, tx, claim); err != nil {
			return err
		}
		if err := syncConversationDuplicateMessages(ctx, tx, claim.Message.ID); err != nil {
			return err
		}
		return recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
			ObjectType: "message", ObjectID: claim.Message.ID, Operation: "upsert", MutationID: claim.Message.ClientMessageID})
	})
}

// DeferConversationRoute releases only the current lease and gives other
// messages a chance to route while a predecessor is not yet available.
func (s *Store) DeferConversationRoute(ctx context.Context, claim app.ConversationRouteClaim, delay time.Duration) error {
	if !domain.ValidMessageID(claim.Message.ID) || !domain.ValidServiceInstanceID(claim.ServiceInstanceID) ||
		claim.LeaseOwner == "" || claim.LeaseVersion < 1 || delay < time.Second || delay > 5*time.Minute || delay%time.Second != 0 {
		return domain.InvalidArgument("route_lease", "routing deferral is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		result, err := tx.Exec(ctx, `UPDATE conversation_message_routes
SET state='pending',lease_owner='',lease_expires_at=NULL,
    available_after=clock_timestamp()+($5::bigint * interval '1 second'),updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND message_id=$2 AND state='processing'
  AND lease_owner=$3 AND lease_version=$4 AND lease_expires_at>clock_timestamp()
  AND owner_id=$6 AND actor_id=$7 AND conversation_id=$8
  AND EXISTS (SELECT 1 FROM service_identity i WHERE i.singleton=true AND i.instance_id=service_instance_id)`,
			claim.ServiceInstanceID, claim.Message.ID, claim.LeaseOwner, claim.LeaseVersion, int64(delay/time.Second),
			claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID)
		if err != nil {
			return fmt.Errorf("defer conversation route: %w", err)
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "routing lease is no longer current")
		}
		if err := releaseConversationMainAgentSessionLeaseInTx(ctx, tx, claim); err != nil {
			return err
		}
		if err := syncConversationDuplicateMessages(ctx, tx, claim.Message.ID); err != nil {
			return err
		}
		return recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
			ObjectType: "message", ObjectID: claim.Message.ID, Operation: "upsert", MutationID: claim.Message.ClientMessageID})
	})
}
