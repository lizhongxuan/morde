package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/execution"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

const scheduleColumns = `id, owner_id, version, status, execution_epoch, host_id, model_id, title, objective, file_delivery_intent, timing,
budget_active_seconds, budget_tool_calls, budget_model_tokens, auth_kind, auth_token_id, auth_scopes, auth_client_installation_id,
misfire_policy, notification_events, next_occurrence_key, next_run_at, next_check_at, observation_spec,
personal_rule_binding, observation_config_hash, baseline_fingerprint, created_at, updated_at, execution_policy, origin_conversation_id,
budget_policy_version, budget_protection_calibration_version, budget_protection_window_seconds,
budget_protection_max_active_seconds, budget_protection_max_tool_calls, budget_protection_max_model_tokens`

func storedScheduleExecutionPolicy(value schedule.ExecutionPolicy) schedule.ExecutionPolicy {
	if value == "" {
		return schedule.ExecutionPolicyStandard
	}
	return value
}

func storedScheduleBudgetPolicy(value schedule.BudgetPolicyVersion) schedule.BudgetPolicyVersion {
	if value == "" {
		return schedule.BudgetPolicyLegacyFixed
	}
	return value
}

func scheduleBudgetProtectionValues(value schedule.Schedule) []any {
	policy := storedScheduleBudgetPolicy(value.BudgetPolicyVersion)
	if value.BudgetProtection == nil {
		return []any{string(policy), nil, nil, nil, nil, nil}
	}
	protection := value.BudgetProtection
	return []any{string(policy), protection.CalibrationVersion, protection.WindowSeconds,
		protection.MaxActiveSeconds, protection.MaxToolCalls, protection.MaxModelTokens}
}

