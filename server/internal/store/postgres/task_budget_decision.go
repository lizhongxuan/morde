package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

var taskBudgetDecisionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var taskBudgetDecisionIdempotencyPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{8,128}$`)

type taskBudgetDecisionLockedFacts struct {
	budget      taskBudgetRevisionFacts
	projectIDs  []string
	rootThrough int64
	rootDigest  []byte
}

type taskBudgetDecisionReservationRow struct {
	workChainID    string
	taskRevision   int64
	contract       int16
	policyVersion  string
	budgetVersion  int64
	resources      app.TaskBudgetDecisionResources
	idempotencyKey string
	requestDigest  []byte
}

type taskBudgetDecisionTriggerRow struct {
	binding                   app.TaskBudgetDecisionBinding
	triggerID                 string
	sequence                  int64
	checkpointThroughSequence int64
	checkpointDigest          []byte
	cause                     app.TaskBudgetDecisionCause
	admissionDimension        app.TaskBudgetDecisionAdmissionDimension
	state                     app.TaskBudgetDecisionTriggerState
	resources                 app.TaskBudgetDecisionResources
	idempotencyKey            string
	requestDigest             []byte
}

// InitializeTaskBudgetDecisionReservation establishes an earmark inside the
// Task allocation. It is not a model-account or project-money reservation.
// The transaction follows model-ledger owner -> account -> sorted projects ->
// schedule -> Task/scope -> decision rows, serializing setup with model usage
// and budget revisions.
func (s *Store) InitializeTaskBudgetDecisionReservation(ctx context.Context,
	command app.TaskBudgetDecisionReservationCommand) (app.TaskBudgetDecisionReservationResult, error) {
	if ctx == nil || !validTaskBudgetDecisionReservationCommand(command) {
		return app.TaskBudgetDecisionReservationResult{}, domain.InvalidArgument("task_budget_decision", "Task decision reservation identity is invalid")
	}
	var result app.TaskBudgetDecisionReservationResult
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockTaskBudgetDecisionFactsInTx(ctx, tx, command.Fence, command.TaskRevision,
			command.ExpectedBudgetVersion, nil, nil)
		if err != nil {
			return err
		}
		if err := validateTaskBudgetDecisionContract(locked.budget); err != nil {
			return err
		}
		if locked.budget.budgetVersion != command.ExpectedBudgetVersion {
			return taskBudgetRevisionVersionConflict(command.ExpectedBudgetVersion, locked.budget.budgetVersion)
		}
		if !taskBudgetDecisionResourcesFit(command.Resources, locked.budget.allocated) {
			return domain.InvalidArgument("resources", "Task decision reservation exceeds the current Task allocation")
		}

		stored, found, err := readTaskBudgetDecisionReservationInTx(ctx, tx, command.Fence.TaskID,
			command.Fence.OwnerID, command.ExpectedBudgetVersion)
		if err != nil {
			return err
		}
		if found {
			if stored.taskRevision != command.TaskRevision || stored.idempotencyKey != command.IdempotencyKey ||
				!bytes.Equal(stored.requestDigest, command.RequestDigest) ||
				stored.resources != command.Resources {
				return taskBudgetDecisionIdempotencyConflict()
			}
			usage, err := loadTaskBudgetRevisionUsageInTx(ctx, tx, locked.budget, command.Fence.TaskID)
			if err != nil {
				return err
			}
			result = taskBudgetDecisionReservationResult(command, locked.budget, stored, usage)
			return nil
		}

		usage, err := loadTaskBudgetRevisionUsageInTx(ctx, tx, locked.budget, command.Fence.TaskID)
		if err != nil {
			return err
		}
		if usage.used.ActiveSeconds != 0 || usage.used.ModelTokens != 0 || usage.reserved.ModelTokens != 0 ||
			usage.used.ToolCalls != 0 || usage.reserved.ToolCalls != 0 {
			return domain.NewError(domain.CodeConflict, "Task decision reservation must be initialized before active execution or model/tool use")
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_budget_decision_reservations
(task_id,owner_id,work_chain_id,task_revision,contract_version,policy_version,budget_version,
 reserved_active_seconds,reserved_tool_calls,reserved_model_tokens,idempotency_key,request_digest)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			command.Fence.TaskID, command.Fence.OwnerID, locked.budget.workChainID, command.TaskRevision,
			locked.budget.contractVersion, locked.budget.policyVersion, command.ExpectedBudgetVersion,
			command.Resources.ActiveSeconds, command.Resources.ToolCalls, command.Resources.ModelTokens,
			command.IdempotencyKey, command.RequestDigest)
		if err != nil {
			if isTaskBudgetDecisionUniqueViolation(err) {
				return taskBudgetDecisionIdempotencyConflict()
			}
			return fmt.Errorf("insert Task decision reservation: %w", err)
		}
		stored = taskBudgetDecisionReservationRow{workChainID: locked.budget.workChainID,
			taskRevision: command.TaskRevision, contract: locked.budget.contractVersion,
			policyVersion: locked.budget.policyVersion, budgetVersion: command.ExpectedBudgetVersion,
			resources: command.Resources, idempotencyKey: command.IdempotencyKey,
			requestDigest: append([]byte(nil), command.RequestDigest...)}
		result = taskBudgetDecisionReservationResult(command, locked.budget, stored, usage)
		return nil
	})
	if err != nil {
		return app.TaskBudgetDecisionReservationResult{}, err
	}
	return result, nil
}

// ReadTaskBudgetDecisionReservation returns the current protected headroom,
// derived from Task projections and existing model/tool/activity ledgers.
func (s *Store) ReadTaskBudgetDecisionReservation(ctx context.Context,
	request app.TaskBudgetDecisionReservationReadRequest) (app.TaskBudgetDecisionReservationSnapshot, error) {
	if ctx == nil || !validTaskBudgetDecisionReadRequest(request) {
		return app.TaskBudgetDecisionReservationSnapshot{}, domain.InvalidArgument("task_budget_decision", "Task decision reservation read identity is invalid")
	}
	var result app.TaskBudgetDecisionReservationSnapshot
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockTaskBudgetDecisionFactsInTx(ctx, tx, request.Fence, request.TaskRevision,
			request.ExpectedBudgetVersion, nil, nil)
		if err != nil {
			return err
		}
		if err := validateTaskBudgetDecisionContract(locked.budget); err != nil {
			return err
		}
		if locked.budget.budgetVersion != request.ExpectedBudgetVersion {
			return taskBudgetRevisionVersionConflict(request.ExpectedBudgetVersion, locked.budget.budgetVersion)
		}
		stored, found, err := readTaskBudgetDecisionReservationInTx(ctx, tx, request.Fence.TaskID,
			request.Fence.OwnerID, request.ExpectedBudgetVersion)
		if err != nil {
			return err
		}
		if !found {
			return domain.NewError(domain.CodeNotFound, "Task decision reservation was not initialized")
		}
		if stored.taskRevision != request.TaskRevision {
			return domain.NewError(domain.CodeConflict, "Task decision reservation is bound to a stale Task revision")
		}
		usage, err := loadTaskBudgetRevisionUsageInTx(ctx, tx, locked.budget, request.Fence.TaskID)
		if err != nil {
			return err
		}
		result = taskBudgetDecisionReservationSnapshot(request.Fence, request.TaskRevision,
			locked.budget, stored.resources, usage)
		return nil
	})
	if err != nil {
		return app.TaskBudgetDecisionReservationSnapshot{}, err
	}
	return result, nil
}

// CreateTaskBudgetDecisionTrigger persists one root-only trigger for the
// current Task budget revision and checkpoint. The Task row serializes trigger
// sequence allocation and the partial unique index allows one pending trigger
// per Task/budget version.
func (s *Store) CreateTaskBudgetDecisionTrigger(ctx context.Context,
	command app.TaskBudgetDecisionTriggerCommand) (app.TaskBudgetDecisionTriggerResult, error) {
	if ctx == nil || !validTaskBudgetDecisionTriggerCommand(command) {
		return app.TaskBudgetDecisionTriggerResult{}, domain.InvalidArgument("task_budget_decision", "Task decision trigger identity is invalid")
	}
	var result app.TaskBudgetDecisionTriggerResult
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		through := command.CheckpointThroughSequence
		locked, err := lockTaskBudgetDecisionFactsInTx(ctx, tx, command.Fence, command.TaskRevision,
			command.ExpectedBudgetVersion, &through, command.CheckpointDigest)
		if err != nil {
			return err
		}
		if err := validateTaskBudgetDecisionContract(locked.budget); err != nil {
			return err
		}
		if locked.budget.budgetVersion != command.ExpectedBudgetVersion {
			return taskBudgetRevisionVersionConflict(command.ExpectedBudgetVersion, locked.budget.budgetVersion)
		}
		stored, found, err := readTaskBudgetDecisionReservationInTx(ctx, tx, command.Fence.TaskID,
			command.Fence.OwnerID, command.ExpectedBudgetVersion)
		if err != nil {
			return err
		}
		if !found {
			return domain.NewError(domain.CodeInvalidState, "Task decision reservation is unavailable")
		}
		if stored.taskRevision != command.TaskRevision {
			return domain.NewError(domain.CodeConflict, "Task decision reservation is bound to a stale Task revision")
		}
		usage, err := loadTaskBudgetRevisionUsageInTx(ctx, tx, locked.budget, command.Fence.TaskID)
		if err != nil {
			return err
		}
		if !taskBudgetDecisionResourcesFit(stored.resources, locked.budget.allocated) {
			return domain.NewError(domain.CodeInvalidState, "stored Task decision reservation exceeds its allocation")
		}

		replay, found, err := readTaskBudgetDecisionTriggerByIdentityInTx(ctx, tx, command)
		if err != nil {
			return err
		}
		if found {
			if replay.idempotencyKey != command.IdempotencyKey || replay.triggerID != command.TriggerID ||
				!bytes.Equal(replay.requestDigest, command.RequestDigest) {
				return taskBudgetDecisionIdempotencyConflict()
			}
			if replay.binding.Fence.AgentSessionID != command.Fence.AgentSessionID ||
				replay.binding.TaskRevision != command.TaskRevision || replay.binding.BudgetVersion != command.ExpectedBudgetVersion ||
				replay.checkpointThroughSequence != command.CheckpointThroughSequence ||
				!bytes.Equal(replay.checkpointDigest, command.CheckpointDigest) || replay.cause != command.Cause ||
				replay.admissionDimension != command.AdmissionDimension {
				return taskBudgetDecisionIdempotencyConflict()
			}
			result = taskBudgetDecisionTriggerResult(command.Fence, locked.budget, stored.resources,
				usage, replay)
			return nil
		}
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_budget_decision_triggers
WHERE task_id=$1 AND budget_version=$2 AND state='pending')`, command.Fence.TaskID,
			command.ExpectedBudgetVersion).Scan(&pending); err != nil {
			return fmt.Errorf("check pending Task decision trigger: %w", err)
		}
		if pending {
			return domain.NewError(domain.CodeConflict, "Task already has a pending budget decision trigger")
		}
		var sequence int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(trigger_sequence),0)+1
