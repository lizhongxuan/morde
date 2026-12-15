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
	"morde/server/internal/domain/task"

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
		var stepWaitTarget bool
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
		if value.Action.Kind == monitor.ActionResume {
			stepWaitTarget, err = validateMonitorStepWaitTargetInTx(ctx, tx, value.OwnerID, value.ConversationID, value.Action, true)
			if err != nil {
				return err
			}
			if stepWaitTarget {
				var authorizationVersion int64
				if err := tx.QueryRow(ctx, `SELECT auth_version FROM tasks WHERE id=$1 AND owner_id=$2`,
					value.Action.TaskID, value.OwnerID).Scan(&authorizationVersion); err != nil {
					return err
				}
				if authorizationVersion != value.AuthorizationVersion {
					return domain.NewError(domain.CodeConflict, "monitor Task authorization changed before binding")
				}
			}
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
		if value.Action.Kind == monitor.ActionResume {
			if _, err := tx.Exec(ctx, `INSERT INTO task_wait_event_sources
(owner_id,source_kind,source_id,authorization_version,enabled) VALUES ($1,'monitor',$2,$3,true)`,
				value.OwnerID, value.ID, value.Generation); err != nil {
				return fmt.Errorf("register monitor Task wait authorization: %w", err)
			}
			if stepWaitTarget {
				binding := app.TaskPlanStepWaitSourceBinding{TaskID: value.Action.TaskID, OwnerID: value.OwnerID,
					TaskRevision: value.Action.TaskRevision, WaitSequence: value.Action.WaitSequence,
					SourceKind: task.TaskWaitEventSourceMonitor, SourceID: value.ID, SourceAuthorizationVersion: value.Generation,
					EventType: value.Action.EventType}
				if err := bindTaskPlanStepWaitSourceInTx(ctx, tx, binding); err != nil {
					return err
				}
			}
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
		if current.Action.Kind == monitor.ActionResume {
			enabled := updated.Status == monitor.StatusEnabled || updated.Status == monitor.StatusSatisfied
			tag, err := tx.Exec(ctx, `UPDATE task_wait_event_sources SET authorization_version=$4,enabled=$5,
updated_at=clock_timestamp() WHERE owner_id=$1 AND source_kind='monitor' AND source_id=$2 AND authorization_version=$3`,
				ownerID, id, current.Generation, updated.Generation, enabled)
			if err != nil {
				return fmt.Errorf("update monitor Task wait authorization: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "monitor Task wait authorization changed")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE monitor_action_outbox SET status='cancelled',completed_at=clock_timestamp(),
last_error_code='monitor_changed',claim_owner=NULL,claim_expires_at=NULL
WHERE monitor_id=$1 AND owner_id=$2 AND status='pending' AND generation<>$3
  AND NOT EXISTS (SELECT 1 FROM task_external_wait_events event WHERE event.event_id=monitor_action_outbox.id
    AND event.owner_id=monitor_action_outbox.owner_id AND event.task_id=monitor_action_outbox.target_task_id
    AND event.task_revision=monitor_action_outbox.target_task_revision AND event.wait_seq=monitor_action_outbox.target_wait_sequence
    AND event.event_type=monitor_action_outbox.target_event_type AND event.source_kind='monitor'
    AND event.source_id=monitor_action_outbox.monitor_id AND event.source_authorization_version=monitor_action_outbox.generation)
  AND NOT EXISTS (SELECT 1 FROM task_plan_step_wait_events event WHERE event.event_id=monitor_action_outbox.id
    AND event.owner_id=monitor_action_outbox.owner_id AND event.task_id=monitor_action_outbox.target_task_id
    AND event.task_revision=monitor_action_outbox.target_task_revision AND event.wait_seq=monitor_action_outbox.target_wait_sequence
    AND event.event_type=monitor_action_outbox.target_event_type AND event.source_kind='monitor'
    AND event.source_id=monitor_action_outbox.monitor_id AND event.source_authorization_version=monitor_action_outbox.generation)`,
			id, ownerID, updated.Generation); err != nil {
			return fmt.Errorf("cancel stale monitor actions after control: %w", err)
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
		if _, err := tx.Exec(ctx, `WITH expired AS (
 UPDATE monitors SET status='expired',version=version+1,generation=generation+1,
   next_check_at=NULL,lease_owner=NULL,lease_generation=NULL,lease_expires_at=NULL,updated_at=clock_timestamp()
 WHERE (status IN ('enabled','paused') OR
     (status='satisfied' AND EXISTS (SELECT 1 FROM monitor_action_outbox pending
       WHERE pending.monitor_id=monitors.id AND pending.owner_id=monitors.owner_id AND pending.status='pending')))
   AND expires_at<=clock_timestamp()
   AND NOT EXISTS (SELECT 1 FROM task_plan_step_wait_events event JOIN task_plan_step_waits wait
     ON wait.task_id=event.task_id AND wait.task_revision=event.task_revision AND wait.wait_seq=event.wait_seq
     WHERE event.owner_id=monitors.owner_id AND event.source_kind='monitor' AND event.source_id=monitors.id
       AND event.source_authorization_version=monitors.generation AND wait.state IN ('prepared','active','ready'))
   AND version<9223372036854775807 AND generation<9223372036854775807
 RETURNING id,owner_id,generation
)
UPDATE task_wait_event_sources source SET authorization_version=expired.generation,enabled=false,updated_at=clock_timestamp()
FROM expired WHERE source.owner_id=expired.owner_id AND source.source_kind='monitor' AND source.source_id=expired.id`); err != nil {
			return fmt.Errorf("expire due monitors: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE monitor_action_outbox outbox SET status='cancelled',completed_at=clock_timestamp(),
last_error_code='monitor_expired',claim_owner=NULL,claim_expires_at=NULL
FROM monitors current WHERE current.id=outbox.monitor_id AND current.owner_id=outbox.owner_id
  AND outbox.status='pending' AND (current.status='expired' OR current.generation<>outbox.generation)
  AND NOT EXISTS (SELECT 1 FROM task_external_wait_events event WHERE event.event_id=outbox.id
    AND event.owner_id=outbox.owner_id AND event.task_id=outbox.target_task_id
    AND event.task_revision=outbox.target_task_revision AND event.wait_seq=outbox.target_wait_sequence
    AND event.event_type=outbox.target_event_type AND event.source_kind='monitor'
    AND event.source_id=outbox.monitor_id AND event.source_authorization_version=outbox.generation)
  AND NOT EXISTS (SELECT 1 FROM task_plan_step_wait_events event WHERE event.event_id=outbox.id
    AND event.owner_id=outbox.owner_id AND event.task_id=outbox.target_task_id
    AND event.task_revision=outbox.target_task_revision AND event.wait_seq=outbox.target_wait_sequence
    AND event.event_type=outbox.target_event_type AND event.source_kind='monitor'
    AND event.source_id=outbox.monitor_id AND event.source_authorization_version=outbox.generation)`); err != nil {
			return fmt.Errorf("cancel monitor actions for expired monitors: %w", err)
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
		priorWasSatisfied := current.LastObservation != nil && current.LastObservation.Outcome == monitor.OutcomeSatisfied
		if observation.Outcome == monitor.OutcomeSatisfied && !priorWasSatisfied {
			receiptID, err := domain.NewOperationID()
			if err != nil {
				return fmt.Errorf("generate monitor action receipt ID: %w", err)
			}
			digest := app.MonitorActionConfigDigest(current.Monitor)
			if len(digest) != sha256.Size {
				return domain.NewError(domain.CodeInvalidState, "monitor action configuration digest is unavailable")
			}
			var taskID, eventType any
			var taskRevision, waitSequence any
			if updated.Action.Kind == monitor.ActionResume {
				taskID, taskRevision, waitSequence, eventType = updated.Action.TaskID, updated.Action.TaskRevision,
					updated.Action.WaitSequence, updated.Action.EventType
			}
			if _, err := tx.Exec(ctx, `INSERT INTO monitor_action_outbox
(id,monitor_id,owner_id,generation,monitor_version,authorization_version,observation_lease,action_kind,
target_task_id,target_task_revision,target_wait_sequence,target_event_type,config_digest)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, receiptID, id, ownerID,
				updated.Generation, updated.Version, updated.AuthorizationVersion, lease.Version, string(updated.Action.Kind),
				taskID, taskRevision, waitSequence, eventType, digest); err != nil {
				return fmt.Errorf("persist monitor action receipt: %w", err)
			}
		}
		committed = true
		return nil
	})
	return result, committed, err
}

func (s *Store) ClaimMonitorActions(ctx context.Context, workerID string, limit int32,
	leaseDuration time.Duration) ([]app.MonitorActionClaim, error) {
	if !monitorWorkerIDPattern.MatchString(workerID) || limit < 1 || limit > 100 ||
		leaseDuration < 10*time.Second || leaseDuration > 10*time.Minute {
		return nil, domain.InvalidArgument("monitor_action_claim", "monitor action claim fields are invalid")
	}
	claims := make([]app.MonitorActionClaim, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `WITH due AS (
 SELECT id FROM monitor_action_outbox
 WHERE status='pending' AND next_attempt_at<=clock_timestamp()
   AND (claim_expires_at IS NULL OR claim_expires_at<=clock_timestamp())
   AND claim_version<9223372036854775807
 ORDER BY next_attempt_at,created_at,id FOR UPDATE SKIP LOCKED LIMIT $1
)
UPDATE monitor_action_outbox action SET claim_owner=$2,claim_version=action.claim_version+1,
claim_expires_at=clock_timestamp()+$3::double precision*interval '1 second',attempts=action.attempts+1
FROM due WHERE action.id=due.id
RETURNING action.id,action.owner_id,action.monitor_id,action.generation,action.monitor_version,
action.authorization_version,action.observation_lease,action.action_kind,COALESCE(action.target_task_id,''),
COALESCE(action.target_task_revision,0),COALESCE(action.target_wait_sequence,0),COALESCE(action.target_event_type,''),
action.config_digest,action.claim_owner,action.claim_version,action.attempts,action.claim_expires_at`,
			limit, workerID, leaseDuration.Seconds())
		if err != nil {
			return fmt.Errorf("claim pending monitor actions: %w", err)
		}
		for rows.Next() {
			var claim app.MonitorActionClaim
			var actionKind string
			if err := rows.Scan(&claim.ID, &claim.OwnerID, &claim.MonitorID, &claim.Generation, &claim.MonitorVersion,
				&claim.AuthorizationVersion, &claim.ObservationLease, &actionKind, &claim.TaskID, &claim.TaskRevision,
				&claim.WaitSequence, &claim.EventType, &claim.ConfigDigest, &claim.ClaimOwner, &claim.ClaimVersion,
				&claim.Attempts, &claim.ClaimExpiresAt); err != nil {
				rows.Close()
				return fmt.Errorf("scan claimed monitor action: %w", err)
			}
			claim.ActionKind = monitor.ActionKind(actionKind)
			claims = append(claims, claim)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate claimed monitor actions: %w", err)
		}
		rows.Close()
		return nil
	})
	return claims, err
}

func (s *Store) IsCurrentMonitorAction(ctx context.Context, claim app.MonitorActionClaim) (bool, error) {
	if err := validateMonitorActionClaim(claim); err != nil {
		return false, err
	}
	return isCurrentMonitorActionQuery(ctx, s.pool, claim)
}

func (s *Store) HasAcceptedMonitorWaitEvent(ctx context.Context, claim app.MonitorActionClaim) (bool, error) {
	if err := validateMonitorActionClaim(claim); err != nil || claim.ActionKind != monitor.ActionResume {
		return false, domain.InvalidArgument("monitor_action_claim", "monitor wait action claim is invalid")
	}
	var accepted bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM monitor_action_outbox action
 JOIN task_external_wait_events event ON event.event_id=action.id
 WHERE action.id=$1 AND action.owner_id=$2 AND action.monitor_id=$3
   AND action.action_kind='resume_wait' AND event.owner_id=action.owner_id
   AND event.task_id=action.target_task_id AND event.task_revision=action.target_task_revision
   AND event.wait_seq=action.target_wait_sequence AND event.event_type=action.target_event_type
   AND event.source_kind='monitor' AND event.source_id=action.monitor_id
   AND event.source_authorization_version=action.generation
) OR EXISTS (
 SELECT 1 FROM monitor_action_outbox action
 JOIN task_plan_step_wait_events event ON event.event_id=action.id
 WHERE action.id=$1 AND action.owner_id=$2 AND action.monitor_id=$3
   AND action.action_kind='resume_wait' AND event.owner_id=action.owner_id
   AND event.task_id=action.target_task_id AND event.task_revision=action.target_task_revision
   AND event.wait_seq=action.target_wait_sequence AND event.event_type=action.target_event_type
   AND event.source_kind='monitor' AND event.source_id=action.monitor_id
   AND event.source_authorization_version=action.generation
)`, claim.ID, claim.OwnerID, claim.MonitorID).Scan(&accepted)
	if err != nil {
		return false, fmt.Errorf("check stable monitor wait event receipt: %w", err)
	}
	return accepted, nil
}

func (s *Store) EnqueueMonitorNotification(ctx context.Context, claim app.MonitorActionClaim) error {
	if err := validateMonitorActionClaim(claim); err != nil || claim.ActionKind != monitor.ActionNotify {
		return domain.InvalidArgument("monitor_action_claim", "monitor notification action claim is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := loadMonitor(ctx, tx, claim.OwnerID, claim.MonitorID, true)
		if err != nil {
			return err
		}
		if !monitorActionRecordMatches(current, claim) {
			return domain.NewError(domain.CodeConflict, "monitor action configuration changed")
		}
		latest, err := isCurrentMonitorActionQuery(ctx, tx, claim)
		if err != nil {
			return err
		}
		if !latest {
			return domain.NewError(domain.CodeConflict, "monitor action observation was superseded")
		}
		var conversationID string
		if err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id=$1 AND owner_id=$2 FOR SHARE`,
			current.ConversationID, current.OwnerID).Scan(&conversationID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeForbidden, "monitor notification conversation is unavailable")
			}
			return fmt.Errorf("recheck monitor notification conversation: %w", err)
		}
		var insertedID int64
		err = tx.QueryRow(ctx, `INSERT INTO notification_source_events
(source_kind,source_id,source_version,event_kind,recipient_id)
VALUES ('monitor',$1,$2,'monitor_satisfied',$3)
ON CONFLICT DO NOTHING RETURNING id`, claim.MonitorID, claim.ObservationLease, claim.OwnerID).Scan(&insertedID)
		if errors.Is(err, pgx.ErrNoRows) {
			var existing bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM notification_source_events
WHERE source_kind='monitor' AND source_id=$1 AND source_version=$2 AND event_kind='monitor_satisfied' AND recipient_id=$3)`,
				claim.MonitorID, claim.ObservationLease, claim.OwnerID).Scan(&existing); err != nil {
				return fmt.Errorf("verify monitor notification receipt replay: %w", err)
			}
			if !existing {
				return domain.NewError(domain.CodeConflict, "monitor notification identity conflicts with another event")
			}
		} else if err != nil {
			return fmt.Errorf("enqueue monitor notification source event: %w", err)
		}
		if err := completeMonitorActionTx(ctx, tx, claim, false); err != nil {
			return err
		}
		return nil
	})
}

func (s *Store) CompleteMonitorAction(ctx context.Context, claim app.MonitorActionClaim) error {
	if err := validateMonitorActionClaim(claim); err != nil || claim.ActionKind != monitor.ActionResume {
		return domain.InvalidArgument("monitor_action_claim", "monitor wait action claim is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := loadMonitor(ctx, tx, claim.OwnerID, claim.MonitorID, true)
		if err != nil {
			return err
		}
		if err := completeMonitorActionTx(ctx, tx, claim, true); err != nil {
			return err
		}
		if current.Policy.Mode == monitor.ModeOnce && current.Generation == claim.Generation && current.Status == monitor.StatusSatisfied {
			var stepEvent bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_events event
WHERE event.event_id=$1 AND event.owner_id=$2 AND event.task_id=$3 AND event.task_revision=$4 AND event.wait_seq=$5
 AND event.source_kind='monitor' AND event.source_id=$6 AND event.source_authorization_version=$7 AND event.event_type=$8)`,
				claim.ID, claim.OwnerID, claim.TaskID, claim.TaskRevision, claim.WaitSequence, claim.MonitorID, claim.Generation, claim.EventType).Scan(&stepEvent); err != nil {
				return err
			}
			// Step waits still need to consume the already authorized event. A
			// later explicit revoke changes the source version or Task authority.
			if !stepEvent {
				if _, err := tx.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false,updated_at=clock_timestamp()
WHERE owner_id=$1 AND source_kind='monitor' AND source_id=$2 AND authorization_version=$3`,
					claim.OwnerID, claim.MonitorID, claim.Generation); err != nil {
					return fmt.Errorf("disable completed one-time monitor Task wait grant: %w", err)
				}
			}
		}
		return nil
	})
}