func setScheduledTaskBudgetContract(ctx context.Context, tx pgx.Tx, taskID, ownerID string, policy schedule.BudgetPolicyVersion) error {
	if policy != schedule.BudgetPolicyAutoRenew {
		return domain.InvalidArgument("task_budget_scope", "scheduled Task budget policy is invalid")
	}
	tag, err := tx.Exec(ctx, `UPDATE task_budget_scopes SET contract_version=1,policy_version=$3
WHERE task_id=$1 AND owner_id=$2 AND contract_version=0 AND policy_version='legacy.fixed.v0'`, taskID, ownerID, string(policy))
	if err != nil {
		return fmt.Errorf("set scheduled Task budget contract: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "scheduled Task budget contract changed")
	}
	return nil
}

type scheduleRowScanner interface {
	Scan(...any) error
}

func (s *Store) CreateSchedule(ctx context.Context, value schedule.Schedule, record app.IdempotencyRecord) (schedule.Schedule, bool, error) {
	if value.FileDeliveryIntent == "" {
		value.FileDeliveryIntent = task.FileDeliveryNone
	}
	if value.BudgetPolicyVersion == "" {
		value.BudgetPolicyVersion = schedule.BudgetPolicyLegacyFixed
	}
	if record.OwnerID != value.OwnerID || record.ResourceID != value.ID || !schedule.ValidID(value.ID) || !domain.ValidUserID(value.OwnerID) {
		return schedule.Schedule{}, false, domain.InvalidArgument("schedule", "schedule owner or idempotency fields are invalid")
	}
	var result schedule.Schedule
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		stored, replay, err := reserveIdempotency(ctx, tx, record, value.ID, "")
		if err != nil {
			return err
		}
		if replay {
			result, err = loadSchedule(ctx, tx, record.OwnerID, stored.ResourceID)
			if err == nil {
				replayed = true
			}
			return err
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, value.OwnerID, nil)
		if err != nil {
			return err
		}
		if err := lockSchedulePersonalRuleOwner(ctx, tx, value.OwnerID); err != nil {
			return err
		}
		valid, err := validateScheduleAuthorizationInTx(ctx, tx, value.OwnerID, value.Authorization)
		if err != nil {
			return err
		}
		if !valid {
			return domain.NewError(domain.CodeUnauthenticated, "schedule authorization is unavailable")
		}
		if value.OriginConversationID != "" {
			if !domain.ValidConversationID(value.OriginConversationID) {
				return domain.InvalidArgument("result_delivery", "schedule origin conversation is invalid")
			}
			var privateOrigin bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM conversations WHERE id=$1 AND owner_id=$2 AND project_id IS NULL
)`, value.OriginConversationID, value.OwnerID).Scan(&privateOrigin)
			if err != nil {
				return fmt.Errorf("check schedule result conversation: %w", err)
			}
			if !privateOrigin {
				return domain.NewError(domain.CodeForbidden, "schedule result conversation is unavailable")
			}
		}
		value.PersonalRule, err = resolveSchedulePersonalRuleBindingInTx(ctx, tx, value.OwnerID, value.PersonalRule)
		if err != nil {
			return err
		}
		value.ExecutionPolicy = storedScheduleExecutionPolicy(value.ExecutionPolicy)
		value.ExecutionEpoch = gate.epoch
		if err := schedule.Validate(value); err != nil {
			return domain.InvalidArgument("schedule", err.Error())
		}
		if err := validateScheduleTaskFields(value); err != nil {
			return err
		}
		timing, err := json.Marshal(value.Timing)
		if err != nil {
			return fmt.Errorf("encode schedule timing: %w", err)
		}
		observation, err := marshalObservation(value.Observation)
		if err != nil {
			return err
		}
		personalRuleBinding, err := marshalPersonalRuleBinding(value.PersonalRule)
		if err != nil {
			return err
		}
		insertArgs := []any{
			value.ID, value.OwnerID, value.Version, string(value.Status), value.ExecutionEpoch, nullableText(value.HostID), value.ModelID, value.Title, value.Objective,
			string(value.FileDeliveryIntent), timing,
			value.Budget.ActiveSeconds, value.Budget.ToolCalls, value.Budget.ModelTokens, value.Authorization.Kind,
			value.Authorization.TokenID, nonNilStrings(value.Authorization.Scopes), nullableText(value.Authorization.ClientInstallationID), string(value.MisfirePolicy),
			notificationEventStrings(value.NotificationEvents), value.NextOccurrenceKey,
			nullableTimestamp(value.NextRunAt), nullableTimestamp(value.NextCheckAt), observation,
			personalRuleBinding, value.ObservationConfigHash, value.BaselineFingerprint, string(value.ExecutionPolicy), value.OriginConversationID,
		}
		insertArgs = append(insertArgs, scheduleBudgetProtectionValues(value)...)
		_, err = tx.Exec(ctx, `INSERT INTO schedules (
id, owner_id, version, status, execution_epoch, host_id, model_id, title, objective, file_delivery_intent, timing,
budget_active_seconds, budget_tool_calls, budget_model_tokens, auth_kind, auth_token_id, auth_scopes,
auth_client_installation_id, misfire_policy, notification_events, next_occurrence_key, next_run_at, next_check_at, observation_spec,
personal_rule_binding, observation_config_hash, baseline_fingerprint, execution_policy, origin_conversation_id,
budget_policy_version,budget_protection_calibration_version,budget_protection_window_seconds,
 budget_protection_max_active_seconds,budget_protection_max_tool_calls,budget_protection_max_model_tokens
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35)`, insertArgs...)
		if err != nil {
			return fmt.Errorf("create schedule: %w", err)
		}
		if err := recordScheduleDefinitionChange(ctx, tx, value.OwnerID, value.ID, value.Version); err != nil {
			return err
		}
		contentBytes, err := personalScheduleContentBytesInTx(ctx, tx, value.OwnerID, value.ID)
		if err != nil {
			return err
		}
		instanceID, err := serviceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		if err := applyPersonalObjectUsageDeltaInTx(ctx, tx, instanceID, value.OwnerID, contentBytes); err != nil {
			return err
		}
		result, err = loadSchedule(ctx, tx, value.OwnerID, value.ID)
		return err
	})
	return result, replayed, err
}

func (s *Store) ListSchedules(ctx context.Context, ownerID string, hostIDs []string, status schedule.Status, page app.PageRequest) (app.SchedulePage, error) {
	if !domain.ValidUserID(ownerID) || (status != "" && !status.Valid()) {
		return app.SchedulePage{}, domain.InvalidArgument("schedule_filter", "schedule filter is invalid")
	}
	limit, cursorAt, cursorID, err := pagination(page.Limit, page.Cursor)
	if err != nil {
		return app.SchedulePage{}, err
	}
	for _, hostID := range hostIDs {
		if !domain.ValidHostID(hostID) {
			return app.SchedulePage{}, domain.InvalidArgument("host_ids", "host id is invalid")
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT `+prefixScheduleColumns("s")+`
FROM schedules s
WHERE s.owner_id=$1 AND ($2='' OR s.status=$2) AND ($3::text[] IS NULL OR s.host_id=ANY($3))
  AND (NOT $4::boolean OR (s.created_at,s.id)<($5,$6))
ORDER BY s.created_at DESC,s.id DESC LIMIT $7`, ownerID, string(status), hostIDs, cursorAt.Valid, cursorAt, cursorID, limit+1)
	if err != nil {
		return app.SchedulePage{}, fmt.Errorf("list schedules: %w", err)
	}
	values := make([]schedule.Schedule, 0)
	for rows.Next() {
		value, err := scanSchedule(rows)
		if err != nil {
			rows.Close()
			return app.SchedulePage{}, fmt.Errorf("scan schedule: %w", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return app.SchedulePage{}, fmt.Errorf("iterate schedules: %w", err)
	}
	rows.Close()
	pageResult := app.SchedulePage{Items: values}
	pageResult.NextCursor = nextPageCursor(values, limit, func(value schedule.Schedule) (string, time.Time) { return value.ID, value.CreatedAt })
	if int32(len(values)) > limit {
		pageResult.Items = values[:limit]
	}
	for i := range pageResult.Items {
		lastRun, err := loadLastScheduleRun(ctx, s.pool, pageResult.Items[i].ID, ownerID)
		if err != nil {
			return app.SchedulePage{}, err
		}
		pageResult.Items[i].LastRun = lastRun
	}
	return pageResult, nil
}

func (s *Store) GetSchedule(ctx context.Context, ownerID, id string) (schedule.Schedule, error) {
	if !domain.ValidUserID(ownerID) || !schedule.ValidID(id) {
		return schedule.Schedule{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	return loadSchedule(ctx, s.pool, ownerID, id)
}

func (s *Store) UpdateSchedule(ctx context.Context, ownerID string, record app.IdempotencyRecord, value schedule.Schedule, expectedVersion int64) (schedule.Schedule, error) {
	if value.FileDeliveryIntent == "" {
		value.FileDeliveryIntent = task.FileDeliveryNone
	}
	if !domain.ValidUserID(ownerID) || value.OwnerID != ownerID || record.OwnerID != ownerID || record.Operation != "schedule.update" ||
		record.ResourceID != value.ID || expectedVersion < 1 || !schedule.ValidID(value.ID) {
		return schedule.Schedule{}, domain.InvalidArgument("schedule", "schedule update fields are invalid")
	}
	var result schedule.Schedule
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		stored, replay, err := reserveIdempotency(ctx, tx, record, value.ID, "")
		if err != nil {
			return err
		}
		if replay {
			if stored.ResourceID != value.ID {
				return domain.NewError(domain.CodeIdempotencyConflict, "idempotency key was used for a different schedule")
			}
			result, err = loadSchedule(ctx, tx, ownerID, stored.ResourceID)
			return err
		}
		if err := lockSchedulePersonalRuleOwner(ctx, tx, ownerID); err != nil {
			return err
		}
		gate, err := lockOwnerExecutionControl(ctx, tx, ownerID, false)
		if err != nil {
			return err
		}
		current, err := loadScheduleForUpdate(ctx, tx, ownerID, value.ID, true)
		if err != nil {
			return err
		}
		if current.Version != expectedVersion {
			return scheduleVersionConflictError(expectedVersion, current.Version)
		}
		valid, err := validateScheduleAuthorizationInTx(ctx, tx, ownerID, value.Authorization)
		if err != nil {
			return err
		}
		if !valid {
			return domain.NewError(domain.CodeUnauthenticated, "schedule authorization is unavailable")
		}
		value.PersonalRule, err = resolveSchedulePersonalRuleBindingInTx(ctx, tx, ownerID, value.PersonalRule)
		if err != nil {
			return err
		}
		value.Version = current.Version + 1
		value.ExecutionEpoch = gate.epoch
		if value.Status == schedule.StatusEnabled && gate.state != execution.StateEnabled {
			return ownerExecutionDisabledError(gate)
		}
		if err := schedule.Validate(value); err != nil {
			return domain.InvalidArgument("schedule", err.Error())
		}
		if err := validateScheduleTaskFields(value); err != nil {
			return err
		}
		previousContentBytes, err := personalScheduleContentBytesInTx(ctx, tx, ownerID, value.ID)
		if err != nil {
			return err
		}
		if err := updateScheduleRow(ctx, tx, ownerID, value); err != nil {
			return err
		}
		if err := recordScheduleDefinitionChange(ctx, tx, ownerID, value.ID, value.Version); err != nil {
			return err
		}
		nextContentBytes, err := personalScheduleContentBytesInTx(ctx, tx, ownerID, value.ID)
		if err != nil {
			return err
		}
		instanceID, err := serviceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		if err := applyPersonalObjectUsageDeltaInTx(ctx, tx, instanceID, ownerID, nextContentBytes-previousContentBytes); err != nil {
			return err
		}
		result, err = loadSchedule(ctx, tx, ownerID, value.ID)
		return err
	})
	return result, err
}

func (s *Store) SetScheduleStatus(ctx context.Context, record app.IdempotencyRecord, id string, target schedule.Status, expectedVersion int64, authorization task.Authorization, expectedRunID string) (schedule.Schedule, error) {
	if !schedule.ValidID(id) || !domain.ValidUserID(record.OwnerID) || record.ResourceID != id || expectedVersion < 1 ||
		(target != schedule.StatusEnabled && target != schedule.StatusDisabled) ||
		(expectedRunID != "" && (target != schedule.StatusDisabled || !schedule.ValidRunID(expectedRunID))) {
		return schedule.Schedule{}, domain.InvalidArgument("schedule_action", "schedule action fields are invalid")
	}
	var result schedule.Schedule
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		gate, err := lockOwnerExecutionControl(ctx, tx, record.OwnerID, false)
		if err != nil {
			return err
		}
		stored, replay, err := reserveIdempotency(ctx, tx, record, id, "")
		if err != nil {
			return err
		}
		if replay {
			result, err = loadSchedule(ctx, tx, record.OwnerID, stored.ResourceID)
			return err
		}
		if err := lockSchedulePersonalRuleOwner(ctx, tx, record.OwnerID); err != nil {
			return err
		}
		value, err := loadScheduleForUpdate(ctx, tx, record.OwnerID, id, true)
		if err != nil {
			return err
		}
		if value.Version != expectedVersion {
			return scheduleVersionConflictError(expectedVersion, value.Version)
		}
		if expectedRunID != "" {
			if err := cancelScheduleRunInTx(ctx, tx, value, expectedRunID); err != nil {
				return err
			}
		}
		if target == schedule.StatusEnabled && gate.state != execution.StateEnabled {
			return ownerExecutionDisabledError(gate)
		}
		if value.Status == schedule.StatusCompleted && target == schedule.StatusEnabled {
			return domain.NewError(domain.CodeInvalidState, "completed schedule cannot be enabled")
		}
		statusChanged := value.Status != target
		changed := statusChanged
		if target == schedule.StatusEnabled {
			previousAuthorization := value.Authorization
			value.Authorization = authorization
			changed = changed || !sameTaskAuthorization(previousAuthorization, value.Authorization)
			valid, err := validateScheduleAuthorizationInTx(ctx, tx, record.OwnerID, value.Authorization)
			if err != nil {
				return err
			}
			if !valid {
				return domain.NewError(domain.CodeUnauthenticated, "schedule authorization is unavailable")
			}
			bindingValid, err := schedulePersonalRuleBindingValidInTx(ctx, tx, record.OwnerID, value.PersonalRule)
			if err != nil {
				return err
			}
			if !bindingValid {
				return domain.NewError(domain.CodeConflict, "the selected personal rule changed or is no longer available; edit the schedule before enabling it")
			}
		}
		if changed {
			if statusChanged {
				value.Status = target
			}
			value.Version++
			value.ExecutionEpoch = gate.epoch
			if statusChanged && target == schedule.StatusEnabled {
				next, err := schedule.FirstOccurrence(value.Timing, time.Now().UTC())
				if err != nil {
					return fmt.Errorf("calculate enabled schedule occurrence: %w", err)
				}
				value.NextOccurrenceKey, value.NextRunAt, value.NextCheckAt = next.Key, next.ScheduledAt, &next.CheckAt
			} else if statusChanged {
				value.NextOccurrenceKey, value.NextRunAt, value.NextCheckAt = "", nil, nil
			}
			if err := schedule.Validate(value); err != nil {
				return domain.InvalidArgument("schedule", err.Error())
			}
			if err := validateScheduleTaskFields(value); err != nil {
				return err
			}
			if err := updateScheduleRow(ctx, tx, record.OwnerID, value); err != nil {
				return err
			}
			if err := recordScheduleDefinitionChange(ctx, tx, record.OwnerID, value.ID, value.Version); err != nil {
				return err
			}
		}
		result, err = loadSchedule(ctx, tx, record.OwnerID, id)
		return err
	})
	return result, err
}

