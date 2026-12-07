package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

type taskBudgetRevisionFacts struct {
	ownerID, initiatorID, modelID, status, authKind string
	projectID, scheduleID, scheduleRunID            pgtype.Text
	workChainID, policyVersion                      string
	contractVersion                                 int16
	budgetVersion, currentRevision, desiredRevision int64
	leaseOwner, agentInstanceID, agentSessionID     string
	leaseVersion, authorizationVersion              int64
	agentGeneration                                 int64
	engineVersion, profileVersion                   string
	allocated                                       task.Budget
	usedActive, usedTools, usedTokens               int64
	usageTokensValid                                bool
	usageTokensProjection                           pgtype.Int8
	updatedAt, createdAt                            time.Time
	scopeCreatedAt, recentSince                     time.Time
	activeLimit, toolLimit, tokenLimit              pgtype.Int8
	initial                                         task.Budget
}

type taskBudgetRevisionUsage struct {
	used, reserved, recent task.Budget
}

type taskBudgetRevisionWorkItemBudget struct {
	projectID, workItemID       string
	version, allocated, initial int64
	newAllocation, increase     int64
	hardLimit                   pgtype.Int8
	usedTokens, reservedTokens  int64
	boundAt                     time.Time
}

type taskBudgetRevisionProjectSnapshot struct {
	projectID string
	version   *int64
	currency  *string
	available *int64
}

