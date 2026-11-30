-- +goose Up
-- Preserve an explicit causal link when a routed message creates a new Task
-- after its immediately preceding Task has already reached a terminal state.
ALTER TABLE tasks
  ADD CONSTRAINT tasks_id_owner_initiator_conversation_unique
    UNIQUE (id, owner_id, initiator_id, conversation_id);

ALTER TABLE conversation_messages
  ADD CONSTRAINT conversation_messages_id_actor_scope_task_unique
    UNIQUE (id, owner_id, actor_id, conversation_id, task_id);

CREATE TABLE task_followup_links (
  source_message_id text PRIMARY KEY,
  owner_id text NOT NULL,
  initiator_id text NOT NULL,
  conversation_id text NOT NULL,
  previous_task_id text NOT NULL,
  followup_task_id text NOT NULL UNIQUE,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CHECK (previous_task_id <> followup_task_id),
  FOREIGN KEY (source_message_id, owner_id, initiator_id, conversation_id, followup_task_id)
    REFERENCES conversation_messages(id, owner_id, actor_id, conversation_id, task_id) ON DELETE RESTRICT,
  FOREIGN KEY (previous_task_id, owner_id, initiator_id, conversation_id)
    REFERENCES tasks(id, owner_id, initiator_id, conversation_id) ON DELETE RESTRICT,
  FOREIGN KEY (followup_task_id, owner_id, initiator_id, conversation_id)
    REFERENCES tasks(id, owner_id, initiator_id, conversation_id) ON DELETE RESTRICT
);

CREATE INDEX task_followup_links_previous_task
  ON task_followup_links(previous_task_id, created_at, source_message_id);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_followup_links) THEN
    RAISE EXCEPTION 'cannot remove persisted Task follow-up associations';
  END IF;
END $$;
-- +goose StatementEnd

DROP INDEX task_followup_links_previous_task;
DROP TABLE task_followup_links;
ALTER TABLE conversation_messages DROP CONSTRAINT conversation_messages_id_actor_scope_task_unique;
ALTER TABLE tasks DROP CONSTRAINT tasks_id_owner_initiator_conversation_unique;