// cancelScheduleRunInTx runs under the schedule row lock after the definition
// version check. Never wait for a running Task that is settling a result and may
// need the schedule row itself; report a conflict so neither write is committed.
func cancelScheduleRunInTx(ctx context.Context, tx pgx.Tx, value schedule.Schedule, expectedRunID string) error {
	conflict := domain.NewError(domain.CodeConflict, "current schedule run changed or is busy")
	conflict.Details["expected_run_id"] = expectedRunID
	run := value.CurrentRun
	if run == nil || run.ID != expectedRunID || run.TaskID == nil {
		return conflict
	}

	var status task.Status
	var leaseVersion int64
	err := tx.QueryRow(ctx, `SELECT status, lease_version
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE NOWAIT`, *run.TaskID, value.OwnerID).Scan(&status, &leaseVersion)
	var pgErr *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &pgErr) && pgErr.Code == "55P03") {
		return conflict
	}
	if err != nil {
		return fmt.Errorf("lock current scheduled task for cancellation: %w", err)
	}
	if !actionAllowedFrom(task.ActionCancel, status) {
		return conflict
	}
	if leaseVersion == math.MaxInt64 {
		return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
	}
	requestID, err := domain.NewTaskActionID()
	if err != nil {
		return fmt.Errorf("generate scheduled task stop id: %w", err)
	}
	return queueTaskStopInTx(ctx, tx, *run.TaskID, value.OwnerID, task.ActionCancel, status, requestID)
}

// recordScheduleDefinitionChange publishes the definition's business version
// to personal sync without storing a second copy of the schedule body. The
// schedule row is the source of truth for both its definition and revision.
func recordScheduleDefinitionChange(ctx context.Context, tx pgx.Tx, ownerID, scheduleID string, revision int64) error {
	if !domain.ValidUserID(ownerID) || !schedule.ValidID(scheduleID) || revision < 1 {
		return domain.InvalidArgument("schedule", "schedule sync fields are invalid")
	}
	instanceID, err := serviceInstanceIDInTx(ctx, tx)
	if err != nil {
		return err
	}
	lastSequence, err := lockAccountChangeCounter(ctx, tx, instanceID, ownerID)
	if err != nil {
		return err
	}
	if lastSequence == math.MaxInt64 {
		return domain.NewError(domain.CodeInvalidState, "account change sequence is exhausted")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO account_object_versions
(service_instance_id, owner_id, object_type, object_id, revision, is_deleted)
VALUES ($1::uuid,$2,'schedule',$3,$4,false)
ON CONFLICT (service_instance_id, owner_id, object_type, object_id) DO UPDATE
SET revision=EXCLUDED.revision, is_deleted=false, updated_at=clock_timestamp()`,
		instanceID, ownerID, scheduleID, revision); err != nil {
		return fmt.Errorf("advance schedule sync version: %w", err)
	}
	lastSequence++
	if _, err := tx.Exec(ctx, `INSERT INTO account_change_log
(service_instance_id, owner_id, change_sequence, object_type, object_id, revision, operation)
VALUES ($1::uuid,$2,$3,'schedule',$4,$5,'upsert')`, instanceID, ownerID, lastSequence, scheduleID, revision); err != nil {
		return fmt.Errorf("append schedule account change: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE account_change_counters SET last_sequence=$3, updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2`, instanceID, ownerID, lastSequence); err != nil {
		return fmt.Errorf("advance schedule account change counter: %w", err)
	}
	return nil
}

