-- +goose Up
-- A follow-up Schedule may create a run receipt without creating a second Task.
-- +goose StatementBegin
DO $$
DECLARE
  task_presence_constraint text;
BEGIN
  SELECT conname INTO task_presence_constraint
  FROM pg_constraint
  WHERE conrelid = 'schedule_runs'::regclass
    AND contype = 'c'
    AND pg_get_constraintdef(oid) ILIKE '%task_id IS NULL%'
    AND pg_get_constraintdef(oid) ILIKE '%task_id IS NOT NULL%'
    AND pg_get_constraintdef(oid) ILIKE '%skipped%'
    AND pg_get_constraintdef(oid) ILIKE '%missed%'
  LIMIT 1;
  IF task_presence_constraint IS NULL THEN
    RAISE EXCEPTION 'schedule run task presence constraint was not found';
  END IF;
  EXECUTE format('ALTER TABLE schedule_runs DROP CONSTRAINT %I', task_presence_constraint);
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  status_constraint text;
BEGIN
  SELECT conname INTO status_constraint
  FROM pg_constraint
  WHERE conrelid = 'schedule_runs'::regclass
    AND contype = 'c'
    AND pg_get_constraintdef(oid) ILIKE '%queued%'
    AND pg_get_constraintdef(oid) ILIKE '%waiting_user%'
    AND pg_get_constraintdef(oid) ILIKE '%cancelled%'
    AND pg_get_constraintdef(oid) ILIKE '%missed%'
    AND pg_get_constraintdef(oid) NOT ILIKE '%task_id%'
  LIMIT 1;
  IF status_constraint IS NULL THEN
    RAISE EXCEPTION 'schedule run status constraint was not found';
  END IF;
  EXECUTE format('ALTER TABLE schedule_runs DROP CONSTRAINT %I', status_constraint);
END
$$;
-- +goose StatementEnd

ALTER TABLE schedule_runs
  ADD CONSTRAINT schedule_runs_status_check CHECK (status IN (
    'queued', 'running', 'waiting_user', 'pausing', 'paused', 'stopping',
    'completed', 'failed', 'cancelled', 'skipped', 'missed',
    'followup_pending', 'followup_dispatched', 'followup_paused', 'followup_unknown'
  ));

ALTER TABLE schedule_runs
  ADD CONSTRAINT schedule_runs_task_presence_check CHECK (
    (status IN ('skipped', 'missed', 'followup_pending', 'followup_dispatched', 'followup_paused', 'followup_unknown') AND task_id IS NULL)
    OR (status NOT IN ('skipped', 'missed', 'followup_pending', 'followup_dispatched', 'followup_paused', 'followup_unknown') AND task_id IS NOT NULL)
  );

CREATE TABLE schedule_followups (
  schedule_id              text PRIMARY KEY,
  owner_id                 text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  conversation_id          text NOT NULL,
  task_id                  text NOT NULL,
  task_revision            bigint NOT NULL CHECK (task_revision >= 0),
  wait_sequence            bigint NOT NULL CHECK (wait_sequence > 0),
  event_type               text NOT NULL CHECK (event_type IN (
    'connector_state_changed', 'device_online', 'external_confirmation', 'resource_changed', 'workspace_changed'
  )),
  authorization_version    bigint NOT NULL CHECK (authorization_version > 0),
  enabled                  boolean NOT NULL,
  created_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (schedule_id, owner_id),
  UNIQUE (owner_id, task_id, task_revision, wait_sequence),
  FOREIGN KEY (schedule_id, owner_id) REFERENCES schedules(id, owner_id) ON DELETE CASCADE,
  CHECK (task_id ~ '^q[a-z0-9]{7}$')
);

CREATE TABLE schedule_followup_receipts (
  id                          text PRIMARY KEY CHECK (id ~ '^o[a-z0-9]{7}$'),
  run_id                      text NOT NULL UNIQUE REFERENCES schedule_runs(id) ON DELETE CASCADE,
  schedule_id                 text NOT NULL,
  owner_id                    text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  occurrence_key              text NOT NULL CHECK (occurrence_key <> ''),
  conversation_id             text NOT NULL,
  task_id                     text NOT NULL,
  task_revision               bigint NOT NULL CHECK (task_revision >= 0),
  wait_sequence               bigint NOT NULL CHECK (wait_sequence > 0),
  event_type                  text NOT NULL CHECK (event_type IN (
    'connector_state_changed', 'device_online', 'external_confirmation', 'resource_changed', 'workspace_changed'
  )),
  source_authorization_version bigint NOT NULL CHECK (source_authorization_version > 0),
  status                      text NOT NULL CHECK (status IN ('pending', 'dispatched', 'paused', 'unknown')),
  attempt                     integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
  failure_code                text NOT NULL DEFAULT '' CHECK (failure_code = '' OR failure_code ~ '^[a-z][a-z0-9_]{0,63}$'),
  next_attempt_at             timestamptz,
  lease_owner                 text NOT NULL DEFAULT '',
  lease_until                 timestamptz,
  created_at                  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at                  timestamptz NOT NULL DEFAULT clock_timestamp(),
  dispatched_at               timestamptz,
  UNIQUE (schedule_id, occurrence_key),
  FOREIGN KEY (schedule_id, owner_id) REFERENCES schedules(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (schedule_id, owner_id) REFERENCES schedule_followups(schedule_id, owner_id) ON DELETE CASCADE,
  CHECK (task_id ~ '^q[a-z0-9]{7}$'),
  CHECK ((status = 'pending' AND next_attempt_at IS NOT NULL) OR status <> 'pending'),
  CHECK ((lease_owner = '') = (lease_until IS NULL)),
  CHECK ((status = 'dispatched') = (dispatched_at IS NOT NULL))
);

CREATE INDEX schedule_followup_receipts_due
  ON schedule_followup_receipts(next_attempt_at, created_at, id)
  WHERE status = 'pending';

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM schedule_followup_receipts) OR EXISTS (SELECT 1 FROM schedule_followups) THEN
    RAISE EXCEPTION 'cannot remove Schedule follow-up authorization or receipt history';
  END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX schedule_followup_receipts_due;
DROP TABLE schedule_followup_receipts;
DROP TABLE schedule_followups;

ALTER TABLE schedule_runs DROP CONSTRAINT schedule_runs_task_presence_check;
ALTER TABLE schedule_runs DROP CONSTRAINT schedule_runs_status_check;
ALTER TABLE schedule_runs
  ADD CONSTRAINT schedule_runs_status_check CHECK (status IN (
    'queued', 'running', 'waiting_user', 'pausing', 'paused', 'stopping',
    'completed', 'failed', 'cancelled', 'skipped', 'missed'
  ));
ALTER TABLE schedule_runs
  ADD CONSTRAINT schedule_runs_task_presence_check CHECK (
    (status IN ('skipped', 'missed') AND task_id IS NULL)
    OR (status NOT IN ('skipped', 'missed') AND task_id IS NOT NULL)
  );