// ApplyTaskBudgetRevision serializes a root Agent's proposal with model usage,
// project limits, schedule protection, and explicitly linked work-item budgets.
// The supplied policy is a sizing input only; all usage and authorization facts
// are reloaded inside this transaction.
func (s *Store) ApplyTaskBudgetRevision(ctx context.Context, command app.TaskBudgetRevisionCommand,
	policy app.TaskBudgetRevisionPolicy) (app.TaskBudgetRevisionResult, error) {
	if ctx == nil || !validTaskBudgetRevisionStoreCommand(command) || !policy.Enabled ||
		policy.Version != app.TaskBudgetRevisionPolicyVersionV1 || policy.SafetyMarginBasisPoints < 1 ||
		policy.SafetyMarginBasisPoints > 100_000 || policy.MaxSingleIncrease.Validate() != nil {
		return app.TaskBudgetRevisionResult{}, domain.InvalidArgument("task_budget_revision", "Task budget revision identity or policy is invalid")
	}
	if policy.ExplorationBudget != nil && policy.ExplorationBudget.Validate() != nil {
		return app.TaskBudgetRevisionResult{}, domain.InvalidArgument("task_budget_revision", "finite exploration budget is invalid")
	}
	if command.ExpectedBudgetVersion == math.MaxInt64 {
		return app.TaskBudgetRevisionResult{}, domain.NewError(domain.CodeInvalidState, "Task budget version is exhausted")
	}
	digest, err := taskBudgetRevisionRequestDigest(command, policy)
	if err != nil {
		return app.TaskBudgetRevisionResult{}, err
	}
	var result app.TaskBudgetRevisionResult
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		// Model call preparation, settlement, and budget revisions all serialize
		// first on the caller's model-ledger advisory lock.
		if err := lockModelLedgerOwner(ctx, tx, command.Fence.InitiatorID); err != nil {
			return err
		}
		if err := verifyTaskBudgetRevisionUsersInTx(ctx, tx, command.Fence.OwnerID, command.Fence.InitiatorID); err != nil {
			return err
		}
		var preliminaryModelID string
		var preliminaryProjectID pgtype.Text
		var preliminaryScheduleID pgtype.Text
		var preliminary task.Budget
		if err := tx.QueryRow(ctx, `SELECT t.model_id,t.project_id,scope.schedule_id,
t.budget_active_seconds,t.budget_tool_calls,t.budget_model_tokens
FROM tasks t JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.initiator_id=$3`, command.Fence.TaskID, command.Fence.OwnerID,
			command.Fence.InitiatorID).Scan(&preliminaryModelID, &preliminaryProjectID, &preliminaryScheduleID,
			&preliminary.ActiveSeconds, &preliminary.ToolCalls, &preliminary.ModelTokens); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "Task budget scope was not found")
			}
			return fmt.Errorf("read preliminary Task budget revision scope: %w", err)
		}
		personalModel, accountAvailable, err := lockTaskBudgetRevisionAccountInTx(ctx, tx, command.Fence.InitiatorID, preliminaryModelID)
		if err != nil {
			return err
		}

		projectIDs, err := taskBudgetRevisionProjectIDsInTx(ctx, tx, command.Fence.TaskID, preliminaryProjectID)
		if err != nil {
			return err
		}
		for _, projectID := range projectIDs {
			if _, _, err := lockProjectForActorInTx(ctx, tx, command.Fence.InitiatorID, projectID, project.RoleMember, false); err != nil {
				return err
			}
		}

		if preliminaryScheduleID.Valid {
			var lockedID string
			if err := tx.QueryRow(ctx, `SELECT id FROM schedules WHERE id=$1 FOR UPDATE`, preliminaryScheduleID.String).Scan(&lockedID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return domain.NewError(domain.CodeNotFound, "scheduled Task budget scope was not found")
				}
				return fmt.Errorf("lock Task budget schedule: %w", err)
			}
			// The schedule helper locks every Task in this schedule in stable ID
			// order. Calling it before any target Task lock preserves schedule→Task.
			if err := checkScheduleBudgetReservationInTx(ctx, tx, preliminaryScheduleID.String,
				command.Fence.TaskID, preliminary, time.Now().UTC()); err != nil {
				return scheduleBudgetRevisionError(err)
			}
		}
		// Reuse the model-call authorization fence so revision decisions observe
		// the same token, Host, Workspace, execution-gate, lease, and checkpoint
		// checks as an actual Task model call. This remains after schedule locks
		// and before the budget-scope/Task CAS locks.
		modelFence := app.ModelTaskFence{
			TaskID: command.Fence.TaskID, OwnerID: command.Fence.OwnerID, InitiatorID: command.Fence.InitiatorID,
			TaskRevision: command.TaskRevision, LeaseOwner: command.Fence.LeaseOwner,
			LeaseVersion: command.Fence.LeaseVersion, AgentInstanceID: command.Fence.AgentInstanceID,
			AgentGeneration: command.Fence.AgentGeneration, AgentSessionID: command.Fence.AgentSessionID,
			AgentRootSessionID: command.Fence.AgentRootSessionID, AuthorizationVersion: command.Fence.AuthorizationVersion,
			ThroughSequence: command.CheckpointThroughSequence, EngineVersion: command.Fence.EngineVersion,
			ProfileVersion: command.Fence.ProfileVersion,
		}
		if err := checkTaskModelFence(ctx, tx, modelFence, preliminaryModelID, false); err != nil {
			return err
		}

		facts, err := lockTaskBudgetRevisionFactsInTx(ctx, tx, command)
		if err != nil {
			return err
		}
		if preliminaryScheduleID.Valid != facts.scheduleID.Valid || preliminaryScheduleID.Valid &&
			preliminaryScheduleID.String != facts.scheduleID.String {
			return domain.NewError(domain.CodeConflict, "scheduled Task scope changed during budget revision")
		}
		if preliminaryProjectID.Valid != facts.projectID.Valid || preliminaryProjectID.Valid && preliminaryProjectID.String != facts.projectID.String {
			return domain.NewError(domain.CodeConflict, "Task project scope changed during budget revision")
		}
		actualProjectIDs, err := taskBudgetRevisionProjectIDsInTx(ctx, tx, command.Fence.TaskID, facts.projectID)
		if err != nil {
			return err
		}
		if !sameTaskBudgetRevisionProjectIDs(projectIDs, actualProjectIDs) {
			return domain.NewError(domain.CodeConflict, "Task project bindings changed during budget revision")
		}
		if err := validateTaskBudgetRevisionFence(ctx, tx, command, facts); err != nil {
			return err
		}
		if facts.contractVersion != 1 || facts.policyVersion != app.TaskBudgetRevisionPolicyVersionV1 {
			return domain.NewError(domain.CodeInvalidState, "fixed-budget Tasks cannot be automatically renewed")
		}
		if err := validateTaskBudgetRevisionAllocation(facts, command.Fence.TaskID); err != nil {
			return err
		}
		// Idempotent replay is still an execution decision: verify the current
		// Task, root Agent, checkpoint, lease, and auth fence before returning a
		// prior result, while checking replay before the expected-version CAS.
		if replay, found, err := taskBudgetRevisionReplayInTx(ctx, tx, command, digest); err != nil {
			return err
		} else if found {
			result = replay
			return nil
		}
		if err := rejectReusedTaskBudgetRevisionTriggerInTx(ctx, tx, command, digest); err != nil {
			return err
		}
		if facts.budgetVersion != command.ExpectedBudgetVersion {
			return taskBudgetRevisionVersionConflict(command.ExpectedBudgetVersion, facts.budgetVersion)
		}

		usage, err := loadTaskBudgetRevisionUsageInTx(ctx, tx, facts, command.Fence.TaskID)
		if err != nil {
			return err
		}
		limit := taskBudgetRevisionHardLimit(facts)
		sizing, err := app.PlanTaskBudgetRevision(policy, app.TaskBudgetRevisionSizingInput{
			Current: facts.allocated, Used: usage.used, Reserved: usage.reserved, RecentActual: usage.recent,
			NextStepMinimum: command.NextStepMinimum, HardLimit: limit,
		})
		if err != nil {
			return domain.NewError(domain.CodeInvalidState, "Task budget revision could not be calculated from verified usage")
		}
		baseResult := app.TaskBudgetRevisionResult{BudgetVersion: facts.budgetVersion,
			Allocation: facts.allocated, WorkItems: make([]app.TaskBudgetRevisionWorkItemResult, 0)}
		if sizing.NeedsReplan {
			baseResult.NeedsReplan = true
			baseResult.ReasonCode = sizing.ReasonCode
			result = baseResult
			return nil
		}
		if personalModel {
			// Personal/BYOK credentials have no Morde account balance. Task and
			// work-item token allocations still apply and are CAS-updated below.
		} else if accountAvailable == nil {
			return domain.NewError(domain.CodeInvalidState, "platform model account capacity is unavailable")
		} else {
			stepNeed, ok := taskBudgetRevisionStepTokenNeed(policy, usage, command.NextStepMinimum)
			if !ok || stepNeed > *accountAvailable {
				baseResult.NeedsReplan = true
				baseResult.ReasonCode = "account_capacity_insufficient"
				result = baseResult
				return nil
			}
		}

		projectSnapshots, err := loadTaskBudgetRevisionProjectSnapshotsInTx(ctx, tx, projectIDs, personalModel)
		if err != nil {
			return err
		}
		stepNeed, stepNeedValid := taskBudgetRevisionStepTokenNeed(policy, usage, command.NextStepMinimum)
		if !stepNeedValid {
			baseResult.NeedsReplan = true
			baseResult.ReasonCode = "system_limit_insufficient"
			result = baseResult
			return nil
		}
		if !personalModel && stepNeed > 0 {
			for _, snapshot := range projectSnapshots {
				if snapshot.available != nil && *snapshot.available <= 0 {
					baseResult.NeedsReplan = true
					baseResult.ReasonCode = "project_capacity_insufficient"
					result = baseResult
					return nil
				}
			}
		}

		workItems, err := lockTaskBudgetRevisionWorkItemsInTx(ctx, tx, command.Fence.TaskID, facts.initiatorID)
		if err != nil {
			return err
		}
		if err := validateTaskBudgetRevisionWorkItemVersions(command.WorkItemBudgetVersions, workItems); err != nil {
			return err
		}
		for index := range workItems {
			usage, unknown, err := loadWorkItemModelUsageForTaskBudgetRevisionInTx(ctx, tx,
				command.Fence.TaskID, workItems[index].projectID, workItems[index].workItemID,
				facts.recentSince)
			if err != nil {
				return err
			}
			if unknown {
				baseResult.NeedsReplan = true
				baseResult.ReasonCode = "work_item_usage_unknown"
				result = baseResult
				return nil
			}
			workItems[index].usedTokens, workItems[index].reservedTokens = usage.usedTokens, usage.reservedTokens
			workPolicy := policy
			workPolicy.ExplorationBudget = nil
			workMinimumTokens := int64(0)
			if policy.ExplorationBudget != nil {
				workMinimumTokens = policy.ExplorationBudget.ModelTokens
			}
			if command.NextStepMinimum != nil {
				workMinimumTokens = command.NextStepMinimum.ModelTokens
			}
			sized, err := planTaskBudgetRevisionWorkItemTokens(workPolicy, workItems[index].allocated,
				usage.usedTokens, usage.reservedTokens, usage.recentCurrentTask, workMinimumTokens,
				workItems[index].hardLimit)
			if err != nil {
				return domain.NewError(domain.CodeInvalidState, "work-item budget revision could not be calculated from verified usage")
			}
			if sized.needsReplan {
				baseResult.NeedsReplan = true
				baseResult.ReasonCode = "work_item_" + sized.reasonCode
				result = baseResult
				return nil
			}
			workItems[index].newAllocation = sized.newAllocation
			workItems[index].increase = sized.increase
		}

		if sizing.Increase == (task.Budget{}) {
			workItemIncrease := false
			for _, item := range workItems {
				if item.increase > 0 {
					workItemIncrease = true
					break
				}
			}
			if !workItemIncrease {
				baseResult.ReasonCode = "no_increase_needed"
				result = baseResult
				return nil
			}
		}
		if facts.budgetVersion == math.MaxInt64 {
			return domain.NewError(domain.CodeInvalidState, "Task budget version is exhausted")
		}
		afterVersion := facts.budgetVersion + 1
		if facts.scheduleID.Valid && sizing.Increase != (task.Budget{}) {
			if err := checkScheduleBudgetReservationInTx(ctx, tx, facts.scheduleID.String,
				command.Fence.TaskID, sizing.NewAllocation, time.Now().UTC()); err != nil {
				return scheduleBudgetRevisionError(err)
			}
		}

		for _, item := range workItems {
			if item.increase <= 0 {
				continue
			}
			tag, err := tx.Exec(ctx, `UPDATE project_work_item_model_budgets
SET allocated_model_tokens=$4,version=version+1,updated_at=clock_timestamp()
WHERE project_id=$1 AND work_item_id=$2 AND version=$3 AND allocated_model_tokens=$5`,
				item.projectID, item.workItemID, item.version, item.newAllocation, item.allocated)
			if err != nil {
				return fmt.Errorf("increase project work-item model budget: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "project work-item budget changed during Task renewal")
			}
		}
		if sizing.Increase != (task.Budget{}) {
			tag, err := tx.Exec(ctx, `UPDATE tasks SET budget_active_seconds=$3,budget_tool_calls=$4,budget_model_tokens=$5,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND current_revision=$6 AND desired_revision=$6
 AND budget_active_seconds=$7 AND budget_tool_calls=$8 AND budget_model_tokens=$9`, command.Fence.TaskID,
				command.Fence.OwnerID, sizing.NewAllocation.ActiveSeconds, sizing.NewAllocation.ToolCalls,
				sizing.NewAllocation.ModelTokens, command.TaskRevision, facts.allocated.ActiveSeconds,
				facts.allocated.ToolCalls, facts.allocated.ModelTokens)
			if err != nil {
				return fmt.Errorf("update Task budget allocation: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "Task changed during budget renewal")
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE task_budget_scopes SET budget_version=$3
WHERE task_id=$1 AND owner_id=$2 AND budget_version=$4 AND contract_version=1 AND policy_version=$5`,
			command.Fence.TaskID, command.Fence.OwnerID, afterVersion, facts.budgetVersion, policy.Version)
		if err != nil {
			return fmt.Errorf("advance Task budget version: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "Task budget version changed during renewal")
		}
		if err := copyTaskBudgetDecisionReservationToVersionInTx(ctx, tx, command,
			facts.budgetVersion, afterVersion, sizing.NewAllocation); err != nil {
			return err
		}

		evidenceDigest := taskBudgetRevisionEvidenceDigest(command.Evidence)
		nextMinimum := task.Budget{}
		if command.NextStepMinimum != nil {
			nextMinimum = *command.NextStepMinimum
		}
		var accountAvailableArg any
		if accountAvailable != nil {
			accountAvailableArg = *accountAvailable
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_budget_revisions (
task_id,owner_id,work_chain_id,budget_version_before,budget_version_after,task_revision,initiator_id,
lease_owner,lease_version,authorization_version,agent_instance_id,agent_generation,agent_session_id,
checkpoint_through_sequence,checkpoint_digest,trigger_id,idempotency_key,request_digest,policy_version,
decision,reason_code,evidence_digest,next_step_min_active_seconds,next_step_min_tool_calls,next_step_min_model_tokens,
used_active_seconds,used_tool_calls,used_model_tokens,reserved_active_seconds,reserved_tool_calls,reserved_model_tokens,
recent_active_seconds,recent_tool_calls,recent_model_tokens,policy_safety_margin_basis_points,
policy_max_increase_active_seconds,policy_max_increase_tool_calls,policy_max_increase_model_tokens,
policy_exploration_active_seconds,policy_exploration_tool_calls,policy_exploration_model_tokens,
allocated_active_seconds_before,allocated_tool_calls_before,allocated_model_tokens_before,
hard_limit_active_seconds,hard_limit_tool_calls,hard_limit_model_tokens,
increase_active_seconds,increase_tool_calls,increase_model_tokens,
allocated_active_seconds_after,allocated_tool_calls_after,allocated_model_tokens_after,
platform_account_available_tokens)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,
$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,$43,$44,
$45,$46,$47,$48,$49,$50,$51,$52,$53,$54)`, command.Fence.TaskID, command.Fence.OwnerID, facts.workChainID,
			facts.budgetVersion, afterVersion, command.TaskRevision, command.Fence.InitiatorID,
			command.Fence.LeaseOwner, command.Fence.LeaseVersion, command.Fence.AuthorizationVersion,
			command.Fence.AgentInstanceID, command.Fence.AgentGeneration, command.Fence.AgentSessionID,
			command.CheckpointThroughSequence, command.CheckpointDigest, command.TriggerID, command.IdempotencyKey,
			digest, policy.Version, string(command.Decision), string(command.Reason), evidenceDigest,
			nextMinimum.ActiveSeconds, nextMinimum.ToolCalls, nextMinimum.ModelTokens,
			usage.used.ActiveSeconds, usage.used.ToolCalls, usage.used.ModelTokens,
			usage.reserved.ActiveSeconds, usage.reserved.ToolCalls, usage.reserved.ModelTokens,
			usage.recent.ActiveSeconds, usage.recent.ToolCalls, usage.recent.ModelTokens,
			policy.SafetyMarginBasisPoints, policy.MaxSingleIncrease.ActiveSeconds, policy.MaxSingleIncrease.ToolCalls,
			policy.MaxSingleIncrease.ModelTokens, taskBudgetRevisionExploration(policy, 0),
			taskBudgetRevisionExploration(policy, 1), taskBudgetRevisionExploration(policy, 2),
			facts.allocated.ActiveSeconds, facts.allocated.ToolCalls, facts.allocated.ModelTokens,
			nullableInt8(facts.activeLimit), nullableInt8(facts.toolLimit), nullableInt8(facts.tokenLimit),
			sizing.Increase.ActiveSeconds, sizing.Increase.ToolCalls, sizing.Increase.ModelTokens,
			sizing.NewAllocation.ActiveSeconds, sizing.NewAllocation.ToolCalls, sizing.NewAllocation.ModelTokens,
			accountAvailableArg)
		if err != nil {
			if isTaskBudgetRevisionUniqueViolation(err) {
				return domain.NewError(domain.CodeIdempotencyConflict, "Task budget decision was already applied")
			}
			return fmt.Errorf("record Task budget revision: %w", err)
		}
		for _, reference := range command.Evidence {
			if err := verifyTaskBudgetRevisionEvidenceInTx(ctx, tx, command, reference); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO task_budget_revision_evidence
(task_id,budget_version_after,reference_kind,reference_id,reference_sha256)
VALUES ($1,$2,$3,$4,$5)`, command.Fence.TaskID, afterVersion, string(reference.Kind), reference.ID, reference.SHA256); err != nil {
				return fmt.Errorf("record Task budget evidence reference: %w", err)
			}
		}
		for _, item := range workItems {
			if item.increase <= 0 {
				continue
			}
			_, err := tx.Exec(ctx, `INSERT INTO task_budget_revision_work_items (
task_id,budget_version_after,project_id,work_item_id,work_item_budget_version_before,
work_item_budget_version_after,work_item_used_tokens,work_item_reserved_tokens,
allocated_model_tokens_before,increase_model_tokens,allocated_model_tokens_after,hard_limit_model_tokens)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, command.Fence.TaskID, afterVersion,
				item.projectID, item.workItemID, item.version, item.version+1, item.usedTokens, item.reservedTokens,
				item.allocated, item.increase, item.newAllocation, nullableInt8(item.hardLimit))
			if err != nil {
				return fmt.Errorf("record Task work-item budget revision: %w", err)
			}
		}
		for _, snapshot := range projectSnapshots {
			if _, err := tx.Exec(ctx, `INSERT INTO task_budget_revision_projects
(task_id,budget_version_after,project_id,project_budget_version,currency,available_micros)
VALUES ($1,$2,$3,$4,$5,$6)`, command.Fence.TaskID, afterVersion, snapshot.projectID,
				snapshot.version, snapshot.currency, snapshot.available); err != nil {
				return fmt.Errorf("record Task revision project budget snapshot: %w", err)
			}
		}
		result = app.TaskBudgetRevisionResult{Applied: true, BudgetVersion: afterVersion,
			Allocation: sizing.NewAllocation, Increase: sizing.Increase,
			WorkItems: make([]app.TaskBudgetRevisionWorkItemResult, 0, len(workItems))}
		for _, item := range workItems {
			if item.increase <= 0 {
				continue
			}
			result.WorkItems = append(result.WorkItems, app.TaskBudgetRevisionWorkItemResult{
				ProjectID: item.projectID, WorkItemID: item.workItemID, BudgetVersionBefore: item.version,
				BudgetVersionAfter: item.version + 1, AllocatedTokensBefore: item.allocated,
				IncreaseTokens: item.increase, AllocatedTokensAfter: item.newAllocation,
			})
		}
		return nil
	})
	if err != nil {
		return app.TaskBudgetRevisionResult{}, err
	}
	return result, nil
}