func completeMonitorActionTx(ctx context.Context, tx pgx.Tx, claim app.MonitorActionClaim, requireWaitEvent bool) error {
	var status, claimOwner string
	var claimVersion int64
	err := tx.QueryRow(ctx, `SELECT status,COALESCE(claim_owner,''),claim_version
FROM monitor_action_outbox WHERE id=$1 AND owner_id=$2 AND monitor_id=$3 FOR UPDATE`,
		claim.ID, claim.OwnerID, claim.MonitorID).Scan(&status, &claimOwner, &claimVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "monitor action receipt not found")
	}
	if err != nil {
		return fmt.Errorf("lock monitor action receipt: %w", err)
	}
	if status == "dispatched" {
		return nil
	}
	if status != "pending" || claimOwner != claim.ClaimOwner || claimVersion != claim.ClaimVersion {
		return domain.NewError(domain.CodeConflict, "monitor action receipt lease changed")
	}
	if requireWaitEvent {
		var accepted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM task_external_wait_events event JOIN monitor_action_outbox action ON action.id=$1
 WHERE event.event_id=action.id AND event.owner_id=action.owner_id AND event.task_id=action.target_task_id
   AND event.task_revision=action.target_task_revision AND event.wait_seq=action.target_wait_sequence
   AND event.event_type=action.target_event_type AND event.source_kind='monitor'
   AND event.source_id=action.monitor_id AND event.source_authorization_version=action.generation
) OR EXISTS (
 SELECT 1 FROM task_plan_step_wait_events event JOIN monitor_action_outbox action ON action.id=$1
 WHERE event.event_id=action.id AND event.owner_id=action.owner_id AND event.task_id=action.target_task_id
   AND event.task_revision=action.target_task_revision AND event.wait_seq=action.target_wait_sequence
   AND event.event_type=action.target_event_type AND event.source_kind='monitor'
   AND event.source_id=action.monitor_id AND event.source_authorization_version=action.generation
)`, claim.ID).Scan(&accepted); err != nil {
			return fmt.Errorf("verify accepted monitor Task wait event: %w", err)
		}
		if !accepted {
			return domain.NewError(domain.CodeConflict, "monitor Task wait event receipt is missing")
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE monitor_action_outbox SET status='dispatched',completed_at=clock_timestamp(),
claim_owner=NULL,claim_expires_at=NULL,last_error_code=NULL
WHERE id=$1 AND owner_id=$2 AND monitor_id=$3 AND status='pending' AND claim_owner=$4 AND claim_version=$5`,
		claim.ID, claim.OwnerID, claim.MonitorID, claim.ClaimOwner, claim.ClaimVersion)
	if err != nil {
		return fmt.Errorf("complete monitor action receipt: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "monitor action receipt lease changed")
	}
	return nil
}

