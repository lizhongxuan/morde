-- +goose Up
ALTER TABLE tasks ADD COLUMN active_time_accounted_until timestamptz;
ALTER TABLE tasks ADD COLUMN active_time_attempt_started_at timestamptz;

-- Existing workers did not record active time. Start accounting at migration
-- time for their still-valid lease, rather than charging historical runtime.
WITH migration_clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
UPDATE tasks
SET active_time_accounted_until=LEAST(migration_clock.now, lease_expires_at),
    active_time_attempt_started_at=LEAST(migration_clock.now, lease_expires_at)
FROM migration_clock
WHERE status='running' AND lease_owner<>'' AND lease_expires_at IS NOT NULL;

-- +goose Down
ALTER TABLE tasks DROP COLUMN active_time_attempt_started_at;
ALTER TABLE tasks DROP COLUMN active_time_accounted_until;
