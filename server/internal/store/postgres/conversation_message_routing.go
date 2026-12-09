package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/project"
)

// AcceptConversationMessage serializes receipt with the conversation and project
// membership locks, so message order and idempotency commit in one transaction.
func (s *Store) AcceptConversationMessage(ctx context.Context, receipt app.ConversationMessageReceipt) (conversation.Message, bool, error) {
	message := receipt.Message
	if !domain.ValidMessageID(message.ID) || !domain.ValidConversationID(message.ConversationID) ||
		!domain.ValidUserID(message.OwnerID) || !domain.ValidUserID(message.ActorID) ||
		message.Role != conversation.RoleUser || message.TaskID != "" || len(receipt.RequestHash) != 32 || !domain.ValidServiceInstanceID(receipt.ServiceInstanceID) ||
		receipt.ClientID == "" || receipt.Authorization.Kind == "" || receipt.Authorization.Version < 1 {
		return conversation.Message{}, false, domain.InvalidArgument("message", "conversation receipt fields are invalid")
	}
	authorization, err := json.Marshal(receipt.Authorization)
	if err != nil {
		return conversation.Message{}, false, fmt.Errorf("encode conversation authorization: %w", err)
	}
	var result conversation.Message
	var replayed bool
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		return s.acceptConversationMessageInTx(ctx, tx, receipt, nil, authorization, &result, &replayed)
	})
	return result, replayed, err
}

func (s *Store) acceptConversationMessageInTx(ctx context.Context, tx pgx.Tx, receipt app.ConversationMessageReceipt,
	_ []byte, authorization []byte, result *conversation.Message, replayed *bool) error {
	message := receipt.Message
	if err := lockConversationReceiptScopeInTx(ctx, tx, receipt); err != nil {
		return err
	}
	value, requestHash, err := loadConversationReceipt(ctx, tx, message.ActorID, message.ConversationID, receipt.ClientID)
	if err == nil {
		if !bytes.Equal(requestHash, receipt.RequestHash) {
			return domain.NewError(domain.CodeIdempotencyConflict, "client message id was used for a different request")
		}
		*result, *replayed = value, true
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := captureConversationProjectWorkspaceSnapshot(ctx, tx, &receipt.Input, message.ActorID); err != nil {
		return err
	}
	metadata, err := json.Marshal(receipt.Input)
	if err != nil {
		return fmt.Errorf("encode conversation routing input: %w", err)
	}
	message.ModelID = receipt.Input.ModelID
	message.SourceKind = "conversation"
	message.DeliveryStatus = conversation.DeliveryPending
	if err := insertMessage(ctx, tx, message); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,
 previous_client_message_id,reference_task_id,request_hash,request_metadata,authorization_snapshot,execution_version,main_agent_tools_enabled)
SELECT instance_id,$1,$2,$3,$4,$5,NULLIF($6,''),NULLIF($7,''),$8,$9::jsonb,$10::jsonb,$11,true
FROM service_identity WHERE singleton=true`, message.OwnerID, message.ActorID, message.ConversationID,
		message.ID, receipt.ClientID, receipt.Input.PreviousClientMessageID, receipt.Input.ReferenceTaskID,
		receipt.RequestHash, metadata, authorization, app.ConversationRouteExecutionVersionMainAgent)
	if err != nil {
		return fmt.Errorf("insert conversation routing receipt: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE conversations SET updated_at=clock_timestamp() WHERE id=$1 AND owner_id=$2`,
		message.ConversationID, message.OwnerID); err != nil {
		return fmt.Errorf("touch conversation after receipt: %w", err)
	}
	if err := recordAccountObjectChanges(ctx, tx,
		accountObjectChange{OwnerID: message.OwnerID, ObjectType: "conversation", ObjectID: message.ConversationID, Operation: "upsert", MutationID: receipt.ClientID},
		accountObjectChange{OwnerID: message.OwnerID, ObjectType: "message", ObjectID: message.ID, Operation: "upsert", MutationID: receipt.ClientID},
	); err != nil {
		return err
	}
	*result, _, err = loadConversationReceipt(ctx, tx, message.ActorID, message.ConversationID, receipt.ClientID)
	return err
}