func validTaskBudgetRevisionStoreCommand(value app.TaskBudgetRevisionCommand) bool {
	return domain.ValidTaskID(value.Fence.TaskID) && domain.ValidUserID(value.Fence.OwnerID) &&
		domain.ValidUserID(value.Fence.InitiatorID) && value.Fence.AgentSessionID == value.Fence.AgentRootSessionID &&
		value.Fence.AgentInstanceID != "" && value.Fence.AgentGeneration >= 1 && value.Fence.AuthorizationVersion >= 1 &&
		value.Fence.LeaseOwner != "" && value.Fence.LeaseVersion >= 1 && value.Fence.EngineVersion != "" && value.Fence.ProfileVersion != "" &&
		value.TaskRevision >= 0 && value.ExpectedBudgetVersion >= 1 && value.CheckpointThroughSequence >= 0 &&
		len(value.CheckpointDigest) == sha256.Size && value.TriggerID != "" && value.IdempotencyKey != "" &&
		len(value.Evidence) > 0 && len(value.Evidence) <= 32
}

func copyTaskBudgetDecisionReservationToVersionInTx(ctx context.Context, tx pgx.Tx,
	command app.TaskBudgetRevisionCommand, beforeVersion, afterVersion int64, newAllocation task.Budget) error {
	if ctx == nil || tx == nil || beforeVersion < 1 || afterVersion != beforeVersion+1 ||
		command.TaskRevision < 0 || command.Fence.AgentSessionID != command.Fence.AgentRootSessionID {
		return domain.NewError(domain.CodeInvalidState, "Task decision reserve version transition is invalid")
	}
	var storedRevision int64
	var contractVersion int16
	var policyVersion string
	var resources app.TaskBudgetDecisionResources
	err := tx.QueryRow(ctx, `SELECT task_revision,contract_version,policy_version,
reserved_active_seconds,reserved_tool_calls,reserved_model_tokens
FROM task_budget_decision_reservations WHERE task_id=$1 AND owner_id=$2 AND budget_version=$3 FOR UPDATE`,
		command.Fence.TaskID, command.Fence.OwnerID, beforeVersion).Scan(&storedRevision, &contractVersion,
		&policyVersion, &resources.ActiveSeconds, &resources.ToolCalls, &resources.ModelTokens)
	if errors.Is(err, pgx.ErrNoRows) {
		// Legacy/internal v1 scopes without a calibrated reservation remain
		// usable for isolated AR05 validation. AR13 gates production admission.
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Task decision reserve before budget revision: %w", err)
	}
	if storedRevision != command.TaskRevision || contractVersion != app.TaskBudgetDecisionTaskContractVersion ||
		policyVersion != app.TaskBudgetDecisionPolicyVersion || !validTaskBudgetDecisionResources(resources) ||
		!taskBudgetDecisionResourcesFit(resources, newAllocation) {
		return domain.NewError(domain.CodeConflict, "Task decision reserve is stale or invalid during budget revision")
	}
	key := fmt.Sprintf("budget-reserve-v1-%d", afterVersion)
	digestRequest := struct {
		Fence                 app.AgentCheckpointFence
		TaskRevision          int64
		ExpectedBudgetVersion int64
		Resources             app.TaskBudgetDecisionResources
		IdempotencyKey        string
	}{command.Fence, command.TaskRevision, afterVersion, resources, key}
	encoded, err := json.Marshal(digestRequest)
	if err != nil {
		return fmt.Errorf("encode Task decision reserve version: %w", err)
	}
	digest := sha256.Sum256(encoded)
	_, err = tx.Exec(ctx, `INSERT INTO task_budget_decision_reservations
(task_id,owner_id,work_chain_id,task_revision,contract_version,policy_version,budget_version,
 reserved_active_seconds,reserved_tool_calls,reserved_model_tokens,idempotency_key,request_digest)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, command.Fence.TaskID, command.Fence.OwnerID,
		"task:"+command.Fence.TaskID, command.TaskRevision, contractVersion, policyVersion, afterVersion,
		resources.ActiveSeconds, resources.ToolCalls, resources.ModelTokens, key, digest[:])
	if err != nil {
		return fmt.Errorf("carry Task decision reserve to renewed budget version: %w", err)
	}
	return nil
}

func taskBudgetRevisionRequestDigest(command app.TaskBudgetRevisionCommand, policy app.TaskBudgetRevisionPolicy) ([]byte, error) {
	encoded, err := json.Marshal(struct {
		Command app.TaskBudgetRevisionCommand
		Policy  app.TaskBudgetRevisionPolicy
	}{command, policy})
	if err != nil {
		return nil, fmt.Errorf("encode Task budget revision proposal: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return digest[:], nil
}

func taskBudgetRevisionEvidenceDigest(references []app.TaskBudgetEvidenceReference) []byte {
	encoded, _ := json.Marshal(references)
	digest := sha256.Sum256(encoded)
	return digest[:]
}

func taskBudgetRevisionReplayInTx(ctx context.Context, tx pgx.Tx, command app.TaskBudgetRevisionCommand,
	digest []byte) (app.TaskBudgetRevisionResult, bool, error) {
	var ownerID, initiatorID string
	var requestDigest []byte
	var result app.TaskBudgetRevisionResult
	var activeIncrease, toolsIncrease, tokensIncrease int64
	var activeAfter, toolsAfter, tokensAfter int64
	err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id,request_digest,budget_version_after,
increase_active_seconds,increase_tool_calls,increase_model_tokens,
allocated_active_seconds_after,allocated_tool_calls_after,allocated_model_tokens_after
FROM task_budget_revisions WHERE task_id=$1 AND idempotency_key=$2`, command.Fence.TaskID, command.IdempotencyKey).
		Scan(&ownerID, &initiatorID, &requestDigest, &result.BudgetVersion, &activeIncrease, &toolsIncrease,
			&tokensIncrease, &activeAfter, &toolsAfter, &tokensAfter)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskBudgetRevisionResult{}, false, nil
	}
	if err != nil {
		return app.TaskBudgetRevisionResult{}, false, fmt.Errorf("read Task budget revision replay: %w", err)
	}
	if ownerID != command.Fence.OwnerID || initiatorID != command.Fence.InitiatorID || !bytes.Equal(requestDigest, digest) {
		return app.TaskBudgetRevisionResult{}, false, domain.NewError(domain.CodeIdempotencyConflict, "Task budget revision key was used for a different proposal")
	}
	result.Applied = true
	result.Allocation = task.Budget{ActiveSeconds: activeAfter, ToolCalls: toolsAfter, ModelTokens: tokensAfter}
	result.Increase = task.Budget{ActiveSeconds: activeIncrease, ToolCalls: toolsIncrease, ModelTokens: tokensIncrease}
	result.WorkItems = make([]app.TaskBudgetRevisionWorkItemResult, 0)
	rows, err := tx.Query(ctx, `SELECT project_id,work_item_id,work_item_budget_version_before,
work_item_budget_version_after,allocated_model_tokens_before,increase_model_tokens,allocated_model_tokens_after
FROM task_budget_revision_work_items WHERE task_id=$1 AND budget_version_after=$2
ORDER BY project_id,work_item_id`, command.Fence.TaskID, result.BudgetVersion)
	if err != nil {
		return app.TaskBudgetRevisionResult{}, false, fmt.Errorf("read Task work-item budget revision replay: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item app.TaskBudgetRevisionWorkItemResult
		if err := rows.Scan(&item.ProjectID, &item.WorkItemID, &item.BudgetVersionBefore,
			&item.BudgetVersionAfter, &item.AllocatedTokensBefore, &item.IncreaseTokens, &item.AllocatedTokensAfter); err != nil {
			return app.TaskBudgetRevisionResult{}, false, fmt.Errorf("scan Task work-item revision replay: %w", err)
		}
		result.WorkItems = append(result.WorkItems, item)
	}
	if err := rows.Err(); err != nil {
		return app.TaskBudgetRevisionResult{}, false, fmt.Errorf("iterate Task work-item revision replay: %w", err)
	}
	return result, true, nil
}

