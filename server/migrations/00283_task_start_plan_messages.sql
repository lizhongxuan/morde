-- A task-start plan is a durable assistant message with explicit semantics.
-- Clients that have not negotiated this message kind receive a compatibility
-- projection that omits these rows.
-- +goose Up
ALTER TABLE conversation_messages
  ADD COLUMN message_kind text;

ALTER TABLE conversation_messages
  ADD CONSTRAINT conversation_messages_message_kind_check CHECK (
    message_kind IS NULL OR
    (message_kind = 'task_start_plan' AND role = 'assistant' AND task_id IS NOT NULL)
  );

-- +goose Down
ALTER TABLE conversation_messages
  DROP CONSTRAINT conversation_messages_message_kind_check,
  DROP COLUMN message_kind;