func (s *Store) ListScheduleRuns(ctx context.Context, ownerID, scheduleID string, hostIDs []string, page app.PageRequest) (app.ScheduleRunPage, error) {
	if !domain.ValidUserID(ownerID) || !schedule.ValidID(scheduleID) {
		return app.ScheduleRunPage{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	limit, cursorAt, cursorID, err := pagination(page.Limit, page.Cursor)
	if err != nil {
		return app.ScheduleRunPage{}, err
	}
	for _, hostID := range hostIDs {
		if !domain.ValidHostID(hostID) {
			return app.ScheduleRunPage{}, domain.InvalidArgument("host_ids", "host id is invalid")
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT r.id,r.schedule_id,r.owner_id,r.schedule_version,r.occurrence_key,r.scheduled_at,
r.coalesced_count,r.status,r.skip_reason,r.task_id,r.notification_events,r.observation_spec,r.observation_config_hash,
r.personal_rule_binding,r.personal_rule_validation_status,r.personal_rule_validated_at,r.personal_rule_revoked_at,
r.observation_outcome,r.observation_fingerprint,r.created_at,r.updated_at,r.finished_at,
t.status,t.updated_at,t.finished_at
FROM schedule_runs r JOIN schedules s ON s.id=r.schedule_id AND s.owner_id=r.owner_id
LEFT JOIN tasks t ON t.id=r.task_id
WHERE r.owner_id=$1 AND r.schedule_id=$2 AND ($3::text[] IS NULL OR s.host_id=ANY($3))
  AND (NOT $4::boolean OR (r.created_at,r.id)<($5,$6))
ORDER BY r.created_at DESC,r.id DESC LIMIT $7`, ownerID, scheduleID, hostIDs, cursorAt.Valid, cursorAt, cursorID, limit+1)
	if err != nil {
		return app.ScheduleRunPage{}, fmt.Errorf("list schedule runs: %w", err)
	}
	values := make([]schedule.Run, 0)
	for rows.Next() {
		value, err := scanRunWithTask(rows)
		if err != nil {
			rows.Close()
			return app.ScheduleRunPage{}, fmt.Errorf("scan schedule run: %w", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return app.ScheduleRunPage{}, fmt.Errorf("iterate schedule runs: %w", err)
	}
	rows.Close()
	pageResult := app.ScheduleRunPage{Items: values}
	pageResult.NextCursor = nextPageCursor(values, limit, func(value schedule.Run) (string, time.Time) { return value.ID, value.CreatedAt })
	if int32(len(values)) > limit {
		pageResult.Items = values[:limit]
	}
	return pageResult, nil
}

func (s *Store) ListDueSchedules(ctx context.Context, now time.Time, limit int32) ([]schedule.Schedule, error) {
	if now.IsZero() || limit < 1 || limit > 100 {
		return nil, domain.InvalidArgument("schedule_poll", "schedule poll bounds are invalid")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+prefixScheduleColumns("s")+`
FROM schedules s WHERE s.status='enabled' AND s.next_check_at <= $1
ORDER BY s.next_check_at,s.id LIMIT $2`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("list due schedules: %w", err)
	}
	values := make([]schedule.Schedule, 0)
	for rows.Next() {
		value, err := scanSchedule(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan due schedule: %w", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate due schedules: %w", err)
	}
	rows.Close()
	return values, nil
}

func (s *Store) CommitScheduleOccurrence(ctx context.Context, commit app.ScheduleOccurrenceCommit) (schedule.Run, bool, error) {
	if !domain.ValidUserID(commit.OwnerID) || !schedule.ValidID(commit.ScheduleID) || commit.ExpectedVersion < 1 || commit.ExpectedEpoch < 1 ||
		commit.Occurrence.Key == "" || commit.Occurrence.CheckAt.IsZero() || !commit.Occurrence.Status.Valid() ||
		(commit.Occurrence.Status == schedule.RunSkipped && commit.Occurrence.SkipReason == nil) ||
		(commit.Occurrence.Status != schedule.RunSkipped && commit.Occurrence.SkipReason != nil) {
		return schedule.Run{}, false, domain.InvalidArgument("occurrence", "scheduled occurrence fields are invalid")
	}
	if commit.Occurrence.ScheduledAt == nil && (commit.Occurrence.SkipReason == nil || *commit.Occurrence.SkipReason != schedule.SkipDSTGap) {
		return schedule.Run{}, false, domain.InvalidArgument("occurrence", "only a DST gap may have no scheduled instant")
	}
	if err := validateScheduleNotificationEvents(commit.NotificationEvents); err != nil {
		return schedule.Run{}, false, err
	}
	runID, err := schedule.NewRunID()
	if err != nil {
		return schedule.Run{}, false, fmt.Errorf("generate schedule run id: %w", err)
	}
	var taskID, conversationID, messageID string
	if commit.Occurrence.Status == schedule.RunQueued {
		if commit.Occurrence.ScheduledAt == nil {
			return schedule.Run{}, false, domain.InvalidArgument("occurrence", "queued occurrence requires a scheduled instant")
		}
		if taskID, err = domain.NewTaskID(); err != nil {
			return schedule.Run{}, false, fmt.Errorf("generate scheduled task id: %w", err)
		}
		if conversationID, err = domain.NewConversationID(); err != nil {
			return schedule.Run{}, false, fmt.Errorf("generate scheduled conversation id: %w", err)
		}
		if messageID, err = domain.NewMessageID(); err != nil {
			return schedule.Run{}, false, fmt.Errorf("generate scheduled message id: %w", err)
		}
	}
	var result schedule.Run
	var committed bool
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		gate, err := requireOwnerExecutionEnabled(ctx, tx, commit.OwnerID, &commit.ExpectedEpoch)
		if err != nil {
			return err
		}
		if err := lockSchedulePersonalRuleOwner(ctx, tx, commit.OwnerID); err != nil {
			return err
		}
		value, err := loadScheduleForOccurrence(ctx, tx, commit.OwnerID, commit.ScheduleID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if value.Status != schedule.StatusEnabled || value.Version != commit.ExpectedVersion || value.ExecutionEpoch != gate.epoch ||
			value.NextOccurrenceKey == "" || value.NextOccurrenceKey != commit.Occurrence.Key || value.NextCheckAt == nil ||
			!value.NextCheckAt.Equal(commit.Occurrence.CheckAt) || !sameTime(value.NextRunAt, commit.Occurrence.ScheduledAt) {
			return nil
		}
		var due bool
		if err := tx.QueryRow(ctx, `SELECT next_check_at <= clock_timestamp() FROM schedules WHERE id=$1 AND owner_id=$2`, value.ID, value.OwnerID).Scan(&due); err != nil {
			return fmt.Errorf("recheck scheduled occurrence due time: %w", err)
		}
		if !due {
			return nil
		}
		validAuthorization, err := validateScheduleAuthorizationInTx(ctx, tx, value.OwnerID, value.Authorization)
		if err != nil {
			return err
		}
		occurrence := commit.Occurrence
		personalRuleRevoked := false
		bindingValid, err := schedulePersonalRuleBindingValidInTx(ctx, tx, value.OwnerID, value.PersonalRule)
		if err != nil {
			return err
		}
		if !bindingValid {
			reason := schedule.SkipPersonalRuleRevoked
			occurrence.Status, occurrence.SkipReason, occurrence.CoalescedCount = schedule.RunSkipped, &reason, 0
			taskID = ""
			personalRuleRevoked = true
		}
		if !validAuthorization {
			reason := schedule.SkipAuthorizationEnded
			occurrence.Status, occurrence.SkipReason, occurrence.CoalescedCount = schedule.RunSkipped, &reason, 0
			taskID = ""
		}
		next, err := schedule.NextOccurrence(value.Timing, commit.Occurrence.Key)
		if value.Timing.Kind == schedule.TimingOnce {
			if commit.NextOccurrence != nil {
				return domain.InvalidArgument("next_occurrence", "one-time schedule cannot have a next occurrence")
			}
		} else if err != nil || commit.NextOccurrence == nil || next.Key != commit.NextOccurrence.Key ||
			!next.CheckAt.Equal(commit.NextOccurrence.CheckAt) || !sameTime(next.ScheduledAt, commit.NextOccurrence.ScheduledAt) {
			return domain.InvalidArgument("next_occurrence", "next scheduled occurrence does not match timing")
		}
		var existing string
		err = tx.QueryRow(ctx, `SELECT id FROM schedule_runs WHERE schedule_id=$1 AND occurrence_key=$2`, value.ID, commit.Occurrence.Key).Scan(&existing)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check duplicate schedule occurrence: %w", err)
		}

		if occurrence.Status == schedule.RunQueued {
			var priorTask string
			err := tx.QueryRow(ctx, `SELECT t.id FROM schedule_runs r JOIN tasks t ON t.id=r.task_id
WHERE r.schedule_id=$1 AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
ORDER BY r.created_at DESC,r.id DESC LIMIT 1 FOR UPDATE OF t`, value.ID).Scan(&priorTask)
			if err == nil {
				reason := schedule.SkipOverlap
				occurrence.Status, occurrence.SkipReason = schedule.RunSkipped, &reason
				taskID = ""
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("check overlapping schedule run: %w", err)
			}
		}
		if occurrence.Status == schedule.RunQueued && value.BudgetPolicyVersion == schedule.BudgetPolicyAutoRenew {
			if err := checkScheduleBudgetReservationInTx(ctx, tx, value.ID, "", value.Budget, time.Now().UTC()); err != nil {
				switch {
				case errors.Is(err, errScheduleBudgetUsageUnknown), errors.Is(err, errScheduleBudgetProtectionExceeded):
					reason := schedule.SkipBudgetProtection
					occurrence.Status, occurrence.SkipReason, occurrence.CoalescedCount = schedule.RunSkipped, &reason, 0
					taskID = ""
				default:
					return err
				}
			}
		}
		if occurrence.Status == schedule.RunQueued {
			if value.HostID != "" {
				if err := lockAIHost(ctx, tx, value.HostID, value.OwnerID); err != nil {
					return err
				}
			}
			if err := validateScheduleTaskFields(value); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO conversations (id,owner_id,host_id,title) VALUES ($1,$2,$3,$4)`,
				conversationID, value.OwnerID, nullableText(value.HostID), truncateScheduleTitle(value.Title)); err != nil {
				return fmt.Errorf("create scheduled conversation: %w", err)
			}
			scheduledScopes := identity.ScheduleTaskExecutionScopes()
			if value.HostID == "" {
				scheduledScopes = identity.HostlessScheduleTaskExecutionScopes()
			}
			if value.ExecutionPolicy == schedule.ExecutionPolicyGoalFollowupReadOnly {
				if value.HostID != "" {
					return domain.NewError(domain.CodeInvalidState, "read-only Goal follow-up schedule cannot target a Host")
				}
				scheduledScopes = identity.GoalFollowupScheduleTaskExecutionScopes()
			}
			internalAuthorization := task.Authorization{Kind: string(identity.KindScheduleTask), TokenID: runID, Scopes: make([]string, 0, len(scheduledScopes)), Version: 1}
			for _, scope := range scheduledScopes {
				internalAuthorization.Scopes = append(internalAuthorization.Scopes, string(scope))
			}
			taskValue := normalizeNewTask(task.Task{
				ID: taskID, OwnerID: value.OwnerID, InitiatorID: value.OwnerID, ConversationID: conversationID, HostID: value.HostID,
				ExecutionLocation: "server", ModelID: value.ModelID, Objective: value.Objective, FileDeliveryIntent: value.FileDeliveryIntent, Status: task.StatusQueued,
				Authorization: internalAuthorization, Budget: value.Budget,
			})
			if err := validateTask(taskValue); err != nil {
				return err
			}
			_, contextManifest, err := captureTaskConversationContext(ctx, tx, value.OwnerID, conversationID, s.operationResultSealer.Load())
			if err != nil {
				return err
			}
			initialEventPayload, err := attachTaskConversationContextManifest([]byte(`{"status":"queued"}`), contextManifest)
			if err != nil {
				return err
			}
			if err := insertTask(ctx, tx, taskValue, 1, gate.epoch); err != nil {
				return err
			}
			message := conversation.Message{
				ID: messageID, ConversationID: conversationID, OwnerID: value.OwnerID, Role: conversation.RoleUser,
				Content: value.Objective, TaskID: taskID,
			}
			if err := validateMessage(message); err != nil {
				return err
			}
			if err := insertMessage(ctx, tx, message); err != nil {
				return err
			}
			if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: 1, Type: "task.status", Payload: initialEventPayload}); err != nil {
				return err
			}
		}
		var taskIDValue any
		if taskID != "" {
			taskIDValue = taskID
		}
		var scheduledAt any
		if occurrence.ScheduledAt != nil {
			scheduledAt = *occurrence.ScheduledAt
		}
		var skipReason any
		if occurrence.SkipReason != nil {
			skipReason = string(*occurrence.SkipReason)
		}
		observation, err := marshalObservation(value.Observation)
		if err != nil {
			return err
		}
		personalRuleBinding, err := marshalPersonalRuleBinding(value.PersonalRule)
		if err != nil {
			return err
		}
		personalRuleValidationStatus := schedule.PersonalRuleNotBound
		if value.PersonalRule != nil {
			personalRuleValidationStatus = schedule.PersonalRuleValidated
			if personalRuleRevoked {
				personalRuleValidationStatus = schedule.PersonalRuleRevoked
			}
		}
		protectionSnapshot := scheduleBudgetProtectionValues(value)
		_, err = tx.Exec(ctx, `INSERT INTO schedule_runs (
id,schedule_id,owner_id,schedule_version,occurrence_key,scheduled_at,coalesced_count,status,skip_reason,task_id,notification_events,
observation_spec,personal_rule_binding,personal_rule_validation_status,personal_rule_validated_at,personal_rule_revoked_at,
observation_config_hash,observation_outcome,observation_fingerprint,finished_at,
budget_policy_version,budget_protection_calibration_version,budget_protection_window_seconds,
budget_protection_max_active_seconds,budget_protection_max_tool_calls,budget_protection_max_model_tokens
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,
  CASE WHEN $14='validated' THEN clock_timestamp() ELSE NULL END,
  CASE WHEN $14='revoked' THEN clock_timestamp() ELSE NULL END,
  $15,'unknown','',CASE WHEN $8 IN ('skipped','missed') THEN clock_timestamp() ELSE NULL END,
  $16,$17,$18,$19,$20,$21)`, runID, value.ID, value.OwnerID, value.Version,
			occurrence.Key, scheduledAt, occurrence.CoalescedCount, string(occurrence.Status), skipReason,
			taskIDValue, notificationEventStrings(commit.NotificationEvents), observation, personalRuleBinding,
			string(personalRuleValidationStatus), value.ObservationConfigHash,
			protectionSnapshot[0], protectionSnapshot[1], protectionSnapshot[2],
			protectionSnapshot[3], protectionSnapshot[4], protectionSnapshot[5])
		if err != nil {
			return fmt.Errorf("record schedule occurrence: %w", err)
		}
		if taskID != "" {
			if err := attachTaskBudgetScheduleScope(ctx, tx, taskID, value.OwnerID, value.ID, runID, value.Version); err != nil {
				return err
			}
			if value.BudgetPolicyVersion == schedule.BudgetPolicyAutoRenew {
				if err := setScheduledTaskBudgetContract(ctx, tx, taskID, value.OwnerID, value.BudgetPolicyVersion); err != nil {
					return err
				}
			}
		}
		var completedDefinitionVersion int64
		if personalRuleRevoked {
			_, err = tx.Exec(ctx, `UPDATE schedules SET status='disabled',version=version+1,next_occurrence_key='',next_run_at=NULL,next_check_at=NULL,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2`, value.ID, value.OwnerID)
			completedDefinitionVersion = value.Version + 1
		} else if value.Timing.Kind == schedule.TimingOnce {
			_, err = tx.Exec(ctx, `UPDATE schedules SET status='completed',version=version+1,next_occurrence_key='',next_run_at=NULL,next_check_at=NULL,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2`, value.ID, value.OwnerID)
			completedDefinitionVersion = value.Version + 1
		} else {
			_, err = tx.Exec(ctx, `UPDATE schedules SET next_occurrence_key=$3,next_run_at=$4,next_check_at=$5,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2`, value.ID, value.OwnerID, commit.NextOccurrence.Key,
				nullableTimestamp(commit.NextOccurrence.ScheduledAt), commit.NextOccurrence.CheckAt)
		}
		if err != nil {
			return fmt.Errorf("advance schedule occurrence: %w", err)
		}
		if taskID != "" {
			if err := recordAccountObjectChanges(ctx, tx,
				accountObjectChange{OwnerID: value.OwnerID, ObjectType: "conversation", ObjectID: conversationID, Operation: "upsert"},
				accountObjectChange{OwnerID: value.OwnerID, ObjectType: "message", ObjectID: messageID, Operation: "upsert"},
			); err != nil {
				return err
			}
		}
		if completedDefinitionVersion > 0 {
			if err := recordScheduleDefinitionChange(ctx, tx, value.OwnerID, value.ID, completedDefinitionVersion); err != nil {
				return err
			}
		}
		result = schedule.Run{
			ID: runID, ScheduleID: value.ID, ScheduleVersion: value.Version, OccurrenceKey: occurrence.Key,
			ScheduledAt: occurrence.ScheduledAt, CoalescedCount: occurrence.CoalescedCount, Status: occurrence.Status,
			SkipReason: occurrence.SkipReason, NotificationEvents: append([]schedule.NotificationEvent(nil), commit.NotificationEvents...),
			Observation: value.Observation, PersonalRule: value.PersonalRule, ObservationConfigHash: value.ObservationConfigHash, ObservationOutcome: schedule.ObservationUnknown,
		}
		if taskID != "" {
			result.TaskID = &taskID
		}
		var finishedAt, ruleValidatedAt, ruleRevokedAt pgtype.Timestamptz
		var storedRuleValidationStatus string
		if err := tx.QueryRow(ctx, `SELECT created_at,updated_at,finished_at,personal_rule_validation_status,
personal_rule_validated_at,personal_rule_revoked_at FROM schedule_runs WHERE id=$1`, runID).
			Scan(&result.CreatedAt, &result.UpdatedAt, &finishedAt, &storedRuleValidationStatus, &ruleValidatedAt, &ruleRevokedAt); err != nil {
			return fmt.Errorf("read created schedule run: %w", err)
		}
		result.PersonalRuleValidationStatus = schedule.PersonalRuleValidationStatus(storedRuleValidationStatus)
		result.PersonalRuleValidatedAt = timePointer(ruleValidatedAt)
		result.PersonalRuleRevokedAt = timePointer(ruleRevokedAt)
		if finishedAt.Valid {
			result.FinishedAt = &finishedAt.Time
		}
		committed = true
		return nil
	})
	return result, committed, err
}

