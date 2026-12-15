-- +goose Up
CREATE TABLE task_agent_child_messages (
  task_id                 text NOT NULL,
  owner_id                text NOT NULL,
  task_revision            bigint NOT NULL CHECK (task_revision >= 0),
  conversation_id          text NOT NULL,
  agent_instance_id        text NOT NULL CHECK (agent_instance_id <> ''),
  agent_generation         bigint NOT NULL CHECK (agent_generation > 0),
  authorization_version    bigint NOT NULL CHECK (authorization_version > 0),
  parent_session_id        text NOT NULL,
  child_session_id         text NOT NULL,
  operation_key            text NOT NULL CHECK (length(operation_key) BETWEEN 1 AND 512),
  message_id               text NOT NULL CHECK (length(message_id) = 8),
  ciphertext               bytea NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 32832),
  content_sha256           bytea NOT NULL CHECK (octet_length(content_sha256) = 32),
  state                    text NOT NULL CHECK (state IN ('pending', 'delivering', 'applied', 'unknown')),
  claim_agent_generation   bigint CHECK (claim_agent_generation IS NULL OR claim_agent_generation > 0),
  claim_lease_version      bigint CHECK (claim_lease_version IS NULL OR claim_lease_version > 0),
  checkpoint_sequence      bigint NOT NULL DEFAULT -1,
  checkpoint_through_seq   bigint NOT NULL DEFAULT -1,
  checkpoint_digest        bytea,
  created_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, parent_session_id, operation_key),
  UNIQUE (task_id, child_session_id, message_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, parent_session_id) REFERENCES task_agent_sessions(task_id, session_id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, child_session_id) REFERENCES task_agent_sessions(task_id, session_id) ON DELETE CASCADE,
  CHECK (parent_session_id <> child_session_id),
  CHECK ((claim_agent_generation IS NULL) = (claim_lease_version IS NULL)),
  CHECK (
    (state = 'applied' AND checkpoint_sequence >= 0 AND checkpoint_through_seq >= checkpoint_sequence
      AND checkpoint_digest IS NOT NULL AND octet_length(checkpoint_digest) = 32
      AND claim_agent_generation IS NOT NULL)
    OR
    (state <> 'applied' AND checkpoint_sequence = -1 AND checkpoint_through_seq = -1 AND checkpoint_digest IS NULL)
  )
);

CREATE INDEX task_agent_child_messages_pending
  ON task_agent_child_messages(task_id, parent_session_id, created_at)
  WHERE state IN ('pending', 'delivering');

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_agent_child_messages) THEN
    RAISE EXCEPTION 'cannot remove durable child message delivery receipts';
  END IF;
END $$;
-- +goose StatementEnd

DROP INDEX task_agent_child_messages_pending;
DROP TABLE task_agent_child_messages;
