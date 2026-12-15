-- +goose Up
CREATE TABLE task_active_time_intervals (
  task_id       text NOT NULL,
  owner_id      text NOT NULL,
  lease_version bigint NOT NULL CHECK (lease_version > 0),
  attempt_id    text NOT NULL CHECK (attempt_id = 'lease:' || lease_version::text),
  started_at    timestamptz NOT NULL,
  ended_at      timestamptz,
  created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, lease_version, attempt_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  CHECK (ended_at IS NULL OR ended_at >= started_at)
);

CREATE INDEX task_active_time_intervals_open
  ON task_active_time_intervals(task_id, lease_version)
  WHERE ended_at IS NULL;

-- Close the backfill-to-runtime-transition race with an in-flight Task write.
LOCK TABLE tasks IN SHARE ROW EXCLUSIVE MODE;

-- Preserve active attempts that were already in progress when this migration
-- is applied. Their lease version is the stable attempt identity used by T27.
WITH migration_clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
INSERT INTO task_active_time_intervals (
  task_id, owner_id, lease_version, attempt_id, started_at, ended_at
)
SELECT t.id, t.owner_id, t.lease_version, 'lease:' || t.lease_version::text,
       t.active_time_attempt_started_at,
       CASE WHEN t.status='running' AND t.lease_expires_at > migration_clock.now THEN NULL
            ELSE GREATEST(t.active_time_attempt_started_at,
                          LEAST(migration_clock.now, COALESCE(t.lease_expires_at, migration_clock.now)))
       END
FROM tasks t
CROSS JOIN migration_clock
WHERE t.active_time_attempt_started_at IS NOT NULL AND t.lease_version > 0
ON CONFLICT (task_id, lease_version, attempt_id) DO NOTHING;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_active_time_intervals) THEN
    RAISE EXCEPTION 'cannot roll back persisted Task active-time interval facts';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX task_active_time_intervals_open;
DROP TABLE task_active_time_intervals;