func loadSchedule(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, ownerID, id string) (schedule.Schedule, error) {
	value, err := scanSchedule(queryer.QueryRow(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE owner_id=$1 AND id=$2`, ownerID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return schedule.Schedule{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	if err != nil {
		return schedule.Schedule{}, fmt.Errorf("load schedule: %w", err)
	}
	value.LastRun, err = loadLastScheduleRun(ctx, queryer, id, ownerID)
	if err != nil {
		return schedule.Schedule{}, err
	}
	value.CurrentRun, err = loadCurrentScheduleRun(ctx, queryer, id, ownerID)
	if err != nil {
		return schedule.Schedule{}, err
	}
	return value, nil
}

func loadScheduleForUpdate(ctx context.Context, tx pgx.Tx, ownerID, id string, lock bool) (schedule.Schedule, error) {
	query := `SELECT ` + scheduleColumns + ` FROM schedules WHERE owner_id=$1 AND id=$2`
	if lock {
		query += ` FOR UPDATE`
	}
	value, err := scanSchedule(tx.QueryRow(ctx, query, ownerID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return schedule.Schedule{}, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	if err != nil {
		return schedule.Schedule{}, fmt.Errorf("load schedule for update: %w", err)
	}
	value.LastRun, err = loadLastScheduleRun(ctx, tx, id, ownerID)
	if err != nil {
		return schedule.Schedule{}, err
	}
	value.CurrentRun, err = loadCurrentScheduleRun(ctx, tx, id, ownerID)
	return value, err
}

func loadScheduleForOccurrence(ctx context.Context, tx pgx.Tx, ownerID, id string) (schedule.Schedule, error) {
	return scanSchedule(tx.QueryRow(ctx, `SELECT `+scheduleColumns+`
FROM schedules WHERE owner_id=$1 AND id=$2 FOR UPDATE SKIP LOCKED`, ownerID, id))
}

func loadLastScheduleRun(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id, ownerID string) (*schedule.Run, error) {
	row, err := scanRunWithTask(queryer.QueryRow(ctx, `SELECT r.id,r.schedule_id,r.owner_id,r.schedule_version,r.occurrence_key,r.scheduled_at,
r.coalesced_count,r.status,r.skip_reason,r.task_id,r.notification_events,r.observation_spec,r.observation_config_hash,
r.personal_rule_binding,r.personal_rule_validation_status,r.personal_rule_validated_at,r.personal_rule_revoked_at,
r.observation_outcome,r.observation_fingerprint,r.created_at,r.updated_at,r.finished_at,
t.status,t.updated_at,t.finished_at
FROM schedule_runs r LEFT JOIN tasks t ON t.id=r.task_id
WHERE r.schedule_id=$1 AND r.owner_id=$2 ORDER BY r.created_at DESC,r.id DESC LIMIT 1`, id, ownerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load latest schedule run: %w", err)
	}
	return &row, nil
}

func loadCurrentScheduleRun(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id, ownerID string) (*schedule.Run, error) {
	row, err := scanRunWithTask(queryer.QueryRow(ctx, `SELECT r.id,r.schedule_id,r.owner_id,r.schedule_version,r.occurrence_key,r.scheduled_at,
r.coalesced_count,r.status,r.skip_reason,r.task_id,r.notification_events,r.observation_spec,r.observation_config_hash,
r.personal_rule_binding,r.personal_rule_validation_status,r.personal_rule_validated_at,r.personal_rule_revoked_at,
r.observation_outcome,r.observation_fingerprint,r.created_at,r.updated_at,r.finished_at,
t.status,t.updated_at,t.finished_at
FROM schedule_runs r JOIN tasks t ON t.id=r.task_id
WHERE r.schedule_id=$1 AND r.owner_id=$2 AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
ORDER BY r.created_at DESC,r.id DESC LIMIT 1`, id, ownerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load current schedule run: %w", err)
	}
	return &row, nil
}

func scanSchedule(row scheduleRowScanner) (schedule.Schedule, error) {
	var value schedule.Schedule
	var status, authKind, misfirePolicy, executionPolicy string
	var budgetPolicyVersion string
	var authClientInstallationID pgtype.Text
	var budgetProtectionCalibrationVersion pgtype.Text
	var budgetProtectionWindowSeconds, budgetProtectionMaxActiveSeconds, budgetProtectionMaxToolCalls, budgetProtectionMaxModelTokens pgtype.Int8
	var timingJSON, observationJSON, personalRuleBindingJSON []byte
	var authScopes, notificationEvents []string
	var nextRunAt, nextCheckAt, createdAt, updatedAt pgtype.Timestamptz
	var hostID pgtype.Text
	err := row.Scan(&value.ID, &value.OwnerID, &value.Version, &status, &value.ExecutionEpoch, &hostID, &value.ModelID,
		&value.Title, &value.Objective, &value.FileDeliveryIntent, &timingJSON, &value.Budget.ActiveSeconds, &value.Budget.ToolCalls, &value.Budget.ModelTokens,
		&authKind, &value.Authorization.TokenID, &authScopes, &authClientInstallationID, &misfirePolicy, &notificationEvents, &value.NextOccurrenceKey,
		&nextRunAt, &nextCheckAt, &observationJSON, &personalRuleBindingJSON, &value.ObservationConfigHash, &value.BaselineFingerprint, &createdAt, &updatedAt, &executionPolicy, &value.OriginConversationID,
		&budgetPolicyVersion, &budgetProtectionCalibrationVersion, &budgetProtectionWindowSeconds,
		&budgetProtectionMaxActiveSeconds, &budgetProtectionMaxToolCalls, &budgetProtectionMaxModelTokens)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if err := json.Unmarshal(timingJSON, &value.Timing); err != nil {
		return schedule.Schedule{}, fmt.Errorf("decode schedule timing: %w", err)
	}
	if len(observationJSON) != 0 {
		var observation schedule.ObservationSpec
		if err := json.Unmarshal(observationJSON, &observation); err != nil {
			return schedule.Schedule{}, fmt.Errorf("decode schedule observation: %w", err)
		}
		value.Observation = &observation
	}
	if len(personalRuleBindingJSON) != 0 {
		var binding schedule.PersonalRuleBinding
		if err := json.Unmarshal(personalRuleBindingJSON, &binding); err != nil {
			return schedule.Schedule{}, fmt.Errorf("decode schedule personal rule binding: %w", err)
		}
		value.PersonalRule = &binding
	}
	value.Status = schedule.Status(status)
	value.HostID = hostID.String
	value.MisfirePolicy = schedule.MisfirePolicy(misfirePolicy)
	value.ExecutionPolicy = schedule.ExecutionPolicy(executionPolicy)
	value.BudgetPolicyVersion = schedule.BudgetPolicyVersion(budgetPolicyVersion)
	if value.BudgetPolicyVersion == schedule.BudgetPolicyAutoRenew {
		if !budgetProtectionCalibrationVersion.Valid || !budgetProtectionWindowSeconds.Valid || !budgetProtectionMaxActiveSeconds.Valid ||
			!budgetProtectionMaxToolCalls.Valid || !budgetProtectionMaxModelTokens.Valid {
			return schedule.Schedule{}, fmt.Errorf("schedule budget protection snapshot is incomplete")
		}
		value.BudgetProtection = &schedule.BudgetProtection{
			CalibrationVersion: budgetProtectionCalibrationVersion.String,
			WindowSeconds:      budgetProtectionWindowSeconds.Int64,
			MaxActiveSeconds:   budgetProtectionMaxActiveSeconds.Int64,
			MaxToolCalls:       budgetProtectionMaxToolCalls.Int64,
			MaxModelTokens:     budgetProtectionMaxModelTokens.Int64,
		}
	} else if value.BudgetPolicyVersion != schedule.BudgetPolicyLegacyFixed {
		return schedule.Schedule{}, fmt.Errorf("schedule budget policy version is invalid")
	}
	value.Authorization.Kind = authKind
	value.Authorization.Scopes = append([]string(nil), authScopes...)
	value.Authorization.ClientInstallationID = authClientInstallationID.String
	value.NotificationEvents = scheduleNotificationEvents(notificationEvents)
	value.NextRunAt, value.NextCheckAt = timePointer(nextRunAt), timePointer(nextCheckAt)
	value.CreatedAt, value.UpdatedAt = createdAt.Time, updatedAt.Time
	return value, nil
}

func scanRunWithTask(row scheduleRowScanner) (schedule.Run, error) {
	var value schedule.Run
	var ownerID, status, personalRuleValidationStatus string
	var skipReason, taskID, taskStatus pgtype.Text
	var scheduledAt, finishedAt, taskUpdatedAt, taskFinishedAt pgtype.Timestamptz
	var personalRuleValidatedAt, personalRuleRevokedAt pgtype.Timestamptz
	var notificationEvents []string
	var observationJSON, personalRuleBindingJSON []byte
	err := row.Scan(&value.ID, &value.ScheduleID, &ownerID, &value.ScheduleVersion, &value.OccurrenceKey, &scheduledAt,
		&value.CoalescedCount, &status, &skipReason, &taskID, &notificationEvents, &observationJSON, &value.ObservationConfigHash,
		&personalRuleBindingJSON, &personalRuleValidationStatus, &personalRuleValidatedAt, &personalRuleRevokedAt,
		&value.ObservationOutcome, &value.ObservationFingerprint, &value.CreatedAt, &value.UpdatedAt, &finishedAt,
		&taskStatus, &taskUpdatedAt, &taskFinishedAt)
	if err != nil {
		return schedule.Run{}, err
	}
	value.ScheduledAt = timePointer(scheduledAt)
	value.Status = schedule.RunStatus(status)
	value.PersonalRuleValidationStatus = schedule.PersonalRuleValidationStatus(personalRuleValidationStatus)
	value.PersonalRuleValidatedAt = timePointer(personalRuleValidatedAt)
	value.PersonalRuleRevokedAt = timePointer(personalRuleRevokedAt)
	value.NotificationEvents = scheduleNotificationEvents(notificationEvents)
	if len(observationJSON) != 0 {
		var observation schedule.ObservationSpec
		if err := json.Unmarshal(observationJSON, &observation); err != nil {
			return schedule.Run{}, fmt.Errorf("decode schedule run observation: %w", err)
		}
		value.Observation = &observation
	}
	if len(personalRuleBindingJSON) != 0 {
		var binding schedule.PersonalRuleBinding
		if err := json.Unmarshal(personalRuleBindingJSON, &binding); err != nil {
			return schedule.Run{}, fmt.Errorf("decode schedule run personal rule binding: %w", err)
		}
		value.PersonalRule = &binding
	}
	if skipReason.Valid {
		reason := schedule.SkipReason(skipReason.String)
		if !reason.Valid() {
			return schedule.Run{}, fmt.Errorf("schedule run skip reason is invalid")
		}
		value.SkipReason = &reason
	}
	if taskID.Valid {
		value.TaskID = &taskID.String
	}
	if finishedAt.Valid {
		value.FinishedAt = &finishedAt.Time
	}
	if taskStatus.Valid {
		value.Status = scheduleRunStatus(task.Status(taskStatus.String))
	}
	if taskUpdatedAt.Valid && taskUpdatedAt.Time.After(value.UpdatedAt) {
		value.UpdatedAt = taskUpdatedAt.Time
	}
	if taskFinishedAt.Valid {
		value.FinishedAt = &taskFinishedAt.Time
	}
	return value, nil
}

func scheduleRunStatus(status task.Status) schedule.RunStatus {
	if status == task.StatusCancelling {
		return schedule.RunStopping
	}
	return schedule.RunStatus(status)
}

func updateScheduleRow(ctx context.Context, tx pgx.Tx, ownerID string, value schedule.Schedule) error {
	timing, err := json.Marshal(value.Timing)
	if err != nil {
		return fmt.Errorf("encode schedule timing: %w", err)
	}
	observation, err := marshalObservation(value.Observation)
	if err != nil {
		return err
	}
	personalRuleBinding, err := marshalPersonalRuleBinding(value.PersonalRule)
	if err != nil {
		return err
	}
	updateArgs := []any{value.ID, ownerID, value.Version, string(value.Status), value.ExecutionEpoch, nullableText(value.HostID), value.ModelID,
		value.Title, value.Objective, string(value.FileDeliveryIntent), timing, value.Budget.ActiveSeconds, value.Budget.ToolCalls, value.Budget.ModelTokens,
		value.Authorization.Kind, value.Authorization.TokenID, nonNilStrings(value.Authorization.Scopes), nullableText(value.Authorization.ClientInstallationID), string(value.MisfirePolicy),
		notificationEventStrings(value.NotificationEvents), value.NextOccurrenceKey, nullableTimestamp(value.NextRunAt), nullableTimestamp(value.NextCheckAt),
		observation, personalRuleBinding, value.ObservationConfigHash, value.BaselineFingerprint, string(storedScheduleExecutionPolicy(value.ExecutionPolicy))}
	updateArgs = append(updateArgs, scheduleBudgetProtectionValues(value)...)
	command, err := tx.Exec(ctx, `UPDATE schedules SET version=$3,status=$4,execution_epoch=$5,host_id=$6,model_id=$7,title=$8,objective=$9,file_delivery_intent=$10,timing=$11,
budget_active_seconds=$12,budget_tool_calls=$13,budget_model_tokens=$14,auth_kind=$15,auth_token_id=$16,auth_scopes=$17,
auth_client_installation_id=$18,misfire_policy=$19,notification_events=$20,next_occurrence_key=$21,next_run_at=$22,next_check_at=$23,observation_spec=$24,
personal_rule_binding=$25,observation_config_hash=$26,baseline_fingerprint=$27,execution_policy=$28,
budget_policy_version=$29,budget_protection_calibration_version=$30,budget_protection_window_seconds=$31,
budget_protection_max_active_seconds=$32,budget_protection_max_tool_calls=$33,budget_protection_max_model_tokens=$34,updated_at=clock_timestamp()
		WHERE id=$1 AND owner_id=$2`, updateArgs...)
	if err != nil {
		return fmt.Errorf("update schedule: %w", err)
	}
	if command.RowsAffected() != 1 {
		return domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	return nil
}

func personalScheduleContentBytesInTx(ctx context.Context, tx pgx.Tx, ownerID, scheduleID string) (int64, error) {
	var contentBytes int64
	err := tx.QueryRow(ctx, `SELECT octet_length(jsonb_build_object(
  'title',title,'objective',objective,'file_delivery_intent',file_delivery_intent,'model',model_id,'host',host_id,'timing',timing,
  'budgets',jsonb_build_object('active_seconds',budget_active_seconds,'tool_calls',budget_tool_calls,'model_tokens',budget_model_tokens),
  'misfire',misfire_policy,'notification',to_jsonb(notification_events),'observation',observation_spec,
  'personal_rule',personal_rule_binding,'execution_policy',execution_policy
)::text) FROM schedules WHERE id=$1 AND owner_id=$2`, scheduleID, ownerID).Scan(&contentBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.NewError(domain.CodeNotFound, "schedule not found")
	}
	if err != nil {
		return 0, fmt.Errorf("measure schedule personal data content: %w", err)
	}
	if contentBytes < 1 {
		return 0, domain.NewError(domain.CodeInternal, "schedule personal data size is invalid")
	}
	return contentBytes, nil
}

func marshalObservation(value *schedule.ObservationSpec) ([]byte, error) {
	if value == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode schedule observation: %w", err)
	}
	return encoded, nil
}

func prefixScheduleColumns(alias string) string {
	columns := strings.Split(scheduleColumns, ",")
	for i := range columns {
		columns[i] = alias + "." + strings.TrimSpace(columns[i])
	}
	return strings.Join(columns, ",")
}

func validateScheduleTaskFields(value schedule.Schedule) error {
	if value.Authorization.Kind == "" || strings.TrimSpace(value.Objective) == "" || value.ModelID == "" ||
		(value.HostID != "" && !domain.ValidHostID(value.HostID)) || !domain.ValidUserID(value.OwnerID) ||
		!value.FileDeliveryIntent.Valid() || value.FileDeliveryIntent != task.FileDeliveryNone ||
		(value.HostID == "" && value.Observation != nil) {
		return domain.InvalidArgument("schedule", "scheduled task fields are invalid")
	}
	if err := value.Budget.ValidateSchedule(); err != nil {
		return domain.InvalidArgument("budget", err.Error())
	}
	return nil
}

func validateScheduleNotificationEvents(values []schedule.NotificationEvent) error {
	seen := make(map[schedule.NotificationEvent]struct{}, len(values))
	for _, value := range values {
		if !value.Valid() {
			return domain.InvalidArgument("notification_events", "notification event is invalid")
		}
		if _, ok := seen[value]; ok {
			return domain.InvalidArgument("notification_events", "notification events must be unique")
		}
		seen[value] = struct{}{}
	}
	return nil
}

var (
	errScheduleBudgetProtectionUnavailable = errors.New("schedule budget protection is unavailable")
	errScheduleBudgetUsageUnknown          = errors.New("schedule budget usage is unknown")
	errScheduleBudgetProtectionExceeded    = errors.New("schedule budget protection is exhausted")
)

type scheduleBudgetRunSnapshot struct {
	policyVersion schedule.BudgetPolicyVersion
	protection    *schedule.BudgetProtection
}

func checkScheduleBudgetReservationInTx(ctx context.Context, tx pgx.Tx, scheduleID, taskID string, proposedBudget task.Budget, now time.Time) error {
	if ctx == nil || tx == nil || !schedule.ValidID(scheduleID) || now.IsZero() {
		return domain.InvalidArgument("schedule_budget", "schedule budget protection identity is invalid")
	}
	if taskID != "" && !domain.ValidTaskID(taskID) {
		return domain.InvalidArgument("schedule_budget", "scheduled Task identity is invalid")
	}
	if err := proposedBudget.Validate(); err != nil {
		return domain.InvalidArgument("budget", err.Error())
	}

	// Caller holds the schedule row lock. Every schedule reservation/revision
	// locks schedule first, then scheduled Tasks in stable ID order. No project
	// or work-item row is acquired here; AR05 continues that lock order afterward.
	var ownerID, status, policyVersion string
	var protectionCalibration pgtype.Text
	var protectionWindow, protectionActive, protectionTools, protectionTokens pgtype.Int8
	err := tx.QueryRow(ctx, `SELECT owner_id,status,budget_policy_version,
budget_protection_calibration_version,budget_protection_window_seconds,budget_protection_max_active_seconds,
budget_protection_max_tool_calls,budget_protection_max_model_tokens
FROM schedules WHERE id=$1`, scheduleID).Scan(&ownerID, &status, &policyVersion, &protectionCalibration,
		&protectionWindow, &protectionActive, &protectionTools, &protectionTokens)
	if err != nil {
		return fmt.Errorf("read schedule budget protection: %w", err)
	}
	if policyVersion != string(schedule.BudgetPolicyAutoRenew) || !protectionCalibration.Valid || !protectionWindow.Valid ||
		!protectionActive.Valid || !protectionTools.Valid || !protectionTokens.Valid {
		return errScheduleBudgetProtectionUnavailable
	}
	protection := schedule.BudgetProtection{CalibrationVersion: protectionCalibration.String,
		WindowSeconds: protectionWindow.Int64, MaxActiveSeconds: protectionActive.Int64,
		MaxToolCalls: protectionTools.Int64, MaxModelTokens: protectionTokens.Int64}
	if err := protection.Validate(task.Budget{ActiveSeconds: 1, ToolCalls: 1, ModelTokens: 1}); err != nil {
		return fmt.Errorf("%w: stored schedule protection is invalid", errScheduleBudgetProtectionUnavailable)
	}
	if taskID == "" && status != string(schedule.StatusEnabled) {
		return fmt.Errorf("%w: schedule is not enabled for a new occurrence", errScheduleBudgetProtectionUnavailable)
	}
	if taskID != "" && status != string(schedule.StatusEnabled) && status != string(schedule.StatusDisabled) &&
		status != string(schedule.StatusCompleted) {
		return fmt.Errorf("%w: scheduled Task cannot continue under this schedule state", errScheduleBudgetProtectionUnavailable)
	}

	windowStart := now.UTC().Add(-time.Duration(protection.WindowSeconds) * time.Second)
	lockedTasks := make(map[string]task.Status)
	lockedSnapshots := make(map[string]scheduleBudgetRunSnapshot)
	rows, err := tx.Query(ctx, `SELECT r.schedule_version,scope.schedule_version,t.id,t.status,r.budget_policy_version,r.budget_protection_calibration_version,
r.budget_protection_window_seconds,r.budget_protection_max_active_seconds,r.budget_protection_max_tool_calls,r.budget_protection_max_model_tokens
FROM task_budget_scopes scope
JOIN tasks t ON t.id=scope.task_id AND t.owner_id=scope.owner_id
JOIN schedule_runs r ON r.id=scope.schedule_run_id AND r.schedule_id=scope.schedule_id AND r.owner_id=scope.owner_id
WHERE scope.schedule_id=$1
ORDER BY t.id FOR UPDATE OF t`, scheduleID)
	if err != nil {
		return fmt.Errorf("lock Tasks in schedule budget scope: %w", err)
	}
	for rows.Next() {
		var id, taskStatus, runPolicy string
		var runVersion, scopeVersion int64
		var calibration pgtype.Text
		var window, active, tools, tokens pgtype.Int8
		if err := rows.Scan(&runVersion, &scopeVersion, &id, &taskStatus, &runPolicy, &calibration, &window, &active, &tools, &tokens); err != nil {
			rows.Close()
			return fmt.Errorf("scan schedule budget scope lock: %w", err)
		}
		if runVersion != scopeVersion {
			rows.Close()
			return fmt.Errorf("%w: scheduled Task version snapshot is inconsistent", errScheduleBudgetProtectionUnavailable)
		}
		lockedTasks[id] = task.Status(taskStatus)
		if runPolicy == string(schedule.BudgetPolicyAutoRenew) && calibration.Valid && window.Valid && active.Valid && tools.Valid && tokens.Valid {
			lockedSnapshots[id] = scheduleBudgetRunSnapshot{policyVersion: schedule.BudgetPolicyVersion(runPolicy),
				protection: &schedule.BudgetProtection{CalibrationVersion: calibration.String, WindowSeconds: window.Int64,
					MaxActiveSeconds: active.Int64, MaxToolCalls: tools.Int64, MaxModelTokens: tokens.Int64}}
		} else {
			lockedSnapshots[id] = scheduleBudgetRunSnapshot{policyVersion: schedule.BudgetPolicyVersion(runPolicy)}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate schedule budget scope locks: %w", err)
	}
	rows.Close()
	if taskID != "" {
		targetStatus, exists := lockedTasks[taskID]
		if !exists {
			return domain.NewError(domain.CodeNotFound, "scheduled Task budget scope not found")
		}
		if targetStatus != task.StatusRunning && targetStatus != task.StatusWaitingUser && targetStatus != task.StatusPaused {
			return fmt.Errorf("%w: scheduled Task is no longer active", errScheduleBudgetProtectionUnavailable)
		}
		if !sameScheduleBudgetProtection(lockedSnapshots[taskID], protection) {
			return fmt.Errorf("%w: scheduled Task policy snapshot changed", errScheduleBudgetProtectionUnavailable)
		}
	}

	// Aggregate source ledgers by the immutable schedule scope. Unknown calls
	// block until reconciled; prepared/dispatched calls and the unspent part of
	// every active Task allocation remain reserved. Projection deltas are treated
	// as in-window when they changed in the window because historical projections
	// have no reliable per-event timestamp.
	rows, err = tx.Query(ctx, `SELECT t.id,t.status,t.budget_active_seconds,t.budget_tool_calls,t.budget_model_tokens,
t.usage_active_seconds,t.usage_tool_calls,t.usage_model_tokens,t.updated_at,
COALESCE(model.settled_all,0)::bigint,COALESCE(model.settled_window,0)::bigint,
COALESCE(model.pending,0)::bigint,COALESCE(model.has_unknown,false),
COALESCE(tool.settled_all,0)::bigint,COALESCE(tool.settled_window,0)::bigint,
COALESCE(tool.pending,0)::bigint,COALESCE(tool.has_unknown,false),
COALESCE(active.interval_count,0)::bigint,COALESCE(active.lifetime_seconds,0)::bigint,COALESCE(active.window_seconds,0)::bigint
FROM task_budget_scopes scope
JOIN tasks t ON t.id=scope.task_id AND t.owner_id=scope.owner_id
LEFT JOIN LATERAL (
  SELECT COALESCE(SUM(input_tokens+output_tokens) FILTER (WHERE state='settled'),0) AS settled_all,
         COALESCE(SUM(input_tokens+output_tokens) FILTER (WHERE state='settled' AND settled_at >= $3),0) AS settled_window,
         COALESCE(SUM(reserved_tokens) FILTER (WHERE state IN ('prepared','dispatched')),0) AS pending,
         COALESCE(bool_or(state='unknown'),false) AS has_unknown
  FROM model_call_ledger WHERE task_id=t.id
) model ON true
LEFT JOIN LATERAL (
  SELECT count(*) FILTER (WHERE state='settled') AS settled_all,
         count(*) FILTER (WHERE state='settled' AND settled_at >= $3) AS settled_window,
         count(*) FILTER (WHERE state IN ('reserved','dispatched')) AS pending,
         COALESCE(bool_or(state='unknown'),false) AS has_unknown
  FROM task_agent_tool_call_usage WHERE task_id=t.id
) tool ON true
LEFT JOIN LATERAL (
  SELECT count(*) AS interval_count,
         COALESCE(CEIL(SUM(GREATEST(0,EXTRACT(EPOCH FROM (LEAST(COALESCE(ended_at,$2),$2)-started_at))))),0)::bigint AS lifetime_seconds,
         COALESCE(CEIL(SUM(GREATEST(0,EXTRACT(EPOCH FROM (LEAST(COALESCE(ended_at,$2),$2)-GREATEST(started_at,$3)))))
           FILTER (WHERE started_at < $2 AND COALESCE(ended_at,$2) > $3)),0)::bigint AS window_seconds
  FROM task_active_time_intervals WHERE task_id=t.id AND started_at < $2
) active ON true
WHERE scope.schedule_id=$1 ORDER BY t.id`, scheduleID, now.UTC(), windowStart)
	if err != nil {
		return fmt.Errorf("aggregate schedule budget ledgers: %w", err)
	}
	var activeWindow, toolWindow, tokenWindow, activePending, toolPending, tokenPending int64
	targetFound := taskID == ""
	for rows.Next() {
		var id, taskStatus string
		var allocatedActive, allocatedTools, allocatedTokens int64
		var usedActive, usedTools int64
		var usedTokens pgtype.Int8
		var updatedAt time.Time
		var modelSettledAll, modelSettledWindow, modelPending int64
		var modelUnknown bool
		var toolSettledAll, toolSettledWindow, toolInFlight int64
		var toolUnknown bool
		var intervalCount, intervalLifetime, intervalWindow int64
		if err := rows.Scan(&id, &taskStatus, &allocatedActive, &allocatedTools, &allocatedTokens,
			&usedActive, &usedTools, &usedTokens, &updatedAt, &modelSettledAll, &modelSettledWindow,
			&modelPending, &modelUnknown, &toolSettledAll, &toolSettledWindow, &toolInFlight, &toolUnknown,
			&intervalCount, &intervalLifetime, &intervalWindow); err != nil {
			rows.Close()
			return fmt.Errorf("scan schedule budget ledger aggregate: %w", err)
		}
		if modelUnknown || toolUnknown {
			rows.Close()
			return errScheduleBudgetUsageUnknown
		}
		// The legacy Task projection is nullable while reconciliation is pending.
		// A missing value is not equivalent to zero: it may represent model usage
		// that has not been materialized in model_call_ledger yet, so protected
		// schedules must fail closed until the projection is reconciled.
		if !usedTokens.Valid {
			rows.Close()
			return errScheduleBudgetUsageUnknown
		}
		if id == taskID {
			targetFound = true
		}
		projectedTokens := usedTokens.Int64
		lifetimeTokens := maxInt64(modelSettledAll, projectedTokens)
		windowTokens := modelSettledWindow
		if projectedTokens > modelSettledAll && updatedAt.After(windowStart) {
			windowTokens = addSaturating(windowTokens, projectedTokens-modelSettledAll)
		}
		lifetimeTools := maxInt64(toolSettledAll, usedTools)
		windowTools := toolSettledWindow
		if usedTools > toolSettledAll && updatedAt.After(windowStart) {
			windowTools = addSaturating(windowTools, usedTools-toolSettledAll)
		}
		lifetimeActive := maxInt64(usedActive, intervalLifetime)
		windowActive := intervalWindow
		if usedActive > intervalLifetime && updatedAt.After(windowStart) {
			windowActive = addSaturating(windowActive, usedActive-intervalLifetime)
		} else if intervalCount == 0 && usedActive > 0 && updatedAt.After(windowStart) {
			windowActive = usedActive
		}
		activeWindow = addSaturating(activeWindow, windowActive)
		toolWindow = addSaturating(toolWindow, addSaturating(windowTools, toolInFlight))
		tokenWindow = addSaturating(tokenWindow, addSaturating(windowTokens, modelPending))
		if isScheduleBudgetTaskActive(taskStatus) {
			budgetActive, budgetTools, budgetTokens := allocatedActive, allocatedTools, allocatedTokens
			if id == taskID {
				budgetActive, budgetTools, budgetTokens = proposedBudget.ActiveSeconds, proposedBudget.ToolCalls, proposedBudget.ModelTokens
			}
			activePending = addSaturating(activePending, remainingBudget(budgetActive, lifetimeActive, 0))
			toolPending = addSaturating(toolPending, remainingBudget(budgetTools, lifetimeTools, toolInFlight))
			tokenPending = addSaturating(tokenPending, remainingBudget(budgetTokens, lifetimeTokens, modelPending))
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate schedule budget ledger aggregate: %w", err)
	}
	rows.Close()
	if !targetFound {
		return domain.NewError(domain.CodeNotFound, "scheduled Task budget scope not found")
	}
	if taskID == "" {
		activePending = addSaturating(activePending, proposedBudget.ActiveSeconds)
		toolPending = addSaturating(toolPending, proposedBudget.ToolCalls)
		tokenPending = addSaturating(tokenPending, proposedBudget.ModelTokens)
	}
	if addSaturating(activeWindow, activePending) > protection.MaxActiveSeconds ||
		addSaturating(toolWindow, toolPending) > protection.MaxToolCalls ||
		addSaturating(tokenWindow, tokenPending) > protection.MaxModelTokens {
		return errScheduleBudgetProtectionExceeded
	}
	return nil
}

func sameScheduleBudgetProtection(snapshot scheduleBudgetRunSnapshot, current schedule.BudgetProtection) bool {
	if snapshot.policyVersion != schedule.BudgetPolicyAutoRenew || snapshot.protection == nil {
		return false
	}
	return snapshot.protection.CalibrationVersion == current.CalibrationVersion && snapshot.protection.WindowSeconds == current.WindowSeconds &&
		snapshot.protection.MaxActiveSeconds == current.MaxActiveSeconds && snapshot.protection.MaxToolCalls == current.MaxToolCalls &&
		snapshot.protection.MaxModelTokens == current.MaxModelTokens
}

func remainingBudget(allocation, actual, inFlight int64) int64 {
	remaining := allocation - actual - inFlight
	if remaining < 0 {
		return 0
	}
	return remaining
}

func addSaturating(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	if right < 0 && left < math.MinInt64-right {
		return math.MinInt64
	}
	return left + right
}

func maxInt64(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
}

func isScheduleBudgetTaskActive(status string) bool {
	switch task.Status(status) {
	case task.StatusQueued, task.StatusRunning, task.StatusWaitingUser, task.StatusPausing, task.StatusPaused, task.StatusCancelling:
		return true
	default:
		return false
	}
}

func notificationEventStrings(values []schedule.NotificationEvent) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, string(value))
	}
	return result
}

func scheduleNotificationEvents(values []string) []schedule.NotificationEvent {
	result := make([]schedule.NotificationEvent, 0, len(values))
	for _, value := range values {
		result = append(result, schedule.NotificationEvent(value))
	}
	return result
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func sameTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func truncateScheduleTitle(value string) string {
	runes := []rune(value)
	if len(runes) > 120 {
		runes = runes[:120]
	}
	return string(runes)
}

func scheduleVersionConflictError(expected, actual int64) error {
	conflict := domain.NewError(domain.CodeConflict, "schedule version changed")
	conflict.Details["expected_version"] = expected
	conflict.Details["actual_version"] = actual
	return conflict
}

var _ app.ScheduleStore = (*Store)(nil)
