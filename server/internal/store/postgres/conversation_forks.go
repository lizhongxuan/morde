package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/project"
	"morde/server/internal/store/postgres/sqlcgen"
)

const (
	conversationForkSourceKind    = "conversation_fork_context"
	conversationForkOutputMarker  = "[分支历史回复已保护]"
	conversationForkOutputAADHead = "morde/conversation-fork-message/v1\n"
)

type conversationForkAnchorReader interface {
	GetConversationForkAnchorSequence(context.Context, string, string, string, string) (int64, error)
}

// GetConversationForkAnchorSequence returns the sequence of a message the
// actor can currently read. Project role and source conversation access are
// checked in the same read transaction.
func (s *Store) GetConversationForkAnchorSequence(ctx context.Context, actorID, projectID, conversationID, messageID string) (int64, error) {
	if !domain.ValidUserID(actorID) || !domain.ValidConversationID(conversationID) || !domain.ValidMessageID(messageID) ||
		(projectID != "" && !project.ValidID(projectID)) {
		return 0, domain.NewError(domain.CodeNotFound, "conversation message not found")
	}
	var sequence int64
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if projectID != "" {
			if _, _, err := lockProjectForActorInTx(ctx, tx, actorID, projectID, project.RoleMember, false); err != nil {
				return err
			}
			err := tx.QueryRow(ctx, `SELECT m.sequence FROM conversations c
JOIN conversation_messages m ON m.conversation_id=c.id AND m.owner_id=c.owner_id
WHERE c.id=$1 AND c.project_id=$2 AND c.archived_at IS NULL AND m.id=$3
 AND m.source_kind NOT IN ('task_result_review','conversation_variant_input')`, conversationID, projectID, messageID).Scan(&sequence)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "conversation message not found")
			}
			if err != nil {
				return fmt.Errorf("read project conversation fork anchor: %w", err)
			}
			return nil
		}
		err := tx.QueryRow(ctx, `SELECT m.sequence FROM conversations c
JOIN conversation_messages m ON m.conversation_id=c.id AND m.owner_id=c.owner_id
WHERE c.id=$1 AND c.owner_id=$2 AND c.project_id IS NULL AND c.archived_at IS NULL AND m.id=$3
 AND m.source_kind NOT IN ('task_result_review','conversation_variant_input')`, conversationID, actorID, messageID).Scan(&sequence)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "conversation message not found")
		}
		if err != nil {
			return fmt.Errorf("read conversation fork anchor: %w", err)
		}
		return nil
	})
	return sequence, err
}

