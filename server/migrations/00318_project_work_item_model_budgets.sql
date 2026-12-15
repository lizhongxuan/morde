-- Work-item token allocations are shared across explicitly bound Tasks and
-- serialized independently of each member's personal account ledger.
-- No rows are backfilled: existing work items have no user-configured budget.
-- +goose Up
CREATE TABLE project_work_item_model_budgets (
  project_id             text NOT NULL,
  work_item_id           text NOT NULL,
  policy_version         text NOT NULL CHECK (policy_version = 'morde.auto_renew.v1'),
  initial_model_tokens   bigint NOT NULL CHECK (initial_model_tokens > 0),
  allocated_model_tokens bigint NOT NULL CHECK (allocated_model_tokens >= initial_model_tokens),
  hard_limit_model_tokens bigint CHECK (hard_limit_model_tokens IS NULL OR hard_limit_model_tokens >= allocated_model_tokens),
  version                bigint NOT NULL DEFAULT 1 CHECK (version >= 1),
  created_at             timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at             timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (project_id, work_item_id),
  FOREIGN KEY (project_id, work_item_id) REFERENCES project_work_items(project_id, id) ON DELETE CASCADE
);

CREATE INDEX model_call_ledger_task_budget_scope
  ON model_call_ledger(task_id, created_at, owner_id, source)
  WHERE task_id IS NOT NULL;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM project_work_item_model_budgets) THEN
    RAISE EXCEPTION 'cannot roll back configured project work item model budgets';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX model_call_ledger_task_budget_scope;
DROP TABLE project_work_item_model_budgets;
