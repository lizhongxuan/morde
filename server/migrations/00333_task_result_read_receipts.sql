-- A read receipt must be bound to the exact published final message. The
-- composite key lets PostgreSQL enforce that the stored digest and message
-- still identify the Task revision's publication slot.
-- +goose Up
ALTER TABLE task_outcome_publication_slots
  ADD CONSTRAINT task_outcome_publication_read_anchor_unique
    UNIQUE (task_id, task_revision, publication_kind, message_id, content_sha256);

CREATE TABLE conversation_result_read_receipts (
  actor_id       text NOT NULL,
  owner_id       text NOT NULL,
  task_id        text NOT NULL,
  conversation_id text NOT NULL,
  task_revision  bigint NOT NULL CHECK (task_revision >= 0),
  publication_kind text NOT NULL DEFAULT 'final' CHECK (publication_kind = 'final'),
  message_id     text NOT NULL,
  content_sha256 bytea NOT NULL CHECK (octet_length(content_sha256) = 32),
  read_at        timestamptz NOT NULL DEFAULT clock_timestamp(),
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

CREATE INDEX conversation_result_read_receipts_message
  ON conversation_result_read_receipts(message_id);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_result_read_receipts) THEN
    RAISE EXCEPTION 'cannot remove Task result read receipt history';
  END IF;
END $$;
-- +goose StatementEnd

DROP INDEX conversation_result_read_receipts_message;
DROP TABLE conversation_result_read_receipts;
ALTER TABLE task_outcome_publication_slots
  DROP CONSTRAINT task_outcome_publication_read_anchor_unique;