func rejectReusedTaskBudgetRevisionTriggerInTx(ctx context.Context, tx pgx.Tx, command app.TaskBudgetRevisionCommand,
	digest []byte) error {
	var idempotencyKey string
	var requestDigest []byte
	err := tx.QueryRow(ctx, `SELECT idempotency_key,request_digest FROM task_budget_revisions
WHERE task_id=$1 AND trigger_id=$2`, command.Fence.TaskID, command.TriggerID).Scan(&idempotencyKey, &requestDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check Task budget revision trigger replay: %w", err)
	}
	if idempotencyKey != command.IdempotencyKey || !bytes.Equal(requestDigest, digest) {
		return domain.NewError(domain.CodeIdempotencyConflict, "Task budget decision trigger was already consumed")
	}
	return nil
}

func lockTaskBudgetRevisionAccountInTx(ctx context.Context, tx pgx.Tx, ownerID, modelID string) (bool, *int64, error) {
	var connectionOwner pgtype.Text
	if err := tx.QueryRow(ctx, `SELECT owner_id FROM model_connections WHERE id=$1 FOR SHARE`, modelID).Scan(&connectionOwner); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil, domain.NewError(domain.CodeNotFound, "Task model connection was not found")
		}
		return false, nil, fmt.Errorf("lock Task model connection: %w", err)
	}
	personal := connectionOwner.Valid
	if personal && connectionOwner.String != ownerID {
		return false, nil, domain.NewError(domain.CodeNotFound, "Task model connection was not found")
	}
	if personal {
		return true, nil, nil
	}
	limit, _, err := lockPlatformModelBudget(ctx, tx, ownerID)
	if err != nil {
		return false, nil, err
	}
	var unknown bool
	var availableText string
	err = tx.QueryRow(ctx, `SELECT COALESCE(bool_or(state='unknown'),false),
GREATEST(0::numeric,$2::numeric-COALESCE(SUM(CASE
 WHEN state='settled' THEN input_tokens::numeric+output_tokens::numeric
 WHEN state IN ('prepared','dispatched') THEN reserved_tokens::numeric ELSE 0::numeric END),0))::text
FROM model_call_ledger WHERE owner_id=$1 AND NOT personal_model`, ownerID, limit).Scan(&unknown, &availableText)
	if err != nil {
		return false, nil, fmt.Errorf("read platform model account usage for Task budget renewal: %w", err)
	}
	if unknown {
		return false, nil, domain.NewError(domain.CodeInvalidState, "platform model account usage is unknown and requires reconciliation")
	}
	available, err := parseNonNegativeBudgetInt64(availableText)
	if err != nil {
		return false, nil, err
	}
	return false, &available, nil
}

