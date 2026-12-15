-- One durable accounting row per admitted DSH tool-call identity. The row
-- stores only hashes and scope identifiers; it never duplicates tool input,
-- output, credentials, or private file contents.
-- +goose Up
CREATE TABLE task_agent_tool_call_usage (
  task_id         text NOT NULL,
  owner_id        text NOT NULL,
  initiator_id    text NOT NULL,
  operation_key   text NOT NULL CHECK (length(operation_key) BETWEEN 1 AND 512),
  request_digest  bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  task_revision   bigint NOT NULL CHECK (task_revision >= 0),
  agent_session_id text NOT NULL CHECK (length(agent_session_id) BETWEEN 1 AND 128),
  work_chain_id   text NOT NULL CHECK (length(work_chain_id) BETWEEN 1 AND 128),
  state           text NOT NULL CHECK (state IN ('reserved','dispatched','settled','not_dispatched','unknown')),
  work_item_scope_captured boolean NOT NULL DEFAULT false,
  evidence        text NOT NULL CHECK (length(evidence) BETWEEN 1 AND 40),
  created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
  dispatched_at   timestamptz,
  settled_at      timestamptz,
  not_dispatched_at timestamptz,
  unknown_at      timestamptz,
  PRIMARY KEY (task_id, operation_key),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  CHECK (state <> 'dispatched' OR dispatched_at IS NOT NULL),
  CHECK (state <> 'settled' OR settled_at IS NOT NULL),
  CHECK (state <> 'not_dispatched' OR not_dispatched_at IS NOT NULL),
  CHECK (state <> 'unknown' OR unknown_at IS NOT NULL)
);

CREATE INDEX task_agent_tool_call_usage_task_state
  ON task_agent_tool_call_usage(task_id, state);

CREATE TABLE task_agent_tool_call_usage_work_items (
  task_id       text NOT NULL,
  owner_id      text NOT NULL,
  operation_key text NOT NULL,
  project_id    text NOT NULL,
  work_item_id  text NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, operation_key, project_id, work_item_id),
  FOREIGN KEY (task_id, owner_id)
    REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, operation_key)
    REFERENCES task_agent_tool_call_usage(task_id, operation_key) ON DELETE CASCADE,
  FOREIGN KEY (task_id, project_id, work_item_id)
    REFERENCES task_budget_work_item_bindings(task_id, project_id, work_item_id) ON DELETE RESTRICT
);

CREATE INDEX task_agent_tool_call_usage_work_item_scope
  ON task_agent_tool_call_usage_work_items(project_id, work_item_id, task_id);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_agent_tool_call_usage) THEN
    RAISE EXCEPTION 'cannot roll back task tool-call usage with recorded reservations or outcomes';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE task_agent_tool_call_usage_work_items;
DROP INDEX task_agent_tool_call_usage_task_state;
DROP TABLE task_agent_tool_call_usage;