// captureConversationProjectWorkspaceSnapshot records the project resource and
// Workspace state under the same locks that serialize receipt acceptance. The
// caller-provided owner and resource version are never trusted. Existing
// revision/digest values are retained so an already stale internal snapshot
// remains fail-closed when the route is applied; ordinary App submissions do
// not provide these values and receive the current snapshot here.
func captureConversationProjectWorkspaceSnapshot(ctx context.Context, tx pgx.Tx, input *app.ConversationRoutingInput, actorID string) error {
	input.WorkspaceOwnerID = ""
	input.WorkspaceProjectResourceVersion = nil
	if input.ProjectID == "" {
		return nil
	}
	if input.WorkspaceID == "" {
		input.WorkspaceInputRevision = nil
		input.WorkspaceContextDigest = nil
		return nil
	}

	ownerID, resourceVersion, err := lockProjectTaskWorkspaceAccess(contextWithoutProjectWorkspacePermit(ctx), tx,
		input.ProjectID, actorID, input.WorkspaceID, false)
	if err != nil {
		input.WorkspaceInputRevision = nil
		input.WorkspaceContextDigest = nil
		if domain.CodeOf(err) == domain.CodeInternal {
			return err
		}
		// A regular conversation can still be received when the selected
		// Workspace is unavailable. A later file-delivery route will reject
		// the missing snapshot rather than treating the selection as access.
		return nil
	}

	var currentOwnerID, state string
	var revision int64
	var deleted bool
	err = tx.QueryRow(ctx, `SELECT owner_id,state,revision,deleted_at IS NOT NULL
FROM workspaces WHERE id=$1 FOR SHARE`, input.WorkspaceID).Scan(&currentOwnerID, &state, &revision, &deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		input.WorkspaceInputRevision = nil
		input.WorkspaceContextDigest = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock project Workspace for conversation receipt: %w", err)
	}
	if currentOwnerID != ownerID || state != "ready" || deleted {
		input.WorkspaceInputRevision = nil
		input.WorkspaceContextDigest = nil
		return nil
	}

	input.WorkspaceOwnerID = ownerID
	version := resourceVersion
	input.WorkspaceProjectResourceVersion = &version
	if input.WorkspaceInputRevision == nil && len(input.WorkspaceContextDigest) == 0 {
		digest, err := conversationRouteWorkspaceManifestDigest(ctx, tx, input.WorkspaceID, revision)
		if err != nil {
			return fmt.Errorf("capture project Workspace manifest for conversation receipt: %w", err)
		}
		input.WorkspaceInputRevision = &revision
		input.WorkspaceContextDigest = digest
	}
	return nil
}

// Conversation receipt and route acceptance must hold the current database
// authorization locks; a Task-scoped execution permit is not applicable here.
func contextWithoutProjectWorkspacePermit(ctx context.Context) context.Context {
	return context.WithValue(ctx, workspaceMutationPermitKey{}, (*workspaceMutationPermit)(nil))
}

func lockConversationReceiptScopeInTx(ctx context.Context, tx pgx.Tx, receipt app.ConversationMessageReceipt) error {
	message := receipt.Message
	if err := requireConversationServiceInstance(ctx, tx, receipt.ServiceInstanceID); err != nil {
		return err
	}
	if receipt.Input.ProjectID != "" {
		// Receipt acceptance only reads project membership. Shared row locks keep
		// the authorization decision stable against revocation while allowing
		// different members and conversations in the same project to submit in
		// parallel. The conversation row below remains the per-conversation
		// serialization point for message ordering.
		if _, _, err := lockProjectForActorInTx(ctx, tx, message.ActorID, receipt.Input.ProjectID, project.RoleMember, false); err != nil {
			return err
		}
		value, err := loadProjectConversationForActorInTx(ctx, tx, message.ActorID, receipt.Input.ProjectID, message.ConversationID, true)
		if err != nil {
			return err
		}
		if value.OwnerID != message.OwnerID {
			return domain.NewError(domain.CodeNotFound, "conversation not found")
		}
	} else {
		if message.ActorID != message.OwnerID {
			return domain.NewError(domain.CodeNotFound, "conversation not found")
		}
		var lockedID string
		err := tx.QueryRow(ctx, `SELECT id FROM conversations
WHERE id=$1 AND owner_id=$2 AND project_id IS NULL FOR UPDATE`, message.ConversationID, message.OwnerID).Scan(&lockedID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "conversation not found")
		}
		if err != nil {
			return fmt.Errorf("lock conversation for receipt: %w", err)
		}
	}
	return nil
}

func requireConversationServiceInstance(ctx context.Context, tx pgx.Tx, expected string) error {
	if !domain.ValidServiceInstanceID(expected) {
		return domain.InvalidArgument("service_instance_id", "service instance id is invalid")
	}
	var actual string
	if err := tx.QueryRow(ctx, `SELECT instance_id::text FROM service_identity WHERE singleton=true FOR SHARE`).Scan(&actual); err != nil {
		return fmt.Errorf("lock service instance identity: %w", err)
	}
	if actual != expected {
		return domain.NewError(domain.CodeConflict, "service instance has changed")
	}
	return nil
}

