package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/eventtrigger"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const eventTriggerDeliveryColumns = `i.receipt_id,i.owner_id,i.trigger_id,d.webhook_protocol,i.external_delivery_id,i.payload_sha256,
d.trigger_revision,d.secret_version,d.event_type,d.status,d.attempts,d.lease_owner,d.lease_version,d.lease_until,
d.available_at,d.payload_expires_at,d.error_code,i.received_at,d.created_at,d.updated_at,d.dispatched_at,d.result_message_id`

type eventTriggerDeliveryScanner interface {
	Scan(...any) error
}

func scanEventTriggerDelivery(row eventTriggerDeliveryScanner) (app.EventTriggerDeliveryRecord, error) {
	return scanEventTriggerDeliveryWithPayload(row, false)
}

func scanEventTriggerDeliveryWithPayload(row eventTriggerDeliveryScanner, withPayload bool) (app.EventTriggerDeliveryRecord, error) {
	var value eventtrigger.Delivery
	var triggerID, protocol, status string
	var leaseUntil, payloadExpiresAt, dispatchedAt pgtype.Timestamptz
	var resultMessageID pgtype.Text
	var record app.EventTriggerDeliveryRecord
	args := []any{
		&value.ReceiptID, &value.OwnerID, &triggerID, &protocol, &value.ExternalDeliveryID, &value.PayloadSHA256,
		&value.TriggerRevision, &value.SecretVersion, &value.EventType, &status, &value.Attempts,
		&value.LeaseOwner, &value.LeaseVersion, &leaseUntil, &value.AvailableAt, &payloadExpiresAt,
		&value.ErrorCode, &value.ReceivedAt, &value.CreatedAt, &value.UpdatedAt, &dispatchedAt, &resultMessageID,
	}
	if withPayload {
		args = append(args, &record.PayloadCipher)
	}
	if err := row.Scan(args...); err != nil {
		return app.EventTriggerDeliveryRecord{}, err
	}
	value.TriggerID = eventtrigger.ID(triggerID)
	value.Protocol = eventtrigger.WebhookProtocol(protocol)
	value.Status = eventtrigger.DeliveryStatus(status)
	if leaseUntil.Valid {
		at := leaseUntil.Time.UTC()
		value.LeaseUntil = &at
	}
	if payloadExpiresAt.Valid {
		at := payloadExpiresAt.Time.UTC()
		value.PayloadExpiresAt = &at
	}
	if dispatchedAt.Valid {
		at := dispatchedAt.Time.UTC()
		value.DispatchedAt = &at
	}
	if resultMessageID.Valid {
		record.ResultMessageID = resultMessageID.String
	}
	value.AvailableAt = value.AvailableAt.UTC()
	value.ReceivedAt = value.ReceivedAt.UTC()
	value.CreatedAt = value.CreatedAt.UTC()
	value.UpdatedAt = value.UpdatedAt.UTC()
	if err := value.Validate(); err != nil {
		return app.EventTriggerDeliveryRecord{}, domain.NewError(domain.CodeInvalidState, "stored event trigger delivery is invalid")
	}
	record.Delivery = value
	return record, nil
}

func (s *Store) AcceptEventTriggerDelivery(ctx context.Context, params app.AcceptEventTriggerDeliveryParams) (app.EventTriggerDeliveryRecord, bool, error) {
	delivery := params.Record.Delivery
	if err := params.Policy.Validate(); err != nil || delivery.Validate() != nil ||
		(delivery.Status != eventtrigger.DeliveryPending && delivery.Status != eventtrigger.DeliveryIgnored) ||
		(delivery.Status == eventtrigger.DeliveryPending && (len(params.Record.PayloadCipher) < 28 || len(params.Record.PayloadCipher) > 262172)) ||
		(delivery.Status == eventtrigger.DeliveryIgnored && len(params.Record.PayloadCipher) != 0) {
		return app.EventTriggerDeliveryRecord{}, false, domain.InvalidArgument("delivery", "webhook delivery record is invalid")
	}
	var stored app.EventTriggerDeliveryRecord
	inserted := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		trigger, err := lockCurrentDeliveryTrigger(ctx, tx, delivery)
		if err != nil {
			return err
		}
		var sourceVersion int64
		var sourceEnabled bool
		if err := tx.QueryRow(ctx, `SELECT authorization_version,enabled FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2 FOR SHARE`, delivery.OwnerID, delivery.TriggerID).Scan(&sourceVersion, &sourceEnabled); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeForbidden, "webhook trigger authorization is inactive")
			}
			return fmt.Errorf("read webhook delivery source authorization: %w", err)
		}
		if !sourceEnabled || sourceVersion != trigger.revision {
			return domain.NewError(domain.CodeConflict, "webhook trigger authorization changed before receipt")
		}
		already, err := findEventTriggerDelivery(ctx, tx, delivery.TriggerID, delivery.ExternalDeliveryID)
		if err == nil {
			if !bytesEqualHash(already.Delivery.PayloadSHA256, delivery.PayloadSHA256) {
				return domain.NewError(domain.CodeConflict, "webhook delivery ID was reused with different content")
			}
			stored = already
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read webhook delivery identity: %w", err)
		}
		var quotaGuard bool
		if err := tx.QueryRow(ctx, `SELECT singleton FROM event_trigger_delivery_quota_guard WHERE singleton=true FOR UPDATE`).Scan(&quotaGuard); err != nil {
			return fmt.Errorf("lock webhook delivery quota: %w", err)
		}
		now := trigger.now
		var recentCount int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM event_trigger_delivery_identities
WHERE trigger_id=$1 AND received_at >= $2::timestamptz - interval '1 minute'`, delivery.TriggerID, now).Scan(&recentCount); err != nil {
			return fmt.Errorf("count webhook delivery window: %w", err)
		}
		if recentCount >= int64(params.Policy.MaxDeliveriesPerTriggerMinute) {
			return eventTriggerDeliveryRateLimited("webhook trigger delivery window is full")
		}
		filtered := !containsDatabaseEventType(trigger.eventTypes, delivery.EventType)
		status := delivery.Status
		payloadCipher := params.Record.PayloadCipher
		if filtered {
			status = eventtrigger.DeliveryIgnored
			payloadCipher = nil
		} else if status != eventtrigger.DeliveryPending {
			return domain.InvalidArgument("delivery", "matching webhook event has an ignored status")
		}
		if !filtered {
			var duplicateFingerprint bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM event_trigger_delivery_identities
WHERE trigger_id=$1 AND payload_sha256=$2 AND external_delivery_id<>$3
  AND received_at >= $4::timestamptz - ($5 * interval '1 second'))`,
				delivery.TriggerID, delivery.PayloadSHA256, delivery.ExternalDeliveryID, now, params.Policy.FingerprintReviewWindow.Seconds()).Scan(&duplicateFingerprint); err != nil {
				return fmt.Errorf("check repeated webhook payload fingerprint: %w", err)
			}
			if duplicateFingerprint {
				status = eventtrigger.DeliveryPendingReview
			}
		}
		if status == eventtrigger.DeliveryPending || status == eventtrigger.DeliveryPendingReview {
			var globalPending, triggerPending int64
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM event_trigger_delivery_outbox
WHERE status IN ('pending','pending_review','processing')`).Scan(&globalPending); err != nil {
				return fmt.Errorf("count pending webhook deliveries: %w", err)
			}
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM event_trigger_delivery_outbox
WHERE trigger_id=$1 AND status IN ('pending','pending_review','processing')`, delivery.TriggerID).Scan(&triggerPending); err != nil {
				return fmt.Errorf("count pending deliveries for webhook trigger: %w", err)
			}
			if globalPending >= int64(params.Policy.MaxPendingTotal) || triggerPending >= int64(params.Policy.MaxPendingPerTrigger) {
				return eventTriggerDeliveryRateLimited("webhook delivery queue is full")
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO event_trigger_delivery_identities
(trigger_id,owner_id,external_delivery_id,receipt_id,payload_sha256,received_at,retain_until)
VALUES ($1,$2,$3,$4,$5,$6::timestamptz,$6::timestamptz+($7::double precision * interval '1 second'))`, delivery.TriggerID, delivery.OwnerID, delivery.ExternalDeliveryID,
			delivery.ReceiptID, delivery.PayloadSHA256, now, params.Policy.IdentityRetention.Seconds()); err != nil {
			return mapEventTriggerDeliveryInsertError(err)
		}
		var payloadExpiry any
		if len(payloadCipher) != 0 {
			payloadExpiry = now.Add(params.Policy.PayloadRetention)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO event_trigger_delivery_outbox
(receipt_id,trigger_id,owner_id,trigger_revision,secret_version,event_type,status,webhook_protocol,payload_ciphertext,payload_expires_at,
 attempts,lease_owner,lease_version,available_at,error_code,received_at,created_at,updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,0,'',0,$11,'',$11,$11,$11)`,
			delivery.ReceiptID, delivery.TriggerID, delivery.OwnerID, delivery.TriggerRevision, delivery.SecretVersion,
			delivery.EventType, status, delivery.Protocol, payloadCipher, payloadExpiry, now); err != nil {
			return fmt.Errorf("create webhook delivery outbox record: %w", err)
		}
		row, err := findEventTriggerDelivery(ctx, tx, delivery.TriggerID, delivery.ExternalDeliveryID)
		if err != nil {
			return fmt.Errorf("read created webhook delivery receipt: %w", err)
		}
		stored, inserted = row, true
		return nil
	})
	if err != nil {
		return app.EventTriggerDeliveryRecord{}, false, err
	}
	return stored, inserted, nil
}

type currentDeliveryTrigger struct {
	ownerID       string
	revision      int64
	secretVersion int64
	protocol      eventtrigger.EventTriggerProtocol
	enabled       bool
	expiresAt     pgtype.Timestamptz
	deletedAt     pgtype.Timestamptz
	eventTypes    []string
	now           time.Time
}

func lockCurrentDeliveryTrigger(ctx context.Context, tx pgx.Tx, delivery eventtrigger.Delivery) (currentDeliveryTrigger, error) {
	var trigger currentDeliveryTrigger
	err := tx.QueryRow(ctx, `SELECT owner_id,revision,secret_version,webhook_protocol,enabled,expires_at,deleted_at,event_types,clock_timestamp()
FROM event_triggers WHERE id=$1 FOR UPDATE`, delivery.TriggerID).Scan(
		&trigger.ownerID, &trigger.revision, &trigger.secretVersion, &trigger.protocol, &trigger.enabled,
		&trigger.expiresAt, &trigger.deletedAt, &trigger.eventTypes, &trigger.now,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return currentDeliveryTrigger{}, domain.NewError(domain.CodeNotFound, "webhook trigger not found")
		}
		return currentDeliveryTrigger{}, fmt.Errorf("lock webhook trigger for receipt: %w", err)
	}
	if trigger.ownerID != delivery.OwnerID || trigger.revision != delivery.TriggerRevision || trigger.secretVersion != delivery.SecretVersion ||
		string(trigger.protocol) != string(delivery.Protocol) {
		return currentDeliveryTrigger{}, domain.NewError(domain.CodeConflict, "webhook trigger configuration changed before receipt")
	}
	if !trigger.enabled || trigger.deletedAt.Valid || trigger.expiresAt.Valid && !trigger.expiresAt.Time.After(trigger.now) {
		return currentDeliveryTrigger{}, domain.NewError(domain.CodeForbidden, "webhook trigger is inactive")
	}
	return trigger, nil
}

func findEventTriggerDelivery(ctx context.Context, tx pgx.Tx, triggerID eventtrigger.ID, externalDeliveryID string) (app.EventTriggerDeliveryRecord, error) {
	query := `SELECT ` + eventTriggerDeliveryColumns + ` FROM event_trigger_delivery_identities i
JOIN event_trigger_delivery_outbox d ON d.receipt_id=i.receipt_id
WHERE i.trigger_id=$1 AND i.external_delivery_id=$2`
	return scanEventTriggerDelivery(tx.QueryRow(ctx, query, triggerID, externalDeliveryID))
}

func (s *Store) ListEventTriggerDeliveries(ctx context.Context, ownerID, triggerID string, limit int) ([]eventtrigger.Delivery, error) {
	if !domain.ValidUserID(ownerID) || !eventtrigger.ValidID(triggerID) || limit < 1 || limit > 100 {
		return nil, domain.InvalidArgument("deliveries", "event trigger delivery query is invalid")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+eventTriggerDeliveryColumns+`
FROM event_trigger_delivery_identities i JOIN event_trigger_delivery_outbox d ON d.receipt_id=i.receipt_id
WHERE i.owner_id=$1 AND i.trigger_id=$2
ORDER BY i.received_at DESC,i.receipt_id DESC LIMIT $3`, ownerID, triggerID, limit)
	if err != nil {
		return nil, fmt.Errorf("list event trigger deliveries: %w", err)
	}
	defer rows.Close()
	deliveries := make([]eventtrigger.Delivery, 0, limit)
	for rows.Next() {
		record, scanErr := scanEventTriggerDelivery(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan event trigger delivery: %w", scanErr)
		}
		deliveries = append(deliveries, record.Delivery)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate event trigger deliveries: %w", err)
	}
	return deliveries, nil
}

func (s *Store) ClaimEventTriggerDeliveries(ctx context.Context, params app.EventTriggerDeliveryClaimParams) ([]app.EventTriggerDeliveryRecord, error) {
	if !validPostgresDeliveryWorkerID(params.WorkerID) || params.Limit < 1 || params.Limit > 100 || params.Policy.Validate() != nil {
		return nil, domain.InvalidArgument("claim", "webhook delivery claim is invalid")
	}
	claimed := make([]app.EventTriggerDeliveryRecord, 0, params.Limit)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		// A durable Task-source or post_only result proves the side effect was
		// committed with this receipt. Finalize it even if configuration changed
		// before the worker could acknowledge the expired lease.
		if _, err := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox d SET
status='dispatched',dispatched_at=COALESCE(d.dispatched_at,clock_timestamp()),lease_owner='',lease_until=NULL,
error_code='',updated_at=clock_timestamp()
WHERE d.status='processing' AND d.lease_until<=clock_timestamp()
  AND (d.result_message_id IS NOT NULL OR EXISTS (
    SELECT 1 FROM event_trigger_delivery_identities i JOIN task_submission_sources source
      ON source.owner_id=i.owner_id AND source.source_kind='event_trigger'
      AND source.source_id=i.trigger_id AND source.source_receipt_id=i.receipt_id
    WHERE i.receipt_id=d.receipt_id AND i.owner_id=d.owner_id
  ))`); err != nil {
			return fmt.Errorf("reconcile completed webhook delivery side effects: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox d SET
status=CASE WHEN d.attempts < $1 THEN 'pending' ELSE 'unknown' END,
lease_owner='',lease_until=NULL,
error_code=CASE WHEN d.attempts < $1 THEN 'lease_expired_retry' ELSE 'attempts_exhausted' END,
available_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE d.status='processing' AND d.lease_until<=clock_timestamp()
  AND EXISTS (SELECT 1 FROM event_triggers t JOIN task_wait_event_sources source
    ON source.owner_id=t.owner_id AND source.source_id=t.id AND source.source_kind='webhook'
    WHERE t.id=d.trigger_id AND t.owner_id=d.owner_id AND t.revision=d.trigger_revision
      AND t.secret_version=d.secret_version AND t.enabled=true AND t.deleted_at IS NULL
      AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp()) AND source.enabled=true
      AND source.authorization_version=t.revision)`, params.Policy.MaxAttempts); err != nil {
			return fmt.Errorf("recover expired webhook delivery leases: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox d SET status='unknown',lease_owner='',lease_until=NULL,
error_code='worker_lease_expired',updated_at=clock_timestamp()
WHERE d.status='processing' AND d.lease_until<=clock_timestamp()`); err != nil {
			return fmt.Errorf("mark stale webhook delivery leases unknown: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox d SET status='failed',lease_owner='',lease_until=NULL,
error_code='trigger_changed',updated_at=clock_timestamp()
WHERE d.status='pending' AND NOT EXISTS (
  SELECT 1 FROM event_triggers t JOIN task_wait_event_sources source
    ON source.owner_id=t.owner_id AND source.source_id=t.id AND source.source_kind='webhook'
  WHERE t.id=d.trigger_id AND t.owner_id=d.owner_id AND t.revision=d.trigger_revision AND t.secret_version=d.secret_version
    AND t.enabled=true AND t.deleted_at IS NULL AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp())
    AND source.enabled=true AND source.authorization_version=t.revision
)`); err != nil {
			return fmt.Errorf("fail stale webhook deliveries: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox SET status='failed',lease_owner='',lease_until=NULL,
error_code='payload_expired',updated_at=clock_timestamp()
WHERE status='pending' AND (payload_ciphertext IS NULL OR payload_expires_at<=clock_timestamp())`); err != nil {
			return fmt.Errorf("fail expired webhook delivery payloads: %w", err)
		}
		rows, err := tx.Query(ctx, `SELECT `+eventTriggerDeliveryColumns+` FROM event_trigger_delivery_identities i
JOIN event_trigger_delivery_outbox d ON d.receipt_id=i.receipt_id
WHERE d.status='pending' AND d.available_at<=clock_timestamp()
ORDER BY d.available_at,d.received_at,d.receipt_id
LIMIT $1 FOR UPDATE OF d SKIP LOCKED`, params.Limit)
		if err != nil {
			return fmt.Errorf("select claimable webhook deliveries: %w", err)
		}
		candidates := make([]app.EventTriggerDeliveryRecord, 0, params.Limit)
		for rows.Next() {
			value, scanErr := scanEventTriggerDelivery(rows)
			if scanErr != nil {
				rows.Close()
				return fmt.Errorf("scan claimable webhook delivery: %w", scanErr)
			}
			candidates = append(candidates, value)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate claimable webhook deliveries: %w", err)
		}
		rows.Close()
		for _, candidate := range candidates {
			trigger, err := lockCurrentDeliveryTrigger(ctx, tx, candidate.Delivery)
			if err != nil {
				if domain.CodeOf(err) == domain.CodeConflict || domain.CodeOf(err) == domain.CodeForbidden || domain.CodeOf(err) == domain.CodeNotFound {
					if _, updateErr := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox SET status='failed',error_code='trigger_changed',
updated_at=clock_timestamp() WHERE receipt_id=$1 AND status='pending'`, candidate.Delivery.ReceiptID); updateErr != nil {
						return fmt.Errorf("fail stale webhook delivery: %w", updateErr)
					}
					continue
				}
				return err
			}
			var sourceVersion int64
			var sourceEnabled bool
			if err := tx.QueryRow(ctx, `SELECT authorization_version,enabled FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2 FOR SHARE`, candidate.Delivery.OwnerID, candidate.Delivery.TriggerID).Scan(&sourceVersion, &sourceEnabled); err != nil || !sourceEnabled || sourceVersion != trigger.revision {
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("verify webhook delivery source during claim: %w", err)
				}
				if _, updateErr := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox SET status='failed',error_code='trigger_changed',
updated_at=clock_timestamp() WHERE receipt_id=$1 AND status='pending'`, candidate.Delivery.ReceiptID); updateErr != nil {
					return fmt.Errorf("fail unauthorized webhook delivery: %w", updateErr)
				}
				continue
			}
			row, err := scanEventTriggerDeliveryWithPayload(tx.QueryRow(ctx, `UPDATE event_trigger_delivery_outbox d
SET status='processing',attempts=attempts+1,lease_owner=$2,lease_version=lease_version+1,
lease_until=clock_timestamp()+($3 * interval '1 second'),updated_at=clock_timestamp()
FROM event_trigger_delivery_identities i WHERE d.receipt_id=$1 AND i.receipt_id=d.receipt_id
RETURNING `+eventTriggerDeliveryColumns+`,d.payload_ciphertext`,
				candidate.Delivery.ReceiptID, params.WorkerID, params.Policy.LeaseDuration.Seconds()), true)
			if err != nil {
				return fmt.Errorf("claim webhook delivery: %w", err)
			}
			claimed = append(claimed, row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

func (s *Store) CompleteEventTriggerDelivery(ctx context.Context, completion app.EventTriggerDeliveryCompletion, policy app.EventTriggerDeliveryPolicy) (eventtrigger.Delivery, error) {
	if !domain.ValidOperationID(completion.ReceiptID) || !validPostgresDeliveryWorkerID(completion.WorkerID) || completion.LeaseVersion < 1 || policy.Validate() != nil ||
		(completion.Status != eventtrigger.DeliveryDispatched && completion.Status != eventtrigger.DeliveryFailed &&
			completion.Status != eventtrigger.DeliveryUnknown && completion.Status != eventtrigger.DeliveryPending) ||
		(completion.ErrorCode != "" && !eventtrigger.ValidDeliveryErrorCode(completion.ErrorCode)) ||
		((completion.Status == eventtrigger.DeliveryFailed || completion.Status == eventtrigger.DeliveryUnknown) && completion.ErrorCode == "") {
		return eventtrigger.Delivery{}, domain.InvalidArgument("completion", "webhook delivery completion is invalid")
	}
	var updated app.EventTriggerDeliveryRecord
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := scanEventTriggerDelivery(tx.QueryRow(ctx, `SELECT `+eventTriggerDeliveryColumns+`
FROM event_trigger_delivery_identities i JOIN event_trigger_delivery_outbox d ON d.receipt_id=i.receipt_id
WHERE i.receipt_id=$1 FOR UPDATE OF d`, completion.ReceiptID))
		if err != nil {
			return storeError("get webhook delivery for completion", "event trigger delivery", err)
		}
		if current.Delivery.Status != eventtrigger.DeliveryProcessing || current.Delivery.LeaseOwner != completion.WorkerID ||
			current.Delivery.LeaseVersion != completion.LeaseVersion || current.Delivery.LeaseUntil == nil {
			return domain.NewError(domain.CodeConflict, "webhook delivery lease is no longer current")
		}
		status := completion.Status
		errorCode := completion.ErrorCode
		availableAt := current.Delivery.AvailableAt
		if status == eventtrigger.DeliveryPending {
			if current.Delivery.Attempts >= policy.MaxAttempts {
				status = eventtrigger.DeliveryFailed
				if errorCode == "" {
					errorCode = "attempts_exhausted"
				}
			} else {
				availableAt = completion.RetryAt.UTC()
			}
		}
		updated, err = scanEventTriggerDelivery(tx.QueryRow(ctx, `UPDATE event_trigger_delivery_outbox d
SET status=$4,error_code=$5,available_at=$6,lease_owner='',lease_until=NULL,
dispatched_at=CASE WHEN $4='dispatched' THEN clock_timestamp() ELSE NULL END,updated_at=clock_timestamp()
FROM event_trigger_delivery_identities i
WHERE d.receipt_id=$1 AND i.receipt_id=d.receipt_id AND d.status='processing' AND d.lease_owner=$2 AND d.lease_version=$3
  AND d.lease_until>clock_timestamp()
RETURNING `+eventTriggerDeliveryColumns,
			completion.ReceiptID, completion.WorkerID, completion.LeaseVersion, status, errorCode, availableAt))
		if err != nil {
			return domain.NewError(domain.CodeConflict, "webhook delivery lease changed during completion")
		}
		return nil
	})
	return updated.Delivery, err
}

