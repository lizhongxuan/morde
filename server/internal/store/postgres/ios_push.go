package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/notification"
)

// These selection predicates also apply on notification tap. Never use the
// persisted actionable bit alone: a request can be answered/revoked/expired
// or superseded before the notification event consumer has marked it handled.
const iosPushNotificationJoins = `
JOIN tasks t ON t.id=n.task_id AND t.owner_id=n.owner_id
JOIN task_events e ON e.task_id=t.id AND e.sequence=n.event_sequence
`
const iosPushEligibility = `
n.source_event_id IS NULL
AND e.task_revision=t.current_revision AND t.current_revision=t.desired_revision
AND t.conversation_id IS NOT NULL
AND NOT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls uses_tool WHERE uses_tool.task_id=t.id)
AND ((n.project_id IS NULL AND t.project_id IS NULL) OR EXISTS (
  SELECT 1 FROM project_members pm
  WHERE pm.project_id=COALESCE(t.project_id,n.project_id) AND pm.user_id=n.owner_id
    AND (n.project_id IS NULL OR t.project_id IS NULL OR n.project_id=t.project_id)
))
AND (
  (n.kind='completed' AND t.status='completed')
  OR
  (n.actionable AND n.handled_at IS NULL AND t.status='waiting_user' AND (
    (n.kind='approval_required' AND EXISTS (
      SELECT 1 FROM task_pending_requests r WHERE r.id=n.request_id AND r.task_id=t.id
        AND r.version=n.request_version AND r.status='pending'
        AND (r.expires_at IS NULL OR r.expires_at>clock_timestamp())
    ))
    OR
    (n.kind='clarification_required' AND EXISTS (
      SELECT 1 FROM task_clarification_requests r WHERE r.id=n.request_id AND r.task_id=t.id
        AND r.version=n.request_version AND r.status='pending'
    ))
  ))
)
`
const iosPushActiveInstallation = `
i.platform='ios' AND i.revoked_at IS NULL
AND (i.expires_at IS NULL OR i.expires_at>clock_timestamp())
AND u.status='approved' AND NOT u.must_change_password
`

func (s *Store) RegisterIOSPushDevice(ctx context.Context, value app.IOSPushDevice) error {
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		var platform string
		err := tx.QueryRow(ctx, `SELECT i.platform FROM client_installations i JOIN users u ON u.id=i.owner_id
WHERE i.id=$1 AND i.owner_id=$2 AND i.revoked_at IS NULL
  AND (i.expires_at IS NULL OR i.expires_at>clock_timestamp())
  AND u.status='approved' AND NOT u.must_change_password
FOR UPDATE OF i`, value.InstallationID, value.OwnerID).Scan(&platform)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingIOSPushInstallation()
		}
		if err != nil {
			return fmt.Errorf("check push installation: %w", err)
		}
		if platform != "ios" {
			return domain.NewError(domain.CodeForbidden, "an iOS client credential is required")
		}
		// The same token can be re-claimed only from an installation that is
		// already expired, revoked, or owned by a disabled account.
		if _, err := tx.Exec(ctx, `DELETE FROM ios_push_devices d
USING client_installations i, users u
WHERE d.installation_id=i.id AND u.id=i.owner_id AND d.environment=$1 AND d.token_sha256=$2
  AND NOT (`+iosPushActiveInstallation+`)`, value.Environment, value.TokenHash); err != nil {
			return fmt.Errorf("remove inactive push registration: %w", err)
		}
		baseline, _, err := notificationDeliveryState(ctx, tx, value.OwnerID, true)
		if err != nil {
			return fmt.Errorf("establish push notification baseline: %w", err)
		}
		// A retry of the same opt-in is a no-op; do not skip pending events.
		_, err = tx.Exec(ctx, `INSERT INTO ios_push_devices
(installation_id,owner_id,environment,token_sha256,token_ciphertext,acknowledged_sequence)
VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (installation_id) DO UPDATE
SET environment=excluded.environment,token_sha256=excluded.token_sha256,token_ciphertext=excluded.token_ciphertext,
    acknowledged_sequence=CASE WHEN ios_push_devices.environment=excluded.environment
      THEN ios_push_devices.acknowledged_sequence ELSE excluded.acknowledged_sequence END,
    attempt_sequence=0,attempts=0,
    next_attempt_at='-infinity',lease_until='-infinity',lease_version=ios_push_devices.lease_version+1,
    registered_at=clock_timestamp()
WHERE ios_push_devices.token_sha256<>excluded.token_sha256 OR ios_push_devices.environment<>excluded.environment`,
			value.InstallationID, value.OwnerID, value.Environment, value.TokenHash, value.TokenCiphertext, baseline)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return domain.NewError(domain.CodeConflict, "device token is already registered by another active installation")
		}
		if err != nil {
			return fmt.Errorf("persist push registration: %w", err)
		}
		return nil
	})
}

