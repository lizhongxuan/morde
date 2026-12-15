-- A fork is a new conversation with an immutable source boundary. Assistant
-- text copied from protected Task outputs remains encrypted in the branch.
-- +goose Up
CREATE TABLE conversation_forks (
  branch_conversation_id text PRIMARY KEY,
  branch_owner_id text NOT NULL,
  project_id text REFERENCES projects(id) ON DELETE RESTRICT,
  source_conversation_id text NOT NULL,
  source_owner_id text NOT NULL,
  source_message_id text NOT NULL,
  source_variant_group_id text NOT NULL,
  source_variant_version bigint NOT NULL CHECK (source_variant_version >= 1),
  source_message_sequence bigint NOT NULL CHECK (source_message_sequence >= 1),
  copied_message_count integer NOT NULL CHECK (copied_message_count >= 1),
  context_truncated boolean NOT NULL DEFAULT false,
  created_by text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (branch_conversation_id, branch_owner_id)
    REFERENCES conversations(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (source_conversation_id, source_owner_id)
    REFERENCES conversations(id, owner_id) ON DELETE RESTRICT,
  FOREIGN KEY (source_message_id, source_owner_id, source_conversation_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id) ON DELETE RESTRICT,
  FOREIGN KEY (source_variant_group_id, source_owner_id, source_conversation_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id) ON DELETE RESTRICT,
  CHECK (branch_owner_id = created_by),
  CHECK (
    (project_id IS NULL AND branch_owner_id = source_owner_id) OR
    (project_id IS NOT NULL AND project_id ~ '^j[a-z0-9]{7}$')
  )
);

CREATE INDEX conversation_forks_source
  ON conversation_forks(source_conversation_id, source_message_sequence DESC);

CREATE TABLE conversation_fork_message_contents (
  branch_message_id text PRIMARY KEY,
  branch_owner_id text NOT NULL,
  branch_conversation_id text NOT NULL,
  source_message_id text NOT NULL CHECK (source_message_id ~ '^m[a-z0-9]{7}$'),
  source_sequence bigint NOT NULL CHECK (source_sequence >= 1),
  source_variant_group_id text NOT NULL CHECK (source_variant_group_id ~ '^m[a-z0-9]{7}$'),
  source_variant_version bigint NOT NULL CHECK (source_variant_version >= 1),
  output_ciphertext bytea NOT NULL CHECK (octet_length(output_ciphertext) BETWEEN 29 AND 2097216),
  output_sha256 bytea NOT NULL CHECK (octet_length(output_sha256) = 32),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (branch_message_id, branch_owner_id, branch_conversation_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id) ON DELETE CASCADE,
  FOREIGN KEY (branch_conversation_id, branch_owner_id)
    REFERENCES conversations(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (branch_conversation_id)
    REFERENCES conversation_forks(branch_conversation_id) ON DELETE CASCADE
);

CREATE INDEX conversation_fork_message_contents_conversation
  ON conversation_fork_message_contents(branch_owner_id, branch_conversation_id, source_sequence);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_forks) OR EXISTS (SELECT 1 FROM conversation_fork_message_contents) THEN
    RAISE EXCEPTION 'cannot remove conversation fork records after use';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX conversation_fork_message_contents_conversation;
DROP TABLE conversation_fork_message_contents;
DROP INDEX conversation_forks_source;
DROP TABLE conversation_forks;
