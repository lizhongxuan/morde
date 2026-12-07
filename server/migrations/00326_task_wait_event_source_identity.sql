-- +goose Up
CREATE TABLE task_wait_event_sources (
  owner_id                 text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  source_kind              text NOT NULL CHECK (source_kind IN ('webhook', 'app', 'monitor', 'schedule')),
  source_id                text NOT NULL CHECK (source_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$'),
  authorization_version    bigint NOT NULL CHECK (authorization_version > 0),
  enabled                  boolean NOT NULL,
  updated_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (owner_id, source_kind, source_id)
);

ALTER TABLE task_external_wait_events
  ADD COLUMN owner_id text,
  ADD COLUMN task_authorization_version bigint,
  ADD COLUMN source_kind text,
  ADD COLUMN source_id text,
  ADD COLUMN source_authorization_version bigint;

UPDATE task_external_wait_events e
SET owner_id=w.owner_id,
    task_authorization_version=w.authorization_version,
    source_kind='legacy',
    source_id='legacy',
    source_authorization_version=1
FROM task_external_waits w
WHERE w.task_id=e.task_id AND w.task_revision=e.task_revision AND w.wait_seq=e.wait_seq;

ALTER TABLE task_external_wait_events
  ALTER COLUMN owner_id SET NOT NULL,
  ALTER COLUMN task_authorization_version SET NOT NULL,
  ALTER COLUMN source_kind SET NOT NULL,
  ALTER COLUMN source_id SET NOT NULL,
  ALTER COLUMN source_authorization_version SET NOT NULL,
  ADD CONSTRAINT task_external_wait_events_owner_fk
    FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  ADD CONSTRAINT task_external_wait_events_auth_version_check
    CHECK (task_authorization_version > 0 AND source_authorization_version > 0),
  ADD CONSTRAINT task_external_wait_events_source_kind_check
    CHECK (source_kind IN ('legacy', 'webhook', 'app', 'monitor', 'schedule')),
  ADD CONSTRAINT task_external_wait_events_source_id_check
    CHECK (source_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$');

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_external_wait_events WHERE source_kind <> 'legacy') THEN
    RAISE EXCEPTION 'cannot remove external Task wait event source identity';
  END IF;
  IF EXISTS (SELECT 1 FROM task_wait_event_sources) THEN
    RAISE EXCEPTION 'cannot remove Task wait event source authorizations';
  END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE task_external_wait_events
  DROP CONSTRAINT task_external_wait_events_source_id_check,
  DROP CONSTRAINT task_external_wait_events_source_kind_check,
  DROP CONSTRAINT task_external_wait_events_auth_version_check,
  DROP CONSTRAINT task_external_wait_events_owner_fk,
  DROP COLUMN source_authorization_version,
  DROP COLUMN source_id,
  DROP COLUMN source_kind,
  DROP COLUMN task_authorization_version,
  DROP COLUMN owner_id;
DROP TABLE task_wait_event_sources;
