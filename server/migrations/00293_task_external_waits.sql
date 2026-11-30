-- +goose Up
CREATE TABLE task_external_waits (
  task_id                       text NOT NULL,
  owner_id                      text NOT NULL,
  task_revision                 bigint NOT NULL CHECK (task_revision >= 0),
  wait_seq                      bigint NOT NULL CHECK (wait_seq > 0),
  operation_key                 text NOT NULL CHECK (operation_key ~ '^o[a-z0-9]{7}$'),
  request_digest                bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  lease_owner                   text NOT NULL CHECK (length(lease_owner) BETWEEN 1 AND 255),
  lease_version                 bigint NOT NULL CHECK (lease_version > 0),
  authorization_version         bigint NOT NULL CHECK (authorization_version > 0),
  agent_instance_id             text NOT NULL CHECK (agent_instance_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  agent_generation              bigint NOT NULL CHECK (agent_generation > 0),
  agent_session_id              text NOT NULL CHECK (agent_session_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  checkpoint_through_sequence   bigint NOT NULL CHECK (checkpoint_through_sequence >= 0),
  checkpoint_digest             bytea NOT NULL CHECK (octet_length(checkpoint_digest) = 32),
  blocked_requirement_ids       text[] NOT NULL DEFAULT '{}',
  resource_ids                  text[] NOT NULL DEFAULT '{}',
  wake_event_types              text[] NOT NULL,
  recheck_at                    timestamptz,
  expires_at                    timestamptz NOT NULL,
  expiry_action                 text NOT NULL CHECK (expiry_action IN ('resume', 'pause')),
  state                         text NOT NULL CHECK (state IN ('prepared', 'active', 'ready', 'consumed', 'expired', 'superseded')),
  ready_at                      timestamptz,
  created_at                    timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at                    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, task_revision, wait_seq),
  UNIQUE (task_id, task_revision, operation_key),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  CHECK (cardinality(blocked_requirement_ids) <= 64),
  CHECK (cardinality(resource_ids) <= 64),
  CHECK (cardinality(wake_event_types) BETWEEN 1 AND 16),
  CHECK (cardinality(blocked_requirement_ids) > 0 OR cardinality(resource_ids) > 0),
  CHECK (array_position(wake_event_types, NULL) IS NULL),
  CHECK (expires_at > created_at),
  CHECK (recheck_at IS NULL OR recheck_at <= expires_at),
  CHECK ((state IN ('ready', 'consumed')) = (ready_at IS NOT NULL))
);

CREATE UNIQUE INDEX task_external_waits_one_current
  ON task_external_waits(task_id)
  WHERE state IN ('prepared', 'active', 'ready');
CREATE INDEX task_external_waits_due
  ON task_external_waits(recheck_at, expires_at, task_id, task_revision, wait_seq)
  WHERE state = 'active';

CREATE TABLE task_external_wait_events (
  task_id        text NOT NULL,
  task_revision  bigint NOT NULL,
  wait_seq       bigint NOT NULL,
  event_id       text NOT NULL CHECK (event_id ~ '^o[a-z0-9]{7}$'),
  event_type     text NOT NULL CHECK (event_type ~ '^[a-z][a-z0-9_]{0,63}$'),
  received_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, event_id),
  FOREIGN KEY (task_id, task_revision, wait_seq)
    REFERENCES task_external_waits(task_id, task_revision, wait_seq) ON DELETE CASCADE
);
CREATE INDEX task_external_wait_events_wait
  ON task_external_wait_events(task_id, task_revision, wait_seq, received_at);

ALTER TABLE tasks
  ADD CONSTRAINT tasks_external_wait_reason_check
  CHECK (waiting_reason NOT IN ('external_conditions', 'external_conditions_expired') OR status IN ('queued', 'paused'));

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_external_waits) OR EXISTS (SELECT 1 FROM task_external_wait_events) THEN
    RAISE EXCEPTION 'cannot remove durable Task wait history';
  END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE tasks DROP CONSTRAINT tasks_external_wait_reason_check;
DROP INDEX task_external_wait_events_wait;
DROP TABLE task_external_wait_events;
DROP INDEX task_external_waits_due;
DROP INDEX task_external_waits_one_current;
DROP TABLE task_external_waits;
