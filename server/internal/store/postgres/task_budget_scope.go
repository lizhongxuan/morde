package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

const legacyTaskBudgetPolicyVersion = "legacy.fixed.v0"

func insertTaskBudgetScope(ctx context.Context, tx pgx.Tx, value task.Task) error {
	if !domain.ValidTaskID(value.ID) || !domain.ValidUserID(value.OwnerID) ||
		value.Budget.ActiveSeconds < 1 || value.Budget.ToolCalls < 1 || value.Budget.ModelTokens < 1 {
		return domain.InvalidArgument("task_budget_scope", "task budget scope identity or initial allocation is invalid")
	}
	_, err := tx.Exec(ctx, `INSERT INTO task_budget_scopes (
task_id,owner_id,work_chain_id,contract_version,policy_version,
initial_budget_active_seconds,initial_budget_tool_calls,initial_budget_model_tokens
) VALUES ($1,$2,'task:'||$1,0,$3,$4,$5,$6)`, value.ID, value.OwnerID, legacyTaskBudgetPolicyVersion,
		value.Budget.ActiveSeconds, value.Budget.ToolCalls, value.Budget.ModelTokens)
	if err != nil {
		return fmt.Errorf("insert Task budget scope: %w", err)
	}
	return nil
}

func attachTaskBudgetScheduleScope(ctx context.Context, tx pgx.Tx, taskID, ownerID, scheduleID, runID string, scheduleVersion int64) error {
	if !domain.ValidTaskID(taskID) || !domain.ValidUserID(ownerID) || scheduleID == "" || runID == "" || scheduleVersion < 1 {
		return domain.InvalidArgument("task_budget_scope", "scheduled Task budget scope identity is invalid")
	}
	tag, err := tx.Exec(ctx, `UPDATE task_budget_scopes SET schedule_id=$3,schedule_run_id=$4,schedule_version=$5
WHERE task_id=$1 AND owner_id=$2 AND schedule_id IS NULL AND schedule_run_id IS NULL AND schedule_version IS NULL`,
		taskID, ownerID, scheduleID, runID, scheduleVersion)
	if err != nil {
		return fmt.Errorf("attach scheduled Task budget scope: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "scheduled Task budget scope is missing or already assigned")
	}
	return nil
}

func bindTaskBudgetWorkItem(ctx context.Context, tx pgx.Tx, projectID, workItemID, taskID string) error {
	if !project.ValidID(projectID) || !project.ValidID(workItemID) || !domain.ValidTaskID(taskID) {
		return domain.InvalidArgument("task_budget_scope", "project work item budget scope identity is invalid")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_budget_scopes (
task_id,owner_id,work_chain_id,contract_version,policy_version,
initial_budget_active_seconds,initial_budget_tool_calls,initial_budget_model_tokens
)
SELECT t.id,t.owner_id,'task:'||t.id,0,$2,t.budget_active_seconds,t.budget_tool_calls,t.budget_model_tokens
FROM tasks t WHERE t.id=$1
ON CONFLICT (task_id) DO NOTHING`, taskID, legacyTaskBudgetPolicyVersion); err != nil {
		return fmt.Errorf("ensure Task budget scope before work item binding: %w", err)
	}
	var contractVersion int16
	var taskStatus string
	var activeSeconds, toolCalls int64
	var modelTokens pgtype.Int8
	var pendingModelCall, pendingOperation, alreadyBound, hasWorkItemBudget bool
	err := tx.QueryRow(ctx, `SELECT scope.contract_version,t.status,t.usage_active_seconds,t.usage_tool_calls,t.usage_model_tokens,
EXISTS(SELECT 1 FROM model_call_ledger call WHERE call.task_id=t.id AND call.state IN ('prepared','dispatched','unknown')),
EXISTS(SELECT 1 FROM task_operations operation WHERE operation.task_id=t.id AND operation.status IN ('prepared','dispatched','unknown'))
FROM tasks t JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id
WHERE t.id=$1 FOR UPDATE OF t,scope`, taskID).
		Scan(&contractVersion, &taskStatus, &activeSeconds, &toolCalls, &modelTokens, &pendingModelCall, &pendingOperation)
	if err != nil {
		return fmt.Errorf("read Task budget scope before work item binding: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT
EXISTS(SELECT 1 FROM task_budget_work_item_bindings WHERE task_id=$1 AND project_id=$2 AND work_item_id=$3),
EXISTS(SELECT 1 FROM project_work_item_model_budgets WHERE project_id=$2 AND work_item_id=$3)`,
		taskID, projectID, workItemID).Scan(&alreadyBound, &hasWorkItemBudget); err != nil {
		return fmt.Errorf("check existing Task work item model budget binding: %w", err)
	}
	if alreadyBound {
		return nil
	}
	if (contractVersion == 1 || hasWorkItemBudget) && (taskStatus != string(task.StatusQueued) || activeSeconds != 0 || toolCalls != 0 ||
		!modelTokens.Valid || modelTokens.Int64 != 0 || pendingModelCall || pendingOperation) {
		return domain.NewError(domain.CodeConflict, "an automatic-budget Task can only be bound before execution begins")
	}
	_, err = tx.Exec(ctx, `INSERT INTO task_budget_work_item_bindings (
task_id,owner_id,project_id,work_item_id,bound_at,baseline_active_seconds,baseline_tool_calls,baseline_model_tokens
)
SELECT t.id,t.owner_id,$2,$3,clock_timestamp(),t.usage_active_seconds,t.usage_tool_calls,t.usage_model_tokens
FROM tasks t JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id
WHERE t.id=$1
ON CONFLICT (task_id,project_id,work_item_id) DO NOTHING`, taskID, projectID, workItemID)
	if err != nil {
		return fmt.Errorf("bind Task to project work item budget scope: %w", err)
	}
	return nil
}