func taskBudgetRevisionProjectIDsInTx(ctx context.Context, tx pgx.Tx, taskID string, taskProject pgtype.Text) ([]string, error) {
	var taskProjectArg any
	if taskProject.Valid {
		taskProjectArg = taskProject.String
	}
	rows, err := tx.Query(ctx, `SELECT project_id FROM task_budget_work_item_bindings WHERE task_id=$1
UNION SELECT $2::text WHERE $2::text IS NOT NULL ORDER BY 1`, taskID, taskProjectArg)
	if err != nil {
		return nil, fmt.Errorf("list Task budget revision project scopes: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan Task budget revision project scope: %w", err)
		}
		if !project.ValidID(id) {
			return nil, domain.NewError(domain.CodeInvalidState, "Task project scope is invalid")
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Task budget revision project scopes: %w", err)
	}
	return ids, nil
}

func verifyTaskBudgetRevisionUsersInTx(ctx context.Context, tx pgx.Tx, ownerID, initiatorID string) error {
	userIDs := []string{ownerID}
	if initiatorID != ownerID {
		userIDs = append(userIDs, initiatorID)
	}
	rows, err := tx.Query(ctx, `SELECT id,status FROM users WHERE id=ANY($1::text[]) ORDER BY id FOR SHARE`, userIDs)
	if err != nil {
		return fmt.Errorf("lock Task budget revision users: %w", err)
	}
	defer rows.Close()
	found := 0
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return fmt.Errorf("scan Task budget revision user: %w", err)
		}
		found++
		if status != "approved" {
			return domain.NewError(domain.CodeUnauthenticated, "Task budget revision user is unavailable")
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate Task budget revision users: %w", err)
	}
	if found != len(userIDs) {
		return domain.NewError(domain.CodeUnauthenticated, "Task budget revision user is unavailable")
	}
	return nil
}

func sameTaskBudgetRevisionProjectIDs(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func taskBudgetRevisionStepTokenNeed(policy app.TaskBudgetRevisionPolicy, usage taskBudgetRevisionUsage,
	nextStep *task.Budget) (int64, bool) {
	stepTokens := int64(0)
	if nextStep != nil {
		stepTokens = nextStep.ModelTokens
	} else if policy.ExplorationBudget != nil {
		stepTokens = policy.ExplorationBudget.ModelTokens
	}
	if usage.recent.ModelTokens > stepTokens {
		stepTokens = usage.recent.ModelTokens
	}
	margin, ok := taskBudgetRevisionMargin(stepTokens, policy.SafetyMarginBasisPoints)
	if !ok {
		return 0, false
	}
	return taskBudgetRevisionAddAmounts(stepTokens, margin)
}

type taskBudgetRevisionWorkItemSizing struct {
	newAllocation int64
	increase      int64
	needsReplan   bool
	reasonCode    string
}

// planTaskBudgetRevisionWorkItemTokens uses int64 bounds because a shared
// work-item budget can cover many Tasks and is stored as bigint. Task.Budget
// deliberately has lower per-Task ceilings, so feeding an aggregate through
// app.PlanTaskBudgetRevision would reject valid shared budgets.
func planTaskBudgetRevisionWorkItemTokens(policy app.TaskBudgetRevisionPolicy, current, used, reserved, recent, minimum int64,
	hardLimit pgtype.Int8) (taskBudgetRevisionWorkItemSizing, error) {
	if current < 1 || used < 0 || reserved < 0 || recent < 0 || minimum < 0 ||
		policy.SafetyMarginBasisPoints < 1 || policy.SafetyMarginBasisPoints > 100_000 || policy.MaxSingleIncrease.ModelTokens < 1 {
		return taskBudgetRevisionWorkItemSizing{}, fmt.Errorf("invalid work-item token sizing inputs")
	}
	if hardLimit.Valid && (hardLimit.Int64 < 1 || hardLimit.Int64 < current) {
		return taskBudgetRevisionWorkItemSizing{}, fmt.Errorf("work-item hard limit is below its current allocation")
	}
	stepTokens := minimum
	if recent > stepTokens {
		stepTokens = recent
	}
	margin, ok := taskBudgetRevisionMargin(stepTokens, policy.SafetyMarginBasisPoints)
	if !ok {
		return taskBudgetRevisionWorkItemSizing{needsReplan: true,
			reasonCode: app.TaskBudgetRevisionReasonSystemLimitInsufficient}, nil
	}
	required, ok := taskBudgetRevisionAddAmounts(used, reserved, stepTokens, margin)
	if !ok {
		return taskBudgetRevisionWorkItemSizing{needsReplan: true,
			reasonCode: app.TaskBudgetRevisionReasonSystemLimitInsufficient}, nil
	}
	newAllocation := current
	if required > newAllocation {
		newAllocation = required
	}
	if hardLimit.Valid && newAllocation > hardLimit.Int64 {
		return taskBudgetRevisionWorkItemSizing{newAllocation: current, needsReplan: true,
			reasonCode: app.TaskBudgetRevisionReasonHardLimitInsufficient}, nil
	}
	increase := newAllocation - current
	if increase > policy.MaxSingleIncrease.ModelTokens {
		return taskBudgetRevisionWorkItemSizing{newAllocation: current, needsReplan: true,
			reasonCode: app.TaskBudgetRevisionReasonSingleIncreaseInsufficient}, nil
	}
	return taskBudgetRevisionWorkItemSizing{newAllocation: newAllocation, increase: increase}, nil
}

func taskBudgetRevisionMargin(amount, basisPoints int64) (int64, bool) {
	if amount < 0 || basisPoints < 0 {
		return 0, false
	}
	if amount == 0 || basisPoints == 0 {
		return 0, true
	}
	hi, lo := bits.Mul64(uint64(amount), uint64(basisPoints))
	if hi >= 10_000 {
		return 0, false
	}
	quotient, remainder := bits.Div64(hi, lo, 10_000)
	if remainder != 0 {
		quotient++
	}
	if quotient > math.MaxInt64 {
		return 0, false
	}
	return int64(quotient), true
}

func taskBudgetRevisionAddAmounts(values ...int64) (int64, bool) {
	total := int64(0)
	for _, value := range values {
		if value < 0 || total > math.MaxInt64-value {
			return 0, false
		}
		total += value
	}
	return total, true
}

func lockTaskBudgetRevisionFactsInTx(ctx context.Context, tx pgx.Tx,
	command app.TaskBudgetRevisionCommand) (taskBudgetRevisionFacts, error) {
	var f taskBudgetRevisionFacts
	var activeLimit, toolLimit, tokenLimit pgtype.Int8
	err := tx.QueryRow(ctx, `SELECT t.owner_id,t.initiator_id,t.model_id,t.status,t.auth_kind,t.project_id,
t.current_revision,t.desired_revision,t.lease_owner,t.lease_version,t.auth_version,t.agent_instance_id,
t.agent_generation,t.agent_session_id,t.agent_engine_version,t.agent_profile_version,
t.budget_active_seconds,t.budget_tool_calls,t.budget_model_tokens,t.usage_active_seconds,t.usage_tool_calls,
t.usage_model_tokens,t.updated_at,t.created_at,scope.work_chain_id,scope.contract_version,scope.policy_version,
scope.budget_version,scope.schedule_id,scope.schedule_run_id,scope.schedule_version,
scope.hard_limit_active_seconds,scope.hard_limit_tool_calls,scope.hard_limit_model_tokens,
scope.initial_budget_active_seconds,scope.initial_budget_tool_calls,scope.initial_budget_model_tokens,
scope.created_at,COALESCE((SELECT max(revision.created_at) FROM task_budget_revisions revision WHERE revision.task_id=t.id),scope.created_at)
FROM tasks t JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.initiator_id=$3 FOR UPDATE OF t,scope`,
		command.Fence.TaskID, command.Fence.OwnerID, command.Fence.InitiatorID).Scan(
		&f.ownerID, &f.initiatorID, &f.modelID, &f.status, &f.authKind, &f.projectID,
		&f.currentRevision, &f.desiredRevision, &f.leaseOwner, &f.leaseVersion, &f.authorizationVersion,
		&f.agentInstanceID, &f.agentGeneration, &f.agentSessionID, &f.engineVersion, &f.profileVersion,
		&f.allocated.ActiveSeconds, &f.allocated.ToolCalls, &f.allocated.ModelTokens, &f.usedActive, &f.usedTools,
		&f.usageTokensProjection, &f.updatedAt, &f.createdAt, &f.workChainID, &f.contractVersion,
		&f.policyVersion, &f.budgetVersion, &f.scheduleID, &f.scheduleRunID, new(pgtype.Int8),
		&activeLimit, &toolLimit, &tokenLimit, &f.initial.ActiveSeconds, &f.initial.ToolCalls,
		&f.initial.ModelTokens, &f.scopeCreatedAt, &f.recentSince)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return taskBudgetRevisionFacts{}, domain.NewError(domain.CodeNotFound, "Task budget scope was not found")
		}
		return taskBudgetRevisionFacts{}, fmt.Errorf("lock Task budget revision facts: %w", err)
	}
	f.usageTokensValid = f.usageTokensProjection.Valid
	if f.usageTokensProjection.Valid {
		f.usedTokens = f.usageTokensProjection.Int64
	}
	f.activeLimit, f.toolLimit, f.tokenLimit = activeLimit, toolLimit, tokenLimit
	return f, nil
}

