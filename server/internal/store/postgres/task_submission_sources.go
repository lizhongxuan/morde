package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const taskSubmissionSourceColumns = `owner_id,source_kind,source_id,source_receipt_id,source_revision,secret_version,
webhook_protocol,event_type,payload_sha256,request_sha256,permission_sha256,target_conversation_id,target_host_id,
target_model_id,allowed_tools,resource_ids,task_id,message_id`

type taskSubmissionSourceScanner interface {
	Scan(...any) error
}

type storedTaskSubmissionSource struct {
	Source    app.TaskSubmissionSource
	TaskID    string
	MessageID string
}

func scanTaskSubmissionSource(row taskSubmissionSourceScanner) (storedTaskSubmissionSource, error) {
	var value storedTaskSubmissionSource
	var protocol string
	err := row.Scan(
		&value.Source.OwnerID, &value.Source.Kind, &value.Source.SourceID, &value.Source.ReceiptID,
		&value.Source.SourceRevision, &value.Source.SecretVersion, &protocol, &value.Source.EventType,
		&value.Source.PayloadSHA256, &value.Source.RequestSHA256, &value.Source.PermissionSHA256,
		&value.Source.TargetConversationID, &value.Source.TargetHostID, &value.Source.TargetModelID,
		&value.Source.AllowedTools, &value.Source.ResourceIDs, &value.TaskID, &value.MessageID,
	)
	if err != nil {
		return storedTaskSubmissionSource{}, err
	}
	value.Source.Protocol = eventtrigger.WebhookProtocol(protocol)
	return value, nil
}

func lockEventTriggerTaskSubmissionSource(ctx context.Context, tx pgx.Tx, source app.TaskSubmissionSource, value task.Task) error {
	trigger, err := scanEventTrigger(tx.QueryRow(ctx, `SELECT `+eventTriggerColumns+`
FROM event_triggers WHERE id=$1 AND owner_id=$2 FOR SHARE`, source.SourceID, source.OwnerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeForbidden, "Task source trigger is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock Task source trigger: %w", err)
	}
	config := trigger.Config
	if config.ID != eventtrigger.ID(source.SourceID) || config.OwnerID != source.OwnerID ||
		config.Revision != source.SourceRevision || config.SecretVersion != source.SecretVersion ||
		string(config.Protocol) != string(source.Protocol) || config.Action != eventtrigger.ActionCreateTask || !config.Enabled ||
		!config.HasSecret || config.DeletedAt != nil ||
		config.AuthorizationTokenID == "" || value.Authorization.TokenID != config.AuthorizationTokenID ||
		value.Authorization.Kind != string(identity.KindSession) ||
		config.TargetConversationID != source.TargetConversationID || !containsDatabaseEventType(config.EventTypes, source.EventType) ||
		!sameStringSet(config.AllowedTools, source.AllowedTools) || !sameStringSet(config.ResourceIDs, source.ResourceIDs) {
		return domain.NewError(domain.CodeConflict, "Task source trigger policy changed before submission")
	}

	var authorizationVersion int64
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT authorization_version,enabled FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2 FOR SHARE`, source.OwnerID, source.SourceID).
		Scan(&authorizationVersion, &enabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeForbidden, "Task source authorization is inactive")
		}
		return fmt.Errorf("lock Task source authorization: %w", err)
	}
	if !enabled || authorizationVersion != source.SourceRevision {
		return domain.NewError(domain.CodeConflict, "Task source authorization changed before submission")
	}

	var payloadSHA256 []byte
	var protocol, status, eventType, leaseOwner string
	var triggerRevision, secretVersion, leaseVersion int64
	var leaseUntil pgtype.Timestamptz
	err = tx.QueryRow(ctx, `SELECT i.payload_sha256,d.webhook_protocol,d.status,d.event_type,d.trigger_revision,d.secret_version,
d.lease_owner,d.lease_version,d.lease_until
FROM event_trigger_delivery_identities i JOIN event_trigger_delivery_outbox d ON d.receipt_id=i.receipt_id
WHERE i.receipt_id=$1 AND i.trigger_id=$2 AND i.owner_id=$3 FOR UPDATE OF d`,
		source.ReceiptID, source.SourceID, source.OwnerID).Scan(&payloadSHA256, &protocol, &status, &eventType,
		&triggerRevision, &secretVersion, &leaseOwner, &leaseVersion, &leaseUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "Task source receipt not found")
	}
	if err != nil {
		return fmt.Errorf("lock Task source receipt: %w", err)
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return fmt.Errorf("read database time for Task source lease: %w", err)
	}
	if !bytesEqualHash(payloadSHA256, source.PayloadSHA256) || protocol != string(source.Protocol) ||
		eventType != source.EventType || triggerRevision != source.SourceRevision || secretVersion != source.SecretVersion ||
		status != string(eventtrigger.DeliveryProcessing) || leaseOwner != source.WorkerID || leaseVersion != source.LeaseVersion ||
		!leaseUntil.Valid || !leaseUntil.Time.After(now) || config.ExpiresAt != nil && !config.ExpiresAt.After(now) {
		return domain.NewError(domain.CodeConflict, "Task source receipt lease or identity changed")
	}

	var conversationHostID, conversationModelID string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(host_id,''),model_id FROM conversations
WHERE id=$1 AND owner_id=$2 AND project_id IS NULL FOR UPDATE`, source.TargetConversationID, source.OwnerID).
		Scan(&conversationHostID, &conversationModelID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeForbidden, "Task source target conversation is unavailable")
		}
		return fmt.Errorf("lock Task source target conversation: %w", err)
	}
	if conversationHostID != source.TargetHostID || conversationModelID == "" || conversationModelID != source.TargetModelID ||
		value.OwnerID != source.OwnerID || value.ConversationID != source.TargetConversationID ||
		value.HostID != source.TargetHostID || value.ModelID != source.TargetModelID {
		return domain.NewError(domain.CodeConflict, "Task source target changed before submission")
	}
	return nil
}

