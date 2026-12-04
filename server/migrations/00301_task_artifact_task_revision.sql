-- +goose Up
ALTER TABLE task_artifacts ADD COLUMN task_revision bigint;

UPDATE task_artifacts a
SET task_revision = COALESCE(
  (
    SELECT CASE
      WHEN e.payload->>'task_revision' ~ '^[0-9]+$' THEN (e.payload->>'task_revision')::bigint
    END
    FROM task_events e
    WHERE e.task_id=a.task_id AND e.event_type='task.artifact' AND e.payload->>'artifact_id'=a.id
    ORDER BY e.sequence DESC
    LIMIT 1
  ),
  (SELECT s.task_revision FROM task_steps s WHERE s.task_id=a.task_id AND s.id=a.step_id),
  (SELECT t.current_revision FROM tasks t WHERE t.id=a.task_id)
);

ALTER TABLE task_artifacts
  ALTER COLUMN task_revision SET NOT NULL,
  ADD CONSTRAINT task_artifacts_task_revision_check CHECK (task_revision >= 0);

DROP INDEX task_artifacts_task_path_unique;
DROP INDEX task_artifacts_batch_attempt_path_unique;

CREATE UNIQUE INDEX task_artifacts_task_revision_path_unique
  ON task_artifacts (task_id, task_revision, path)
  WHERE batch_item_id IS NULL;

CREATE UNIQUE INDEX task_artifacts_batch_revision_attempt_path_unique
  ON task_artifacts (task_id, task_revision, batch_item_id, batch_attempt, path)
  WHERE batch_item_id IS NOT NULL;

-- +goose Down
DROP INDEX task_artifacts_batch_revision_attempt_path_unique;
DROP INDEX task_artifacts_task_revision_path_unique;

-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM task_artifacts
    WHERE batch_item_id IS NULL
    GROUP BY task_id, path
    HAVING count(*) > 1
  ) OR EXISTS (
    SELECT 1 FROM task_artifacts
    WHERE batch_item_id IS NOT NULL
    GROUP BY task_id, batch_item_id, batch_attempt, path
    HAVING count(*) > 1
  ) THEN
    RAISE EXCEPTION 'cannot roll back task artifact revisions while duplicate historical paths exist';
  END IF;
END $$;
-- +goose StatementEnd

CREATE UNIQUE INDEX task_artifacts_task_path_unique
  ON task_artifacts (task_id, path)
  WHERE batch_item_id IS NULL;

CREATE UNIQUE INDEX task_artifacts_batch_attempt_path_unique
  ON task_artifacts (task_id, batch_item_id, batch_attempt, path)
  WHERE batch_item_id IS NOT NULL;

ALTER TABLE task_artifacts
  DROP CONSTRAINT task_artifacts_task_revision_check,
  DROP COLUMN task_revision;