func (s *Store) UnregisterIOSPushDevice(ctx context.Context, ownerID, installationID string) error {
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		var platform string
		err := tx.QueryRow(ctx, `SELECT platform FROM client_installations
WHERE id=$1 AND owner_id=$2 AND revoked_at IS NULL
  AND (expires_at IS NULL OR expires_at>clock_timestamp()) FOR UPDATE`, installationID, ownerID).Scan(&platform)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingIOSPushInstallation()
		}
		if err != nil {
			return fmt.Errorf("check push installation: %w", err)
		}
		if platform != "ios" {
			return domain.NewError(domain.CodeForbidden, "an iOS client credential is required")
		}
		if _, err := tx.Exec(ctx, `DELETE FROM ios_push_devices WHERE installation_id=$1 AND owner_id=$2`, installationID, ownerID); err != nil {
			return fmt.Errorf("remove push registration: %w", err)
		}
		return nil
	})
}

func missingIOSPushInstallation() error {
	return domain.NewError(domain.CodeNotFound, "push installation not found")
}

func (s *Store) GetIOSPushNotification(ctx context.Context, ownerID, installationID, id string) (notification.Notification, int64, error) {
	row := s.pool.QueryRow(ctx, `
SELECT e.task_revision,n.id,n.owner_id,n.task_id,n.event_sequence,COALESCE(n.source_event_id,0),
COALESCE(n.source_kind,''),COALESCE(n.source_id,''),COALESCE(n.source_version,0),
COALESCE(n.project_id,''),n.kind,n.summary,n.request_id,n.request_version,
n.actionable,n.read_at,n.handled_at,n.created_at
FROM notifications n `+iosPushNotificationJoins+`
JOIN client_installations i ON i.owner_id=n.owner_id AND i.id=$3
JOIN users u ON u.id=n.owner_id
WHERE n.id=$1 AND n.owner_id=$2 AND `+iosPushActiveInstallation+` AND `+iosPushEligibility, id, ownerID, installationID)
	var rev int64
	value, err := scanNotificationRow(iosPushDetailRow{row: row, revision: &rev})
	if errors.Is(err, pgx.ErrNoRows) {
		return notification.Notification{}, 0, domain.NewError(domain.CodeNotFound, "notification not found")
	}
	if err != nil {
		return notification.Notification{}, 0, fmt.Errorf("load current notification: %w", err)
	}
	return value, rev, nil
}

type iosPushDetailRow struct {
	row      pgx.Row
	revision *int64
}

func (r iosPushDetailRow) Scan(dest ...any) error {
	return r.row.Scan(append([]any{r.revision}, dest...)...)
}