func lockActiveTaskSubmissionSourceForToolCall(ctx context.Context, tx pgx.Tx, source app.TaskSubmissionSource) error {
	trigger, err := scanEventTrigger(tx.QueryRow(ctx, `SELECT `+eventTriggerColumns+`
FROM event_triggers WHERE id=$1 AND owner_id=$2 FOR SHARE`, source.SourceID, source.OwnerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeForbidden, "Task source trigger is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock Task source trigger for tool admission: %w", err)
	}
	config := trigger.Config
	now := time.Now().UTC()
	if config.ID != eventtrigger.ID(source.SourceID) || config.OwnerID != source.OwnerID ||
		config.Revision != source.SourceRevision || config.SecretVersion != source.SecretVersion ||
		string(config.Protocol) != string(source.Protocol) || config.Action != eventtrigger.ActionCreateTask || !config.Enabled ||
		!config.HasSecret || config.DeletedAt != nil || config.ExpiresAt != nil && !config.ExpiresAt.After(now) ||
		config.TargetConversationID != source.TargetConversationID || !containsDatabaseEventType(config.EventTypes, source.EventType) ||
		!sameStringSet(config.AllowedTools, source.AllowedTools) || !sameStringSet(config.ResourceIDs, source.ResourceIDs) {
		return domain.NewError(domain.CodeForbidden, "Task source trigger authorization is no longer active")
	}
	var authorizationVersion int64
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT authorization_version,enabled FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2 FOR SHARE`, source.OwnerID, source.SourceID).
		Scan(&authorizationVersion, &enabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeForbidden, "Task source authorization is inactive")
		}
		return fmt.Errorf("lock Task source authorization for tool admission: %w", err)
	}
	if !enabled || authorizationVersion != source.SourceRevision {
		return domain.NewError(domain.CodeForbidden, "Task source authorization is no longer active")
	}
	return nil
}

func insertTaskSubmissionSource(ctx context.Context, tx pgx.Tx, source app.TaskSubmissionSource, taskID, messageID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO task_submission_sources (
owner_id,source_kind,source_id,source_receipt_id,source_revision,secret_version,webhook_protocol,event_type,
payload_sha256,request_sha256,permission_sha256,target_conversation_id,target_host_id,target_model_id,allowed_tools,
resource_ids,task_id,message_id)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		source.OwnerID, source.Kind, source.SourceID, source.ReceiptID, source.SourceRevision, source.SecretVersion,
		string(source.Protocol), source.EventType, source.PayloadSHA256, source.RequestSHA256, source.PermissionSHA256,
		source.TargetConversationID, source.TargetHostID, source.TargetModelID, source.AllowedTools, source.ResourceIDs,
		taskID, messageID)
	if err != nil {
		return fmt.Errorf("record Task submission source: %w", err)
	}
	return nil
}

func loadTaskSubmissionSource(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, ownerID, sourceID, receiptID string) (storedTaskSubmissionSource, error) {
	return scanTaskSubmissionSource(queryer.QueryRow(ctx, `SELECT `+taskSubmissionSourceColumns+`
FROM task_submission_sources WHERE owner_id=$1 AND source_kind=$2 AND source_id=$3 AND source_receipt_id=$4`,
		ownerID, app.EventTriggerTaskSubmissionSource, sourceID, receiptID))
}

func loadTaskSubmissionSourceByTask(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, ownerID, taskID string) (storedTaskSubmissionSource, bool, error) {
	record, err := scanTaskSubmissionSource(queryer.QueryRow(ctx, `SELECT `+taskSubmissionSourceColumns+`
FROM task_submission_sources WHERE owner_id=$1 AND task_id=$2`, ownerID, taskID))
	if errors.Is(err, pgx.ErrNoRows) {
		return storedTaskSubmissionSource{}, false, nil
	}
	if err != nil {
		return storedTaskSubmissionSource{}, false, fmt.Errorf("load Task source authorization: %w", err)
	}
	if record.TaskID != taskID || record.Source.OwnerID != ownerID {
		return storedTaskSubmissionSource{}, false,
			domain.NewError(domain.CodeInvalidState, "Task source authorization identity is invalid")
	}
	if err := verifyTaskSubmissionSourceIdempotency(ctx, queryer, record); err != nil {
		return storedTaskSubmissionSource{}, false, err
	}
	var value task.Task
	if err := queryer.QueryRow(ctx, `SELECT id,owner_id,initiator_id,conversation_id,COALESCE(project_id,''),COALESCE(host_id,''),
COALESCE(model_id,''),COALESCE(workspace_id,'') FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).
		Scan(&value.ID, &value.OwnerID, &value.InitiatorID, &value.ConversationID, &value.ProjectID, &value.HostID,
			&value.ModelID, &value.WorkspaceID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storedTaskSubmissionSource{}, false,
				domain.NewError(domain.CodeInvalidState, "Task source target is unavailable")
		}
		return storedTaskSubmissionSource{}, false, fmt.Errorf("load Task source target: %w", err)
	}
	var messageBound bool
	if err := queryer.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM conversation_messages WHERE id=$1 AND owner_id=$2 AND conversation_id=$3 AND task_id=$4
)`, record.MessageID, ownerID, record.Source.TargetConversationID, taskID).Scan(&messageBound); err != nil {
		return storedTaskSubmissionSource{}, false, fmt.Errorf("verify Task source message association: %w", err)
	}
	if !messageBound {
		return storedTaskSubmissionSource{}, false,
			domain.NewError(domain.CodeInvalidState, "Task source message association is invalid")
	}
	if err := record.Source.ValidateStored(value); err != nil {
		return storedTaskSubmissionSource{}, false,
			domain.NewError(domain.CodeInvalidState, "stored Task source identity is invalid")
	}
	return record, true, nil
}

func loadTaskSubmissionSourceResult(ctx context.Context, tx pgx.Tx, ownerID, sourceID, receiptID string, expected *app.TaskSubmissionSource) (
	app.TaskSubmissionSource, app.TaskSubmissionResult, bool, error) {
	record, err := loadTaskSubmissionSource(ctx, tx, ownerID, sourceID, receiptID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false, nil
	}
	if err != nil {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false, fmt.Errorf("load Task submission source: %w", err)
	}
	if expected != nil && !sameTaskSubmissionSource(record.Source, *expected) {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false,
			domain.NewError(domain.CodeIdempotencyConflict, "Task source receipt was reused with different input or policy")
	}
	if err := verifyTaskSubmissionSourceIdempotency(ctx, tx, record); err != nil {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false, err
	}
	result, err := loadSubmissionResult(ctx, tx, ownerID, record.TaskID, record.MessageID)
	if err != nil {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false, err
	}
	if result.Message.ID != record.MessageID || result.Message.OwnerID != ownerID ||
		result.Message.ConversationID != record.Source.TargetConversationID || result.Message.TaskID != record.TaskID {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false,
			domain.NewError(domain.CodeInvalidState, "stored Task source message association is invalid")
	}
	if err := record.Source.ValidateStored(result.Task); err != nil {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false,
			domain.NewError(domain.CodeInvalidState, "stored Task source identity is invalid")
	}
	return record.Source, result, true, nil
}

func (s *Store) GetTaskSubmissionSource(ctx context.Context, ownerID, sourceID, receiptID string) (
	app.TaskSubmissionSource, app.TaskSubmissionResult, bool, error) {
	if !domain.ValidUserID(ownerID) || !eventtrigger.ValidID(sourceID) || !domain.ValidOperationID(receiptID) {
		return app.TaskSubmissionSource{}, app.TaskSubmissionResult{}, false,
			domain.InvalidArgument("task_submission_source", "Task source identity is invalid")
	}
	var source app.TaskSubmissionSource
	var result app.TaskSubmissionResult
	found := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var loadErr error
		source, result, found, loadErr = loadTaskSubmissionSourceResult(ctx, tx, ownerID, sourceID, receiptID, nil)
		return loadErr
	})
	return source, result, found, err
}

func (s *Store) GetTaskSubmissionSourceByTask(ctx context.Context, ownerID, taskID string) (
	app.TaskSubmissionSource, bool, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) {
		return app.TaskSubmissionSource{}, false,
			domain.InvalidArgument("task_submission_source", "Task source identity is invalid")
	}
	var source app.TaskSubmissionSource
	found := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		record, exists, err := loadTaskSubmissionSourceByTask(ctx, tx, ownerID, taskID)
		if err != nil {
			return err
		}
		if exists {
			source, found = record.Source, true
		}
		return nil
	})
	return source, found, err
}

func verifyTaskSubmissionSourceIdempotency(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, record storedTaskSubmissionSource) error {
	var exists bool
	if err := queryer.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM idempotency_keys WHERE owner_id=$1 AND operation='task.submit' AND key=$2
  AND request_hash=$3 AND resource_id=$4 AND related_id=$5)`, record.Source.OwnerID,
		record.Source.IdempotencyKey(), record.Source.RequestSHA256, record.TaskID, record.MessageID).Scan(&exists); err != nil {
		return fmt.Errorf("verify Task source idempotency record: %w", err)
	}
	if !exists {
		return domain.NewError(domain.CodeInvalidState, "Task source idempotency record is missing")
	}
	return nil
}

func sameTaskSubmissionSource(left, right app.TaskSubmissionSource) bool {
	return left.OwnerID == right.OwnerID && left.Kind == right.Kind && left.SourceID == right.SourceID &&
		left.ReceiptID == right.ReceiptID && left.SourceRevision == right.SourceRevision &&
		left.SecretVersion == right.SecretVersion && left.Protocol == right.Protocol && left.EventType == right.EventType &&
		bytesEqualHash(left.PayloadSHA256, right.PayloadSHA256) && bytesEqualHash(left.RequestSHA256, right.RequestSHA256) &&
		bytesEqualHash(left.PermissionSHA256, right.PermissionSHA256) &&
		left.TargetConversationID == right.TargetConversationID && left.TargetHostID == right.TargetHostID &&
		left.TargetModelID == right.TargetModelID && sameStringSet(left.AllowedTools, right.AllowedTools) &&
		sameStringSet(left.ResourceIDs, right.ResourceIDs)
}
