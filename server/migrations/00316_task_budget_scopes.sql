-- +goose Up
ALTER TABLE schedule_runs
  ADD CONSTRAINT schedule_runs_budget_scope_identity_unique
  UNIQUE (id, schedule_id, owner_id);

CREATE TABLE task_budget_scopes (
  task_id                    text PRIMARY KEY,
  owner_id                   text NOT NULL,
  work_chain_id              text NOT NULL UNIQUE,
  contract_version           smallint NOT NULL DEFAULT 0 CHECK (contract_version IN (0, 1)),
  policy_version             text NOT NULL DEFAULT 'legacy.fixed.v0'
    CHECK (policy_version IN ('legacy.fixed.v0', 'morde.auto_renew.v1')),
  initial_budget_active_seconds integer NOT NULL CHECK (initial_budget_active_seconds > 0),
  initial_budget_tool_calls     integer NOT NULL CHECK (initial_budget_tool_calls > 0),
  initial_budget_model_tokens  bigint NOT NULL CHECK (initial_budget_model_tokens > 0),
  schedule_id                text,
  schedule_run_id            text,
  schedule_version           bigint,
  created_at                 timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (task_id, owner_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (schedule_run_id, schedule_id, owner_id)
    REFERENCES schedule_runs(id, schedule_id, owner_id) ON DELETE RESTRICT,
  CHECK (work_chain_id = 'task:' || task_id),
  CHECK ((contract_version = 0 AND policy_version = 'legacy.fixed.v0') OR
         (contract_version = 1 AND policy_version = 'morde.auto_renew.v1')),
  CHECK ((schedule_id IS NULL AND schedule_run_id IS NULL AND schedule_version IS NULL) OR
         (schedule_id IS NOT NULL AND schedule_run_id IS NOT NULL AND schedule_version > 0))
);

CREATE INDEX task_budget_scopes_schedule ON task_budget_scopes(schedule_id, schedule_version, task_id)
  WHERE schedule_id IS NOT NULL;

CREATE TABLE task_budget_work_item_bindings (
  task_id                  text NOT NULL,
  owner_id                 text NOT NULL,
  project_id               text NOT NULL CHECK (project_id <> ''),
  work_item_id             text NOT NULL CHECK (work_item_id <> ''),
  bound_at                 timestamptz NOT NULL DEFAULT clock_timestamp(),
  baseline_active_seconds  bigint NOT NULL CHECK (baseline_active_seconds >= 0),
  baseline_tool_calls      bigint NOT NULL CHECK (baseline_tool_calls >= 0),
  baseline_model_tokens    bigint CHECK (baseline_model_tokens IS NULL OR baseline_model_tokens >= 0),
  PRIMARY KEY (task_id, project_id, work_item_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES task_budget_scopes(task_id, owner_id) ON DELETE CASCADE
);

CREATE INDEX task_budget_work_item_bindings_scope
  ON task_budget_work_item_bindings(project_id, work_item_id, task_id);

-- Historical Tasks remain fixed-contract work chains. Explicit historical
-- work-item links are recorded from migration time forward without reattributing
-- their prior usage to the linked item's future aggregate budget.
INSERT INTO task_budget_scopes (
  task_id, owner_id, work_chain_id, contract_version, policy_version,
  initial_budget_active_seconds, initial_budget_tool_calls, initial_budget_model_tokens,
  schedule_id, schedule_run_id, schedule_version
)
SELECT t.id, t.owner_id, 'task:' || t.id, 0, 'legacy.fixed.v0',
       t.budget_active_seconds, t.budget_tool_calls, t.budget_model_tokens,
       r.schedule_id, r.id, r.schedule_version
FROM tasks t
LEFT JOIN schedule_runs r ON r.task_id = t.id;

INSERT INTO task_budget_work_item_bindings (
  task_id, owner_id, project_id, work_item_id, bound_at,
  baseline_active_seconds, baseline_tool_calls, baseline_model_tokens
)
SELECT t.id, t.owner_id, link.project_id, link.work_item_id, clock_timestamp(),
       t.usage_active_seconds, t.usage_tool_calls, t.usage_model_tokens
FROM project_work_item_tasks link
JOIN tasks t ON t.id = link.task_id;

-- +goose Down
DROP TABLE task_budget_work_item_bindings;
DROP TABLE task_budget_scopes;
ALTER TABLE schedule_runs DROP CONSTRAINT schedule_runs_budget_scope_identity_unique;