func (s *Store) ClaimIOSPush(ctx context.Context, environment string) (app.IOSPushWork, bool, error) {
	row := s.pool.QueryRow(ctx, `
WITH next AS (
  SELECT d.installation_id,n.id,n.delivery_sequence,n.expires_at
  FROM ios_push_devices d
  JOIN client_installations i ON i.id=d.installation_id AND i.owner_id=d.owner_id
  JOIN users u ON u.id=d.owner_id
  JOIN LATERAL (
    SELECT n.id,n.delivery_sequence,n.created_at,
      CASE WHEN n.kind='approval_required' THEN LEAST(n.created_at+interval '1 hour', (
        SELECT r.expires_at FROM task_pending_requests r WHERE r.id=n.request_id AND r.task_id=t.id AND r.version=n.request_version
      )) ELSE n.created_at+interval '1 hour' END AS expires_at
    FROM notifications n `+iosPushNotificationJoins+`
    WHERE n.owner_id=d.owner_id AND n.delivery_sequence>d.acknowledged_sequence
      AND n.created_at>clock_timestamp()-interval '1 hour'
      AND `+iosPushEligibility+`
    ORDER BY n.delivery_sequence LIMIT 1
  ) n ON true
  WHERE d.environment=$1 AND d.next_attempt_at<=clock_timestamp() AND d.lease_until<=clock_timestamp()
    AND `+iosPushActiveInstallation+`
  ORDER BY n.created_at,d.installation_id
  LIMIT 1 FOR UPDATE OF d SKIP LOCKED
)
UPDATE ios_push_devices d SET lease_until=clock_timestamp()+interval '45 seconds',
  lease_version=d.lease_version+1,
  attempts=CASE WHEN d.attempt_sequence=next.delivery_sequence THEN d.attempts+1 ELSE 1 END,
  attempt_sequence=next.delivery_sequence
FROM next WHERE d.installation_id=next.installation_id
RETURNING d.owner_id,d.installation_id,d.environment,d.token_sha256,d.token_ciphertext,
next.id,next.delivery_sequence,d.lease_version,d.attempts,next.expires_at`, environment)
	var result app.IOSPushWork
	err := row.Scan(&result.OwnerID, &result.InstallationID, &result.Environment, &result.TokenHash, &result.TokenCiphertext,
		&result.NotificationID, &result.Sequence, &result.LeaseVersion, &result.Attempt, &result.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.IOSPushWork{}, false, nil
	}
	if err != nil {
		return app.IOSPushWork{}, false, fmt.Errorf("claim push notification: %w", err)
	}
	return result, true, nil
}

func (s *Store) IOSPushStillEligible(ctx context.Context, value app.IOSPushWork) (bool, error) {
	var eligible bool
	err := s.pool.QueryRow(ctx, `
SELECT EXISTS(
  SELECT 1 FROM notifications n `+iosPushNotificationJoins+`
  JOIN ios_push_devices d ON d.owner_id=n.owner_id
  JOIN client_installations i ON i.id=d.installation_id AND i.owner_id=d.owner_id
  JOIN users u ON u.id=d.owner_id
  WHERE n.id=$1 AND n.owner_id=$2 AND d.installation_id=$3 AND d.lease_version=$4
    AND n.delivery_sequence=$5 AND d.attempt_sequence=$5 AND d.token_sha256=$6
    AND d.lease_until>clock_timestamp()
    AND n.created_at>clock_timestamp()-interval '1 hour'
    AND `+iosPushActiveInstallation+` AND `+iosPushEligibility+`
)`, value.NotificationID, value.OwnerID, value.InstallationID, value.LeaseVersion, value.Sequence, value.TokenHash).Scan(&eligible)
	if err != nil {
		return false, fmt.Errorf("recheck push eligibility: %w", err)
	}
	return eligible, nil
}

func (s *Store) FinishIOSPush(ctx context.Context, value app.IOSPushWork, disposition app.IOSPushDisposition) error {
	args := []any{value.InstallationID, value.OwnerID, value.LeaseVersion, value.Sequence, value.TokenHash}
	where := ` WHERE installation_id=$1 AND owner_id=$2 AND lease_version=$3 AND attempt_sequence=$4 AND token_sha256=$5`
	var query string
	switch disposition {
	case app.IOSPushInvalidToken:
		query = `DELETE FROM ios_push_devices` + where
	case app.IOSPushRetry:
		if value.Attempt < 5 {
			query = `UPDATE ios_push_devices SET lease_until='-infinity',
  next_attempt_at=clock_timestamp()+CASE attempts WHEN 1 THEN interval '5 seconds' WHEN 2 THEN interval '30 seconds'
    WHEN 3 THEN interval '2 minutes' ELSE interval '5 minutes' END` + where
			break
		}
		fallthrough
	default:
		query = `UPDATE ios_push_devices SET acknowledged_sequence=GREATEST(acknowledged_sequence,$4),
  lease_until='-infinity',next_attempt_at='-infinity',attempt_sequence=0,attempts=0` + where
	}
	if _, err := s.pool.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("settle push notification: %w", err)
	}
	return nil
}