FROM task_budget_decision_triggers WHERE task_id=$1 AND budget_version=$2`,
			command.Fence.TaskID, command.ExpectedBudgetVersion).Scan(&sequence); err != nil {
			return fmt.Errorf("allocate Task decision trigger sequence: %w", err)
		}
		if sequence < 1 || sequence == math.MaxInt64 {
			return domain.NewError(domain.CodeInvalidState, "Task decision trigger sequence is exhausted")
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_budget_decision_triggers
(task_id,owner_id,initiator_id,work_chain_id,task_revision,budget_version,trigger_sequence,
 trigger_id,idempotency_key,request_digest,agent_instance_id,agent_generation,agent_session_id,
 agent_root_session_id,authorization_version,lease_owner,lease_version,engine_version,profile_version,
 checkpoint_through_sequence,checkpoint_digest,cause,admission_dimension,state)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,'pending')`,
			command.Fence.TaskID, command.Fence.OwnerID, command.Fence.InitiatorID, locked.budget.workChainID,
			command.TaskRevision, command.ExpectedBudgetVersion, sequence, command.TriggerID,
			command.IdempotencyKey, command.RequestDigest, command.Fence.AgentInstanceID,
			command.Fence.AgentGeneration, command.Fence.AgentSessionID, command.Fence.AuthorizationVersion,
			command.Fence.LeaseOwner, command.Fence.LeaseVersion, command.Fence.EngineVersion,
			command.Fence.ProfileVersion, command.CheckpointThroughSequence, command.CheckpointDigest,
			string(command.Cause), nullableTaskBudgetDecisionAdmissionDimension(command.AdmissionDimension))
		if err != nil {
			if isTaskBudgetDecisionUniqueViolation(err) {
				return domain.NewError(domain.CodeConflict, "Task budget decision trigger changed concurrently")
			}
			return fmt.Errorf("insert Task budget decision trigger: %w", err)
		}
		row := taskBudgetDecisionTriggerRow{binding: app.TaskBudgetDecisionBinding{Fence: command.Fence,
			TaskRevision: command.TaskRevision, ContractVersion: locked.budget.contractVersion,
			PolicyVersion: locked.budget.policyVersion, BudgetVersion: command.ExpectedBudgetVersion},
			triggerID: command.TriggerID, sequence: sequence,
			checkpointThroughSequence: command.CheckpointThroughSequence,
			checkpointDigest:          append([]byte(nil), command.CheckpointDigest...), cause: command.Cause,
			admissionDimension: command.AdmissionDimension, state: app.TaskBudgetDecisionTriggerPending,
			resources: stored.resources, idempotencyKey: command.IdempotencyKey,
			requestDigest: append([]byte(nil), command.RequestDigest...)}
		result = taskBudgetDecisionTriggerResult(command.Fence, locked.budget, stored.resources, usage, row)
		return nil
	})
	if err != nil {
		return app.TaskBudgetDecisionTriggerResult{}, err
	}
	return result, nil
}

// PendingTaskBudgetDecisionTriggers returns only current-version pending
// triggers for the authorized root. A pending checkpoint that no longer
// matches the persisted Task/root head is surfaced as a conflict, not silently
// delivered as current work.
func (s *Store) PendingTaskBudgetDecisionTriggers(ctx context.Context,
	request app.TaskBudgetDecisionPendingRequest) ([]app.TaskBudgetDecisionTriggerResult, error) {
	if ctx == nil || !validTaskBudgetDecisionPendingRequest(request) {
		return nil, domain.InvalidArgument("task_budget_decision", "Task decision pending-read identity is invalid")
	}
	results := make([]app.TaskBudgetDecisionTriggerResult, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		locked, err := lockTaskBudgetDecisionFactsInTx(ctx, tx, request.Fence, request.TaskRevision,
			request.ExpectedBudgetVersion, nil, nil)
		if err != nil {
			return err
		}
		if err := validateTaskBudgetDecisionContract(locked.budget); err != nil {
			return err
		}
		if locked.budget.budgetVersion != request.ExpectedBudgetVersion {
			return taskBudgetRevisionVersionConflict(request.ExpectedBudgetVersion, locked.budget.budgetVersion)
		}
		stored, found, err := readTaskBudgetDecisionReservationInTx(ctx, tx, request.Fence.TaskID,
			request.Fence.OwnerID, request.ExpectedBudgetVersion)
		if err != nil {
			return err
		}
		if !found {
			return domain.NewError(domain.CodeInvalidState, "Task decision reservation is unavailable")
		}
		if stored.taskRevision != request.TaskRevision {
			return domain.NewError(domain.CodeConflict, "Task decision reservation is bound to a stale Task revision")
		}
		usage, err := loadTaskBudgetRevisionUsageInTx(ctx, tx, locked.budget, request.Fence.TaskID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT trigger_sequence,trigger_id,idempotency_key,request_digest,
task_revision,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,authorization_version,
lease_owner,lease_version,engine_version,profile_version,checkpoint_through_sequence,checkpoint_digest,cause,
COALESCE(admission_dimension,''),state,work_chain_id,initiator_id
FROM task_budget_decision_triggers WHERE task_id=$1 AND owner_id=$2 AND budget_version=$3
AND state='pending' ORDER BY trigger_sequence FOR UPDATE`, request.Fence.TaskID, request.Fence.OwnerID,
			request.ExpectedBudgetVersion)
		if err != nil {
			return fmt.Errorf("read pending Task decision triggers: %w", err)
		}
		pending := make([]taskBudgetDecisionTriggerRow, 0)
		for rows.Next() {
			var row taskBudgetDecisionTriggerRow
			var cause, dimension, state, workChainID, initiatorID, sessionID, rootSessionID string
			var agentInstanceID, leaseOwner, engineVersion, profileVersion string
			var generation, authorizationVersion, leaseVersion int64
			if err := rows.Scan(&row.sequence, &row.triggerID, &row.idempotencyKey, &row.requestDigest,
				&row.binding.TaskRevision, &agentInstanceID, &generation, &sessionID, &rootSessionID,
				&authorizationVersion, &leaseOwner, &leaseVersion, &engineVersion, &profileVersion,
				&row.checkpointThroughSequence, &row.checkpointDigest,
				&cause, &dimension, &state, &workChainID, &initiatorID); err != nil {
				rows.Close()
				return fmt.Errorf("scan pending Task decision trigger: %w", err)
			}
			if row.binding.TaskRevision != request.TaskRevision || sessionID != request.Fence.AgentSessionID ||
				rootSessionID != request.Fence.AgentRootSessionID || agentInstanceID != request.Fence.AgentInstanceID ||
				generation != request.Fence.AgentGeneration || authorizationVersion != request.Fence.AuthorizationVersion ||
				leaseOwner != request.Fence.LeaseOwner || leaseVersion != request.Fence.LeaseVersion ||
				engineVersion != request.Fence.EngineVersion || profileVersion != request.Fence.ProfileVersion ||
				row.checkpointThroughSequence != locked.rootThrough || !bytes.Equal(row.checkpointDigest, locked.rootDigest) ||
				workChainID != locked.budget.workChainID || initiatorID != request.Fence.InitiatorID {
				rows.Close()
				return domain.NewError(domain.CodeConflict, "pending Task decision trigger is bound to a stale Task or checkpoint")
			}
			row.binding = app.TaskBudgetDecisionBinding{Fence: request.Fence, TaskRevision: row.binding.TaskRevision,
				ContractVersion: locked.budget.contractVersion, PolicyVersion: locked.budget.policyVersion,
				BudgetVersion: locked.budget.budgetVersion}
			row.cause = app.TaskBudgetDecisionCause(cause)
			row.admissionDimension = app.TaskBudgetDecisionAdmissionDimension(dimension)
			row.state = app.TaskBudgetDecisionTriggerState(state)
			row.resources = stored.resources
			pending = append(pending, row)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate pending Task decision triggers: %w", err)
		}
		rows.Close()
		for _, row := range pending {
			if !validTaskBudgetDecisionPersistedTrigger(row) {
				return domain.NewError(domain.CodeInvalidState, "stored Task decision trigger is invalid")
			}
			results = append(results, taskBudgetDecisionTriggerResult(request.Fence, locked.budget,
				row.resources, usage, row))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// bindTaskBudgetDecisionModelCallInTx transfers one decision earmark to an
// already prepared, normal model_call_ledger reservation. Callers must invoke
// it inside PrepareTaskModelBudget's transaction after current model/task
// authorization and ordinary model reservation checks. The ledger remains the
// only authority for prepared/dispatched/settled/unknown token usage.
func bindTaskBudgetDecisionModelCallInTx(ctx context.Context, tx pgx.Tx, fence app.ModelTaskFence,
	budgetVersion int64, triggerID, callID, budgetCallID string, requestDigest []byte) error {
	if ctx == nil || tx == nil || !validTaskBudgetDecisionModelBindingFence(fence) || budgetVersion < 1 ||
		!taskBudgetDecisionIDPattern.MatchString(triggerID) || !taskBudgetDecisionIdempotencyPattern.MatchString(callID) ||
		!taskBudgetDecisionIdempotencyPattern.MatchString(budgetCallID) || len(requestDigest) != 32 {
		return domain.InvalidArgument("task_budget_decision_call", "decision model-call binding identity is invalid")
	}
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
	}
	if fence.AgentSessionID != rootSessionID {
		return domain.NewError(domain.CodeUnauthenticated, "Task decision model call must use the root Agent Session")
	}
	var modelID string
	if err := tx.QueryRow(ctx, `SELECT model_id FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3`,
		fence.TaskID, fence.OwnerID, fence.InitiatorID).Scan(&modelID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "Task decision model-call fence is unavailable")
		}
		return fmt.Errorf("read Task model for decision call: %w", err)
	}
	// Recheck the complete model-call authorization fence in the caller's
	// transaction. The caller holds the model-ledger/account/project locks
	// first, matching the ordinary model reservation lock order.
	if err := checkTaskModelFence(ctx, tx, fence, modelID, false); err != nil {
		return err
	}
	var currentBudgetVersion, currentRevision, desiredRevision int64
	var currentContract int16
	var currentPolicy, status, leaseOwner, agentInstanceID, agentSessionID, engineVersion, profileVersion string
	var currentLeaseVersion, currentGeneration, currentAuthVersion int64
	var currentThrough int64
	var currentDigest []byte
	var leaseValid, authValid bool
	err := tx.QueryRow(ctx, `SELECT scope.budget_version,scope.contract_version,scope.policy_version,
t.current_revision,t.desired_revision,t.status,t.lease_owner,t.lease_version,t.agent_instance_id,t.agent_generation,
t.agent_session_id,t.auth_version,t.agent_engine_version,t.agent_profile_version,t.checkpoint_through_seq,t.checkpoint_digest,
t.lease_expires_at>clock_timestamp(),(t.auth_kind='schedule_task' OR t.auth_expires_at>clock_timestamp())
FROM tasks t JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.initiator_id=$3
FOR UPDATE OF t,scope`, fence.TaskID, fence.OwnerID, fence.InitiatorID).
		Scan(&currentBudgetVersion, &currentContract, &currentPolicy, &currentRevision, &desiredRevision,
			&status, &leaseOwner, &currentLeaseVersion, &agentInstanceID, &currentGeneration,
			&agentSessionID, &currentAuthVersion, &engineVersion, &profileVersion, &currentThrough,
			&currentDigest, &leaseValid, &authValid)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeUnauthenticated, "Task decision model-call fence is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock Task scope for decision model call: %w", err)
	}
	if currentBudgetVersion != budgetVersion {
		return taskBudgetRevisionVersionConflict(budgetVersion, currentBudgetVersion)
	}
	if currentContract != app.TaskBudgetDecisionTaskContractVersion || currentPolicy != app.TaskBudgetDecisionPolicyVersion ||
		currentRevision != fence.TaskRevision || desiredRevision != fence.TaskRevision || status != "running" || !leaseValid || !authValid ||
		leaseOwner != fence.LeaseOwner || currentLeaseVersion != fence.LeaseVersion ||
		agentInstanceID != fence.AgentInstanceID || currentGeneration != fence.AgentGeneration ||
		agentSessionID != rootSessionID || currentAuthVersion != fence.AuthorizationVersion ||
		engineVersion != fence.EngineVersion || profileVersion != fence.ProfileVersion ||
		currentThrough != fence.ThroughSequence || len(currentDigest) != 32 {
		return domain.NewError(domain.CodeUnauthenticated, "Task decision model-call fence is unavailable")
	}
	// The current root authorization and checkpoint are checked by the normal
	// model-call fence earlier in this same transaction. Recheck the exact trigger
	// version and root checkpoint reference before consuming it.
	var state, storedCallID, storedBudgetCallID string
	var storedDigest, checkpointDigest []byte
	var storedRevision, storedAuthVersion, checkpointThrough int64
	var storedSession, storedRoot string
	err = tx.QueryRow(ctx, `SELECT state,COALESCE(decision_call_id,''),COALESCE(decision_budget_call_id,''),
decision_request_digest,task_revision,authorization_version,agent_session_id,agent_root_session_id,
checkpoint_through_sequence,checkpoint_digest
FROM task_budget_decision_triggers WHERE task_id=$1 AND owner_id=$2 AND budget_version=$3
AND trigger_id=$4 FOR UPDATE`, fence.TaskID, fence.OwnerID, budgetVersion, triggerID).
		Scan(&state, &storedCallID, &storedBudgetCallID, &storedDigest, &storedRevision, &storedAuthVersion,
			&storedSession, &storedRoot, &checkpointThrough, &checkpointDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "Task decision trigger is not current")
	}
	if err != nil {
		return fmt.Errorf("lock Task decision trigger for model call: %w", err)
	}
	if storedRevision != fence.TaskRevision || storedAuthVersion != fence.AuthorizationVersion ||
		storedSession != fence.AgentSessionID || storedRoot != rootSessionID ||
		checkpointThrough != fence.ThroughSequence || !bytes.Equal(checkpointDigest, currentDigest) {
		return domain.NewError(domain.CodeConflict, "Task decision trigger authorization or revision changed")
	}
	var checkpointCurrent bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_checkpoints c
WHERE c.task_id=$1 AND c.owner_id=$2 AND c.agent_session_id=$3 AND c.agent_root_session_id=$3
AND c.through_seq=$4 AND c.digest=$5 AND c.auth_version=$6 AND c.engine_version=$7
AND c.profile_version=$8 AND c.agent_generation<=$9 AND c.lease_version<=$10)`,
		fence.TaskID, fence.OwnerID, storedSession, checkpointThrough, checkpointDigest, fence.AuthorizationVersion,
		fence.EngineVersion, fence.ProfileVersion, fence.AgentGeneration, fence.LeaseVersion).Scan(&checkpointCurrent); err != nil {
		return fmt.Errorf("verify Task decision trigger checkpoint: %w", err)
	}
	if !checkpointCurrent {
		return domain.NewError(domain.CodeConflict, "Task decision trigger checkpoint is no longer available")
	}

	var ledgerState string
	var ledgerDigest, preparationDigest []byte
	var preparationBudgetCallID, preparationTaskID string
	err = tx.QueryRow(ctx, `SELECT ledger.state,ledger.request_digest,preparation.request_digest,
preparation.budget_call_id,preparation.task_id
FROM model_call_ledger ledger JOIN model_budget_preparations preparation
 ON preparation.owner_id=ledger.owner_id AND preparation.source=ledger.source AND preparation.call_id=ledger.call_id
WHERE ledger.owner_id=$1 AND ledger.source='task' AND ledger.call_id=$2 AND ledger.task_id=$3
FOR UPDATE OF ledger,preparation`, fence.InitiatorID, callID, fence.TaskID).
		Scan(&ledgerState, &ledgerDigest, &preparationDigest, &preparationBudgetCallID, &preparationTaskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeInvalidState, "decision model reservation is not present in the model ledger")
	}
	if err != nil {
		return fmt.Errorf("read decision model reservation: %w", err)
	}
	if !bytes.Equal(ledgerDigest, requestDigest) || !bytes.Equal(preparationDigest, requestDigest) ||
		preparationBudgetCallID != budgetCallID || preparationTaskID != fence.TaskID {
		return domain.NewError(domain.CodeIdempotencyConflict, "decision model reservation digest changed")
	}
	switch ledgerState {
	case "prepared", "dispatched", "settled", "unknown", "rejected":
	default:
		return domain.NewError(domain.CodeInvalidState, "decision model reservation state is invalid")
	}
	if state == string(app.TaskBudgetDecisionTriggerConsumed) {
		if storedCallID == callID && storedBudgetCallID == budgetCallID && bytes.Equal(storedDigest, requestDigest) {
			return nil
		}
		return taskBudgetDecisionIdempotencyConflict()
	}
	if state != string(app.TaskBudgetDecisionTriggerPending) || storedCallID != "" ||
		storedBudgetCallID != "" || len(storedDigest) != 0 {
		return domain.NewError(domain.CodeConflict, "Task decision trigger was already consumed or superseded")
	}
	tag, err := tx.Exec(ctx, `UPDATE task_budget_decision_triggers SET state='consumed',decision_call_id=$5,
decision_budget_call_id=$6,decision_request_digest=$7,decision_consumed_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND budget_version=$3 AND trigger_id=$4 AND state='pending'
AND decision_call_id IS NULL`, fence.TaskID, fence.OwnerID, budgetVersion, triggerID, callID, budgetCallID, requestDigest)
	if err != nil {
		if isTaskBudgetDecisionUniqueViolation(err) {
			return taskBudgetDecisionIdempotencyConflict()
		}
		return fmt.Errorf("consume Task decision trigger for model call: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "Task decision trigger changed during model-call binding")
	}
	return nil
}

func lockTaskBudgetDecisionFactsInTx(ctx context.Context, tx pgx.Tx, fence app.AgentCheckpointFence,
	taskRevision, expectedBudgetVersion int64, requestedThrough *int64, requestedDigest []byte) (taskBudgetDecisionLockedFacts, error) {
	var result taskBudgetDecisionLockedFacts
	if !validTaskBudgetDecisionFence(fence) || taskRevision < 0 || expectedBudgetVersion < 1 ||
		(requestedThrough != nil && (*requestedThrough < 0 || len(requestedDigest) != 32)) {
		return result, domain.InvalidArgument("task_budget_decision", "Task decision root fence is invalid")
	}
	if err := lockModelLedgerOwner(ctx, tx, fence.InitiatorID); err != nil {
		return result, err
	}
	if err := verifyTaskBudgetRevisionUsersInTx(ctx, tx, fence.OwnerID, fence.InitiatorID); err != nil {
		return result, err
	}
	var modelID string
	var projectID, scheduleID pgtype.Text
	var preliminary task.Budget
	var preliminaryThrough int64
	var preliminaryDigest []byte
	if err := tx.QueryRow(ctx, `SELECT t.model_id,t.project_id,scope.schedule_id,t.budget_active_seconds,
t.budget_tool_calls,t.budget_model_tokens,t.checkpoint_through_seq,t.checkpoint_digest
FROM tasks t JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.initiator_id=$3`, fence.TaskID, fence.OwnerID, fence.InitiatorID).
		Scan(&modelID, &projectID, &scheduleID, &preliminary.ActiveSeconds, &preliminary.ToolCalls,
			&preliminary.ModelTokens, &preliminaryThrough, &preliminaryDigest); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, domain.NewError(domain.CodeNotFound, "Task decision budget scope was not found")
		}
		return result, fmt.Errorf("read preliminary Task decision budget scope: %w", err)
	}
	_, _, err := lockTaskBudgetRevisionAccountInTx(ctx, tx, fence.InitiatorID, modelID)
	if err != nil {
		return result, err
	}
	projectIDs, err := taskBudgetRevisionProjectIDsInTx(ctx, tx, fence.TaskID, projectID)
	if err != nil {
		return result, err
	}
	for _, id := range projectIDs {
		if _, _, err := lockProjectForActorInTx(ctx, tx, fence.InitiatorID, id, project.RoleMember, false); err != nil {
			return result, err
		}
	}
	if scheduleID.Valid {
		var lockedScheduleID string
		if err := tx.QueryRow(ctx, `SELECT id FROM schedules WHERE id=$1 FOR UPDATE`, scheduleID.String).Scan(&lockedScheduleID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return result, domain.NewError(domain.CodeNotFound, "scheduled Task budget scope was not found")
			}
			return result, fmt.Errorf("lock Task decision schedule: %w", err)
		}
		if err := checkScheduleBudgetReservationInTx(ctx, tx, scheduleID.String, fence.TaskID,
			preliminary, time.Now().UTC()); err != nil {
			return result, scheduleBudgetRevisionError(err)
		}
	}
	through := preliminaryThrough
	digest := append([]byte(nil), preliminaryDigest...)
	if requestedThrough != nil {
		through = *requestedThrough
		digest = append([]byte(nil), requestedDigest...)
	}
	modelFence := app.ModelTaskFence{TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID,
		TaskRevision: taskRevision, LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion,
		AgentInstanceID: fence.AgentInstanceID, AgentGeneration: fence.AgentGeneration,
		AgentSessionID: fence.AgentSessionID, AgentRootSessionID: fence.AgentRootSessionID,
		AuthorizationVersion: fence.AuthorizationVersion, ThroughSequence: through,
		EngineVersion: fence.EngineVersion, ProfileVersion: fence.ProfileVersion}
	if err := checkTaskModelFence(ctx, tx, modelFence, modelID, false); err != nil {
		return result, err
	}
	revisionCommand := app.TaskBudgetRevisionCommand{Fence: fence, TaskRevision: taskRevision,
		ExpectedBudgetVersion: expectedBudgetVersion, CheckpointThroughSequence: through,
		CheckpointDigest: digest}
	facts, err := lockTaskBudgetRevisionFactsInTx(ctx, tx, revisionCommand)
	if err != nil {
		return result, err
	}
	if err := validateTaskBudgetRevisionFence(ctx, tx, revisionCommand, facts); err != nil {
		return result, err
	}
	if facts.modelID != modelID || facts.projectID.Valid != projectID.Valid ||
		(facts.projectID.Valid && facts.projectID.String != projectID.String) ||
		facts.scheduleID.Valid != scheduleID.Valid || (facts.scheduleID.Valid && facts.scheduleID.String != scheduleID.String) {
		return result, domain.NewError(domain.CodeConflict, "Task decision scope changed during authorization")
	}
	actualProjectIDs, err := taskBudgetRevisionProjectIDsInTx(ctx, tx, fence.TaskID, facts.projectID)
	if err != nil {
		return result, err
	}
	if !sameTaskBudgetRevisionProjectIDs(projectIDs, actualProjectIDs) {
		return result, domain.NewError(domain.CodeConflict, "Task decision project bindings changed during authorization")
	}
	if err := validateTaskBudgetRevisionAllocation(facts, fence.TaskID); err != nil {
		return result, err
	}
	// Keep the lock order aligned with Task budget revisions and adaptive model
	// admission: Task/scope first, then sorted work-item budgets, then the
	// decision reservation/trigger rows read by each caller.
	if _, err := lockTaskBudgetRevisionWorkItemsInTx(ctx, tx, fence.TaskID, fence.InitiatorID); err != nil {
		return result, err
	}
	if facts.budgetVersion != expectedBudgetVersion {
		return result, taskBudgetRevisionVersionConflict(expectedBudgetVersion, facts.budgetVersion)
	}
	result = taskBudgetDecisionLockedFacts{budget: facts, projectIDs: projectIDs,
		rootThrough: through, rootDigest: digest}
	return result, nil
}

func readTaskBudgetDecisionReservationInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string,
	budgetVersion int64) (taskBudgetDecisionReservationRow, bool, error) {
	var result taskBudgetDecisionReservationRow
	err := tx.QueryRow(ctx, `SELECT work_chain_id,task_revision,contract_version,policy_version,budget_version,
reserved_active_seconds,reserved_tool_calls,reserved_model_tokens,idempotency_key,request_digest
FROM task_budget_decision_reservations WHERE task_id=$1 AND owner_id=$2 AND budget_version=$3 FOR UPDATE`,
		taskID, ownerID, budgetVersion).Scan(&result.workChainID, &result.taskRevision, &result.contract,
		&result.policyVersion, &result.budgetVersion, &result.resources.ActiveSeconds, &result.resources.ToolCalls,
		&result.resources.ModelTokens, &result.idempotencyKey, &result.requestDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskBudgetDecisionReservationRow{}, false, nil
	}
	if err != nil {
		return taskBudgetDecisionReservationRow{}, false, fmt.Errorf("read Task decision reservation: %w", err)
	}
	if result.workChainID != "task:"+taskID || result.taskRevision < 0 || result.budgetVersion != budgetVersion || result.contract != 1 ||
		result.policyVersion != app.TaskBudgetDecisionPolicyVersion || len(result.requestDigest) != 32 ||
		!taskBudgetDecisionIdempotencyPattern.MatchString(result.idempotencyKey) ||
		!validTaskBudgetDecisionResources(result.resources) {
		return taskBudgetDecisionReservationRow{}, false, domain.NewError(domain.CodeInvalidState, "stored Task decision reservation is invalid")
	}
	return result, true, nil
}

func readTaskBudgetDecisionTriggerByIdentityInTx(ctx context.Context, tx pgx.Tx,
	command app.TaskBudgetDecisionTriggerCommand) (taskBudgetDecisionTriggerRow, bool, error) {
	var result taskBudgetDecisionTriggerRow
	var cause, dimension, state, workChainID, initiatorID string
	var storedAgentInstanceID, storedLeaseOwner, storedEngineVersion, storedProfileVersion string
	var storedGeneration, storedAuthorizationVersion, storedLeaseVersion int64
	err := tx.QueryRow(ctx, `SELECT decision.trigger_sequence,decision.trigger_id,decision.idempotency_key,decision.request_digest,
decision.task_revision,decision.budget_version,reservation.contract_version,reservation.policy_version,
reservation.reserved_active_seconds,reservation.reserved_tool_calls,reservation.reserved_model_tokens,
decision.agent_instance_id,decision.agent_generation,
decision.agent_session_id,decision.agent_root_session_id,decision.authorization_version,decision.lease_owner,
decision.lease_version,decision.engine_version,decision.profile_version,decision.checkpoint_through_sequence,
decision.checkpoint_digest,decision.cause,COALESCE(decision.admission_dimension,''),decision.state,
decision.work_chain_id,decision.initiator_id
FROM task_budget_decision_triggers decision
JOIN task_budget_decision_reservations reservation
 ON reservation.task_id=decision.task_id AND reservation.owner_id=decision.owner_id
 AND reservation.budget_version=decision.budget_version
WHERE decision.task_id=$1 AND decision.owner_id=$2 AND decision.budget_version=$3
AND (decision.trigger_id=$4 OR decision.idempotency_key=$5) FOR UPDATE OF decision`, command.Fence.TaskID, command.Fence.OwnerID,
		command.ExpectedBudgetVersion, command.TriggerID, command.IdempotencyKey).
		Scan(&result.sequence, &result.triggerID, &result.idempotencyKey, &result.requestDigest,
			&result.binding.TaskRevision, &result.binding.BudgetVersion, &result.binding.ContractVersion,
			&result.binding.PolicyVersion, &result.resources.ActiveSeconds, &result.resources.ToolCalls,
			&result.resources.ModelTokens, &storedAgentInstanceID, &storedGeneration,
			&result.binding.Fence.AgentSessionID, &result.binding.Fence.AgentRootSessionID,
			&storedAuthorizationVersion, &storedLeaseOwner, &storedLeaseVersion, &storedEngineVersion, &storedProfileVersion,
			&result.checkpointThroughSequence, &result.checkpointDigest, &cause, &dimension, &state,
			&workChainID, &initiatorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskBudgetDecisionTriggerRow{}, false, nil
	}
	if err != nil {
		return taskBudgetDecisionTriggerRow{}, false, fmt.Errorf("read Task decision trigger replay: %w", err)
	}
	if workChainID != "task:"+command.Fence.TaskID || initiatorID != command.Fence.InitiatorID {
		return taskBudgetDecisionTriggerRow{}, false, domain.NewError(domain.CodeInvalidState, "stored Task decision trigger scope is invalid")
	}
	if storedAgentInstanceID != command.Fence.AgentInstanceID || storedGeneration != command.Fence.AgentGeneration ||
		result.binding.Fence.AgentSessionID != command.Fence.AgentSessionID ||
		result.binding.Fence.AgentRootSessionID != command.Fence.AgentRootSessionID ||
		storedAuthorizationVersion != command.Fence.AuthorizationVersion || storedLeaseOwner != command.Fence.LeaseOwner ||
		storedLeaseVersion != command.Fence.LeaseVersion || storedEngineVersion != command.Fence.EngineVersion ||
		storedProfileVersion != command.Fence.ProfileVersion {
		return taskBudgetDecisionTriggerRow{}, false, domain.NewError(domain.CodeConflict, "stored Task decision trigger authorization changed")
	}
	result.binding.Fence = command.Fence
	result.cause = app.TaskBudgetDecisionCause(cause)
	result.admissionDimension = app.TaskBudgetDecisionAdmissionDimension(dimension)
	result.state = app.TaskBudgetDecisionTriggerState(state)
	if !validTaskBudgetDecisionPersistedTrigger(result) {
		return taskBudgetDecisionTriggerRow{}, false, domain.NewError(domain.CodeInvalidState, "stored Task decision trigger is invalid")
	}
	return result, true, nil
}