// CommitEventTriggerPostOnly stores the event as a visible conversation
// message, without creating a Task. The receipt-to-message link and message
// share a transaction so a recovered delivery cannot post twice.
func (s *Store) CommitEventTriggerPostOnly(ctx context.Context, params app.EventTriggerPostOnlyParams) (string, error) {
	config, err := params.Trigger.Normalize()
	delivery := params.Delivery
	if err != nil || config.Action != eventtrigger.ActionPostOnly || delivery.Validate() != nil ||
		delivery.Status != eventtrigger.DeliveryProcessing || delivery.OwnerID != config.OwnerID || delivery.TriggerID != config.ID ||
		delivery.TriggerRevision != config.Revision || delivery.SecretVersion != config.SecretVersion ||
		string(delivery.Protocol) != string(config.Protocol) || !containsDatabaseEventType(config.EventTypes, delivery.EventType) ||
		!utf8.ValidString(params.Content) || strings.TrimSpace(params.Content) == "" || utf8.RuneCountInString(params.Content) > 32768 {
		return "", domain.InvalidArgument("event_trigger_post_only", "webhook post_only receipt or message is invalid")
	}
	var messageID string
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockEventTrigger(ctx, tx, config.OwnerID, string(config.ID))
		if err != nil {
			return err
		}
		current := locked.Config
		if current.Revision != delivery.TriggerRevision || current.SecretVersion != delivery.SecretVersion ||
			current.Protocol != config.Protocol || current.Action != eventtrigger.ActionPostOnly || !current.Enabled ||
			!current.HasSecret || current.DeletedAt != nil ||
			current.TargetConversationID != config.TargetConversationID || !containsDatabaseEventType(current.EventTypes, delivery.EventType) {
			return domain.NewError(domain.CodeConflict, "webhook trigger configuration changed before post_only")
		}
		var authVersion int64
		var sourceEnabled bool
		if err := tx.QueryRow(ctx, `SELECT authorization_version,enabled FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2 FOR SHARE`, delivery.OwnerID, delivery.TriggerID).
			Scan(&authVersion, &sourceEnabled); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeForbidden, "webhook source authorization is inactive")
			}
			return fmt.Errorf("read webhook post_only source authorization: %w", err)
		}
		if !sourceEnabled || authVersion != delivery.TriggerRevision {
			return domain.NewError(domain.CodeConflict, "webhook source authorization changed before post_only")
		}
		currentDelivery, err := scanEventTriggerDelivery(tx.QueryRow(ctx, `SELECT `+eventTriggerDeliveryColumns+`
FROM event_trigger_delivery_identities i JOIN event_trigger_delivery_outbox d ON d.receipt_id=i.receipt_id
WHERE i.receipt_id=$1 AND i.trigger_id=$2 AND i.owner_id=$3 FOR UPDATE OF d`,
			delivery.ReceiptID, delivery.TriggerID, delivery.OwnerID))
		if err != nil {
			return storeError("lock webhook post_only receipt", "event trigger delivery", err)
		}
		stored := currentDelivery.Delivery
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return fmt.Errorf("read database time for webhook post_only lease: %w", err)
		}
		if stored.Status != eventtrigger.DeliveryProcessing || stored.LeaseOwner != delivery.LeaseOwner ||
			stored.LeaseVersion != delivery.LeaseVersion || stored.LeaseUntil == nil || !stored.LeaseUntil.After(now) ||
			current.ExpiresAt != nil && !current.ExpiresAt.After(now) ||
			stored.TriggerRevision != delivery.TriggerRevision || stored.SecretVersion != delivery.SecretVersion ||
			stored.Protocol != delivery.Protocol || stored.EventType != delivery.EventType ||
			!bytesEqualHash(stored.PayloadSHA256, delivery.PayloadSHA256) {
			return domain.NewError(domain.CodeConflict, "webhook post_only delivery lease or identity changed")
		}
		if currentDelivery.ResultMessageID != "" {
			messageID = currentDelivery.ResultMessageID
			return nil
		}
		var targetModelID string
		if err := tx.QueryRow(ctx, `SELECT model_id FROM conversations
WHERE id=$1 AND owner_id=$2 AND project_id IS NULL FOR UPDATE`, current.TargetConversationID, current.OwnerID).
			Scan(&targetModelID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "event trigger target conversation not found")
			}
			return fmt.Errorf("lock webhook post_only conversation: %w", err)
		}
		messageID, err = domain.NewMessageID()
		if err != nil {
			return fmt.Errorf("generate webhook post_only message ID: %w", err)
		}
		message := conversation.Message{
			ID: messageID, ConversationID: current.TargetConversationID, OwnerID: current.OwnerID, ActorID: current.OwnerID,
			Role: conversation.RoleAssistant, Content: params.Content, ModelID: targetModelID,
			SourceKind: "event_trigger", SourceExchangeID: delivery.ReceiptID, DeliveryStatus: conversation.DeliveryApplied,
		}
		if err := validateMessage(message); err != nil {
			return err
		}
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `UPDATE event_trigger_delivery_outbox SET result_message_id=$4,updated_at=clock_timestamp()
WHERE receipt_id=$1 AND status='processing' AND lease_owner=$2 AND lease_version=$3 AND lease_until>clock_timestamp()
  AND result_message_id IS NULL`, delivery.ReceiptID, delivery.LeaseOwner, delivery.LeaseVersion, messageID)
		if err != nil {
			return fmt.Errorf("link webhook post_only message to receipt: %w", err)
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "webhook post_only delivery lease changed during commit")
		}
		return nil
	})
	return messageID, err
}

