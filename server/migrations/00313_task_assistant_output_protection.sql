-- Keep exact assistant output only in the authenticated application ciphertext
-- table. User-facing Task/message/snapshot columns hold redacted projections.
-- +goose Up
ALTER TABLE conversation_result_sources ADD COLUMN content_protected boolean NOT NULL DEFAULT false;

CREATE TABLE task_assistant_output_records (
  task_id             text NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  owner_id            text NOT NULL,
  conversation_id     text NOT NULL,
  output_kind         text NOT NULL CHECK (output_kind IN ('task_result','assistant_message','assistant_snapshot')),
  object_id           text NOT NULL DEFAULT '',
  turn_id             text NOT NULL DEFAULT '',
  task_revision       bigint NOT NULL CHECK (task_revision >= 0),
  state               text NOT NULL DEFAULT 'sealed_v2' CHECK (state IN ('sealed_v2','expired_v1')),
  output_ciphertext   bytea NOT NULL,
  output_sha256       bytea NOT NULL CHECK (octet_length(output_sha256) = 32),
  projection_sha256   bytea NOT NULL CHECK (octet_length(projection_sha256) = 32),
  cleanup_deferred    boolean NOT NULL DEFAULT false,
  created_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, output_kind, object_id, task_revision),
  FOREIGN KEY (task_id,owner_id,conversation_id) REFERENCES tasks(id,owner_id,conversation_id) ON DELETE CASCADE,
  CHECK (turn_id='' OR turn_id ~ '^s[a-z0-9]{7}$'),
  CHECK (
    (output_kind='task_result' AND object_id='') OR
    (output_kind IN ('assistant_message','assistant_snapshot') AND object_id ~ '^m[a-z0-9]{7}$')
  ),
  CHECK (
    (state='sealed_v2' AND octet_length(output_ciphertext) BETWEEN 64 AND 2097216) OR
    (state='expired_v1' AND octet_length(output_ciphertext)=96)
  )
);

CREATE INDEX task_assistant_output_records_task ON task_assistant_output_records(task_id, updated_at DESC);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_assistant_output_records) THEN
    RAISE EXCEPTION 'cannot remove protected Task assistant output records';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX task_assistant_output_records_task;
DROP TABLE task_assistant_output_records;
ALTER TABLE conversation_result_sources DROP COLUMN content_protected;
