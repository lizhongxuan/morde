-- +goose Up
ALTER TABLE task_budget_scopes
  ADD COLUMN budget_version bigint NOT NULL DEFAULT 1 CHECK (budget_version >= 1),
  ADD COLUMN hard_limit_active_seconds bigint,
  ADD COLUMN hard_limit_tool_calls bigint,
  ADD COLUMN hard_limit_model_tokens bigint,
  ADD CONSTRAINT task_budget_scope_hard_limits_check CHECK (
    (hard_limit_active_seconds IS NULL OR hard_limit_active_seconds BETWEEN initial_budget_active_seconds AND 31536000) AND
    (hard_limit_tool_calls IS NULL OR hard_limit_tool_calls BETWEEN initial_budget_tool_calls AND 1000000) AND
    (hard_limit_model_tokens IS NULL OR hard_limit_model_tokens BETWEEN initial_budget_model_tokens AND 2147483647)
  ),
  ADD CONSTRAINT task_budget_scope_legacy_hard_limits_check CHECK (
    contract_version = 1 OR
    (hard_limit_active_seconds IS NULL AND hard_limit_tool_calls IS NULL AND hard_limit_model_tokens IS NULL)
  );

CREATE TABLE task_budget_revisions (
  task_id                       text NOT NULL,
  owner_id                      text NOT NULL,
  work_chain_id                 text NOT NULL,
  budget_version_before         bigint NOT NULL CHECK (budget_version_before >= 1),
  budget_version_after          bigint NOT NULL CHECK (budget_version_after = budget_version_before + 1),
  task_revision                 bigint NOT NULL CHECK (task_revision >= 0),
  initiator_id                  text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  lease_owner                   text NOT NULL CHECK (lease_owner <> ''),
  lease_version                 bigint NOT NULL CHECK (lease_version >= 1),
  authorization_version         bigint NOT NULL CHECK (authorization_version >= 1),
  agent_instance_id             text NOT NULL CHECK (agent_instance_id <> ''),
  agent_generation              bigint NOT NULL CHECK (agent_generation >= 1),
  agent_session_id              text NOT NULL CHECK (length(agent_session_id) BETWEEN 1 AND 128),
  checkpoint_through_sequence   bigint NOT NULL CHECK (checkpoint_through_sequence >= 0),
  checkpoint_digest             bytea NOT NULL CHECK (octet_length(checkpoint_digest) = 32),
  trigger_id                    text NOT NULL CHECK (length(trigger_id) BETWEEN 1 AND 128),
  idempotency_key               text NOT NULL CHECK (idempotency_key ~ '^[A-Za-z0-9._~-]{8,128}$'),
  request_digest                bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  policy_version                text NOT NULL CHECK (policy_version = 'morde.auto_renew.v1'),
  decision                      text NOT NULL CHECK (decision IN ('continue', 'change_method')),
  reason_code                   text NOT NULL CHECK (reason_code IN ('progress', 'new_evidence', 'bounded_exploration', 'changed_method')),
  evidence_digest               bytea NOT NULL CHECK (octet_length(evidence_digest) = 32),
  next_step_min_active_seconds  bigint NOT NULL CHECK (next_step_min_active_seconds >= 0),
  next_step_min_tool_calls      bigint NOT NULL CHECK (next_step_min_tool_calls >= 0),
  next_step_min_model_tokens    bigint NOT NULL CHECK (next_step_min_model_tokens >= 0),
  used_active_seconds           bigint NOT NULL CHECK (used_active_seconds >= 0),
  used_tool_calls               bigint NOT NULL CHECK (used_tool_calls >= 0),
  used_model_tokens             bigint NOT NULL CHECK (used_model_tokens >= 0),
  reserved_active_seconds      bigint NOT NULL CHECK (reserved_active_seconds >= 0),
  reserved_tool_calls          bigint NOT NULL CHECK (reserved_tool_calls >= 0),
  reserved_model_tokens        bigint NOT NULL CHECK (reserved_model_tokens >= 0),
  recent_active_seconds        bigint NOT NULL CHECK (recent_active_seconds >= 0),
  recent_tool_calls            bigint NOT NULL CHECK (recent_tool_calls >= 0),
  recent_model_tokens          bigint NOT NULL CHECK (recent_model_tokens >= 0),
  policy_safety_margin_basis_points integer NOT NULL CHECK (policy_safety_margin_basis_points BETWEEN 0 AND 100000),
  policy_max_increase_active_seconds bigint NOT NULL CHECK (policy_max_increase_active_seconds > 0),
  policy_max_increase_tool_calls bigint NOT NULL CHECK (policy_max_increase_tool_calls > 0),
  policy_max_increase_model_tokens bigint NOT NULL CHECK (policy_max_increase_model_tokens > 0),
  policy_exploration_active_seconds bigint CHECK (policy_exploration_active_seconds IS NULL OR policy_exploration_active_seconds > 0),
  policy_exploration_tool_calls bigint CHECK (policy_exploration_tool_calls IS NULL OR policy_exploration_tool_calls > 0),
  policy_exploration_model_tokens bigint CHECK (policy_exploration_model_tokens IS NULL OR policy_exploration_model_tokens > 0),
  allocated_active_seconds_before bigint NOT NULL CHECK (allocated_active_seconds_before > 0),
  allocated_tool_calls_before     bigint NOT NULL CHECK (allocated_tool_calls_before > 0),
  allocated_model_tokens_before   bigint NOT NULL CHECK (allocated_model_tokens_before > 0),
  hard_limit_active_seconds      bigint CHECK (hard_limit_active_seconds IS NULL OR hard_limit_active_seconds >= allocated_active_seconds_before),
  hard_limit_tool_calls          bigint CHECK (hard_limit_tool_calls IS NULL OR hard_limit_tool_calls >= allocated_tool_calls_before),
  hard_limit_model_tokens        bigint CHECK (hard_limit_model_tokens IS NULL OR hard_limit_model_tokens >= allocated_model_tokens_before),
  increase_active_seconds        bigint NOT NULL CHECK (increase_active_seconds >= 0),
  increase_tool_calls            bigint NOT NULL CHECK (increase_tool_calls >= 0),
  increase_model_tokens          bigint NOT NULL CHECK (increase_model_tokens >= 0),
  allocated_active_seconds_after bigint NOT NULL CHECK (allocated_active_seconds_after = allocated_active_seconds_before + increase_active_seconds),
  allocated_tool_calls_after     bigint NOT NULL CHECK (allocated_tool_calls_after = allocated_tool_calls_before + increase_tool_calls),
  allocated_model_tokens_after   bigint NOT NULL CHECK (allocated_model_tokens_after = allocated_model_tokens_before + increase_model_tokens),
  platform_account_available_tokens bigint CHECK (platform_account_available_tokens IS NULL OR platform_account_available_tokens >= 0),
  created_at                    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, budget_version_after),
  UNIQUE (task_id, idempotency_key),
  UNIQUE (task_id, trigger_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES task_budget_scopes(task_id, owner_id) ON DELETE CASCADE,
  CHECK (work_chain_id = 'task:' || task_id)
);

