-- +goose Up
-- Keep the Task and its evidence intact when a privacy-blocked conversation
-- prevents an already completed or in-flight result from being delivered.
ALTER TABLE tasks ADD COLUMN conversation_delivery_blocked_reason text;
ALTER TABLE tasks ADD CONSTRAINT tasks_conversation_delivery_blocked_reason_check
  CHECK (conversation_delivery_blocked_reason IS NULL OR conversation_delivery_blocked_reason='privacy_context_blocked');

ALTER TABLE task_terminal_delivery_outbox ADD COLUMN blocked_reason text;
ALTER TABLE task_terminal_delivery_outbox ADD CONSTRAINT task_terminal_delivery_blocked_reason_check
  CHECK (blocked_reason IS NULL OR (blocked_reason='privacy_context_blocked' AND state='invalidated'));

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM tasks WHERE conversation_delivery_blocked_reason IS NOT NULL)
     OR EXISTS (SELECT 1 FROM task_terminal_delivery_outbox WHERE blocked_reason IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot discard recorded privacy-blocked Task delivery facts';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE task_terminal_delivery_outbox DROP CONSTRAINT task_terminal_delivery_blocked_reason_check;
ALTER TABLE task_terminal_delivery_outbox DROP COLUMN blocked_reason;
ALTER TABLE tasks DROP CONSTRAINT tasks_conversation_delivery_blocked_reason_check;
ALTER TABLE tasks DROP COLUMN conversation_delivery_blocked_reason;