func taskBudgetDecisionReservationResult(command app.TaskBudgetDecisionReservationCommand,
	facts taskBudgetRevisionFacts, row taskBudgetDecisionReservationRow, usage taskBudgetRevisionUsage) app.TaskBudgetDecisionReservationResult {
	return app.TaskBudgetDecisionReservationResult{Snapshot: taskBudgetDecisionReservationSnapshot(command.Fence,
		command.TaskRevision, facts, row.resources, usage), IdempotencyKey: row.idempotencyKey,
		RequestDigest: append([]byte(nil), row.requestDigest...)}
}

func taskBudgetDecisionReservationSnapshot(fence app.AgentCheckpointFence, taskRevision int64,
	facts taskBudgetRevisionFacts, resources app.TaskBudgetDecisionResources,
	usage taskBudgetRevisionUsage) app.TaskBudgetDecisionReservationSnapshot {
	return app.TaskBudgetDecisionReservationSnapshot{
		Binding: app.TaskBudgetDecisionBinding{Fence: fence, TaskRevision: taskRevision,
			ContractVersion: facts.contractVersion, PolicyVersion: facts.policyVersion, BudgetVersion: facts.budgetVersion},
		TaskAllocation: facts.allocated, Resources: resources,
		Remaining: remainingTaskBudgetDecisionResources(facts.allocated, resources, usage),
	}
}

