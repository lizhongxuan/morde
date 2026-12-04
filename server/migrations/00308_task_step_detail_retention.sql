-- +goose Up
-- Historical reads remain in audit_logs. New reads update this timestamp in
-- the same transaction as their audit so cleanup can fence concurrent reads.
ALTER TABLE task_step_details ADD COLUMN last_read_at timestamptz,
  ADD COLUMN cleanup_deferred_until timestamptz;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_step_details WHERE last_read_at IS NOT NULL OR cleanup_deferred_until IS NOT NULL)
     OR EXISTS (SELECT 1 FROM task_steps WHERE detail_state='expired') THEN
    RAISE EXCEPTION 'cannot remove task step detail retention while read or expiry state exists';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE task_step_details DROP COLUMN cleanup_deferred_until, DROP COLUMN last_read_at;
