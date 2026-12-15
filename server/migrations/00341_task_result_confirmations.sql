-- Persist the initiator's explicit acknowledgement of a final Task result.
-- Reading a result or applying its conversation message does not create this row.
-- +goose Up
CREATE TABLE conversation_result_confirmations (
  actor_id        text NOT NULL,
  owner_id        text NOT NULL,
  task_id         text NOT NULL,
  conversation_id text NOT NULL,
  task_revision   bigint NOT NULL CHECK (task_revision >= 0),
  publication_kind text NOT NULL DEFAULT 'final' CHECK (publication_kind = 'final'),
  message_id      text NOT NULL,
  content_sha256  bytea NOT NULL CHECK (octet_length(content_sha256) = 32),
  confirmed_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (actor_id, task_id, task_revision),
  FOREIGN KEY (task_id, owner_id, actor_id)
    REFERENCES tasks(id, owner_id, initiator_id) ON DELETE RESTRICT,
  FOREIGN KEY (task_id, owner_id, conversation_id)
    REFERENCES tasks(id, owner_id, conversation_id) ON DELETE RESTRICT,
  FOREIGN KEY (task_id, task_revision, publication_kind, message_id, content_sha256)
    REFERENCES task_outcome_publication_slots(task_id, task_revision, publication_kind, message_id, content_sha256)
    ON DELETE RESTRICT,
  FOREIGN KEY (message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT
);

CREATE INDEX conversation_result_confirmations_message
  ON conversation_result_confirmations(message_id);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_result_confirmations) THEN
    RAISE EXCEPTION 'cannot remove Task result confirmation history';
  END IF;
END $$;
-- +goose StatementEnd

DROP INDEX conversation_result_confirmations_message;
DROP TABLE conversation_result_confirmations;
