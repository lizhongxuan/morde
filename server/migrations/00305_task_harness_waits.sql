-- +goose Up
-- Persistent Harness waits (design section 7.4, TODO S03). One row is one
-- wait generation of one Task revision: (task_id, task_revision, wait_seq).
-- A Task holds at most one waiting generation at a time; registering a new
-- wait supersedes the previous one. The due index lets a worker reclaim a
-- wait by its earliest wakeable time without any client heartbeat.
CREATE TABLE task_harness_waits (
  task_id                     text NOT NULL,
  task_owner_id               text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  task_revision               bigint NOT NULL CHECK (task_revision >= 0),
  wait_seq                    bigint NOT NULL CHECK (wait_seq > 0),
  reason                      text NOT NULL CHECK (length(reason) BETWEEN 1 AND 256),
  external_ref                text NOT NULL DEFAULT '' CHECK (length(external_ref) <= 512),
  wake_event_kind             text NOT NULL DEFAULT '' CHECK (length(wake_event_kind) <= 128),
  next_check_at               timestamptz NOT NULL,
  deadline_at                 timestamptz,
  on_expiry                   text NOT NULL CHECK (on_expiry IN ('deliver_partial', 'keep_waiting', 'fail')),
  checkpoint_ref              text NOT NULL CHECK (length(checkpoint_ref) BETWEEN 1 AND 256),
  binding_digest              bytea CHECK (binding_digest IS NULL OR octet_length(binding_digest) = 32),
  lease_owner                 text NOT NULL CHECK (length(lease_owner) BETWEEN 1 AND 128),
  lease_version               bigint NOT NULL CHECK (lease_version > 0),
  state                       text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'consumed', 'expired', 'superseded')),
  consumed_via                text NOT NULL DEFAULT '' CHECK (consumed_via IN ('', 'due', 'event')),
  consumed_event_id           text NOT NULL DEFAULT '' CHECK (length(consumed_event_id) <= 256),
  consumed_at                 timestamptz,
  created_at                  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at                  timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, task_revision, wait_seq),
  FOREIGN KEY (task_id, task_owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  CHECK (deadline_at IS NULL OR deadline_at > next_check_at),
  CHECK (state <> 'consumed' OR consumed_at IS NOT NULL),
  CHECK ((consumed_via = 'event') = (consumed_event_id <> '')),
  CHECK (consumed_via <> '' OR state <> 'consumed' OR consumed_event_id = '')
);

-- At most one active wait generation per Task, so a stale generation can
-- never be claimed after a newer wait superseded it.
CREATE UNIQUE INDEX task_harness_waits_one_active
  ON task_harness_waits(task_id) WHERE state = 'waiting';

-- Due scan: earliest wakeable time first. The deadline arm lets a wait
-- whose deadline passed but whose re-check time has not come yet be
-- reclaimed so its pre-stored expiry policy applies on resume.
CREATE INDEX task_harness_waits_due_idx
  ON task_harness_waits(next_check_at, task_id, task_revision, wait_seq)
  WHERE state = 'waiting';

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_harness_waits) THEN
    RAISE EXCEPTION 'cannot roll back while harness waits exist';
  END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX task_harness_waits_due_idx;
DROP INDEX task_harness_waits_one_active;
DROP TABLE task_harness_waits;
