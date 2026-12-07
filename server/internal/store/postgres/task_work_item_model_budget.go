package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type taskWorkItemModelBudget struct {
	projectID  string
	workItemID string
	allocated  int64
	version    int64
}

func isTaskAttributedModelCallSource(source app.ModelCallSource) bool {
	return source == app.ModelCallTask || source == app.ModelCallReview || source == app.ModelCallTerminalDelivery
}

// lockAndCheckTaskWorkItemModelBudgets serializes different Task owners that
// spend against the same explicitly configured work-item allocation. Existing
// work items without a budget row keep their legacy behavior.
func lockAndCheckTaskWorkItemModelBudgets(ctx context.Context, tx pgx.Tx, initiatorID, taskID string, reservedTokens int64) error {
	if !domain.ValidUserID(initiatorID) || !domain.ValidTaskID(taskID) || reservedTokens < 1 {
		return domain.NewError(domain.CodeInvalidState, "work-item model budget attribution is unavailable")
	}
	budgets, err := lockTaskWorkItemModelBudgetRows(ctx, tx, initiatorID, taskID)
	if err != nil {
		return err
	}
	for _, budget := range budgets {
		var unknown, exceeds bool
		err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(ledger.state='unknown'),false),
COALESCE(SUM(CASE WHEN ledger.state='settled' THEN ledger.input_tokens::numeric+ledger.output_tokens::numeric
                  WHEN ledger.state='rejected' THEN 0::numeric ELSE ledger.reserved_tokens::numeric END),0)
  > ($3::numeric-$4::numeric)
FROM task_budget_work_item_bindings binding
JOIN tasks bound_task ON bound_task.id=binding.task_id AND bound_task.owner_id=binding.owner_id
JOIN model_call_ledger ledger ON ledger.task_id=bound_task.id AND ledger.owner_id=bound_task.initiator_id
WHERE binding.project_id=$1 AND binding.work_item_id=$2
  AND ledger.source IN ('task','review','terminal_delivery') AND ledger.created_at>=binding.bound_at`,
			budget.projectID, budget.workItemID, budget.allocated, reservedTokens).
			Scan(&unknown, &exceeds)
		if err != nil {
			return fmt.Errorf("aggregate Task work-item model usage: %w", err)
		}
		if unknown {
			invalid := domain.NewError(domain.CodeInvalidState, "work-item model usage is unknown and requires reconciliation")
			invalid.Details["reason"] = "work_item_model_usage_unknown"
			invalid.Details["project_id"] = budget.projectID
			invalid.Details["work_item_id"] = budget.workItemID
			invalid.Details["budget_version"] = budget.version
			return invalid
		}
		if exceeds {
			limited := domain.NewError(domain.CodeQuotaExceeded, "work-item model token allocation is exhausted")
			limited.Details["reason"] = "work_item_model_budget_exhausted"
			limited.Details["project_id"] = budget.projectID
			limited.Details["work_item_id"] = budget.workItemID
			limited.Details["budget_version"] = budget.version
			limited.Details["work_item_budget_tokens"] = budget.allocated
			limited.Details["request_reserved_tokens"] = reservedTokens
			return limited
		}
	}
	return nil
}

func lockTaskWorkItemModelBudgetRows(ctx context.Context, tx pgx.Tx, initiatorID, taskID string) ([]taskWorkItemModelBudget, error) {
	if !domain.ValidUserID(initiatorID) || !domain.ValidTaskID(taskID) {
		return nil, domain.NewError(domain.CodeInvalidState, "work-item model budget attribution is unavailable")
	}
	rows, err := tx.Query(ctx, `SELECT budget.project_id,budget.work_item_id,budget.allocated_model_tokens,budget.version
FROM task_budget_work_item_bindings binding
JOIN tasks bound_task ON bound_task.id=binding.task_id AND bound_task.owner_id=binding.owner_id
JOIN project_work_item_model_budgets budget
  ON budget.project_id=binding.project_id AND budget.work_item_id=binding.work_item_id
WHERE bound_task.initiator_id=$1 AND binding.task_id=$2
ORDER BY budget.project_id,budget.work_item_id
 FOR UPDATE OF budget`, initiatorID, taskID)
	if err != nil {
		return nil, fmt.Errorf("lock Task work-item model budgets: %w", err)
	}
	budgets := make([]taskWorkItemModelBudget, 0, 1)
	for rows.Next() {
		var budget taskWorkItemModelBudget
		if err := rows.Scan(&budget.projectID, &budget.workItemID, &budget.allocated, &budget.version); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan Task work-item model budget: %w", err)
		}
		if budget.allocated < 1 || budget.version < 1 {
			rows.Close()
			return nil, domain.NewError(domain.CodeInternal, "stored work-item model budget is invalid")
		}
		budgets = append(budgets, budget)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate Task work-item model budgets: %w", err)
	}
	rows.Close()
	return budgets, nil
}

func capTaskModelOutputToWorkItemBudgets(ctx context.Context, tx pgx.Tx, initiatorID, taskID string,
	inputTokens, maxOutputTokens int64) (int64, error) {
	if !domain.ValidUserID(initiatorID) || !domain.ValidTaskID(taskID) || inputTokens < 0 || maxOutputTokens < 0 {
		return 0, domain.NewError(domain.CodeInvalidState, "work-item model budget attribution is unavailable")
	}
	budgets, err := lockTaskWorkItemModelBudgetRows(ctx, tx, initiatorID, taskID)
	if err != nil {
		return 0, err
	}
	limit := maxOutputTokens
	for _, budget := range budgets {
		var unknown bool
		var remaining int64
		err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(ledger.state='unknown'),false),
GREATEST(0::numeric,$3::numeric-COALESCE(SUM(
 CASE WHEN ledger.state='settled' THEN ledger.input_tokens::numeric+ledger.output_tokens::numeric
      WHEN ledger.state='rejected' THEN 0::numeric ELSE ledger.reserved_tokens::numeric END),0))::bigint
FROM task_budget_work_item_bindings binding
JOIN tasks bound_task ON bound_task.id=binding.task_id AND bound_task.owner_id=binding.owner_id
JOIN model_call_ledger ledger ON ledger.task_id=bound_task.id AND ledger.owner_id=bound_task.initiator_id
WHERE binding.project_id=$1 AND binding.work_item_id=$2
  AND ledger.source IN ('task','review','terminal_delivery') AND ledger.created_at>=binding.bound_at`,
			budget.projectID, budget.workItemID, budget.allocated).Scan(&unknown, &remaining)
		if err != nil {
			return 0, fmt.Errorf("read Task work-item model budget remainder: %w", err)
		}
		if unknown {
			invalid := domain.NewError(domain.CodeInvalidState, "work-item model usage is unknown and requires reconciliation")
			invalid.Details["reason"] = "work_item_model_usage_unknown"
			invalid.Details["project_id"] = budget.projectID
			invalid.Details["work_item_id"] = budget.workItemID
			invalid.Details["budget_version"] = budget.version
			return 0, invalid
		}
		if remaining <= inputTokens {
			return 0, nil
		}
		limit = min(limit, remaining-inputTokens)
	}
	return limit, nil
}
