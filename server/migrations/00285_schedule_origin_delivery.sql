-- +goose Up
-- This is a delivery address, never an input or execution context. Existing
-- schedules and schedules created without the explicit opt-in remain isolated.
ALTER TABLE schedules ADD COLUMN origin_conversation_id text NOT NULL DEFAULT ''
  CHECK (origin_conversation_id = '' OR origin_conversation_id ~ '^c[a-z0-9]{7}$');

CREATE INDEX schedules_origin_delivery_enabled ON schedules(id,owner_id) WHERE origin_conversation_id<>'';

CREATE TABLE schedule_origin_delivery_receipts (
  run_id text PRIMARY KEY REFERENCES schedule_runs(id) ON DELETE CASCADE,
  origin_message_id text UNIQUE,
  recorded_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

-- +goose Down
DROP TABLE schedule_origin_delivery_receipts;
DROP INDEX schedules_origin_delivery_enabled;
ALTER TABLE schedules DROP COLUMN origin_conversation_id;
