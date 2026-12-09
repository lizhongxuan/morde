-- +goose Up
-- MA05 creates this immutable choice in the same transaction as a newly
-- accepted Task. Tasks without a row continue their original plan contract.
CREATE TABLE task_plan_dag_contracts (
  task_id       text PRIMARY KEY,
  owner_id      text NOT NULL,
  version       smallint NOT NULL CHECK (version = 1),
  created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (task_id, owner_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE
);

-- A node attempt records the execution fence and the first accepted call. The
-- existing plan events, Task steps, operations and bindings remain the
-- authoritative facts; this table does not duplicate tool result bodies.
CREATE TABLE task_plan_node_attempts (
  attempt_id            text PRIMARY KEY CHECK (attempt_id ~ '^pa_[0-9a-f]{32}$'),
  owner_id              text NOT NULL,
  task_id               text NOT NULL,
  task_revision         bigint NOT NULL CHECK (task_revision >= 0),
  plan_revision         bigint NOT NULL CHECK (plan_revision > 0),
  plan_step_id          text NOT NULL CHECK (plan_step_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$'),
  attempt_no            integer NOT NULL CHECK (attempt_no > 0),
  state                 text NOT NULL CHECK (state IN ('prepared','running','unknown','succeeded','failed','cancelled')),
  agent_session_id      text NOT NULL CHECK (char_length(agent_session_id) BETWEEN 1 AND 128),
  agent_instance_id     text NOT NULL CHECK (char_length(agent_instance_id) BETWEEN 1 AND 128),
  agent_generation      bigint NOT NULL CHECK (agent_generation > 0),
  lease_owner           text NOT NULL CHECK (char_length(lease_owner) BETWEEN 1 AND 256),
  lease_version         bigint NOT NULL CHECK (lease_version > 0),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  claim_call_id         text NOT NULL CHECK (char_length(claim_call_id) BETWEEN 1 AND 256),
  claim_request_digest  bytea NOT NULL CHECK (octet_length(claim_request_digest) = 32),
  receipt_id            text CHECK (receipt_id IS NULL OR char_length(receipt_id) BETWEEN 1 AND 256),
  receipt_digest        bytea CHECK (receipt_digest IS NULL OR octet_length(receipt_digest) = 32),
  verification_state    text NOT NULL DEFAULT 'pending' CHECK (verification_state IN ('pending','not_required','passed')),
  verification_workspace_revision bigint CHECK (verification_workspace_revision IS NULL OR verification_workspace_revision >= 0),
  ready_step_ids        text[] NOT NULL DEFAULT '{}',
  created_at            timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at            timestamptz NOT NULL DEFAULT clock_timestamp(),
  settled_at            timestamptz,
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, owner_id) REFERENCES task_plan_dag_contracts(task_id, owner_id)
    DEFERRABLE INITIALLY DEFERRED,
  UNIQUE (owner_id, task_id, task_revision, plan_revision, plan_step_id, attempt_no),
  UNIQUE (attempt_id, owner_id, task_id, task_revision, plan_revision, plan_step_id),
  UNIQUE (task_id, agent_session_id, claim_call_id),
  CHECK ((receipt_id IS NULL) = (receipt_digest IS NULL)),
  CHECK ((state IN ('succeeded','failed','cancelled')) = (settled_at IS NOT NULL)),
  CHECK (state NOT IN ('succeeded','failed','cancelled') OR receipt_id IS NOT NULL),
  CHECK (state <> 'succeeded' OR verification_state IN ('not_required','passed')),
  CHECK ((verification_state = 'passed') = (verification_workspace_revision IS NOT NULL))
);

CREATE UNIQUE INDEX task_plan_node_attempts_one_active
  ON task_plan_node_attempts(owner_id, task_id, task_revision, plan_revision, plan_step_id)
  WHERE state IN ('prepared','running','unknown');

CREATE UNIQUE INDEX task_plan_node_attempts_receipt_identity
  ON task_plan_node_attempts(task_id, agent_session_id, receipt_id)
  WHERE receipt_id IS NOT NULL;

-- A rejected completion is also a durable result. Retrying the same model
-- call after a crash must not silently turn the previous rejection into a
-- success after other work changes its evidence.
CREATE TABLE task_plan_node_settlement_rejections (
  task_id          text NOT NULL,
  owner_id         text NOT NULL,
  task_revision    bigint NOT NULL CHECK (task_revision >= 0),
  plan_revision    bigint NOT NULL CHECK (plan_revision > 0),
  plan_step_id     text NOT NULL CHECK (plan_step_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$'),
  agent_session_id text NOT NULL,
  receipt_id       text NOT NULL CHECK (char_length(receipt_id) BETWEEN 1 AND 256),
  receipt_digest   bytea NOT NULL CHECK (octet_length(receipt_digest) = 32),
  artifact_ids     text[] NOT NULL DEFAULT '{}',
  created_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, agent_session_id, receipt_id),
  FOREIGN KEY (task_id, owner_id) REFERENCES task_plan_dag_contracts(task_id, owner_id) ON DELETE CASCADE
);

-- A completed output points to the existing current-revision artifact. The
-- artifact and its Workspace bytes are rechecked when a dependant is claimed.
CREATE TABLE task_plan_node_attempt_outputs (
  attempt_id      text NOT NULL REFERENCES task_plan_node_attempts(attempt_id) ON DELETE CASCADE,
  output_index    smallint NOT NULL CHECK (output_index >= 0),
  artifact_id     text NOT NULL,
  content_sha256  text NOT NULL CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
  PRIMARY KEY (attempt_id, output_index)
);

-- A failed verification call may be superseded only after the server has
-- authenticated a later passing run of the same check in this attempt.
CREATE TABLE task_plan_node_resolved_check_failures (
  attempt_id             text NOT NULL REFERENCES task_plan_node_attempts(attempt_id) ON DELETE CASCADE,
  failed_operation_id    text NOT NULL,
  passing_operation_id   text NOT NULL,
  PRIMARY KEY (attempt_id, failed_operation_id),
  CHECK (failed_operation_id <> passing_operation_id)
);

CREATE TABLE task_plan_node_attempt_wakeups (
  attempt_id   text PRIMARY KEY REFERENCES task_plan_node_attempts(attempt_id) ON DELETE CASCADE,
  state        text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','delivered')),
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  delivered_at timestamptz,
  CHECK ((state = 'delivered') = (delivered_at IS NOT NULL))
);

-- Historical bindings stay unmodified. New bindings can be tied to an attempt
-- only when the full Task, revision, plan and node identity is identical.
ALTER TABLE task_plan_step_execution_bindings ADD COLUMN attempt_id text;
ALTER TABLE task_plan_step_execution_bindings
  ADD CONSTRAINT task_plan_binding_attempt_identity_fk
  FOREIGN KEY (attempt_id, owner_id, task_id, task_revision, plan_revision, plan_step_id)
  REFERENCES task_plan_node_attempts(attempt_id, owner_id, task_id, task_revision, plan_revision, plan_step_id)
  DEFERRABLE INITIALLY DEFERRED;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_plan_node_attempts) OR EXISTS (SELECT 1 FROM task_plan_dag_contracts) THEN
    RAISE EXCEPTION 'cannot discard task plan node attempt evidence';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE task_plan_step_execution_bindings DROP CONSTRAINT task_plan_binding_attempt_identity_fk;
ALTER TABLE task_plan_step_execution_bindings DROP COLUMN attempt_id;
DROP TABLE task_plan_node_attempt_wakeups;
DROP TABLE task_plan_node_resolved_check_failures;
DROP TABLE task_plan_node_attempt_outputs;
DROP TABLE task_plan_node_settlement_rejections;
DROP TABLE task_plan_node_attempts;
DROP TABLE task_plan_dag_contracts;
