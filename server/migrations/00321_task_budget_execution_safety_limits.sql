-- +goose Up
-- The request/default contract remains 30 minutes and 100 calls. These wider
-- stored ceilings allow a trusted renewal transaction to raise one Task's
-- allocation without changing legacy create requests.
ALTER TABLE tasks DROP CONSTRAINT tasks_budget_active_seconds_check;
ALTER TABLE tasks DROP CONSTRAINT tasks_budget_tool_calls_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_budget_active_seconds_cumulative_check
  CHECK (budget_active_seconds BETWEEN 1 AND 31536000);
ALTER TABLE tasks ADD CONSTRAINT tasks_budget_tool_calls_cumulative_check
  CHECK (budget_tool_calls BETWEEN 1 AND 1000000);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (
    SELECT 1 FROM tasks WHERE budget_active_seconds > 1800 OR budget_tool_calls > 100
  ) THEN
    RAISE EXCEPTION 'cannot roll back Task budget ceilings while renewed allocations exist';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE tasks DROP CONSTRAINT tasks_budget_active_seconds_cumulative_check;
ALTER TABLE tasks DROP CONSTRAINT tasks_budget_tool_calls_cumulative_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_budget_active_seconds_check
  CHECK (budget_active_seconds BETWEEN 1 AND 1800);
ALTER TABLE tasks ADD CONSTRAINT tasks_budget_tool_calls_check
  CHECK (budget_tool_calls BETWEEN 1 AND 100);