func taskBudgetDecisionTriggerResult(fence app.AgentCheckpointFence, facts taskBudgetRevisionFacts,
	resources app.TaskBudgetDecisionResources, usage taskBudgetRevisionUsage,
	row taskBudgetDecisionTriggerRow) app.TaskBudgetDecisionTriggerResult {
	return app.TaskBudgetDecisionTriggerResult{
		Binding: app.TaskBudgetDecisionBinding{Fence: fence, TaskRevision: row.binding.TaskRevision,
			ContractVersion: facts.contractVersion, PolicyVersion: facts.policyVersion, BudgetVersion: facts.budgetVersion},
		TaskAllocation: facts.allocated, TriggerID: row.triggerID, Sequence: row.sequence,
		CheckpointThroughSequence: row.checkpointThroughSequence, CheckpointDigest: append([]byte(nil), row.checkpointDigest...),
		Cause: row.cause, AdmissionDimension: row.admissionDimension, State: row.state,
		Resources: resources, Remaining: remainingTaskBudgetDecisionResources(facts.allocated, resources, usage),
		IdempotencyKey: row.idempotencyKey, RequestDigest: append([]byte(nil), row.requestDigest...),
	}
}

// Remaining is the protected portion of the existing allocation, after
// subtracting only use beyond the ordinary allocation (Task allocation minus
// the earmark). Prepared/dispatched model and tool reservations count as use;
// the existing budget revision loader rejects unknown ledger outcomes.
func remainingTaskBudgetDecisionResources(allocation task.Budget, reserved app.TaskBudgetDecisionResources,
	usage taskBudgetRevisionUsage) app.TaskBudgetDecisionResources {
	return app.TaskBudgetDecisionResources{
		ActiveSeconds: remainingTaskBudgetDecisionDimension(allocation.ActiveSeconds, reserved.ActiveSeconds,
			usage.used.ActiveSeconds, usage.reserved.ActiveSeconds),
		ToolCalls: remainingTaskBudgetDecisionDimension(allocation.ToolCalls, reserved.ToolCalls,
			usage.used.ToolCalls, usage.reserved.ToolCalls),
		ModelTokens: remainingTaskBudgetDecisionDimension(allocation.ModelTokens, reserved.ModelTokens,
			usage.used.ModelTokens, usage.reserved.ModelTokens),
	}
}

func remainingTaskBudgetDecisionDimension(allocation, reserved, used, inFlight int64) int64 {
	if allocation < 0 || reserved < 0 || used < 0 || inFlight < 0 || reserved > allocation {
		return 0
	}
	ordinaryAllocation := allocation - reserved
	usedIncludingInFlight := saturatingAddInt64(used, inFlight)
	if usedIncludingInFlight <= ordinaryAllocation {
		return reserved
	}
	protectedUsed := usedIncludingInFlight - ordinaryAllocation
	if protectedUsed >= reserved {
		return 0
	}
	return reserved - protectedUsed
}

func saturatingAddInt64(left, right int64) int64 {
	if left < 0 || right < 0 || left > math.MaxInt64-right {
		return math.MaxInt64
	}
	return left + right
}

func validateTaskBudgetDecisionContract(facts taskBudgetRevisionFacts) error {
	if facts.contractVersion != app.TaskBudgetDecisionTaskContractVersion ||
		facts.policyVersion != app.TaskBudgetDecisionPolicyVersion {
		return domain.NewError(domain.CodeInvalidState, "fixed-budget Tasks cannot reserve decision resources")
	}
	return nil
}