func (s *Store) CancelMonitorAction(ctx context.Context, claim app.MonitorActionClaim, code string) error {
	if err := validateMonitorActionClaim(claim); err != nil || !monitorActionErrorCodePattern.MatchString(code) {
		return domain.InvalidArgument("monitor_action_claim", "monitor action cancellation is invalid")
	}
	tag, err := s.pool.Exec(ctx, `UPDATE monitor_action_outbox SET status='cancelled',completed_at=clock_timestamp(),
claim_owner=NULL,claim_expires_at=NULL,last_error_code=$6
WHERE id=$1 AND owner_id=$2 AND monitor_id=$3 AND status='pending' AND claim_owner=$4 AND claim_version=$5`,
		claim.ID, claim.OwnerID, claim.MonitorID, claim.ClaimOwner, claim.ClaimVersion, code)
	if err != nil {
		return fmt.Errorf("cancel monitor action receipt: %w", err)
	}
	if tag.RowsAffected() != 1 {
		var status string
		if err := s.pool.QueryRow(ctx, `SELECT status FROM monitor_action_outbox
WHERE id=$1 AND owner_id=$2 AND monitor_id=$3`, claim.ID, claim.OwnerID, claim.MonitorID).Scan(&status); err == nil &&
			(status == "cancelled" || status == "dispatched") {
			return nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read monitor action receipt after cancellation race: %w", err)
		}
		return domain.NewError(domain.CodeConflict, "monitor action receipt lease changed")
	}
	return nil
}

