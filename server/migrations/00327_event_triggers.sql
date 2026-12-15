-- +goose Up
CREATE TABLE event_triggers (
  id                     text PRIMARY KEY CHECK (id ~ '^e[a-z0-9]{7}$'),
  owner_id               text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  idempotency_key        text NOT NULL CHECK (idempotency_key ~ '^o[a-z0-9]{7}$'),
  name                   text NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
  target_conversation_id text NOT NULL,
  event_types            text[] NOT NULL CHECK (cardinality(event_types) BETWEEN 1 AND 32),
  action                 text NOT NULL CHECK (action IN ('create_task', 'wake_wait', 'post_only')),
  action_event_type      text NOT NULL DEFAULT '',
  instruction            text NOT NULL CHECK (length(instruction) BETWEEN 1 AND 8000),
  allowed_tools          text[] NOT NULL DEFAULT '{}',
  resource_ids           text[] NOT NULL DEFAULT '{}',
  enabled                boolean NOT NULL DEFAULT false,
  revision               bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
  secret_cipher          bytea,
  secret_version         bigint NOT NULL DEFAULT 0 CHECK (secret_version >= 0),
  expires_at             timestamptz,
  deleted_at             timestamptz,
  created_at             timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at             timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (id, owner_id),
  UNIQUE (owner_id, idempotency_key),
  FOREIGN KEY (target_conversation_id, owner_id) REFERENCES conversations(id, owner_id),
  CHECK (array_position(event_types, NULL) IS NULL),
  CHECK (cardinality(allowed_tools) <= 64 AND array_position(allowed_tools, NULL) IS NULL),
  CHECK (cardinality(resource_ids) <= 64 AND array_position(resource_ids, NULL) IS NULL),
  CHECK (
    (action = 'wake_wait' AND action_event_type ~ '^[a-z][a-z0-9_]{0,63}$') OR
    (action <> 'wake_wait' AND action_event_type = '')
  ),
  CHECK (
    (secret_cipher IS NULL AND secret_version = 0 AND enabled = false) OR
    (secret_cipher IS NOT NULL AND octet_length(secret_cipher) BETWEEN 60 AND 4124 AND secret_version > 0)
  ),
  CHECK (deleted_at IS NULL OR (enabled = false AND secret_cipher IS NULL AND secret_version = 0))
);

CREATE UNIQUE INDEX event_triggers_owner_name_active_idx ON event_triggers(owner_id, lower(name)) WHERE deleted_at IS NULL;
CREATE INDEX event_triggers_owner_updated_idx ON event_triggers(owner_id, updated_at DESC, id) WHERE deleted_at IS NULL;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM event_triggers) OR
     EXISTS (SELECT 1 FROM task_wait_event_sources WHERE source_kind = 'webhook') OR
     EXISTS (SELECT 1 FROM task_external_wait_events WHERE source_kind = 'webhook') THEN
    RAISE EXCEPTION 'cannot remove event trigger configuration or authorization history';
  END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX event_triggers_owner_updated_idx;
DROP INDEX event_triggers_owner_name_active_idx;
DROP TABLE event_triggers;
