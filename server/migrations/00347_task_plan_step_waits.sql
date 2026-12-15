-- +goose Up
-- Step waits are distinct from legacy whole-Task waits. Both use one
-- Task/revision wait-sequence namespace, allocated while holding the Task row.
CREATE TABLE task_plan_step_waits (
  task_id                     text NOT NULL,
  owner_id                    text NOT NULL,
  task_revision               bigint NOT NULL CHECK (task_revision >= 0),
  plan_revision               bigint NOT NULL CHECK (plan_revision > 0),
  plan_step_id                text NOT NULL CHECK (plan_step_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$'),
  attempt_id                  text NOT NULL,
  child_session_id            text NOT NULL CHECK (char_length(child_session_id) BETWEEN 1 AND 128),
  wait_seq                    bigint NOT NULL CHECK (wait_seq > 0),
  call_id                     text NOT NULL CHECK (char_length(call_id) BETWEEN 1 AND 256),
  operation_key               text NOT NULL CHECK (operation_key ~ '^o[a-z0-9]{7}$'),
  request_digest              bytea NOT NULL CHECK (octet_length(request_digest)=32),
  admission_digest            bytea NOT NULL CHECK (octet_length(admission_digest)=32),
  lease_owner                 text NOT NULL CHECK (char_length(lease_owner) BETWEEN 1 AND 255),
  lease_version               bigint NOT NULL CHECK (lease_version > 0),
  authorization_version       bigint NOT NULL CHECK (authorization_version > 0),
  agent_instance_id           text NOT NULL CHECK (char_length(agent_instance_id) BETWEEN 1 AND 128),
  agent_generation            bigint NOT NULL CHECK (agent_generation > 0),
  root_session_id             text NOT NULL CHECK (char_length(root_session_id) BETWEEN 1 AND 128),
  checkpoint_through_sequence bigint NOT NULL CHECK (checkpoint_through_sequence >= 0),
  checkpoint_digest           bytea NOT NULL CHECK (octet_length(checkpoint_digest)=32),
  blocked_requirement_ids     text[] NOT NULL DEFAULT '{}',
  resource_ids                text[] NOT NULL DEFAULT '{}',
  wake_event_types            text[] NOT NULL,
  recheck_at                  timestamptz,
  expires_at                  timestamptz NOT NULL,
  business_deadline_at        timestamptz,
  expiry_action               text NOT NULL CHECK (expiry_action IN ('resume','pause')),
  state                       text NOT NULL CHECK (state IN ('prepared','active','ready','consumed','expired','superseded')),
  ready_at                    timestamptz,
  resumed_lease_owner         text,
  resumed_lease_version       bigint,
  consumed_event_id           text,
  consumed_checkpoint_through bigint,
  consumed_checkpoint_digest  bytea,
  consumed_result_digest      bytea,
  created_at                  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at                  timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, task_revision, wait_seq),
  UNIQUE (task_id, task_revision, operation_key),
  UNIQUE (task_id, child_session_id, call_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id,owner_id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, child_session_id) REFERENCES task_agent_sessions(task_id,session_id) ON DELETE CASCADE,
  FOREIGN KEY (attempt_id,owner_id,task_id,task_revision,plan_revision,plan_step_id)
    REFERENCES task_plan_node_attempts(attempt_id,owner_id,task_id,task_revision,plan_revision,plan_step_id),
  CHECK (cardinality(blocked_requirement_ids) <= 64 AND cardinality(resource_ids) <= 64),
  CHECK (cardinality(blocked_requirement_ids) > 0 OR cardinality(resource_ids) > 0),
  CHECK (cardinality(wake_event_types) BETWEEN 1 AND 16 AND array_position(wake_event_types,NULL) IS NULL),
  CHECK (expires_at > created_at AND (business_deadline_at IS NULL OR expires_at <= business_deadline_at)),
  CHECK (recheck_at IS NULL OR recheck_at <= expires_at),
  CHECK ((state IN ('ready','consumed')) = (ready_at IS NOT NULL)),
  CHECK ((resumed_lease_owner IS NULL) = (resumed_lease_version IS NULL)),
  CHECK (resumed_lease_version IS NULL OR resumed_lease_version > 0),
  CHECK ((state='consumed') = (consumed_event_id IS NOT NULL AND consumed_checkpoint_through IS NOT NULL
    AND consumed_checkpoint_digest IS NOT NULL AND consumed_result_digest IS NOT NULL)),
  CHECK (consumed_checkpoint_digest IS NULL OR octet_length(consumed_checkpoint_digest)=32),
  CHECK (consumed_result_digest IS NULL OR octet_length(consumed_result_digest)=32)
);

