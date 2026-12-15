-- Persist the session credential that last authorized a background event
-- trigger. Existing triggers require an explicit update/enable before they can
-- create Tasks under this authorization contract.
-- +goose Up
ALTER TABLE event_triggers
  ADD COLUMN authorization_token_id text NOT NULL DEFAULT '',
  ADD CONSTRAINT event_triggers_authorization_token_id_check
    CHECK (authorization_token_id = '' OR authorization_token_id ~ '^t[a-z0-9]{7}$');

-- A post_only delivery is reconciled by receipt without starting a Task.
ALTER TABLE event_trigger_delivery_outbox
  ADD COLUMN result_message_id text UNIQUE REFERENCES conversation_messages(id) ON DELETE RESTRICT;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM event_trigger_delivery_outbox WHERE result_message_id IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot remove event trigger post_only delivery receipts';
  END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE event_trigger_delivery_outbox DROP COLUMN result_message_id;
ALTER TABLE event_triggers DROP CONSTRAINT event_triggers_authorization_token_id_check;
ALTER TABLE event_triggers DROP COLUMN authorization_token_id;
