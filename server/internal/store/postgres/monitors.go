package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const monitorColumns = `id,owner_id,conversation_id,status,condition_json,policy_json,action_json,expires_at,
version,authorization_version,generation,next_check_at,last_observation,lease_owner,lease_version,
lease_generation,lease_expires_at,created_at,updated_at`

var monitorWorkerIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,254}$`)

type monitorRowScanner interface {
	Scan(...any) error
}

type monitorQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// FindMonitorCreateReplay lets the app return an already-created monitor
// before it needs to recapture a volatile file baseline. The request hash is
// computed without server-generated baseline data.
func (s *Store) FindMonitorCreateReplay(ctx context.Context, idempotency app.IdempotencyRecord) (monitor.Record, bool, error) {
	if err := validateIdempotency(idempotency); err != nil {
		return monitor.Record{}, false, err
	}
	if idempotency.Operation != "monitor.create" || len(idempotency.RequestHash) != sha256.Size {
		return monitor.Record{}, false, domain.InvalidArgument("monitor_idempotency", "monitor idempotency request is invalid")
	}
	var requestHash []byte
	var resourceID string
	err := s.pool.QueryRow(ctx, `SELECT request_hash,resource_id FROM idempotency_keys
WHERE owner_id=$1 AND operation=$2 AND key=$3`, idempotency.OwnerID, idempotency.Operation, idempotency.Key).
		Scan(&requestHash, &resourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return monitor.Record{}, false, nil
	}
	if err != nil {
		return monitor.Record{}, false, fmt.Errorf("find monitor create idempotency receipt: %w", err)
	}
	if !bytes.Equal(requestHash, idempotency.RequestHash) {
		return monitor.Record{}, false, domain.NewError(domain.CodeIdempotencyConflict, "idempotency key was used for a different monitor request")
	}
	if !monitor.ValidID(resourceID) {
		return monitor.Record{}, false, domain.NewError(domain.CodeInvalidState, "stored monitor create receipt is invalid")
	}
	value, err := loadMonitor(ctx, s.pool, idempotency.OwnerID, resourceID, false)
	if err != nil {
		return monitor.Record{}, false, err
	}
	return value, true, nil
}

func (s *Store) CreateMonitor(ctx context.Context, value monitor.Record, idempotency app.IdempotencyRecord) (monitor.Record, bool, error) {
	value = value.Normalize()
	if err := value.Validate(); err != nil || value.Lease != nil || value.Status != monitor.StatusEnabled {
		return monitor.Record{}, false, domain.InvalidArgument("monitor", "monitor record is invalid")
	}
	if idempotency.OwnerID != value.OwnerID || idempotency.Operation != "monitor.create" ||
		idempotency.ResourceID != value.ID || !domain.ValidUserID(value.OwnerID) || !monitor.ValidID(value.ID) {
		return monitor.Record{}, false, domain.InvalidArgument("monitor", "monitor owner or idempotency fields are invalid")
	}
	conditionJSON, policyJSON, actionJSON, err := marshalMonitorConfig(value)
	if err != nil {
		return monitor.Record{}, false, err
	}
	var result monitor.Record
	var replayed bool
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		stored, replay, err := reserveIdempotency(ctx, tx, idempotency, value.ID, "")
		if err != nil {
			return err
		}
		if replay {
			if !monitor.ValidID(stored.ResourceID) {
				return domain.NewError(domain.CodeIdempotencyConflict, "monitor idempotency record is invalid")
			}
			result, err = loadMonitor(ctx, tx, value.OwnerID, stored.ResourceID, false)
			if err == nil {
				replayed = true
			}
			return err
		}
		var conversationExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversations WHERE id=$1 AND owner_id=$2)`,
			value.ConversationID, value.OwnerID).Scan(&conversationExists); err != nil {
			return fmt.Errorf("check monitor conversation authorization: %w", err)
		}
		if !conversationExists {
			return domain.NewError(domain.CodeForbidden, "monitor conversation is unavailable")
		}
		result, err = scanMonitor(tx.QueryRow(ctx, `INSERT INTO monitors (
id,owner_id,conversation_id,status,condition_json,policy_json,action_json,expires_at,
version,authorization_version,generation,next_check_at,created_at,updated_at)
VALUES ($1,$2,$3,$4,$5::jsonb,$6::jsonb,$7::jsonb,$8,$9,$10,$11,$12,$13,$14)
RETURNING `+monitorColumns, value.ID, value.OwnerID, value.ConversationID, string(value.Status), conditionJSON,
			policyJSON, actionJSON, value.Policy.ExpiresAt, value.Version, value.AuthorizationVersion, value.Generation,
			value.NextCheckAt, value.CreatedAt, value.UpdatedAt))
		if err != nil {
			return fmt.Errorf("create monitor: %w", err)
		}
		return nil
	})
	return result, replayed, err
}

