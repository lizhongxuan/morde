-- +goose Up
-- A candidate token is bound to the actual accepted Turn and DSH session.
-- It represents a complete, server-computed live set, not model-supplied IDs.
CREATE TABLE conversation_task_candidate_snapshots (
  snapshot_id text PRIMARY KEY CHECK (snapshot_id ~ '^cands_[a-f0-9]{32}$'),
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  message_id text NOT NULL,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  conversation_id text NOT NULL,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  candidate_digest bytea NOT NULL CHECK (octet_length(candidate_digest) = 32),
  candidate_count integer NOT NULL CHECK (candidate_count >= 0),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (snapshot_id, message_id, session_id),
  UNIQUE (message_id, session_id, authorization_version, candidate_digest),
  FOREIGN KEY (message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT
);

-- A Task created from a main-Agent tool call stays queued until the Turn's
-- checkpoint and dispatched operations have been reconciled. The Task and
-- this record must be inserted in the same transaction as the dispatch fence.
CREATE TABLE conversation_task_handoffs (
  message_id text NOT NULL,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  conversation_id text NOT NULL,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  call_id text NOT NULL CHECK (length(call_id) BETWEEN 1 AND 256),
  task_id text NOT NULL UNIQUE,
  candidate_snapshot_id text NOT NULL,
  candidate_snapshot_digest bytea NOT NULL CHECK (octet_length(candidate_snapshot_digest) = 32),
  task_revision bigint NOT NULL CHECK (task_revision >= 0),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  checkpoint_through_sequence bigint NOT NULL CHECK (checkpoint_through_sequence BETWEEN 0 AND 9007199254740991),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (message_id, session_id, call_id),
  FOREIGN KEY (message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT,
  FOREIGN KEY (message_id, session_id, call_id)
    REFERENCES conversation_main_agent_tool_calls(message_id, session_id, call_id) ON DELETE RESTRICT,
  FOREIGN KEY (candidate_snapshot_id, message_id, session_id)
    REFERENCES conversation_task_candidate_snapshots(snapshot_id, message_id, session_id) ON DELETE RESTRICT,
  FOREIGN KEY (task_id, owner_id, conversation_id)
    REFERENCES tasks(id, owner_id, conversation_id) ON DELETE RESTRICT
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_task_handoffs) OR
     EXISTS (SELECT 1 FROM conversation_task_candidate_snapshots) THEN
    RAISE EXCEPTION 'cannot remove persisted conversation task handoff evidence';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE conversation_task_handoffs;
DROP TABLE conversation_task_candidate_snapshots;