func (s *Store) RetryMonitorAction(ctx context.Context, claim app.MonitorActionClaim, code string, delay time.Duration) error {
	if err := validateMonitorActionClaim(claim); err != nil || !monitorActionErrorCodePattern.MatchString(code) ||
		delay < time.Second || delay > 5*time.Minute {
		return domain.InvalidArgument("monitor_action_claim", "monitor action retry is invalid")
	}
	tag, err := s.pool.Exec(ctx, `UPDATE monitor_action_outbox SET next_attempt_at=clock_timestamp()+$6::double precision*interval '1 second',
claim_owner=NULL,claim_expires_at=NULL,last_error_code=$7
WHERE id=$1 AND owner_id=$2 AND monitor_id=$3 AND status='pending' AND claim_owner=$4 AND claim_version=$5`,
		claim.ID, claim.OwnerID, claim.MonitorID, claim.ClaimOwner, claim.ClaimVersion, delay.Seconds(), code)
	if err != nil {
		return fmt.Errorf("schedule monitor action retry: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "monitor action receipt lease changed")
	}
	return nil
}

var monitorActionErrorCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func validateMonitorActionClaim(claim app.MonitorActionClaim) error {
	return claim.Validate()
}

func isCurrentMonitorActionQuery(ctx context.Context, queryer monitorQueryer, claim app.MonitorActionClaim) (bool, error) {
	query := `SELECT EXISTS (
 SELECT 1 FROM monitor_action_outbox action JOIN monitors current
   ON current.id=action.monitor_id AND current.owner_id=action.owner_id
 WHERE action.id=$1 AND action.owner_id=$2 AND action.monitor_id=$3 AND action.status='pending'
   AND action.claim_owner=$4 AND action.claim_version=$5
   AND action.generation=$6 AND action.monitor_version=$7 AND action.authorization_version=$8
   AND action.observation_lease=$9 AND action.action_kind=$10 AND action.config_digest=$11
   AND current.generation=action.generation AND current.version=action.monitor_version
   AND current.authorization_version=action.authorization_version AND current.status IN ('enabled','satisfied')
   AND current.expires_at>clock_timestamp()
   AND current.action_json->>'Kind'=action.action_kind
   AND EXISTS (SELECT 1 FROM monitor_observations observation WHERE observation.monitor_id=action.monitor_id
     AND observation.owner_id=action.owner_id AND observation.generation=action.generation
     AND observation.lease_version=action.observation_lease AND observation.outcome='satisfied')
   AND NOT EXISTS (SELECT 1 FROM monitor_observations newer WHERE newer.monitor_id=action.monitor_id
     AND newer.owner_id=action.owner_id AND (newer.generation,newer.lease_version)>(action.generation,action.observation_lease))
   AND ((action.action_kind='resume_wait' AND current.action_json->>'TaskID'=action.target_task_id
       AND (current.action_json->>'TaskRevision')::bigint=action.target_task_revision
       AND (current.action_json->>'WaitSequence')::bigint=action.target_wait_sequence
       AND current.action_json->>'EventType'=action.target_event_type)
     OR (action.action_kind<>'resume_wait' AND action.target_task_id IS NULL))
)`
	var current bool
	err := queryer.QueryRow(ctx, query, claim.ID, claim.OwnerID, claim.MonitorID,
		claim.ClaimOwner, claim.ClaimVersion, claim.Generation, claim.MonitorVersion, claim.AuthorizationVersion,
		claim.ObservationLease, string(claim.ActionKind), claim.ConfigDigest).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("check current monitor action occurrence: %w", err)
	}
	return current, nil
}

func monitorActionRecordMatches(record monitor.Record, claim app.MonitorActionClaim) bool {
	if record.ID != claim.MonitorID || record.OwnerID != claim.OwnerID || record.Generation != claim.Generation ||
		record.Version != claim.MonitorVersion || record.AuthorizationVersion != claim.AuthorizationVersion ||
		record.Action.Kind != claim.ActionKind || !bytes.Equal(app.MonitorActionConfigDigest(record.Monitor), claim.ConfigDigest) ||
		(record.Status != monitor.StatusEnabled && record.Status != monitor.StatusSatisfied) ||
		record.LastObservation == nil || record.LastObservation.Outcome != monitor.OutcomeSatisfied {
		return false
	}
	if claim.ActionKind == monitor.ActionResume {
		return record.Action.TaskID == claim.TaskID && record.Action.TaskRevision == claim.TaskRevision &&
			record.Action.WaitSequence == claim.WaitSequence && record.Action.EventType == claim.EventType
	}
	return true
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