func validTaskBudgetDecisionFence(fence app.AgentCheckpointFence) bool {
	return domain.ValidTaskID(fence.TaskID) && domain.ValidUserID(fence.OwnerID) &&
		domain.ValidUserID(fence.InitiatorID) && taskBudgetDecisionIDPattern.MatchString(fence.AgentInstanceID) &&
		fence.AgentGeneration >= 1 && taskBudgetDecisionIDPattern.MatchString(fence.AgentSessionID) &&
		fence.AgentSessionID == fence.AgentRootSessionID && fence.AuthorizationVersion >= 1 &&
		fence.LeaseOwner != "" && len(fence.LeaseOwner) <= 255 && fence.LeaseVersion >= 1 &&
		fence.EngineVersion != "" && len(fence.EngineVersion) <= 128 &&
		fence.ProfileVersion != "" && len(fence.ProfileVersion) <= 128
}

func validTaskBudgetDecisionReservationCommand(command app.TaskBudgetDecisionReservationCommand) bool {
	return validTaskBudgetDecisionFence(command.Fence) && command.TaskRevision >= 0 && command.ExpectedBudgetVersion >= 1 &&
		validTaskBudgetDecisionResources(command.Resources) && taskBudgetDecisionIdempotencyPattern.MatchString(command.IdempotencyKey) &&
		len(command.RequestDigest) == 32
}

func validTaskBudgetDecisionReadRequest(request app.TaskBudgetDecisionReservationReadRequest) bool {
	return validTaskBudgetDecisionFence(request.Fence) && request.TaskRevision >= 0 && request.ExpectedBudgetVersion >= 1
}

func validTaskBudgetDecisionTriggerCommand(command app.TaskBudgetDecisionTriggerCommand) bool {
	if !validTaskBudgetDecisionFence(command.Fence) || command.TaskRevision < 0 || command.ExpectedBudgetVersion < 1 ||
		command.CheckpointThroughSequence < 0 || len(command.CheckpointDigest) != 32 ||
		!taskBudgetDecisionIDPattern.MatchString(command.TriggerID) ||
		!taskBudgetDecisionIdempotencyPattern.MatchString(command.IdempotencyKey) || len(command.RequestDigest) != 32 {
		return false
	}
	switch command.Cause {
	case app.TaskBudgetDecisionCauseModelTokens, app.TaskBudgetDecisionCauseToolCalls, app.TaskBudgetDecisionCauseActiveSeconds:
		return command.AdmissionDimension == ""
	case app.TaskBudgetDecisionCauseNextRequestAdmission:
		switch command.AdmissionDimension {
		case app.TaskBudgetDecisionAdmissionModelTokens, app.TaskBudgetDecisionAdmissionToolCalls,
			app.TaskBudgetDecisionAdmissionActiveSeconds:
			return true
		}
	}
	return false
}

func validTaskBudgetDecisionPendingRequest(request app.TaskBudgetDecisionPendingRequest) bool {
	return validTaskBudgetDecisionFence(request.Fence) && request.TaskRevision >= 0 && request.ExpectedBudgetVersion >= 1
}

func validTaskBudgetDecisionResources(resources app.TaskBudgetDecisionResources) bool {
	return resources.ActiveSeconds >= 0 && resources.ActiveSeconds <= task.MaxCumulativeActiveSeconds &&
		resources.ToolCalls >= 0 && resources.ToolCalls <= task.MaxCumulativeToolCalls &&
		resources.ModelTokens >= 0 && resources.ModelTokens <= task.MaxModelTokens &&
		(resources.ActiveSeconds > 0 || resources.ToolCalls > 0 || resources.ModelTokens > 0)
}

func taskBudgetDecisionResourcesFit(resources app.TaskBudgetDecisionResources, allocation task.Budget) bool {
	return resources.ActiveSeconds >= 0 && resources.ToolCalls >= 0 && resources.ModelTokens >= 0 &&
		resources.ActiveSeconds <= allocation.ActiveSeconds && resources.ToolCalls <= allocation.ToolCalls &&
		resources.ModelTokens <= allocation.ModelTokens
}

func validTaskBudgetDecisionPersistedTrigger(row taskBudgetDecisionTriggerRow) bool {
	if row.sequence < 1 || !taskBudgetDecisionIDPattern.MatchString(row.triggerID) ||
		!taskBudgetDecisionIdempotencyPattern.MatchString(row.idempotencyKey) || len(row.requestDigest) != 32 ||
		row.checkpointThroughSequence < 0 || len(row.checkpointDigest) != 32 || !validTaskBudgetDecisionResources(row.resources) {
		return false
	}
	if row.cause == app.TaskBudgetDecisionCauseNextRequestAdmission {
		if row.admissionDimension != app.TaskBudgetDecisionAdmissionModelTokens &&
			row.admissionDimension != app.TaskBudgetDecisionAdmissionToolCalls &&
			row.admissionDimension != app.TaskBudgetDecisionAdmissionActiveSeconds {
			return false
		}
	} else if row.admissionDimension != "" {
		return false
	}
	return row.binding.TaskRevision >= 0 && row.binding.ContractVersion == app.TaskBudgetDecisionTaskContractVersion &&
		row.binding.PolicyVersion == app.TaskBudgetDecisionPolicyVersion && row.binding.BudgetVersion >= 1 &&
		(row.state == app.TaskBudgetDecisionTriggerPending || row.state == app.TaskBudgetDecisionTriggerConsumed ||
			row.state == app.TaskBudgetDecisionTriggerSuperseded)
}

func nullableTaskBudgetDecisionAdmissionDimension(value app.TaskBudgetDecisionAdmissionDimension) any {
	if value == "" {
		return nil
	}
	return string(value)
}

func validTaskBudgetDecisionModelBindingFence(fence app.ModelTaskFence) bool {
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
	}
	return domain.ValidTaskID(fence.TaskID) && domain.ValidUserID(fence.OwnerID) &&
		domain.ValidUserID(fence.InitiatorID) && fence.AgentSessionID == rootSessionID &&
		taskBudgetDecisionIDPattern.MatchString(rootSessionID) &&
		taskBudgetDecisionIDPattern.MatchString(fence.AgentInstanceID) && fence.AgentGeneration >= 1 &&
		fence.TaskRevision >= 0 && fence.AuthorizationVersion >= 1 && fence.LeaseVersion >= 1 &&
		fence.LeaseOwner != "" && fence.ThroughSequence >= 0 && fence.EngineVersion != "" && fence.ProfileVersion != ""
}

func isTaskBudgetDecisionUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func taskBudgetDecisionIdempotencyConflict() error {
	return domain.NewError(domain.CodeIdempotencyConflict, "Task budget decision identity was reused with different content")
}
