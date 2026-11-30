-- Keep a runtime call's durable wait identity stable across a lost checkpoint
-- and a new Task lease. Legacy wait rows remain readable with a NULL call_id.
-- +goose Up
ALTER TABLE task_external_waits
  ADD COLUMN call_id text,
  ADD CONSTRAINT task_external_waits_call_id_check
    CHECK (call_id IS NULL OR (octet_length(call_id) BETWEEN 1 AND 256 AND call_id ~ '^[A-Za-z0-9_-]+$'));

CREATE UNIQUE INDEX task_external_waits_call_identity
  ON task_external_waits(task_id, task_revision, call_id)
  WHERE call_id IS NOT NULL;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_external_waits WHERE call_id IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot remove durable Task wait call identities';
  END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX task_external_waits_call_identity;
ALTER TABLE task_external_waits
  DROP CONSTRAINT task_external_waits_call_id_check,
  DROP COLUMN call_id;