func validateTaskBudgetRevisionFence(ctx context.Context, tx pgx.Tx, command app.TaskBudgetRevisionCommand,
	f taskBudgetRevisionFacts) error {
	if f.ownerID != command.Fence.OwnerID || f.initiatorID != command.Fence.InitiatorID ||
		f.status != string(task.StatusRunning) || f.currentRevision != command.TaskRevision || f.desiredRevision != f.currentRevision ||
		f.leaseOwner != command.Fence.LeaseOwner || f.leaseVersion != command.Fence.LeaseVersion ||
		f.authorizationVersion != command.Fence.AuthorizationVersion || f.agentInstanceID != command.Fence.AgentInstanceID ||
		f.agentGeneration != command.Fence.AgentGeneration || f.agentSessionID != command.Fence.AgentSessionID ||
		f.engineVersion != command.Fence.EngineVersion || f.profileVersion != command.Fence.ProfileVersion {
		return domain.NewError(domain.CodeConflict, "Task or Agent authorization fence changed before budget renewal")
	}
	var found bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_instances ai JOIN tasks t ON t.id=ai.task_id AND t.owner_id=ai.owner_id
WHERE ai.task_id=$1 AND ai.owner_id=$2 AND ai.agent_instance_id=$3 AND ai.agent_generation=$4
 AND ai.agent_session_id=$5 AND ai.engine_version=$6 AND ai.profile_version=$7
 AND ai.lease_owner=$8 AND ai.lease_version=$9 AND ai.auth_version=$10 AND ai.state='active'
 AND ai.lease_expires_at>clock_timestamp() AND t.lease_expires_at>clock_timestamp()
 AND (t.auth_kind='schedule_task' OR t.auth_expires_at>clock_timestamp())
 AND EXISTS (SELECT 1 FROM task_agent_sessions root WHERE root.task_id=t.id AND root.owner_id=t.owner_id
  AND root.session_id=$5 AND root.parent_session_id IS NULL AND root.task_revision=$11
  AND root.checkpoint_through_seq=$12 AND root.checkpoint_digest=$13)
 AND EXISTS (SELECT 1 FROM task_agent_checkpoints checkpoint WHERE checkpoint.task_id=t.id
  AND checkpoint.owner_id=t.owner_id AND checkpoint.agent_instance_id=$3 AND checkpoint.agent_generation=$4
  AND checkpoint.agent_session_id=$5 AND checkpoint.agent_root_session_id=$5
  AND checkpoint.through_seq=$12 AND checkpoint.digest=$13 AND checkpoint.engine_version=$6
  AND checkpoint.profile_version=$7 AND checkpoint.auth_version=$10 AND checkpoint.lease_version=$9)
 AND t.checkpoint_through_seq=$12 AND t.checkpoint_digest=$13
)`, command.Fence.TaskID, command.Fence.OwnerID, command.Fence.AgentInstanceID,
		command.Fence.AgentGeneration, command.Fence.AgentSessionID, command.Fence.EngineVersion,
		command.Fence.ProfileVersion, command.Fence.LeaseOwner, command.Fence.LeaseVersion,
		command.Fence.AuthorizationVersion, command.TaskRevision, command.CheckpointThroughSequence,
		command.CheckpointDigest).Scan(&found)
	if err != nil {
		return fmt.Errorf("verify root Agent Task budget checkpoint: %w", err)
	}
	if !found {
		return domain.NewError(domain.CodeConflict, "current root Agent checkpoint is unavailable or stale")
	}
	return nil
}

func validateTaskBudgetRevisionAllocation(f taskBudgetRevisionFacts, taskID string) error {
	if f.budgetVersion < 1 || f.workChainID != "task:"+taskID || f.allocated.Validate() != nil || f.initial.Validate() != nil {
		return domain.NewError(domain.CodeInvalidState, "stored Task budget allocation is invalid")
	}
	return nil
}

func loadTaskBudgetRevisionUsageInTx(ctx context.Context, tx pgx.Tx, f taskBudgetRevisionFacts,
	taskID string) (taskBudgetRevisionUsage, error) {
	var result taskBudgetRevisionUsage
	if !f.usageTokensValid || f.usedTokens < 0 || f.usedActive < 0 || f.usedTools < 0 {
		return result, domain.NewError(domain.CodeInvalidState, "Task usage projection is unknown and requires reconciliation")
	}
	var modelUnknown, toolUnknown bool
	var settledTokensText, reservedTokensText, recentTokensText string
	err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(state='unknown'),false),
COALESCE(SUM(input_tokens::numeric+output_tokens::numeric) FILTER (WHERE state='settled'),0)::text,
COALESCE(SUM(reserved_tokens::numeric) FILTER (WHERE state IN ('prepared','dispatched')),0)::text,
COALESCE(SUM(input_tokens::numeric+output_tokens::numeric) FILTER (WHERE state='settled' AND settled_at >= $3),0)::text
FROM model_call_ledger WHERE task_id=$1 AND owner_id=$2 AND source IN ('task','review','terminal_delivery')`,
		taskID, f.initiatorID, f.recentSince).Scan(&modelUnknown, &settledTokensText, &reservedTokensText, &recentTokensText)
	if err != nil {
		return result, fmt.Errorf("aggregate Task model calls for budget revision: %w", err)
	}
	if modelUnknown {
		return result, domain.NewError(domain.CodeInvalidState, "Task model usage is unknown and requires reconciliation")
	}
	settledTokens, err := parseNonNegativeBudgetInt64(settledTokensText)
	if err != nil {
		return result, err
	}
	reservedTokens, err := parseNonNegativeBudgetInt64(reservedTokensText)
	if err != nil {
		return result, err
	}
	recentTokens, err := parseNonNegativeBudgetInt64(recentTokensText)
	if err != nil {
		return result, err
	}
	result.used.ModelTokens = maxInt64(f.usedTokens, settledTokens)
	result.reserved.ModelTokens = reservedTokens
	result.recent.ModelTokens = maxInt64(recentTokens, taskProjectionDelta(f.usedTokens, settledTokens, f.updatedAt, f.recentSince))

	var settledTools int64
	err = tx.QueryRow(ctx, `SELECT COALESCE(bool_or(state='unknown'),false),
count(*) FILTER (WHERE state='settled')::bigint,
count(*) FILTER (WHERE state IN ('reserved','dispatched'))::bigint,
count(*) FILTER (WHERE state='settled' AND settled_at >= $3)::bigint
FROM task_agent_tool_call_usage WHERE task_id=$1 AND owner_id=$2`, taskID, f.ownerID, f.recentSince).
		Scan(&toolUnknown, &settledTools, &result.reserved.ToolCalls, &result.recent.ToolCalls)
	if err != nil {
		return result, fmt.Errorf("aggregate Task tool calls for budget revision: %w", err)
	}
	if toolUnknown {
		return result, domain.NewError(domain.CodeInvalidState, "Task tool-call outcome is unknown and requires reconciliation")
	}
	result.used.ToolCalls = maxInt64(f.usedTools, settledTools)
	result.recent.ToolCalls = maxInt64(result.recent.ToolCalls,
		taskProjectionDelta(f.usedTools, settledTools, f.updatedAt, f.recentSince))

	var totalActiveText, recentActiveText string
	err = tx.QueryRow(ctx, `SELECT
COALESCE(CEIL(SUM(GREATEST(0,EXTRACT(EPOCH FROM (LEAST(COALESCE(ended_at,clock_timestamp()),clock_timestamp())-started_at))))),0)::text,
COALESCE(CEIL(SUM(GREATEST(0,EXTRACT(EPOCH FROM (LEAST(COALESCE(ended_at,clock_timestamp()),clock_timestamp())-GREATEST(started_at,$2)))))
 FILTER (WHERE started_at < clock_timestamp() AND COALESCE(ended_at,clock_timestamp()) > $2)),0)::text
FROM task_active_time_intervals WHERE task_id=$1`, taskID, f.recentSince).Scan(&totalActiveText, &recentActiveText)
	if err != nil {
		return result, fmt.Errorf("aggregate Task active-time intervals for budget revision: %w", err)
	}
	totalActive, err := parseNonNegativeBudgetInt64(totalActiveText)
	if err != nil {
		return result, err
	}
	recentActive, err := parseNonNegativeBudgetInt64(recentActiveText)
	if err != nil {
		return result, err
	}
	result.used.ActiveSeconds = maxInt64(f.usedActive, totalActive)
	result.recent.ActiveSeconds = maxInt64(recentActive,
		taskProjectionDelta(f.usedActive, totalActive, f.updatedAt, f.recentSince))
	return result, nil
}

