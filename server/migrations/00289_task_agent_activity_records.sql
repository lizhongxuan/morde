-- +goose Up
ALTER TABLE task_agent_sessions
  ADD COLUMN display_name text NOT NULL DEFAULT 'MAIN',
  ADD COLUMN result_bytes bigint,
  ADD COLUMN result_sha256 bytea,
  ADD CONSTRAINT task_agent_sessions_result_reference_pair CHECK (
    (result_bytes IS NULL AND result_sha256 IS NULL)
    OR (result_bytes IS NOT NULL AND result_bytes BETWEEN 1 AND 1048576 AND
        result_sha256 IS NOT NULL AND octet_length(result_sha256) = 32)
  );

WITH ranked_children AS (
  SELECT session.task_id, session.session_id,
         row_number() OVER (PARTITION BY session.task_id ORDER BY step.sequence, session.session_id) AS display_order
  FROM task_agent_sessions session
  JOIN task_steps step ON step.task_id=session.task_id AND step.id=session.step_id
  WHERE session.parent_session_id IS NOT NULL
)
UPDATE task_agent_sessions session
SET display_name='SUBAGENT ' || lpad(ranked_children.display_order::text, 2, '0')
FROM ranked_children
WHERE session.task_id=ranked_children.task_id AND session.session_id=ranked_children.session_id;

CREATE UNIQUE INDEX task_agent_sessions_display_name_idx
  ON task_agent_sessions(task_id, display_name)
  WHERE display_name ~ '^SUBAGENT [0-9]{2}$';

ALTER TABLE task_steps
  ADD COLUMN summary_truncated boolean NOT NULL DEFAULT false;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_agent_sessions WHERE result_bytes IS NOT NULL OR result_sha256 IS NOT NULL)
     OR EXISTS (SELECT 1 FROM task_steps WHERE summary_truncated) THEN
    RAISE EXCEPTION 'cannot discard persisted child result references or truncation evidence';
  END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE task_steps DROP COLUMN summary_truncated;
DROP INDEX task_agent_sessions_display_name_idx;
ALTER TABLE task_agent_sessions
  DROP CONSTRAINT task_agent_sessions_result_reference_pair,
  DROP COLUMN result_sha256,
  DROP COLUMN result_bytes,
  DROP COLUMN display_name;