func (s *Store) GetMonitor(ctx context.Context, ownerID, id string) (monitor.Record, error) {
	if !domain.ValidUserID(ownerID) || !monitor.ValidID(id) {
		return monitor.Record{}, domain.NewError(domain.CodeNotFound, "monitor not found")
	}
	return loadMonitor(ctx, s.pool, ownerID, id, false)
}

func (s *Store) ListMonitors(ctx context.Context, ownerID string, status monitor.Status, page app.PageRequest) (app.MonitorPage, error) {
	if !domain.ValidUserID(ownerID) || (status != "" && !status.Valid()) {
		return app.MonitorPage{}, domain.InvalidArgument("monitor_filter", "monitor filter is invalid")
	}
	if page.Search != "" {
		return app.MonitorPage{}, domain.InvalidArgument("search", "monitor search is unavailable")
	}
	limit, cursorAt, cursorID, err := pagination(page.Limit, page.Cursor)
	if err != nil {
		return app.MonitorPage{}, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+qualifiedMonitorColumns("m")+`
FROM monitors m
WHERE m.owner_id=$1 AND ($2='' OR m.status=$2)
  AND (NOT $3::boolean OR (m.created_at,m.id)<($4,$5))
ORDER BY m.created_at DESC,m.id DESC LIMIT $6`, ownerID, string(status), cursorAt.Valid, cursorAt, cursorID, limit+1)
	if err != nil {
		return app.MonitorPage{}, fmt.Errorf("list monitors: %w", err)
	}
	values := make([]monitor.Record, 0)
	for rows.Next() {
		value, err := scanMonitor(rows)
		if err != nil {
			rows.Close()
			return app.MonitorPage{}, fmt.Errorf("scan monitor: %w", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return app.MonitorPage{}, fmt.Errorf("iterate monitors: %w", err)
	}
	rows.Close()
	result := app.MonitorPage{Items: values}
	result.NextCursor = nextPageCursor(values, limit, func(value monitor.Record) (string, time.Time) {
		return value.ID, value.CreatedAt
	})
	if int32(len(values)) > limit {
		result.Items = values[:limit]
	}
	return result, nil
}

func (s *Store) ControlMonitor(ctx context.Context, ownerID, id string, action monitor.ControlAction,
	expectedVersion int64, idempotency app.IdempotencyRecord) (monitor.Record, error) {
	if !domain.ValidUserID(ownerID) || !monitor.ValidID(id) || expectedVersion < 1 ||
		idempotency.OwnerID != ownerID || idempotency.ResourceID != id ||
		idempotency.Operation != "monitor."+string(action) ||
		(action != monitor.ControlPause && action != monitor.ControlResume && action != monitor.ControlStop) {
		return monitor.Record{}, domain.InvalidArgument("monitor_action", "monitor action is invalid")
	}
	var result monitor.Record
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		stored, replay, err := reserveIdempotency(ctx, tx, idempotency, id, "")
		if err != nil {
			return err
		}
		if replay {
			if stored.ResourceID != id {
				return domain.NewError(domain.CodeIdempotencyConflict, "monitor idempotency resource changed")
			}
			result, err = loadMonitor(ctx, tx, ownerID, id, false)
			return err
		}
		current, err := loadMonitor(ctx, tx, ownerID, id, true)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return fmt.Errorf("read database clock for monitor control: %w", err)
		}
		updated, err := current.ApplyControl(action, expectedVersion, now)
		if err != nil {
			return err
		}
		var nextCheck any
		if updated.NextCheckAt != nil {
			nextCheck = *updated.NextCheckAt
		}
		row := tx.QueryRow(ctx, `UPDATE monitors SET status=$4,version=$5,generation=$6,next_check_at=$7,
lease_owner=NULL,lease_generation=NULL,lease_expires_at=NULL,updated_at=$8
WHERE id=$1 AND owner_id=$2 AND version=$3 AND generation=$9
RETURNING `+monitorColumns, id, ownerID, expectedVersion, string(updated.Status), updated.Version, updated.Generation,
			nextCheck, now, current.Generation)
		result, err = scanMonitor(row)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "monitor changed during control")
			}
			return fmt.Errorf("update monitor control: %w", err)
		}
		return nil
	})
	return result, err
}