func (s *Store) PurgeExpiredEventTriggerDeliveryPayloads(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 10_000 {
		return 0, domain.InvalidArgument("limit", "webhook payload purge limit is invalid")
	}
	result, err := s.pool.Exec(ctx, `WITH expired AS (
  SELECT receipt_id FROM event_trigger_delivery_outbox
  WHERE payload_ciphertext IS NOT NULL AND payload_expires_at<=clock_timestamp()
  ORDER BY payload_expires_at,receipt_id FOR UPDATE SKIP LOCKED LIMIT $1
)
UPDATE event_trigger_delivery_outbox d SET payload_ciphertext=NULL,payload_expires_at=NULL,updated_at=clock_timestamp()
FROM expired WHERE d.receipt_id=expired.receipt_id`, limit)
	if err != nil {
		return 0, fmt.Errorf("purge expired webhook delivery payloads: %w", err)
	}
	return result.RowsAffected(), nil
}

func (s *Store) PurgeExpiredEventTriggerDeliveryIdentities(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 10_000 {
		return 0, domain.InvalidArgument("limit", "webhook identity purge limit is invalid")
	}
	result, err := s.pool.Exec(ctx, `WITH expired AS (
  SELECT i.receipt_id FROM event_trigger_delivery_identities i
  JOIN event_trigger_delivery_outbox d ON d.receipt_id=i.receipt_id
  WHERE i.retain_until<=clock_timestamp() AND d.status IN ('ignored','dispatched','failed')
  ORDER BY i.retain_until,i.receipt_id FOR UPDATE OF i SKIP LOCKED LIMIT $1
)
DELETE FROM event_trigger_delivery_identities i USING expired
WHERE i.receipt_id=expired.receipt_id`, limit)
	if err != nil {
		return 0, fmt.Errorf("purge expired webhook delivery identities: %w", err)
	}
	return result.RowsAffected(), nil
}

func mapEventTriggerDeliveryInsertError(err error) error {
	var postgresErr *pgconn.PgError
	if errors.As(err, &postgresErr) && postgresErr.Code == "23505" {
		return domain.NewError(domain.CodeConflict, "webhook delivery identity already exists")
	}
	return fmt.Errorf("create webhook delivery identity: %w", err)
}

func eventTriggerDeliveryRateLimited(message string) error {
	err := domain.NewError(domain.CodeRateLimited, message)
	err.RetryAfter = time.Minute
	return err
}

func containsDatabaseEventType(values []string, eventType string) bool {
	for _, value := range values {
		if value == eventType {
			return true
		}
	}
	return false
}
func bytesEqualHash(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var difference byte
	for i := range left {
		difference |= left[i] ^ right[i]
	}
	return difference == 0
}

func validPostgresDeliveryWorkerID(value string) bool {
	return len(value) > 0 && len(value) <= 128 && !containsControlCharacter(value)
}

func containsControlCharacter(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
