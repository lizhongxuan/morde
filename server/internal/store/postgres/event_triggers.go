package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const eventTriggerColumns = `id,owner_id,name,target_conversation_id,webhook_protocol,event_types,action,action_event_type,
instruction,allowed_tools,resource_ids,authorization_token_id,enabled,revision,secret_version,(secret_cipher IS NOT NULL),
expires_at,deleted_at,created_at,updated_at`

type eventTriggerScanner interface {
	Scan(...any) error
}

func scanEventTrigger(row eventTriggerScanner) (app.EventTriggerRecord, error) {
	return scanEventTriggerRow(row, false)
}

func scanEventTriggerWithSecret(row eventTriggerScanner) (app.EventTriggerRecord, error) {
	return scanEventTriggerRow(row, true)
}

func scanEventTriggerRow(row eventTriggerScanner, withSecret bool) (app.EventTriggerRecord, error) {
	var config eventtrigger.Trigger
	var id, protocol, action string
	var expiresAt, deletedAt pgtype.Timestamptz
	var record app.EventTriggerRecord
	args := []any{
		&id, &config.OwnerID, &config.Name, &config.TargetConversationID, &protocol, &config.EventTypes, &action,
		&config.ActionEventType, &config.Instruction, &config.AllowedTools, &config.ResourceIDs, &config.AuthorizationTokenID, &config.Enabled,
		&config.Revision, &config.SecretVersion, &config.HasSecret, &expiresAt, &deletedAt, &config.CreatedAt, &config.UpdatedAt,
	}
	if withSecret {
		args = append(args, &record.SecretCipher)
	}
	if err := row.Scan(args...); err != nil {
		return app.EventTriggerRecord{}, err
	}
	config.ID = eventtrigger.ID(id)
	config.Protocol = eventtrigger.EventTriggerProtocol(protocol)
	config.Action = eventtrigger.Action(action)
	if expiresAt.Valid {
		value := expiresAt.Time.UTC()
		config.ExpiresAt = &value
	}
	if deletedAt.Valid {
		value := deletedAt.Time.UTC()
		config.DeletedAt = &value
	}
	normalized, err := config.Normalize()
	if err != nil {
		return app.EventTriggerRecord{}, domain.NewError(domain.CodeInvalidState, "stored event trigger configuration is invalid")
	}
	record.Config = normalized
	return record, nil
}