CREATE UNIQUE INDEX task_plan_step_waits_one_current
  ON task_plan_step_waits(attempt_id) WHERE state IN ('prepared','active','ready');
CREATE INDEX task_plan_step_waits_due
  ON task_plan_step_waits(expires_at,task_id,task_revision,wait_seq) WHERE state='active';

-- An authorized source is additionally pinned to one wait and event type;
-- knowing another wait sequence alone never grants permission to wake it.
CREATE TABLE task_plan_step_wait_sources (
  task_id                      text NOT NULL,
  owner_id                     text NOT NULL,
  task_revision                bigint NOT NULL,
  wait_seq                     bigint NOT NULL,
  source_kind                  text NOT NULL CHECK (source_kind IN ('webhook','app','monitor','schedule')),
  source_id                    text NOT NULL,
  source_authorization_version bigint NOT NULL CHECK (source_authorization_version > 0),
  event_type                   text NOT NULL CHECK (event_type ~ '^[a-z][a-z0-9_]{0,63}$'),
  created_at                   timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id,task_revision,wait_seq,source_kind,source_id,event_type),
  FOREIGN KEY (task_id,task_revision,wait_seq)
    REFERENCES task_plan_step_waits(task_id,task_revision,wait_seq) ON DELETE CASCADE,
  FOREIGN KEY (task_id,owner_id) REFERENCES tasks(id,owner_id) ON DELETE CASCADE,
  FOREIGN KEY (owner_id,source_kind,source_id)
    REFERENCES task_wait_event_sources(owner_id,source_kind,source_id) ON DELETE RESTRICT
);

CREATE TABLE task_plan_step_wait_events (
  task_id                     text NOT NULL,
  owner_id                    text NOT NULL,
  task_revision               bigint NOT NULL,
  wait_seq                    bigint NOT NULL,
  event_id                    text NOT NULL CHECK (event_id ~ '^o[a-z0-9]{7}$'),
  event_type                  text NOT NULL CHECK (event_type ~ '^[a-z][a-z0-9_]{0,63}$'),
  task_authorization_version  bigint NOT NULL CHECK (task_authorization_version > 0),
  source_kind                 text NOT NULL CHECK (source_kind IN ('webhook','app','monitor','schedule')),
  source_id                   text NOT NULL CHECK (source_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$'),
  source_authorization_version bigint NOT NULL CHECK (source_authorization_version > 0),
  received_at                 timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id,event_id),
  FOREIGN KEY (task_id,task_revision,wait_seq)
    REFERENCES task_plan_step_waits(task_id,task_revision,wait_seq) ON DELETE CASCADE,
  FOREIGN KEY (task_id,owner_id) REFERENCES tasks(id,owner_id) ON DELETE CASCADE
);
CREATE INDEX task_plan_step_wait_events_wait
  ON task_plan_step_wait_events(task_id,task_revision,wait_seq,received_at);

ALTER TABLE tasks ADD CONSTRAINT tasks_plan_step_wait_reason_check
  CHECK (waiting_reason <> 'plan_step_waits' OR status='queued');

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_plan_step_waits) OR EXISTS (SELECT 1 FROM task_plan_step_wait_events) THEN
    RAISE EXCEPTION 'cannot discard durable plan step wait evidence';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE task_plan_step_wait_events;
DROP TABLE task_plan_step_wait_sources;
DROP TABLE task_plan_step_waits;
ALTER TABLE tasks DROP CONSTRAINT tasks_plan_step_wait_reason_check;
