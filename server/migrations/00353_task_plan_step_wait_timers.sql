-- +goose Up
-- Timer sources are server-owned; model-supplied source lists cannot create
-- or select them. A timer is a request to recheck, not a condition result.
ALTER TABLE task_wait_event_sources DROP CONSTRAINT task_wait_event_sources_source_kind_check;
ALTER TABLE task_wait_event_sources ADD CONSTRAINT task_wait_event_sources_source_kind_check
  CHECK (source_kind IN ('webhook','app','monitor','schedule','timer'));
ALTER TABLE task_plan_step_wait_sources DROP CONSTRAINT task_plan_step_wait_sources_source_kind_check;
ALTER TABLE task_plan_step_wait_sources ADD CONSTRAINT task_plan_step_wait_sources_source_kind_check
  CHECK (source_kind IN ('webhook','app','monitor','schedule','timer'));
ALTER TABLE task_plan_step_wait_events DROP CONSTRAINT task_plan_step_wait_events_source_kind_check;
ALTER TABLE task_plan_step_wait_events ADD CONSTRAINT task_plan_step_wait_events_source_kind_check
  CHECK (source_kind IN ('webhook','app','monitor','schedule','timer'));

CREATE TABLE task_plan_step_wait_timer_receipts (
  task_id       text NOT NULL,
  task_revision bigint NOT NULL,
  wait_seq      bigint NOT NULL,
  event_id      text NOT NULL CHECK (event_id ~ '^o[a-z0-9]{7}$'),
  event_type    text NOT NULL CHECK (event_type IN ('recheck_due','source_changed')),
  scheduled_at  timestamptz NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id,task_revision,wait_seq,event_type),
  UNIQUE (task_id,event_id),
  FOREIGN KEY (task_id,task_revision,wait_seq)
    REFERENCES task_plan_step_waits(task_id,task_revision,wait_seq) ON DELETE CASCADE,
  FOREIGN KEY (task_id,event_id) REFERENCES task_plan_step_wait_events(task_id,event_id) ON DELETE CASCADE
);

-- An issue is a server-observed fact for the current wait, not an approval
-- request or a claim that any external operation completed.
CREATE TABLE task_plan_step_wait_issues (
  task_id        text NOT NULL,
  owner_id       text NOT NULL,
  task_revision  bigint NOT NULL,
  wait_seq       bigint NOT NULL,
  reason         text NOT NULL CHECK (reason IN ('step_wait_source_changed','step_wait_authorization_changed','step_wait_deadline_reached')),
  event_sequence bigint NOT NULL,
  created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id,task_revision,wait_seq,reason),
  FOREIGN KEY (task_id,task_revision,wait_seq)
    REFERENCES task_plan_step_waits(task_id,task_revision,wait_seq) ON DELETE CASCADE,
  FOREIGN KEY (task_id,owner_id) REFERENCES tasks(id,owner_id) ON DELETE CASCADE,
  FOREIGN KEY (task_id,event_sequence) REFERENCES task_events(task_id,sequence) ON DELETE CASCADE
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_plan_step_wait_timer_receipts)
    OR EXISTS (SELECT 1 FROM task_plan_step_wait_issues)
    OR EXISTS (SELECT 1 FROM task_plan_step_wait_events WHERE source_kind='timer')
    OR EXISTS (SELECT 1 FROM task_plan_step_wait_sources WHERE source_kind='timer')
    OR EXISTS (SELECT 1 FROM task_wait_event_sources WHERE source_kind='timer') THEN
    RAISE EXCEPTION 'cannot discard durable step wait timer evidence';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE task_plan_step_wait_issues;
DROP TABLE task_plan_step_wait_timer_receipts;
ALTER TABLE task_plan_step_wait_events DROP CONSTRAINT task_plan_step_wait_events_source_kind_check;
ALTER TABLE task_plan_step_wait_events ADD CONSTRAINT task_plan_step_wait_events_source_kind_check
  CHECK (source_kind IN ('webhook','app','monitor','schedule'));
ALTER TABLE task_plan_step_wait_sources DROP CONSTRAINT task_plan_step_wait_sources_source_kind_check;
ALTER TABLE task_plan_step_wait_sources ADD CONSTRAINT task_plan_step_wait_sources_source_kind_check
  CHECK (source_kind IN ('webhook','app','monitor','schedule'));
ALTER TABLE task_wait_event_sources DROP CONSTRAINT task_wait_event_sources_source_kind_check;
ALTER TABLE task_wait_event_sources ADD CONSTRAINT task_wait_event_sources_source_kind_check
  CHECK (source_kind IN ('webhook','app','monitor','schedule'));