// CreateConversationFork creates the branch, source relation and bounded
// text snapshot atomically. It deliberately writes no Task, route, approval,
// wait, attachment, or external-operation rows.
func (s *Store) CreateConversationFork(ctx context.Context, command app.CreateConversationForkStoreCommand) (app.ConversationForkRecord, bool, error) {
	if err := validateConversation(command.Branch); err != nil {
		return app.ConversationForkRecord{}, false, err
	}
	actorID := command.Idempotency.OwnerID
	if !domain.ValidUserID(actorID) || command.Branch.OwnerID != actorID || command.Branch.ProjectID != command.Source.ProjectID ||
		!domain.ValidConversationID(command.Source.ID) || !domain.ValidUserID(command.Source.OwnerID) ||
		!domain.ValidMessageID(command.AnchorMessageID) || !domain.ValidMessageID(command.AnchorVariantGroupID) ||
		command.AnchorVariantVersion < 1 || command.AnchorSequence < 1 ||
		command.Idempotency.Operation != "conversation.fork" || len(command.Messages) == 0 {
		return app.ConversationForkRecord{}, false, domain.InvalidArgument("conversation_fork", "conversation fork identity is invalid")
	}
	if command.Source.ProjectID != "" && !project.ValidID(command.Source.ProjectID) ||
		(command.ServiceInstanceID != "" && !domain.ValidServiceInstanceID(command.ServiceInstanceID)) {
		return app.ConversationForkRecord{}, false, domain.InvalidArgument("conversation_fork", "conversation fork scope is invalid")
	}
	if err := validateForkSnapshots(command); err != nil {
		return app.ConversationForkRecord{}, false, err
	}
	var result app.ConversationForkRecord
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		serviceID := command.ServiceInstanceID
		if command.ServiceInstanceID != "" {
			if err := requireConversationServiceInstance(ctx, tx, command.ServiceInstanceID); err != nil {
				return err
			}
		} else if err := tx.QueryRow(ctx, `SELECT instance_id::text FROM service_identity WHERE singleton=true FOR SHARE`).Scan(&serviceID); err != nil {
			return fmt.Errorf("read fork service identity: %w", err)
		}
		if command.Source.ProjectID == "" {
			// Match main-conversation selection's owner -> conversation order.
			if err := lockConversationOwnerForInsertInTx(ctx, tx, actorID); err != nil {
				return err
			}
		}
		lockedSource, err := lockConversationForkSource(ctx, tx, actorID, command.Source.ProjectID, command.Source.ID)
		if err != nil {
			return err
		}
		if lockedSource.OwnerID != command.Source.OwnerID || lockedSource.ProjectID != command.Source.ProjectID {
			return domain.NewError(domain.CodeConflict, "source conversation changed")
		}
		blocked, err := conversationPrivacyContextBlockedInTx(ctx, tx, app.ConversationRouteClaim{
			ServiceInstanceID: serviceID, Message: conversation.Message{OwnerID: command.Source.OwnerID,
				ActorID: actorID, ConversationID: command.Source.ID},
		})
		if err != nil {
			return err
		}
		if blocked {
			return domain.NewError(domain.CodeConflict, "conversation requires a new privacy context")
		}
		stored, replay, err := reserveIdempotency(ctx, tx, command.Idempotency, command.Branch.ID, "")
		if err != nil {
			return err
		}
		if replay {
			loaded, err := loadConversationForkRecord(ctx, tx, actorID, command.Source.ProjectID, stored.ResourceID)
			if err != nil {
				return err
			}
			result, replayed = loaded, true
			return nil
		}
		anchorSequence, err := verifyConversationForkAnchor(ctx, tx, command)
		if err != nil {
			return err
		}
		if anchorSequence != command.AnchorSequence {
			return domain.NewError(domain.CodeConflict, "selected conversation message version changed")
		}

		copied := make([]app.ConversationForkMessage, 0, len(command.Messages))
		contextTruncated := command.ContextTruncated
		for _, message := range command.Messages {
			stable, err := verifyConversationForkSnapshot(ctx, tx, command, message)
			if err != nil {
				return err
			}
			if !stable {
				contextTruncated = true
				continue
			}
			copied = append(copied, message)
		}
		if len(copied) == 0 || copied[len(copied)-1].SourceMessageID != command.AnchorMessageID {
			return domain.NewError(domain.CodeConflict, "selected conversation message version is no longer available")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO conversations (id,owner_id,project_id,host_id,title,model_id)
VALUES ($1,$2,NULLIF($3,''),NULL,$4,$5)`, command.Branch.ID, actorID, command.Branch.ProjectID,
			command.Branch.Title, command.Branch.ModelID); err != nil {
			return fmt.Errorf("create conversation fork: %w", err)
		}
		if err := bindForkConversationBotInTx(ctx, tx, command.Source.ID, command.Source.OwnerID, command.Branch.ID, actorID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO conversation_forks
(branch_conversation_id,branch_owner_id,project_id,source_conversation_id,source_owner_id,source_message_id,
 source_variant_group_id,source_variant_version,source_message_sequence,copied_message_count,context_truncated,created_by)
VALUES ($1,$2,NULLIF($3,''),$4,$5,$6,$7,$8,$9,$10,$11,$2)`, command.Branch.ID, actorID, command.Branch.ProjectID,
			command.Source.ID, command.Source.OwnerID, command.AnchorMessageID, command.AnchorVariantGroupID,
			command.AnchorVariantVersion, command.AnchorSequence, len(copied), contextTruncated); err != nil {
			return fmt.Errorf("record conversation fork source: %w", err)
		}
		for _, snapshot := range copied {
			messageID, err := domain.NewMessageID()
			if err != nil {
				return err
			}
			content := snapshot.Content
			var sealed []byte
			var digest []byte
			if snapshot.Role == conversation.RoleAssistant {
				sealer := s.operationResultSealer.Load()
				if sealer == nil {
					return domain.NewError(domain.CodeInvalidState, "conversation fork output protection is unavailable")
				}
				groupID := snapshot.VariantGroupID
				if groupID == "" {
					groupID = snapshot.SourceMessageID
				}
				sealed, err = sealer.SealWithAAD([]byte(snapshot.Content), conversationForkMessageAAD(actorID, command.Branch.ID,
					messageID, snapshot.SourceMessageID, snapshot.SourceSequence, groupID, snapshot.VariantVersion))
				if err != nil {
					return fmt.Errorf("protect conversation fork output: %w", err)
				}
				sum := sha256.Sum256([]byte(snapshot.Content))
				digest = sum[:]
				content = conversationForkOutputMarker
			}
			message := conversation.Message{ID: messageID, ConversationID: command.Branch.ID, OwnerID: actorID,
				ActorID: snapshot.ActorID, Role: snapshot.Role, Content: content, DeliveryStatus: conversation.DeliveryApplied,
				SourceKind: conversationForkSourceKind}
			if err := insertMessage(ctx, tx, message); err != nil {
				return err
			}
			if sealed != nil {
				groupID := snapshot.VariantGroupID
				if groupID == "" {
					groupID = snapshot.SourceMessageID
				}
				if _, err := tx.Exec(ctx, `INSERT INTO conversation_fork_message_contents
(branch_message_id,branch_owner_id,branch_conversation_id,source_message_id,source_sequence,
 source_variant_group_id,source_variant_version,output_ciphertext,output_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, messageID, actorID, command.Branch.ID,
					snapshot.SourceMessageID, snapshot.SourceSequence, groupID, snapshot.VariantVersion, sealed, digest); err != nil {
					return fmt.Errorf("save protected conversation fork output: %w", err)
				}
			}
		}
		if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: actorID, ObjectType: "conversation",
			ObjectID: command.Branch.ID, Operation: "upsert", MutationID: command.Idempotency.Key}); err != nil {
			return err
		}
		result, err = loadConversationForkRecord(ctx, tx, actorID, command.Source.ProjectID, command.Branch.ID)
		return err
	})
	return result, replayed, err
}

func validateForkSnapshots(command app.CreateConversationForkStoreCommand) error {
	seen := make(map[string]struct{}, len(command.Messages))
	previous := int64(0)
	anchorFound := false
	for _, message := range command.Messages {
		if !domain.ValidMessageID(message.SourceMessageID) || !domain.ValidUserID(message.ActorID) || message.SourceSequence <= previous ||
			message.SourceSequence > command.AnchorSequence || (message.Role != conversation.RoleUser && message.Role != conversation.RoleAssistant) ||
			message.Content == "" || !utf8.ValidString(message.Content) || message.VariantVersion < 1 ||
			(message.VariantGroupID != "" && !domain.ValidMessageID(message.VariantGroupID)) {
			return domain.InvalidArgument("conversation_fork", "conversation fork context is invalid")
		}
		if _, exists := seen[message.SourceMessageID]; exists {
			return domain.InvalidArgument("conversation_fork", "conversation fork context contains duplicates")
		}
		seen[message.SourceMessageID] = struct{}{}
		previous = message.SourceSequence
		if message.SourceMessageID == command.AnchorMessageID {
			anchorFound = message.VariantGroupID == command.AnchorVariantGroupID && message.VariantVersion == command.AnchorVariantVersion
		}
	}
	if !anchorFound {
		return domain.NewError(domain.CodeConflict, "selected conversation message version is no longer available")
	}
	return nil
}

func lockConversationForkSource(ctx context.Context, tx pgx.Tx, actorID, projectID, conversationID string) (conversation.Conversation, error) {
	if projectID != "" {
		// A fork inserts a conversation, whose owner lock conflicts with SHARE.
		// Acquire the project/member/user locks exclusively in the existing
		// project lock order instead of upgrading the user SHARE lock later.
		if _, _, err := lockProjectForActorInTx(ctx, tx, actorID, projectID, project.RoleMember, true); err != nil {
			return conversation.Conversation{}, err
		}
		return loadProjectConversationForActorInTx(ctx, tx, actorID, projectID, conversationID, true)
	}
	var row sqlcgen.Conversation
	err := tx.QueryRow(ctx, `SELECT id,owner_id,host_id,title,created_at,updated_at,model_id,source_kind,message_seq,archived_at,project_id
FROM conversations WHERE id=$1 AND owner_id=$2 AND project_id IS NULL AND archived_at IS NULL FOR UPDATE`, conversationID, actorID).
		Scan(&row.ID, &row.OwnerID, &row.HostID, &row.Title, &row.CreatedAt, &row.UpdatedAt, &row.ModelID,
			&row.SourceKind, &row.MessageSeq, &row.ArchivedAt, &row.ProjectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return conversation.Conversation{}, domain.NewError(domain.CodeNotFound, "conversation not found")
	}
	if err != nil {
		return conversation.Conversation{}, fmt.Errorf("lock source conversation for fork: %w", err)
	}
	return conversationDomain(row), nil
}

func verifyConversationForkAnchor(ctx context.Context, tx pgx.Tx, command app.CreateConversationForkStoreCommand) (int64, error) {
	var sequence, version int64
	var groupID string
	err := tx.QueryRow(ctx, `SELECT m.sequence,
COALESCE(m.variant_group_id,CASE WHEN m.role='user' THEN m.id ELSE variant_input.group_id END,''),
COALESCE(m.variant_version,CASE WHEN m.role='user' THEN 1 ELSE variant_input.variant_version END,1)
FROM conversation_messages m
LEFT JOIN LATERAL (
 SELECT COALESCE(input.variant_group_id,input.id) AS group_id,COALESCE(input.variant_version,1) AS variant_version
 FROM conversation_messages input WHERE input.conversation_id=m.conversation_id AND input.owner_id=m.owner_id
  AND input.actor_id=m.actor_id AND input.role='user' AND input.source_kind<>'conversation_variant_input'
  AND ((m.task_id IS NOT NULL AND input.task_id=m.task_id) OR (m.task_id IS NULL AND input.sequence<m.sequence))
 ORDER BY CASE WHEN m.task_id IS NOT NULL THEN input.sequence END ASC,
  CASE WHEN m.task_id IS NULL THEN input.sequence END DESC LIMIT 1
) variant_input ON true
WHERE m.id=$1 AND m.owner_id=$2 AND m.conversation_id=$3 AND m.source_kind NOT IN ('task_result_review','conversation_variant_input')
FOR SHARE OF m`, command.AnchorMessageID, command.Source.OwnerID, command.Source.ID).Scan(&sequence, &groupID, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.NewError(domain.CodeNotFound, "conversation message version not found")
	}
	if err != nil {
		return 0, fmt.Errorf("verify conversation fork anchor: %w", err)
	}
	if groupID != command.AnchorVariantGroupID || version != command.AnchorVariantVersion {
		return 0, domain.NewError(domain.CodeConflict, "selected conversation message version changed")
	}
	return sequence, nil
}

func verifyConversationForkSnapshot(ctx context.Context, tx pgx.Tx, command app.CreateConversationForkStoreCommand,
	snapshot app.ConversationForkMessage) (bool, error) {
	var actorID, role, messageKind, sourceKind, delivery, routeState, duplicateMessageID, outputStatus string
	var taskID, variantGroupID string
	var sequence, variantVersion, outputRevision int64
	var hasAttachments, hasToolActivity bool
	err := tx.QueryRow(ctx, `SELECT m.actor_id,m.role,COALESCE(m.message_kind,''),m.source_kind,m.sequence,
COALESCE(m.task_id,''),COALESCE(r.state,''),COALESCE(r.duplicate_of_message_id,''),m.delivery_status,
CASE WHEN m.output_status='streaming' AND NOT EXISTS (
 SELECT 1 FROM tasks live WHERE live.id=m.task_id AND live.status='running' AND live.lease_expires_at>clock_timestamp()
  AND live.current_revision=live.desired_revision AND live.current_revision=m.output_task_revision
) THEN 'interrupted' ELSE COALESCE(m.output_status,'') END,
COALESCE(m.output_task_revision,
 (SELECT protected.task_revision FROM task_assistant_output_records protected
  WHERE protected.owner_id=m.owner_id AND protected.conversation_id=m.conversation_id
   AND protected.output_kind='assistant_message' AND protected.object_id=m.id ORDER BY protected.task_revision DESC LIMIT 1),
 (SELECT result.task_revision FROM task_events result WHERE result.task_id=m.task_id
  AND result.sequence=m.output_result_event_sequence AND result.event_type='task.result'),
 (SELECT snapshot.task_revision FROM task_assistant_message_snapshots snapshot
  WHERE snapshot.task_id=m.task_id AND snapshot.message_id=m.id AND snapshot.task_revision IS NOT NULL),
 (SELECT current_task.current_revision FROM tasks current_task WHERE current_task.id=m.task_id),0),
COALESCE(m.variant_group_id,CASE WHEN m.role='user' THEN m.id ELSE variant_input.group_id END,''),
COALESCE(m.variant_version,CASE WHEN m.role='user' THEN 1 ELSE variant_input.variant_version END,1),
EXISTS (SELECT 1 FROM conversation_message_attachments a WHERE a.message_id=m.id AND a.owner_id=m.owner_id)
 OR EXISTS (SELECT 1 FROM project_conversation_attachments a WHERE a.message_id=m.id AND a.owner_id=m.owner_id),
EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls tool WHERE tool.message_id=m.id AND tool.owner_id=m.owner_id)
FROM conversation_messages m
LEFT JOIN conversation_message_routes r ON r.message_id=m.id
LEFT JOIN LATERAL (
 SELECT COALESCE(input.variant_group_id,input.id) AS group_id,COALESCE(input.variant_version,1) AS variant_version
 FROM conversation_messages input WHERE input.conversation_id=m.conversation_id AND input.owner_id=m.owner_id
  AND input.actor_id=m.actor_id AND input.role='user' AND input.source_kind<>'conversation_variant_input'
  AND ((m.task_id IS NOT NULL AND input.task_id=m.task_id) OR (m.task_id IS NULL AND input.sequence<m.sequence))
 ORDER BY CASE WHEN m.task_id IS NOT NULL THEN input.sequence END ASC,
  CASE WHEN m.task_id IS NULL THEN input.sequence END DESC LIMIT 1
) variant_input ON true
WHERE m.id=$1 AND m.owner_id=$2 AND m.conversation_id=$3
FOR SHARE OF m`, snapshot.SourceMessageID, command.Source.OwnerID, command.Source.ID).Scan(&actorID, &role, &messageKind,
		&sourceKind, &sequence, &taskID, &routeState, &duplicateMessageID, &delivery, &outputStatus, &outputRevision, &variantGroupID,
		&variantVersion, &hasAttachments, &hasToolActivity)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("recheck conversation fork context: %w", err)
	}
	if actorID != snapshot.ActorID || role != string(snapshot.Role) || sequence != snapshot.SourceSequence ||
		messageKind != string(snapshot.MessageKind) || sourceKind != snapshot.SourceKind || delivery != string(snapshot.DeliveryStatus) ||
		duplicateMessageID != snapshot.DuplicateOfMessageID ||
		outputStatus != string(snapshot.OutputStatus) || outputRevision != outputRevisionValue(snapshot.OutputTaskRevision) ||
		variantGroupID != snapshot.VariantGroupID || variantVersion != snapshot.VariantVersion {
		return false, domain.NewError(domain.CodeConflict, "conversation history changed while creating the fork")
	}
	if sourceKind == "task_result_review" || sourceKind == "conversation_variant_input" || duplicateMessageID != "" || delivery != string(conversation.DeliveryApplied) ||
		messageKind != "" || hasAttachments || hasToolActivity || routeState == "pending" || routeState == "processing" || routeState == "waiting_user" ||
		outputStatus == string(conversation.OutputStreaming) || outputStatus == string(conversation.OutputInterrupted) {
		return false, nil
	}
	for _, relatedTaskID := range []string{taskID, snapshot.RelatedTaskID} {
		if relatedTaskID == "" {
			continue
		}
		terminal, err := conversationForkTaskIsTerminal(ctx, tx, command.Source, relatedTaskID)
		if err != nil {
			return false, err
		}
		if !terminal {
			return false, nil
		}
	}
	return true, nil
}

func outputRevisionValue(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

func conversationForkTaskIsTerminal(ctx context.Context, tx pgx.Tx, source conversation.Conversation, taskID string) (bool, error) {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM tasks
WHERE id=$1 AND owner_id=$2 AND conversation_id=$3 AND project_id IS NOT DISTINCT FROM NULLIF($4,'') FOR SHARE`,
		taskID, source.OwnerID, source.ID, source.ProjectID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("verify conversation fork Task state: %w", err)
	}
	switch status {
	case "completed", "failed", "cancelled":
		return true, nil
	default:
		return false, nil
	}
}

func loadConversationForkRecord(ctx context.Context, tx pgx.Tx, actorID, projectID, branchID string) (app.ConversationForkRecord, error) {
	var branch conversation.Conversation
	var err error
	if projectID != "" {
		branch, err = loadProjectConversationForActorInTx(ctx, tx, actorID, projectID, branchID, false)
	} else {
		var row sqlcgen.Conversation
		row, err = sqlcgen.New(tx).GetConversation(ctx, sqlcgen.GetConversationParams{ID: branchID, OwnerID: actorID})
		branch = conversationDomain(row)
		if err == nil && row.ProjectID.Valid {
			err = domain.NewError(domain.CodeNotFound, "conversation not found")
		}
	}
	if err != nil {
		return app.ConversationForkRecord{}, storeError("load conversation fork", "conversation", err)
	}
	var record app.ConversationForkRecord
	var storedProjectID string
	err = tx.QueryRow(ctx, `SELECT source_conversation_id,source_message_id,source_variant_group_id,
source_variant_version,source_message_sequence,copied_message_count,context_truncated,COALESCE(project_id,'')
FROM conversation_forks WHERE branch_conversation_id=$1 AND branch_owner_id=$2`, branchID, actorID).
		Scan(&record.SourceConversationID, &record.SourceMessageID, &record.SourceVariantGroupID,
			&record.SourceVariantVersion, &record.SourceMessageSequence, &record.CopiedMessageCount,
			&record.ContextTruncated, &storedProjectID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && storedProjectID != projectID {
		return app.ConversationForkRecord{}, domain.NewError(domain.CodeNotFound, "conversation fork not found")
	}
	if err != nil {
		return app.ConversationForkRecord{}, fmt.Errorf("load conversation fork source: %w", err)
	}
	record.Conversation = branch
	return record, nil
}

func conversationForkMessageAAD(ownerID, conversationID, branchMessageID, sourceMessageID string, sourceSequence int64,
	variantGroupID string, variantVersion int64) []byte {
	return []byte(conversationForkOutputAADHead + ownerID + "\n" + conversationID + "\n" + branchMessageID + "\n" +
		sourceMessageID + "\n" + strconv.FormatInt(sourceSequence, 10) + "\n" + variantGroupID + "\n" + strconv.FormatInt(variantVersion, 10))
}

type conversationForkOutput struct {
	SourceMessageID      string
	SourceSequence       int64
	SourceVariantGroupID string
	SourceVariantVersion int64
	Ciphertext           []byte
	SHA256               []byte
}

func (s *Store) openConversationForkMessage(ctx context.Context, queryer taskAssistantOutputQueryer, message *conversation.Message) error {
	if message == nil || message.SourceKind != conversationForkSourceKind || message.Role != conversation.RoleAssistant {
		return nil
	}
	sealer := s.operationResultSealer.Load()
	if sealer == nil {
		return domain.NewError(domain.CodeInvalidState, "conversation fork output protection is unavailable")
	}
	var value conversationForkOutput
	err := queryer.QueryRow(ctx, `SELECT source_message_id,source_sequence,source_variant_group_id,
source_variant_version,output_ciphertext,output_sha256
FROM conversation_fork_message_contents
WHERE branch_message_id=$1 AND branch_owner_id=$2 AND branch_conversation_id=$3`,
		message.ID, message.OwnerID, message.ConversationID).Scan(&value.SourceMessageID, &value.SourceSequence,
		&value.SourceVariantGroupID, &value.SourceVariantVersion, &value.Ciphertext, &value.SHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeInvalidState, "protected conversation fork output is unavailable")
	}
	if err != nil {
		return fmt.Errorf("read protected conversation fork output: %w", err)
	}
	content, err := openConversationForkOutput(sealer, message.OwnerID, message.ConversationID, message.ID, value)
	if err != nil {
		return err
	}
	message.Content = content
	return nil
}

func openConversationForkOutput(sealer *app.Sealer, ownerID, conversationID, branchMessageID string,
	value conversationForkOutput) (string, error) {
	if sealer == nil || !domain.ValidUserID(ownerID) || !domain.ValidConversationID(conversationID) ||
		!domain.ValidMessageID(branchMessageID) || !domain.ValidMessageID(value.SourceMessageID) ||
		value.SourceSequence < 1 || !domain.ValidMessageID(value.SourceVariantGroupID) || value.SourceVariantVersion < 1 || len(value.SHA256) != sha256.Size {
		return "", domain.NewError(domain.CodeInvalidState, "protected conversation fork output identity is invalid")
	}
	plaintext, err := sealer.OpenWithAAD(value.Ciphertext, conversationForkMessageAAD(ownerID, conversationID, branchMessageID,
		value.SourceMessageID, value.SourceSequence, value.SourceVariantGroupID, value.SourceVariantVersion))
	if err != nil {
		return "", domain.NewError(domain.CodeInvalidState, "protected conversation fork output could not be authenticated")
	}
	digest := sha256.Sum256(plaintext)
	if !bytes.Equal(digest[:], value.SHA256) {
		return "", domain.NewError(domain.CodeInvalidState, "protected conversation fork output digest is invalid")
	}
	return string(plaintext), nil
}

var _ conversationForkAnchorReader = (*Store)(nil)
