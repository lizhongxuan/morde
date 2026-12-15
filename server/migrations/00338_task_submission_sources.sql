-- +goose Up
CREATE TABLE task_submission_sources (
  owner_id                 text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  source_kind              text NOT NULL CHECK (source_kind = 'event_trigger'),
  source_id                text NOT NULL CHECK (source_id ~ '^e[a-z0-9]{7}$'),
  source_receipt_id        text NOT NULL CHECK (source_receipt_id ~ '^o[a-z0-9]{7}$'),
  source_revision           bigint NOT NULL CHECK (source_revision > 0),
  secret_version            bigint NOT NULL CHECK (secret_version > 0),
  webhook_protocol          text NOT NULL CHECK (webhook_protocol IN ('generic', 'github')),
  event_type                text NOT NULL CHECK (event_type ~ '^[a-z][a-z0-9_.:-]{0,95}$'),
  payload_sha256            bytea NOT NULL CHECK (octet_length(payload_sha256) = 32),
  request_sha256            bytea NOT NULL CHECK (octet_length(request_sha256) = 32),
  permission_sha256         bytea NOT NULL CHECK (octet_length(permission_sha256) = 32),
  target_conversation_id    text NOT NULL,
  target_host_id            text NOT NULL DEFAULT '',
  target_model_id           text NOT NULL CHECK (length(target_model_id) BETWEEN 1 AND 256),
  allowed_tools             text[] NOT NULL DEFAULT '{}',
  resource_ids              text[] NOT NULL DEFAULT '{}',
  task_id                   text NOT NULL UNIQUE,
  message_id                text NOT NULL UNIQUE,
  created_at                timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (owner_id, source_kind, source_id, source_receipt_id),
  UNIQUE (source_receipt_id),
  FOREIGN KEY (source_id, owner_id) REFERENCES event_triggers(id, owner_id) ON DELETE RESTRICT,
  FOREIGN KEY (task_id, owner_id, target_conversation_id)
    REFERENCES tasks(id, owner_id, conversation_id) ON DELETE CASCADE,
  FOREIGN KEY (message_id) REFERENCES conversation_messages(id) ON DELETE CASCADE,
  CHECK (cardinality(allowed_tools) <= 64 AND array_position(allowed_tools, NULL) IS NULL),
  CHECK (cardinality(resource_ids) <= 64 AND array_position(resource_ids, NULL) IS NULL)
);

CREATE INDEX task_submission_sources_task_idx ON task_submission_sources(task_id, owner_id);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_submission_sources) THEN
    RAISE EXCEPTION 'cannot remove Task source identities while they are in use';
  END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX task_submission_sources_task_idx;
DROP TABLE task_submission_sources;