CREATE INDEX task_budget_revisions_created
  ON task_budget_revisions(task_id, created_at DESC, budget_version_after DESC);

-- A Task may be bound to budgeted work items in more than one project. Keep
-- each applicable project snapshot separate instead of selecting one project
-- as representative of the Task's entire authorization scope.
CREATE TABLE task_budget_revision_projects (
  task_id                 text NOT NULL,
  budget_version_after    bigint NOT NULL,
  project_id              text NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  project_budget_version  bigint,
  currency                text CHECK (currency IS NULL OR currency ~ '^[A-Z]{3}$'),
  available_micros        bigint CHECK (available_micros IS NULL OR available_micros >= 0),
  PRIMARY KEY (task_id, budget_version_after, project_id),
  FOREIGN KEY (task_id, budget_version_after)
    REFERENCES task_budget_revisions(task_id, budget_version_after) ON DELETE CASCADE,
  FOREIGN KEY (project_id, project_budget_version)
    REFERENCES project_budgets(project_id, version) ON DELETE RESTRICT,
  CHECK ((project_budget_version IS NULL) = (currency IS NULL)),
  CHECK ((project_budget_version IS NULL) = (available_micros IS NULL))
);

CREATE TABLE task_budget_revision_evidence (
  task_id              text NOT NULL,
  budget_version_after bigint NOT NULL,
  reference_kind       text NOT NULL CHECK (reference_kind IN ('task_step', 'operation', 'model_call', 'artifact', 'checkpoint', 'agent_activity')),
  reference_id         text NOT NULL CHECK (length(reference_id) BETWEEN 1 AND 256),
  reference_sha256     bytea NOT NULL CHECK (octet_length(reference_sha256) = 32),
  PRIMARY KEY (task_id, budget_version_after, reference_kind, reference_id),
  FOREIGN KEY (task_id, budget_version_after)
    REFERENCES task_budget_revisions(task_id, budget_version_after) ON DELETE CASCADE
);

