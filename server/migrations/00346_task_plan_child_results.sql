-- +goose Up
-- A verified child result remains in the existing encrypted checkpoint. This
-- row records only the exact identity and digest that the Worker read back.
CREATE TABLE task_plan_node_child_results (
  attempt_id         text NOT NULL REFERENCES task_plan_node_attempts(attempt_id) ON DELETE CASCADE,
  task_id            text NOT NULL,
  child_session_id   text NOT NULL,
  checkpoint_through bigint NOT NULL CHECK (checkpoint_through >= 0),
  checkpoint_digest  bytea NOT NULL CHECK (octet_length(checkpoint_digest) = 32),
  result_bytes       bigint NOT NULL CHECK (result_bytes BETWEEN 1 AND 1048576),
  result_sha256      bytea NOT NULL CHECK (octet_length(result_sha256) = 32),
  created_at         timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (attempt_id, child_session_id),
  FOREIGN KEY (task_id, child_session_id) REFERENCES task_agent_sessions(task_id, session_id) ON DELETE CASCADE
);

CREATE TABLE task_plan_node_attempt_text_outputs (
  attempt_id       text NOT NULL REFERENCES task_plan_node_attempts(attempt_id) ON DELETE CASCADE,
  output_index     smallint NOT NULL CHECK (output_index >= 0),
  child_session_id text NOT NULL,
  result_sha256    bytea NOT NULL CHECK (octet_length(result_sha256) = 32),
  PRIMARY KEY (attempt_id, output_index),
  FOREIGN KEY (attempt_id, child_session_id) REFERENCES task_plan_node_child_results(attempt_id, child_session_id)
);

ALTER TABLE task_plan_node_settlement_rejections ADD COLUMN output_references jsonb NOT NULL DEFAULT '[]'::jsonb
  CHECK (jsonb_typeof(output_references) = 'array');

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_plan_node_child_results) OR EXISTS (SELECT 1 FROM task_plan_node_attempt_text_outputs)
     OR EXISTS (SELECT 1 FROM task_plan_node_settlement_rejections WHERE output_references <> '[]'::jsonb) THEN
    RAISE EXCEPTION 'cannot discard task plan child result evidence';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE task_plan_node_settlement_rejections DROP COLUMN output_references;
DROP TABLE task_plan_node_attempt_text_outputs;
DROP TABLE task_plan_node_child_results;