func loadConversationReceipt(ctx context.Context, tx pgx.Tx, actorID, conversationID, clientID string) (conversation.Message, []byte, error) {
	var value conversation.Message
	var role, delivery, routing, instanceID, routingFailure, projectID string
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT m.id,m.conversation_id,m.owner_id,m.actor_id,m.role,m.content,
COALESCE(m.task_id,''),m.model_id,m.sequence,
CASE WHEN r.duplicate_of_message_id IS NOT NULL THEN original_message.delivery_status ELSE m.delivery_status END,
m.created_at,r.client_message_id,CASE WHEN COALESCE(original_route.state,r.state)='processing' AND COALESCE(original_route.cancel_requested_at,r.cancel_requested_at) IS NOT NULL THEN 'cancel_requested' ELSE COALESCE(original_route.state,r.state) END,r.request_hash,r.service_instance_id::text,
COALESCE(original_route.failure_reason,r.failure_reason),COALESCE(c.project_id,''),COALESCE(r.request_metadata->>'response_mode','short'),
COALESCE(r.agent_acknowledged,false),
COALESCE(r.duplicate_of_message_id,''),COALESCE(original_message.task_id,'')
FROM conversation_message_routes r
JOIN service_identity i ON i.instance_id=r.service_instance_id AND i.singleton=true
JOIN conversation_messages m ON m.id=r.message_id AND m.owner_id=r.owner_id AND m.conversation_id=r.conversation_id
JOIN conversations c ON c.id=m.conversation_id AND c.owner_id=m.owner_id
LEFT JOIN conversation_message_routes original_route ON original_route.service_instance_id=r.service_instance_id
 AND original_route.owner_id=r.owner_id AND original_route.actor_id=r.actor_id AND original_route.conversation_id=r.conversation_id
 AND original_route.message_id=r.duplicate_of_message_id
LEFT JOIN conversation_messages original_message ON original_message.id=original_route.message_id
WHERE r.actor_id=$1 AND r.conversation_id=$2 AND r.client_message_id=$3`, actorID, conversationID, clientID).Scan(
		&value.ID, &value.ConversationID, &value.OwnerID, &value.ActorID, &role, &value.Content, &value.TaskID,
		&value.ModelID, &value.Sequence, &delivery, &value.CreatedAt, &value.ClientMessageID, &routing, &hash, &instanceID, &routingFailure, &projectID,
		&value.ResponseMode, &value.AgentAcknowledged, &value.DuplicateOfMessageID, &value.RelatedTaskID)
	if err != nil {
		return conversation.Message{}, nil, err
	}
	value.Role = conversation.Role(role)
	value.DeliveryStatus = conversation.DeliveryStatus(delivery)
	value.RoutingStatus = conversation.RoutingStatus(routing)
	value.RoutingFailureReason = conversation.RoutingFailureReason(routingFailure)
	if projectID != "" {
		value.AttachmentIDs, err = loadProjectMessageAttachmentIDsInTx(ctx, tx, instanceID, projectID, value.OwnerID, value.ActorID, value.ConversationID, value.ID)
	} else {
		value.AttachmentIDs, err = loadHistoryMessageAttachmentIDs(ctx, tx, instanceID, value.OwnerID, value.ConversationID, value.ID)
	}
	if err != nil {
		return conversation.Message{}, nil, err
	}
	return value, hash, nil
}

// FindConversationMessageByClientID only reconciles the caller's own message
// and rechecks project membership in the same query as the lookup.
func (s *Store) FindConversationMessageByClientID(ctx context.Context, actorID, projectID, conversationID, clientID, instanceID string) (conversation.Message, bool, error) {
	var value conversation.Message
	var role, delivery, routing, routingFailure, responseMode string
	var internalToolName, internalTaskStatus, internalStepStatus string
	var internalDispatched, internalUnknown bool
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := requireConversationServiceInstance(ctx, tx, instanceID); err != nil {
			return err
		}
		if projectID != "" {
			if _, _, err := lockProjectForActorInTx(ctx, tx, actorID, projectID, project.RoleMember, false); err != nil {
				return err
			}
		}
		err := tx.QueryRow(ctx, `SELECT m.id,m.conversation_id,m.owner_id,m.actor_id,m.role,m.content,
CASE WHEN EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls hidden WHERE hidden.task_id=m.task_id)
 THEN '' ELSE COALESCE(m.task_id,'') END,m.model_id,m.sequence,
