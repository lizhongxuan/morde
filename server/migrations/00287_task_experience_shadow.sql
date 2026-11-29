-- +goose Up
-- Reference-only catalogue for explicitly opted-in offline task experience.
-- No method, result, conversation body, or model output is copied here.
CREATE TABLE task_experience_shadow (
  task_id text NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  message_id text NOT NULL REFERENCES conversation_messages(id) ON DELETE CASCADE,
  claim_id text NOT NULL CHECK (octet_length(claim_id) BETWEEN 1 AND 120),
  task_revision bigint NOT NULL CHECK (task_revision >= 0),
  result_sequence bigint NOT NULL CHECK (result_sequence > 0),
  result_sha256 text NOT NULL CHECK (result_sha256 ~ '^[0-9a-f]{64}$'),
  expires_at timestamptz NOT NULL,
  version bigint NOT NULL DEFAULT 1 CHECK (version IN (1, 2)),
  state text NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'revoked', 'superseded')),
  PRIMARY KEY (task_id, task_revision, result_sequence, claim_id),
  CHECK ((state = 'active' AND version = 1) OR (state <> 'active' AND version = 2))
);

-- +goose Down
DROP TABLE task_experience_shadow;