func (s *Store) CreateEventTrigger(ctx context.Context, value app.EventTriggerRecord) (app.EventTriggerRecord, bool, error) {
	config, err := value.Config.Normalize()
	if err != nil || !domain.ValidOperationID(value.IdempotencyKey) || len(value.SecretCipher) < 60 || len(value.SecretCipher) > 4124 ||
		!config.Protocol.Valid() || !domain.ValidTokenID(config.AuthorizationTokenID) ||
		config.Revision != 1 || config.SecretVersion != 1 || !config.HasSecret || config.Enabled || config.DeletedAt != nil {
		return app.EventTriggerRecord{}, false, domain.InvalidArgument("event_trigger", "event trigger fields are invalid")
	}
	var created app.EventTriggerRecord
	inserted := false
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		query := `INSERT INTO event_triggers (id,owner_id,idempotency_key,name,target_conversation_id,webhook_protocol,event_types,
 action,action_event_type,instruction,allowed_tools,resource_ids,authorization_token_id,revision,secret_cipher,secret_version,expires_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,1,$14,1,$15)
ON CONFLICT (owner_id,idempotency_key) DO NOTHING RETURNING ` + eventTriggerColumns
		record, scanErr := scanEventTrigger(tx.QueryRow(ctx, query,
			config.ID, config.OwnerID, value.IdempotencyKey, config.Name, config.TargetConversationID, config.Protocol, config.EventTypes,
			config.Action, config.ActionEventType, config.Instruction, config.AllowedTools, config.ResourceIDs,
			config.AuthorizationTokenID, value.SecretCipher, config.ExpiresAt,
		))
		if errors.Is(scanErr, pgx.ErrNoRows) {
			existing, lookupErr := scanEventTrigger(tx.QueryRow(ctx, `SELECT `+eventTriggerColumns+` FROM event_triggers
WHERE owner_id=$1 AND idempotency_key=$2`, config.OwnerID, value.IdempotencyKey))
			if lookupErr != nil {
				return fmt.Errorf("read event trigger idempotency record: %w", lookupErr)
			}
			created = existing
			return nil
		}
		if scanErr != nil {
			return fmt.Errorf("create event trigger: %w", scanErr)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_wait_event_sources
(owner_id,source_kind,source_id,authorization_version,enabled) VALUES ($1,'webhook',$2,1,false)`, config.OwnerID, config.ID); err != nil {
			return fmt.Errorf("register event trigger wait authorization: %w", err)
		}
		record.IdempotencyKey = value.IdempotencyKey
		record.SecretCipher = append([]byte(nil), value.SecretCipher...)
		created, inserted = record, true
		return nil
	})
	if err != nil {
		var postgresErr *pgconn.PgError
		if errors.As(err, &postgresErr) && postgresErr.Code == "23505" {
			return app.EventTriggerRecord{}, false, domain.NewError(domain.CodeConflict, "event trigger name or identity already exists")
		}
		return app.EventTriggerRecord{}, false, err
	}
	return created, inserted, nil
}

func (s *Store) ListEventTriggers(ctx context.Context, ownerID string) ([]app.EventTriggerRecord, error) {
	if !domain.ValidUserID(ownerID) {
		return nil, domain.InvalidArgument("owner_id", "event trigger owner is invalid")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+eventTriggerColumns+` FROM event_triggers
WHERE owner_id=$1 AND deleted_at IS NULL ORDER BY updated_at DESC,id`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("list event triggers: %w", err)
	}
	defer rows.Close()
	items := make([]app.EventTriggerRecord, 0)
	for rows.Next() {
		item, scanErr := scanEventTrigger(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan event trigger: %w", scanErr)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate event triggers: %w", err)
	}
	return items, nil
}

func (s *Store) GetEventTrigger(ctx context.Context, ownerID, id string) (app.EventTriggerRecord, error) {
	if !domain.ValidUserID(ownerID) || !eventtrigger.ValidID(id) {
		return app.EventTriggerRecord{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	record, err := scanEventTrigger(s.pool.QueryRow(ctx, `SELECT `+eventTriggerColumns+` FROM event_triggers
WHERE owner_id=$1 AND id=$2 AND deleted_at IS NULL`, ownerID, id))
	if err != nil {
		return app.EventTriggerRecord{}, storeError("get event trigger", "event trigger", err)
	}
	return record, nil
}

func (s *Store) GetEventTriggerForVerification(ctx context.Context, id string) (app.EventTriggerRecord, error) {
	if !eventtrigger.ValidID(id) {
		return app.EventTriggerRecord{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	record, err := scanEventTriggerWithSecret(s.pool.QueryRow(ctx, `SELECT `+eventTriggerColumns+`,secret_cipher FROM event_triggers
WHERE id=$1 AND enabled=true AND deleted_at IS NULL AND secret_cipher IS NOT NULL
  AND (expires_at IS NULL OR expires_at>clock_timestamp())`, id))
	if err != nil {
		return app.EventTriggerRecord{}, storeError("get event trigger secret", "event trigger", err)
	}
	return record, nil
}

func (s *Store) UpdateEventTrigger(ctx context.Context, ownerID string, value eventtrigger.Trigger, expectedRevision int64) (eventtrigger.Trigger, error) {
	config, err := value.Normalize()
	if err != nil || !domain.ValidUserID(ownerID) || config.OwnerID != ownerID || expectedRevision < 1 ||
		!domain.ValidTokenID(config.AuthorizationTokenID) || config.Revision != expectedRevision+1 || expectedRevision == math.MaxInt64 {
		return eventtrigger.Trigger{}, domain.InvalidArgument("event_trigger", "event trigger update fields are invalid")
	}
	var updated eventtrigger.Trigger
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockEventTrigger(ctx, tx, ownerID, string(config.ID))
		if err != nil {
			return err
		}
		if locked.Config.Revision != expectedRevision {
			return domain.NewError(domain.CodeConflict, "event trigger changed during update")
		}
		protocolTransitionAllowed := locked.Config.Protocol.Valid() && config.Protocol == locked.Config.Protocol ||
			locked.Config.Protocol == eventtrigger.EventTriggerProtocolUnconfigured && !locked.Config.HasSecret && !locked.Config.Enabled && config.Protocol.Valid()
		if !protocolTransitionAllowed {
			return domain.InvalidArgument("protocol", "event trigger protocol cannot change after secret issuance")
		}
		if config.Enabled != locked.Config.Enabled || config.SecretVersion != locked.Config.SecretVersion || config.HasSecret != locked.Config.HasSecret {
			return domain.InvalidArgument("event_trigger", "event trigger update cannot change activation or secret")
		}
		row, err := scanEventTrigger(tx.QueryRow(ctx, `UPDATE event_triggers SET name=$4,target_conversation_id=$5,webhook_protocol=$6,event_types=$7,
 action=$8,action_event_type=$9,instruction=$10,allowed_tools=$11,resource_ids=$12,authorization_token_id=$13,expires_at=$14,
 revision=$15,updated_at=clock_timestamp() WHERE owner_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL RETURNING `+eventTriggerColumns,
			ownerID, config.ID, expectedRevision, config.Name, config.TargetConversationID, config.Protocol, config.EventTypes, config.Action,
			config.ActionEventType, config.Instruction, config.AllowedTools, config.ResourceIDs, config.AuthorizationTokenID,
			config.ExpiresAt, config.Revision))
		if err != nil {
			return classifyEventTriggerUpdateError(ctx, tx, ownerID, string(config.ID), err)
		}
		if err := updateEventTriggerWaitAuthorization(ctx, tx, ownerID, string(config.ID), expectedRevision, config.Revision,
			config.Enabled && (config.ExpiresAt == nil || config.ExpiresAt.After(time.Now()))); err != nil {
			return err
		}
		updated = row.Config
		return nil
	})
	return updated, err
}

func (s *Store) SetEventTriggerEnabled(ctx context.Context, ownerID, id string, enabled bool, expectedRevision int64, authorizationTokenID string) (eventtrigger.Trigger, error) {
	if !domain.ValidUserID(ownerID) || !eventtrigger.ValidID(id) || expectedRevision < 1 || expectedRevision == math.MaxInt64 ||
		!domain.ValidTokenID(authorizationTokenID) {
		return eventtrigger.Trigger{}, domain.InvalidArgument("event_trigger", "event trigger revision is invalid")
	}
	var updated eventtrigger.Trigger
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockEventTrigger(ctx, tx, ownerID, id)
		if err != nil {
			return err
		}
		if locked.Config.Revision != expectedRevision {
			return domain.NewError(domain.CodeConflict, "event trigger changed during update")
		}
		if enabled && (!locked.Config.Protocol.Valid() || !locked.Config.HasSecret || locked.Config.ExpiresAt != nil && !locked.Config.ExpiresAt.After(time.Now())) {
			return domain.NewError(domain.CodeInvalidState, "event trigger has no usable secret or has expired")
		}
		row, err := scanEventTrigger(tx.QueryRow(ctx, `UPDATE event_triggers SET enabled=$4,authorization_token_id=$5,revision=revision+1,updated_at=clock_timestamp()
WHERE owner_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL RETURNING `+eventTriggerColumns,
			ownerID, id, expectedRevision, enabled, authorizationTokenID))
		if err != nil {
			return classifyEventTriggerUpdateError(ctx, tx, ownerID, id, err)
		}
		if err := updateEventTriggerWaitAuthorization(ctx, tx, ownerID, id, expectedRevision, row.Config.Revision,
			row.Config.Enabled && (row.Config.ExpiresAt == nil || row.Config.ExpiresAt.After(time.Now()))); err != nil {
			return err
		}
		updated = row.Config
		return nil
	})
	return updated, err
}

func (s *Store) RotateEventTriggerSecret(ctx context.Context, ownerID, id string, expectedRevision int64, ciphertext []byte, secretVersion int64, authorizationTokenID string) (eventtrigger.Trigger, error) {
	if !domain.ValidUserID(ownerID) || !eventtrigger.ValidID(id) || expectedRevision < 1 || expectedRevision == math.MaxInt64 ||
		secretVersion < 1 || len(ciphertext) < 60 || len(ciphertext) > 4124 || !domain.ValidTokenID(authorizationTokenID) {
		return eventtrigger.Trigger{}, domain.InvalidArgument("event_trigger", "event trigger secret rotation is invalid")
	}
	var updated eventtrigger.Trigger
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockEventTrigger(ctx, tx, ownerID, id)
		if err != nil {
			return err
		}
		if locked.Config.Revision != expectedRevision || locked.Config.SecretVersion+1 != secretVersion || !locked.Config.Protocol.Valid() {
			return domain.NewError(domain.CodeConflict, "event trigger changed during secret rotation")
		}
		row, err := scanEventTrigger(tx.QueryRow(ctx, `UPDATE event_triggers SET secret_cipher=$4,secret_version=$5,authorization_token_id=$6,
 enabled=enabled AND (expires_at IS NULL OR expires_at>clock_timestamp()),revision=revision+1,updated_at=clock_timestamp()
WHERE owner_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL RETURNING `+eventTriggerColumns,
			ownerID, id, expectedRevision, ciphertext, secretVersion, authorizationTokenID))
		if err != nil {
			return classifyEventTriggerUpdateError(ctx, tx, ownerID, id, err)
		}
		if err := updateEventTriggerWaitAuthorization(ctx, tx, ownerID, id, expectedRevision, row.Config.Revision,
			row.Config.Enabled && (row.Config.ExpiresAt == nil || row.Config.ExpiresAt.After(time.Now()))); err != nil {
			return err
		}
		updated = row.Config
		return nil
	})
	return updated, err
}

func (s *Store) DeleteEventTrigger(ctx context.Context, ownerID, id string, expectedRevision int64) error {
	if !domain.ValidUserID(ownerID) || !eventtrigger.ValidID(id) || expectedRevision < 1 || expectedRevision == math.MaxInt64 {
		return domain.InvalidArgument("event_trigger", "event trigger revision is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockEventTrigger(ctx, tx, ownerID, id)
		if err != nil {
			return err
		}
		if locked.Config.Revision != expectedRevision {
			return domain.NewError(domain.CodeConflict, "event trigger changed during delete")
		}
		newRevision := expectedRevision + 1
		if _, err := tx.Exec(ctx, `UPDATE event_triggers SET enabled=false,secret_cipher=NULL,secret_version=0,
 deleted_at=clock_timestamp(),revision=$4,updated_at=clock_timestamp()
WHERE owner_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL`, ownerID, id, expectedRevision, newRevision); err != nil {
			return fmt.Errorf("delete event trigger: %w", err)
		}
		return updateEventTriggerWaitAuthorization(ctx, tx, ownerID, id, expectedRevision, newRevision, false)
	})
}

func (s *Store) AuthorizeEventTriggerWait(ctx context.Context, request app.TaskWaitEventIngressRequest) (int64, error) {
	var sourceVersion, taskAuthVersion int64
	err := s.pool.QueryRow(ctx, `SELECT source.authorization_version,t.auth_version
FROM task_wait_event_sources source
JOIN event_triggers event_trigger ON event_trigger.owner_id=source.owner_id AND event_trigger.id=source.source_id
JOIN tasks t ON t.owner_id=event_trigger.owner_id AND t.conversation_id=event_trigger.target_conversation_id
WHERE source.owner_id=$1 AND source.source_kind='webhook' AND source.source_id=$2
  AND source.authorization_version=$3 AND source.enabled=true
  AND event_trigger.revision=source.authorization_version AND event_trigger.action='wake_wait'
  AND event_trigger.action_event_type=$4 AND event_trigger.enabled=true AND event_trigger.deleted_at IS NULL
  AND (event_trigger.expires_at IS NULL OR event_trigger.expires_at>clock_timestamp())
  AND t.id=$5 AND t.current_revision=$6`,
		request.OwnerID, request.SourceID, request.SourceAuthorizationVersion, request.EventType,
		request.TaskID, request.TaskRevision).Scan(&sourceVersion, &taskAuthVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, domain.NewError(domain.CodeForbidden, "webhook source is not authorized for this Task wait")
		}
		return 0, fmt.Errorf("authorize event trigger Task wait: %w", err)
	}
	return taskAuthVersion, nil
}

type lockedEventTrigger struct {
	Config eventtrigger.Trigger
}

func lockEventTrigger(ctx context.Context, tx pgx.Tx, ownerID, id string) (lockedEventTrigger, error) {
	row, err := scanEventTrigger(tx.QueryRow(ctx, `SELECT `+eventTriggerColumns+` FROM event_triggers
WHERE owner_id=$1 AND id=$2 AND deleted_at IS NULL FOR UPDATE`, ownerID, id))
	if err != nil {
		return lockedEventTrigger{}, storeError("lock event trigger", "event trigger", err)
	}
	return lockedEventTrigger{Config: row.Config}, nil
}

func updateEventTriggerWaitAuthorization(ctx context.Context, tx pgx.Tx, ownerID, id string, oldRevision, newRevision int64, enabled bool) error {
	result, err := tx.Exec(ctx, `UPDATE task_wait_event_sources SET authorization_version=$4,enabled=$5,updated_at=clock_timestamp()
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2 AND authorization_version=$3`,
		ownerID, id, oldRevision, newRevision, enabled)
	if err != nil {
		return fmt.Errorf("update event trigger wait authorization: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "event trigger authorization changed during update")
	}
	return nil
}

func classifyEventTriggerUpdateError(ctx context.Context, tx pgx.Tx, ownerID, id string, err error) error {
	if !errors.Is(err, pgx.ErrNoRows) {
		var postgresErr *pgconn.PgError
		if errors.As(err, &postgresErr) && postgresErr.Code == "23503" {
			return domain.NewError(domain.CodeNotFound, "event trigger target conversation not found")
		}
		if errors.As(err, &postgresErr) && postgresErr.Code == "23505" {
			return domain.NewError(domain.CodeConflict, "event trigger name already exists")
		}
		return fmt.Errorf("update event trigger: %w", err)
	}
	var exists bool
	if lookupErr := tx.QueryRow(ctx, `SELECT true FROM event_triggers WHERE owner_id=$1 AND id=$2 AND deleted_at IS NULL`, ownerID, id).Scan(&exists); errors.Is(lookupErr, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "event trigger not found")
	} else if lookupErr != nil {
		return fmt.Errorf("check event trigger after update conflict: %w", lookupErr)
	}
	return domain.NewError(domain.CodeConflict, "event trigger changed during update")
}