func taskProjectionDelta(projection, ledger int64, updatedAt, since time.Time) int64 {
	if !updatedAt.After(since) || projection <= ledger {
		return 0
	}
	return projection - ledger
}

func taskBudgetRevisionHardLimit(f taskBudgetRevisionFacts) *app.TaskBudgetHardLimit {
	limit := &app.TaskBudgetHardLimit{}
	if f.activeLimit.Valid {
		limit.ActiveSeconds = &f.activeLimit.Int64
	}
	if f.toolLimit.Valid {
		limit.ToolCalls = &f.toolLimit.Int64
	}
	if f.tokenLimit.Valid {
		limit.ModelTokens = &f.tokenLimit.Int64
	}
	return limit
}

func lockTaskBudgetRevisionWorkItemsInTx(ctx context.Context, tx pgx.Tx, taskID, initiatorID string) ([]taskBudgetRevisionWorkItemBudget, error) {
	rows, err := tx.Query(ctx, `SELECT binding.project_id,binding.work_item_id,budget.version,
budget.initial_model_tokens,budget.allocated_model_tokens,budget.hard_limit_model_tokens,binding.bound_at
FROM task_budget_work_item_bindings binding
JOIN tasks bound_task ON bound_task.id=binding.task_id AND bound_task.owner_id=binding.owner_id
JOIN project_work_item_model_budgets budget ON budget.project_id=binding.project_id AND budget.work_item_id=binding.work_item_id
WHERE binding.task_id=$1 AND bound_task.initiator_id=$2
ORDER BY binding.project_id,binding.work_item_id FOR UPDATE OF budget`, taskID, initiatorID)
	if err != nil {
		return nil, fmt.Errorf("lock Task linked work-item model budgets: %w", err)
	}
	defer rows.Close()
	items := make([]taskBudgetRevisionWorkItemBudget, 0)
	for rows.Next() {
		var item taskBudgetRevisionWorkItemBudget
		if err := rows.Scan(&item.projectID, &item.workItemID, &item.version, &item.initial,
			&item.allocated, &item.hardLimit, &item.boundAt); err != nil {
			return nil, fmt.Errorf("scan Task linked work-item model budget: %w", err)
		}
		if item.version < 1 || item.initial < 1 || item.allocated < item.initial || !item.boundAt.IsZero() && item.hardLimit.Valid && item.hardLimit.Int64 < item.allocated {
			return nil, domain.NewError(domain.CodeInvalidState, "stored work-item model budget is invalid")
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Task linked work-item model budgets: %w", err)
	}
	return items, nil
}

func validateTaskBudgetRevisionWorkItemVersions(expected []app.TaskBudgetRevisionWorkItemVersion,
	actual []taskBudgetRevisionWorkItemBudget) error {
	if len(expected) != len(actual) {
		return domain.NewError(domain.CodeConflict, "linked work-item budget versions are incomplete or stale")
	}
	for index, item := range actual {
		if expected[index].ProjectID != item.projectID || expected[index].WorkItemID != item.workItemID || expected[index].ExpectedVersion != item.version {
			return domain.NewError(domain.CodeConflict, "linked work-item budget version changed")
		}
	}
	return nil
}

type workItemRevisionUsage struct {
	usedTokens, reservedTokens, recentCurrentTask int64
}

func loadWorkItemModelUsageForTaskBudgetRevisionInTx(ctx context.Context, tx pgx.Tx, currentTaskID,
	projectID, workItemID string, recentSince time.Time) (workItemRevisionUsage, bool, error) {
	var result workItemRevisionUsage
	var unknown bool
	var usedText, reservedText, recentText string
	err := tx.QueryRow(ctx, `WITH per_task AS (
 SELECT bound_task.id,bound_task.usage_model_tokens,binding.baseline_model_tokens,bound_task.updated_at,
        COALESCE(model.settled,0)::numeric AS settled,
        COALESCE(model.reserved,0)::numeric AS reserved,
        COALESCE(model.recent,0)::numeric AS recent,
        COALESCE(model.unknown,false) OR binding.baseline_model_tokens IS NULL OR bound_task.usage_model_tokens IS NULL AS unknown
 FROM task_budget_work_item_bindings binding
 JOIN tasks bound_task ON bound_task.id=binding.task_id AND bound_task.owner_id=binding.owner_id
 JOIN task_budget_scopes scope ON scope.task_id=bound_task.id AND scope.owner_id=bound_task.owner_id
 LEFT JOIN LATERAL (
   SELECT COALESCE(SUM(input_tokens::numeric+output_tokens::numeric) FILTER (WHERE state='settled'),0) AS settled,
          COALESCE(SUM(reserved_tokens::numeric) FILTER (WHERE state IN ('prepared','dispatched')),0) AS reserved,
          COALESCE(SUM(input_tokens::numeric+output_tokens::numeric) FILTER (WHERE state='settled' AND settled_at >= $4),0) AS recent,
          COALESCE(bool_or(state='unknown'),false) AS unknown
   FROM model_call_ledger ledger WHERE ledger.task_id=bound_task.id AND ledger.owner_id=bound_task.initiator_id
     AND ledger.source IN ('task','review','terminal_delivery') AND ledger.created_at>=binding.bound_at
 ) model ON true
 WHERE binding.project_id=$1 AND binding.work_item_id=$2
)
SELECT COALESCE(bool_or(unknown),false),
COALESCE(SUM(GREATEST(0,usage_model_tokens::numeric-baseline_model_tokens::numeric,settled)),0)::text,
COALESCE(SUM(reserved),0)::text,
COALESCE(SUM(CASE WHEN id=$3 THEN GREATEST(recent,
 CASE WHEN updated_at >= $4 THEN GREATEST(0,usage_model_tokens::numeric-baseline_model_tokens::numeric-settled) ELSE 0 END) ELSE 0 END),0)::text
FROM per_task`, projectID, workItemID, currentTaskID, recentSince).Scan(&unknown, &usedText, &reservedText, &recentText)
	if err != nil {
		return result, false, fmt.Errorf("aggregate linked Task usage for work-item renewal: %w", err)
	}
	if unknown {
		return result, true, nil
	}
	if result.usedTokens, err = parseNonNegativeBudgetInt64(usedText); err != nil {
		return result, false, err
	}
	if result.reservedTokens, err = parseNonNegativeBudgetInt64(reservedText); err != nil {
		return result, false, err
	}
	if result.recentCurrentTask, err = parseNonNegativeBudgetInt64(recentText); err != nil {
		return result, false, err
	}
	return result, false, nil
}

func loadTaskBudgetRevisionProjectSnapshotsInTx(ctx context.Context, tx pgx.Tx,
	projectIDs []string, personalModel bool) ([]taskBudgetRevisionProjectSnapshot, error) {
	snapshots := make([]taskBudgetRevisionProjectSnapshot, 0, len(projectIDs))
	for _, projectID := range projectIDs {
		budget, configured, err := loadCurrentProjectBudgetInTx(ctx, tx, projectID)
		if err != nil {
			return nil, err
		}
		if !configured {
			// Still reject unknown project charges even when a monetary limit has
			// not been configured; an unresolved charge cannot be treated as zero.
			ledger, err := loadProjectBudgetTotalsInTx(ctx, tx, projectID)
			if err != nil {
				return nil, err
			}
			if ledger.HasUnknown {
				return nil, domain.NewError(domain.CodeInvalidState, "project model usage is unknown and requires reconciliation")
			}
			snapshots = append(snapshots, taskBudgetRevisionProjectSnapshot{projectID: projectID})
			continue
		}
		view, err := projectBudgetViewInTx(ctx, tx, projectID, budget, true)
		if err != nil {
			return nil, err
		}
		if view.HasUnknown {
			return nil, domain.NewError(domain.CodeInvalidState, "project model usage is unknown and requires reconciliation")
		}
		if view.SpentMicros > budget.LimitMicros || view.ReservedMicros > budget.LimitMicros-view.SpentMicros {
			return nil, domain.NewError(domain.CodeQuotaExceeded, "project model budget is exhausted")
		}
		available := budget.LimitMicros - view.SpentMicros - view.ReservedMicros
		_ = personalModel // BYOK calls do not create project ledger charges; snapshot reflects existing project capacity.
		version, availableSnapshot, currencySnapshot := budget.Version, available, budget.Currency
		snapshots = append(snapshots, taskBudgetRevisionProjectSnapshot{projectID: projectID,
			version: &version, currency: &currencySnapshot, available: &availableSnapshot})
	}
	return snapshots, nil
}

func verifyTaskBudgetRevisionEvidenceInTx(ctx context.Context, tx pgx.Tx,
	command app.TaskBudgetRevisionCommand, reference app.TaskBudgetEvidenceReference) error {
	var actual []byte
	switch reference.Kind {
	case app.TaskBudgetEvidenceTaskStep:
		var requestDigest []byte
		if err := tx.QueryRow(ctx, `SELECT request_digest FROM task_steps
WHERE task_id=$1 AND id=$2 AND (task_revision IS NULL OR task_revision=$3)`,
			command.Fence.TaskID, reference.ID, command.TaskRevision).Scan(&requestDigest); err != nil {
			return taskBudgetRevisionEvidenceError(err)
		}
		actual = requestDigest
	case app.TaskBudgetEvidenceOperation:
		if err := tx.QueryRow(ctx, `SELECT request_digest FROM task_agent_tool_call_usage
WHERE task_id=$1 AND operation_key=$2 AND task_revision=$3`, command.Fence.TaskID, reference.ID,
			command.TaskRevision).Scan(&actual); err != nil {
			return taskBudgetRevisionEvidenceError(err)
		}
	case app.TaskBudgetEvidenceModelCall:
		if err := tx.QueryRow(ctx, `SELECT request_digest FROM model_call_ledger
WHERE task_id=$1 AND call_id=$2 AND source IN ('task','review','terminal_delivery')`,
			command.Fence.TaskID, reference.ID).Scan(&actual); err != nil {
			return taskBudgetRevisionEvidenceError(err)
		}
	case app.TaskBudgetEvidenceArtifact:
		var digestText string
		if err := tx.QueryRow(ctx, `SELECT sha256 FROM task_artifacts WHERE task_id=$1 AND id=$2
AND task_revision=$3`, command.Fence.TaskID, reference.ID, command.TaskRevision).Scan(&digestText); err != nil {
			return taskBudgetRevisionEvidenceError(err)
		}
		decoded, err := hex.DecodeString(digestText)
		if err != nil || len(decoded) != sha256.Size {
			return domain.NewError(domain.CodeInvalidState, "Task artifact evidence digest is unavailable")
		}
		actual = decoded
	case app.TaskBudgetEvidenceCheckpoint:
		if err := tx.QueryRow(ctx, `SELECT digest FROM task_agent_checkpoints
WHERE task_id=$1 AND agent_session_id=$2 AND through_seq=$3 AND digest=$4`, command.Fence.TaskID,
			command.Fence.AgentRootSessionID, command.CheckpointThroughSequence, command.CheckpointDigest).Scan(&actual); err != nil {
			return taskBudgetRevisionEvidenceError(err)
		}
	case app.TaskBudgetEvidenceAgentActivity:
		var phase, state, activityID string
		var revision int64
		if err := tx.QueryRow(ctx, `SELECT activity_phase,activity_state,activity_id,activity_revision
FROM task_agent_sessions WHERE task_id=$1 AND session_id=$2`, command.Fence.TaskID,
			command.Fence.AgentRootSessionID).Scan(&phase, &state, &activityID, &revision); err != nil {
			return taskBudgetRevisionEvidenceError(err)
		}
		if activityID != reference.ID || revision != command.TaskRevision {
			return domain.NewError(domain.CodeConflict, "Agent activity evidence is stale")
		}
		encoded, _ := json.Marshal(struct {
			Phase, State, ID string
			Revision         int64
		}{phase, state, activityID, revision})
		digest := sha256.Sum256(encoded)
		actual = digest[:]
	default:
		return domain.InvalidArgument("evidence", "Task budget evidence kind is invalid")
	}
	if len(actual) != sha256.Size || !bytes.Equal(actual, reference.SHA256) {
		return domain.NewError(domain.CodeConflict, "Task budget evidence does not match the referenced fact")
	}
	return nil
}

func taskBudgetRevisionEvidenceError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "Task budget evidence reference is missing or unauthorized")
	}
	return fmt.Errorf("read Task budget evidence reference: %w", err)
}