CREATE TABLE task_budget_revision_work_items (
  task_id                       text NOT NULL,
  budget_version_after          bigint NOT NULL,
  project_id                    text NOT NULL,
  work_item_id                  text NOT NULL,
  work_item_budget_version_before bigint NOT NULL CHECK (work_item_budget_version_before >= 1),
  work_item_budget_version_after  bigint NOT NULL CHECK (work_item_budget_version_after = work_item_budget_version_before + 1),
  work_item_used_tokens         bigint NOT NULL CHECK (work_item_used_tokens >= 0),
  work_item_reserved_tokens     bigint NOT NULL CHECK (work_item_reserved_tokens >= 0),
  allocated_model_tokens_before bigint NOT NULL CHECK (allocated_model_tokens_before > 0),
  increase_model_tokens         bigint NOT NULL CHECK (increase_model_tokens > 0),
  allocated_model_tokens_after  bigint NOT NULL CHECK (allocated_model_tokens_after = allocated_model_tokens_before + increase_model_tokens),
  hard_limit_model_tokens       bigint CHECK (hard_limit_model_tokens IS NULL OR hard_limit_model_tokens >= allocated_model_tokens_after),
  PRIMARY KEY (task_id, budget_version_after, project_id, work_item_id),
  FOREIGN KEY (task_id, budget_version_after)
    REFERENCES task_budget_revisions(task_id, budget_version_after) ON DELETE CASCADE,
  FOREIGN KEY (task_id, project_id, work_item_id)
    REFERENCES task_budget_work_item_bindings(task_id, project_id, work_item_id) ON DELETE RESTRICT,
  FOREIGN KEY (project_id, work_item_id)
    REFERENCES project_work_item_model_budgets(project_id, work_item_id) ON DELETE RESTRICT
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_budget_revisions) OR
     EXISTS (SELECT 1 FROM task_budget_revision_projects) OR
     EXISTS (SELECT 1 FROM task_budget_scopes WHERE budget_version > 1 OR
       hard_limit_active_seconds IS NOT NULL OR hard_limit_tool_calls IS NOT NULL OR hard_limit_model_tokens IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot roll back Task budget revision facts or hard limits';
  END IF;
END $$;
-- +goose StatementEnd

DROP TABLE task_budget_revision_work_items;
DROP TABLE task_budget_revision_evidence;
DROP TABLE task_budget_revision_projects;
DROP TABLE task_budget_revisions;
ALTER TABLE task_budget_scopes
  DROP CONSTRAINT task_budget_scope_legacy_hard_limits_check,
  DROP CONSTRAINT task_budget_scope_hard_limits_check,
  DROP COLUMN hard_limit_model_tokens,
  DROP COLUMN hard_limit_tool_calls,
  DROP COLUMN hard_limit_active_seconds,
  DROP COLUMN budget_version;
