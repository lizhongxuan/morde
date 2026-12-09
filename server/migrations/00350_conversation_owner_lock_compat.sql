-- +goose Up
-- Conversation insertion must still serialize with selecting an account's
-- main conversation. NO KEY UPDATE has that property while remaining
-- compatible with KEY SHARE held by prior foreign-key inserts, such as the
-- idempotency receipt. FOR UPDATE caused concurrent receipts to deadlock
-- when both transactions subsequently tried to insert a conversation.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION lock_conversation_owner_before_insert() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  PERFORM id FROM users WHERE id = NEW.owner_id FOR NO KEY UPDATE;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Restore the previous serialization contract when this migration is removed.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION lock_conversation_owner_before_insert() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  PERFORM id FROM users WHERE id = NEW.owner_id FOR UPDATE;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd
