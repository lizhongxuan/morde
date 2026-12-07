-- Task progress messages are durable, source-backed assistant messages. The
-- source-set and call receipts share the transaction with the chat row/event.
-- +goose Up
ALTER TABLE conversation_messages
  DROP CONSTRAINT conversation_messages_message_kind_check,
  ADD CONSTRAINT conversation_messages_message_kind_check CHECK (
    message_kind IS NULL OR
    (message_kind IN ('task_start_plan','task_progress') AND role = 'assistant' AND task_id IS NOT NULL)
  );

CREATE TABLE task_progress_message_source_sets (
  task_id             text NOT NULL,
  owner_id            text NOT NULL,
  task_revision        bigint NOT NULL CHECK (task_revision >= 0),
  source_set_sha256    bytea NOT NULL CHECK (octet_length(source_set_sha256) = 32),
  summary_sha256       bytea NOT NULL CHECK (octet_length(summary_sha256) = 32),
  fact_refs            text[] NOT NULL CHECK (cardinality(fact_refs) BETWEEN 1 AND 3),
  message_id           text NOT NULL UNIQUE REFERENCES conversation_messages(id) ON DELETE RESTRICT,
  created_at           timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, task_revision, source_set_sha256),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  CHECK (array_position(fact_refs, '') IS NULL)
);

CREATE TABLE task_progress_message_receipts (
  task_id             text NOT NULL,
  task_revision        bigint NOT NULL CHECK (task_revision >= 0),
  root_session_id      text NOT NULL CHECK (length(root_session_id) BETWEEN 1 AND 128),
  tool_call_id         text NOT NULL CHECK (length(tool_call_id) BETWEEN 1 AND 256),
  source_set_sha256    bytea NOT NULL CHECK (octet_length(source_set_sha256) = 32),
  summary_sha256       bytea NOT NULL CHECK (octet_length(summary_sha256) = 32),
  message_id           text NOT NULL REFERENCES conversation_messages(id) ON DELETE RESTRICT,
  created_at           timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, task_revision, root_session_id, tool_call_id),
  FOREIGN KEY (task_id, task_revision, source_set_sha256)
    REFERENCES task_progress_message_source_sets(task_id, task_revision, source_set_sha256) ON DELETE RESTRICT
);

CREATE INDEX task_progress_message_receipts_message_idx
  ON task_progress_message_receipts(message_id);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_progress_message_receipts)
     OR EXISTS (SELECT 1 FROM task_progress_message_source_sets)
     OR EXISTS (SELECT 1 FROM conversation_messages WHERE message_kind='task_progress') THEN
    RAISE EXCEPTION 'cannot roll back persisted Task progress messages';
  END IF;
END $$;
-- +goose StatementEnd

DROP INDEX task_progress_message_receipts_message_idx;
DROP TABLE task_progress_message_receipts;
DROP TABLE task_progress_message_source_sets;
ALTER TABLE conversation_messages
  DROP CONSTRAINT conversation_messages_message_kind_check,
  ADD CONSTRAINT conversation_messages_message_kind_check CHECK (
    message_kind IS NULL OR
    (message_kind = 'task_start_plan' AND role = 'assistant' AND task_id IS NOT NULL)
  );