func taskBudgetRevisionVersionConflict(expected, actual int64) error {
	err := domain.NewError(domain.CodeConflict, "Task budget version changed before renewal")
	err.Details["expected_version"] = expected
	err.Details["current_version"] = actual
	return err
}

func scheduleBudgetRevisionError(err error) error {
	switch {
	case errors.Is(err, errScheduleBudgetProtectionUnavailable):
		return domain.NewError(domain.CodeInvalidState, "scheduled Task budget protection is unavailable")
	case errors.Is(err, errScheduleBudgetUsageUnknown):
		return domain.NewError(domain.CodeInvalidState, "scheduled Task usage is unknown and requires reconciliation")
	case errors.Is(err, errScheduleBudgetProtectionExceeded):
		return domain.NewError(domain.CodeQuotaExceeded, "scheduled Task budget protection is exhausted")
	default:
		return err
	}
}

func taskBudgetRevisionExploration(policy app.TaskBudgetRevisionPolicy, dimension int) any {
	if policy.ExplorationBudget == nil {
		return nil
	}
	values := [3]int64{policy.ExplorationBudget.ActiveSeconds, policy.ExplorationBudget.ToolCalls,
		policy.ExplorationBudget.ModelTokens}
	return values[dimension]
}

func parseNonNegativeBudgetInt64(value string) (int64, error) {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 {
		return 0, domain.NewError(domain.CodeInvalidState, "budget ledger total is outside the supported integer range")
	}
	return parsed, nil
}

func nullableInt8(value pgtype.Int8) any {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func isTaskBudgetRevisionUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func sortedTaskBudgetRevisionProjectIDs(values []string) []string {
	result := append([]string(nil), values...)
	sort.Strings(result)
	return result
}