// ClaimDueMonitors serializes through row locks, recovers expired leases, and
// uses PostgreSQL's clock for both due checks and lease deadlines.
func (s *Store) ClaimDueMonitors(ctx context.Context, limit int32, workerID string, leaseDuration time.Duration) ([]monitor.Record, error) {
	if limit < 1 || limit > 100 || !monitorWorkerIDPattern.MatchString(workerID) ||
		leaseDuration < 10*time.Second || leaseDuration > 10*time.Minute {
		return nil, domain.InvalidArgument("monitor_claim", "monitor claim fields are invalid")
	}
	values := make([]monitor.Record, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE monitors SET status='expired',version=version+1,generation=generation+1,
next_check_at=NULL,lease_owner=NULL,lease_generation=NULL,lease_expires_at=NULL,updated_at=clock_timestamp()
WHERE status IN ('enabled','paused') AND expires_at<=clock_timestamp()
  AND version<9223372036854775807 AND generation<9223372036854775807`); err != nil {
			return fmt.Errorf("expire due monitors: %w", err)
		}
		rows, err := tx.Query(ctx, `WITH due AS (
 SELECT id,owner_id FROM monitors
 WHERE status='enabled' AND next_check_at<=clock_timestamp() AND expires_at>clock_timestamp()
   AND (lease_expires_at IS NULL OR lease_expires_at<=clock_timestamp())
   AND lease_version<9223372036854775807
 ORDER BY next_check_at,id FOR UPDATE SKIP LOCKED LIMIT $1
)
UPDATE monitors m SET lease_owner=$2,lease_version=m.lease_version+1,lease_generation=m.generation,
lease_expires_at=clock_timestamp()+$3::double precision*interval '1 second',updated_at=clock_timestamp()
FROM due WHERE m.id=due.id AND m.owner_id=due.owner_id
RETURNING `+qualifiedMonitorColumns("m"), limit, workerID, leaseDuration.Seconds())
		if err != nil {
			return fmt.Errorf("claim due monitors: %w", err)
		}
		for rows.Next() {
			value, err := scanMonitor(rows)
			if err != nil {
				rows.Close()
				return fmt.Errorf("scan claimed monitor: %w", err)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate claimed monitors: %w", err)
		}
		rows.Close()
		return nil
	})
	return values, err
}

// CommitMonitorObservation commits the evidence and reschedule in one
// transaction after a database-clock lease and generation fence.
func (s *Store) CommitMonitorObservation(ctx context.Context, id, ownerID string, lease monitor.Lease,
	observation monitor.Observation, defaultInterval time.Duration) (monitor.Record, bool, error) {
	if !monitor.ValidID(id) || !domain.ValidUserID(ownerID) || lease.Owner == "" || lease.Version < 1 ||
		lease.Generation < 1 || lease.ExpiresAt.IsZero() || observation.Validate() != nil ||
		defaultInterval < 10*time.Second || defaultInterval > 24*time.Hour {
		return monitor.Record{}, false, domain.InvalidArgument("observation", "monitor observation commit is invalid")
	}
	evidenceJSON, err := json.Marshal(observation.Evidence)
	if err != nil {
		return monitor.Record{}, false, fmt.Errorf("encode monitor evidence: %w", err)
	}
	observationJSON, err := json.Marshal(observation)
	if err != nil {
		return monitor.Record{}, false, fmt.Errorf("encode monitor observation: %w", err)
	}
	var result monitor.Record
	var committed bool
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := loadMonitor(ctx, tx, ownerID, id, true)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return fmt.Errorf("read database clock for monitor observation: %w", err)
		}
		updated, err := current.ApplyObservation(observation, lease, now, defaultInterval)
		if err != nil {
			return err
		}
		var nextCheck any
		if updated.NextCheckAt != nil {
			nextCheck = *updated.NextCheckAt
		}
		row := tx.QueryRow(ctx, `UPDATE monitors SET status=$4,next_check_at=$5,last_observation=$6::jsonb,
lease_owner=NULL,lease_generation=NULL,lease_expires_at=NULL,updated_at=$7
WHERE id=$1 AND owner_id=$2 AND generation=$3 AND status='enabled'
  AND authorization_version=$10 AND lease_owner=$8 AND lease_version=$9
  AND lease_generation=$3 AND lease_expires_at>clock_timestamp()
RETURNING `+monitorColumns, id, ownerID, lease.Generation, string(updated.Status), nextCheck,
			observationJSON, now, lease.Owner, lease.Version, lease.AuthorizationVersion)
		result, err = scanMonitor(row)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "monitor lease changed during observation")
			}
			return fmt.Errorf("commit monitor observation: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO monitor_observations
(monitor_id,owner_id,generation,lease_version,outcome,reason,evidence,checked_at)
VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8)`, id, ownerID, lease.Generation, lease.Version,
			string(observation.Outcome), observation.Reason, evidenceJSON, observation.CheckedAt); err != nil {
			return fmt.Errorf("persist monitor observation: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM monitor_observations WHERE (monitor_id,generation,lease_version) IN (
 SELECT monitor_id,generation,lease_version FROM monitor_observations
 WHERE monitor_id=$1 ORDER BY checked_at DESC,generation DESC,lease_version DESC OFFSET 100
)`, id); err != nil {
			return fmt.Errorf("prune monitor observations: %w", err)
		}
		committed = true
		return nil
	})
	return result, committed, err
}

func loadMonitor(ctx context.Context, queryer monitorQueryer, ownerID, id string, forUpdate bool) (monitor.Record, error) {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	value, err := scanMonitor(queryer.QueryRow(ctx, `SELECT `+monitorColumns+`
FROM monitors WHERE owner_id=$1 AND id=$2`+lock, ownerID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return monitor.Record{}, domain.NewError(domain.CodeNotFound, "monitor not found")
	}
	if err != nil {
		return monitor.Record{}, fmt.Errorf("load monitor: %w", err)
	}
	return value, nil
}

func scanMonitor(row monitorRowScanner) (monitor.Record, error) {
	var value monitor.Record
	var conditionJSON, policyJSON, actionJSON []byte
	var lastObservationJSON []byte
	var expiresAt, nextCheckAt, leaseExpiresAt pgtype.Timestamptz
	var leaseOwner pgtype.Text
	var leaseGeneration, leaseVersion pgtype.Int8
	err := row.Scan(&value.ID, &value.OwnerID, &value.ConversationID, &value.Status,
		&conditionJSON, &policyJSON, &actionJSON, &expiresAt, &value.Version, &value.AuthorizationVersion,
		&value.Generation, &nextCheckAt, &lastObservationJSON, &leaseOwner, &leaseVersion,
		&leaseGeneration, &leaseExpiresAt, &value.CreatedAt, &value.UpdatedAt)
	if err != nil {
		return monitor.Record{}, err
	}
	if !expiresAt.Valid || !leaseVersion.Valid {
		return monitor.Record{}, errors.New("stored monitor expiry is missing")
	}
	value.LeaseVersion = leaseVersion.Int64
	if err := decodeMonitorJSON(conditionJSON, &value.Condition); err != nil {
		return monitor.Record{}, fmt.Errorf("decode monitor condition: %w", err)
	}
	if err := decodeMonitorJSON(policyJSON, &value.Policy); err != nil {
		return monitor.Record{}, fmt.Errorf("decode monitor policy: %w", err)
	}
	if !value.Policy.ExpiresAt.Equal(expiresAt.Time) {
		return monitor.Record{}, errors.New("stored monitor expiry does not match its policy")
	}
	if err := decodeMonitorJSON(actionJSON, &value.Action); err != nil {
		return monitor.Record{}, fmt.Errorf("decode monitor action: %w", err)
	}
	if nextCheckAt.Valid {
		next := nextCheckAt.Time
		value.NextCheckAt = &next
	}
	if len(lastObservationJSON) > 0 {
		var observation monitor.Observation
		if err := decodeMonitorJSON(lastObservationJSON, &observation); err != nil {
			return monitor.Record{}, fmt.Errorf("decode latest monitor observation: %w", err)
		}
		value.LastObservation = &observation
	}
	if leaseOwner.Valid {
		if !leaseGeneration.Valid || !leaseExpiresAt.Valid {
			return monitor.Record{}, errors.New("stored monitor lease is incomplete")
		}
		value.Lease = &monitor.Lease{
			Owner: leaseOwner.String, Version: leaseVersion.Int64, Generation: leaseGeneration.Int64,
			AuthorizationVersion: value.AuthorizationVersion, ExpiresAt: leaseExpiresAt.Time,
		}
	} else if leaseGeneration.Valid || leaseExpiresAt.Valid {
		return monitor.Record{}, errors.New("stored monitor lease has partial identity")
	}
	if err := value.Validate(); err != nil {
		return monitor.Record{}, fmt.Errorf("validate stored monitor: %w", err)
	}
	return value, nil
}

func marshalMonitorConfig(value monitor.Record) ([]byte, []byte, []byte, error) {
	conditionJSON, err := json.Marshal(value.Condition)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode monitor condition: %w", err)
	}
	policyJSON, err := json.Marshal(value.Policy)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode monitor policy: %w", err)
	}
	actionJSON, err := json.Marshal(value.Action)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode monitor action: %w", err)
	}
	return conditionJSON, policyJSON, actionJSON, nil
}

func decodeMonitorJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("stored monitor JSON has trailing content")
		}
		return err
	}
	return nil
}

func qualifiedMonitorColumns(alias string) string {
	columns := strings.Split(monitorColumns, ",")
	for i := range columns {
		columns[i] = alias + "." + strings.TrimSpace(columns[i])
	}
	return strings.Join(columns, ",")
}

func (s *Store) GetMonitorObservationHistory(ctx context.Context, ownerID, id string, limit int32) ([]monitor.Observation, error) {
	if !domain.ValidUserID(ownerID) || !monitor.ValidID(id) || limit < 1 || limit > 100 {
		return nil, domain.InvalidArgument("monitor_observations", "monitor observation query is invalid")
	}
	if _, err := s.GetMonitor(ctx, ownerID, id); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT outcome,reason,evidence,checked_at FROM monitor_observations
WHERE owner_id=$1 AND monitor_id=$2 ORDER BY checked_at DESC,generation DESC,lease_version DESC LIMIT $3`, ownerID, id, limit)
	if err != nil {
		return nil, fmt.Errorf("list monitor observations: %w", err)
	}
	values := make([]monitor.Observation, 0)
	for rows.Next() {
		var value monitor.Observation
		var evidenceJSON []byte
		if err := rows.Scan(&value.Outcome, &value.Reason, &evidenceJSON, &value.CheckedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan monitor observation: %w", err)
		}
		if err := decodeMonitorJSON(evidenceJSON, &value.Evidence); err != nil {
			rows.Close()
			return nil, fmt.Errorf("decode monitor observation evidence: %w", err)
		}
		if err := value.Validate(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("validate monitor observation: %w", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate monitor observations: %w", err)
	}
	rows.Close()
	return values, nil
}