CASE WHEN r.duplicate_of_message_id IS NOT NULL THEN original_message.delivery_status ELSE m.delivery_status END,
m.created_at,r.client_message_id,COALESCE(r.duplicate_of_message_id,''),
CASE WHEN EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls hidden WHERE hidden.task_id=original_message.task_id)
 THEN '' ELSE COALESCE(original_message.task_id,'') END,
CASE WHEN COALESCE(original_route.state,r.state)='processing' AND COALESCE(original_route.cancel_requested_at,r.cancel_requested_at) IS NOT NULL THEN 'cancel_requested' ELSE COALESCE(original_route.state,r.state) END,COALESCE(original_route.failure_reason,r.failure_reason),COALESCE(r.request_metadata->>'response_mode','short'),
COALESCE(r.agent_acknowledged,false),
CASE WHEN internal_task.id IS NOT NULL THEN internal_tool.tool_name ELSE '' END,
COALESCE(internal_task.status,''),COALESCE(internal_step.status,''),
EXISTS (SELECT 1 FROM task_mcp_connector_operations op WHERE op.task_id=internal_task.id
 AND op.status IN ('dispatched','unknown','succeeded','failed')),
EXISTS (SELECT 1 FROM task_mcp_connector_operations op WHERE op.task_id=internal_task.id AND op.status='unknown')
FROM conversation_message_routes r
JOIN service_identity i ON i.instance_id=r.service_instance_id AND i.singleton=true
JOIN conversation_messages m ON m.id=r.message_id AND m.owner_id=r.owner_id AND m.conversation_id=r.conversation_id
JOIN conversations c ON c.id=m.conversation_id AND c.owner_id=m.owner_id
LEFT JOIN conversation_message_routes original_route ON original_route.service_instance_id=r.service_instance_id
 AND original_route.owner_id=r.owner_id AND original_route.actor_id=r.actor_id AND original_route.conversation_id=r.conversation_id
 AND original_route.message_id=r.duplicate_of_message_id
LEFT JOIN conversation_messages original_message ON original_message.id=original_route.message_id
LEFT JOIN conversation_route_internal_tool_calls internal_tool ON internal_tool.message_id=m.id
 AND internal_tool.owner_id=m.owner_id AND m.actor_id=$1 AND m.role='user'
LEFT JOIN tasks internal_task ON internal_task.id=internal_tool.task_id AND internal_task.owner_id=m.owner_id
 AND internal_task.initiator_id=m.actor_id AND internal_task.conversation_id=m.conversation_id
 AND internal_task.project_id IS NOT DISTINCT FROM c.project_id
LEFT JOIN task_steps internal_step ON internal_step.task_id=internal_task.id AND internal_step.id=internal_task.current_step AND internal_step.kind='tool'
JOIN users u ON u.id=$1 AND u.status='approved'
WHERE r.actor_id=$1 AND r.conversation_id=$3 AND r.client_message_id=$4 AND c.archived_at IS NULL
  AND (($2='' AND c.project_id IS NULL AND c.owner_id=$1) OR
       ($2<>'' AND c.project_id=$2 AND EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id=$2 AND pm.user_id=$1)))`,
			actorID, projectID, conversationID, clientID).Scan(&value.ID, &value.ConversationID, &value.OwnerID,
			&value.ActorID, &role, &value.Content, &value.TaskID, &value.ModelID, &value.Sequence, &delivery,
			&value.CreatedAt, &value.ClientMessageID, &value.DuplicateOfMessageID, &value.RelatedTaskID, &routing, &routingFailure, &responseMode,
			&value.AgentAcknowledged, &internalToolName, &internalTaskStatus, &internalStepStatus, &internalDispatched, &internalUnknown)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("find conversation receipt: %w", err)
		}
		if projectID != "" {
			value.AttachmentIDs, err = loadProjectMessageAttachmentIDsInTx(ctx, tx, instanceID, projectID, value.OwnerID, value.ActorID, value.ConversationID, value.ID)
		} else {
			value.AttachmentIDs, err = loadHistoryMessageAttachmentIDs(ctx, tx, instanceID, value.OwnerID, value.ConversationID, value.ID)
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return conversation.Message{}, false, err
	}
	if !found {
		return conversation.Message{}, false, nil
	}
	value.Role = conversation.Role(role)
	value.DeliveryStatus = conversation.DeliveryStatus(delivery)
	value.RoutingStatus = conversation.RoutingStatus(routing)
	value.RoutingFailureReason = conversation.RoutingFailureReason(routingFailure)
	value.ResponseMode = responseMode
	value.ToolActivity = conversationToolActivity(internalToolName, internalTaskStatus, internalStepStatus, internalDispatched, internalUnknown)
	return value, found, nil
}
