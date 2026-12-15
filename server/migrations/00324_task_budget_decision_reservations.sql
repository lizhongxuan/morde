-- +goose Up
-- These rows earmark part of the existing Task allocation for a root-Agent
-- budget decision. They are not model/account/project billing ledgers.
CREATE TABLE task_budget_decision_reservations (
  task_id                       text NOT NULL,
  owner_id                      text NOT NULL,
  work_chain_id                 text NOT NULL,
  task_revision                 bigint NOT NULL CHECK (task_revision >= 0),
  contract_version              smallint NOT NULL CHECK (contract_version = 1),
  policy_version                text NOT NULL CHECK (policy_version = 'morde.auto_renew.v1'),
  budget_version                bigint NOT NULL CHECK (budget_version >= 1),
  reserved_active_seconds       bigint NOT NULL CHECK (reserved_active_seconds >= 0),
  reserved_tool_calls           bigint NOT NULL CHECK (reserved_tool_calls >= 0),
  reserved_model_tokens         bigint NOT NULL CHECK (reserved_model_tokens >= 0),
  idempotency_key               text NOT NULL CHECK (idempotency_key ~ '^[A-Za-z0-9._~-]{8,128}$'),
  request_digest                bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  created_at                    timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at                    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, budget_version),
  UNIQUE (task_id, owner_id, budget_version),
  UNIQUE (task_id, budget_version, idempotency_key),
  FOREIGN KEY (task_id, owner_id) REFERENCES task_budget_scopes(task_id, owner_id) ON DELETE CASCADE,
  CHECK (work_chain_id = 'task:' || task_id),
  CHECK (reserved_active_seconds <= 31536000),
  CHECK (reserved_tool_calls <= 1000000),
  CHECK (reserved_model_tokens <= 2147483647),
  CHECK (reserved_active_seconds > 0 OR reserved_tool_calls > 0 OR reserved_model_tokens > 0)
);

CREATE TABLE task_budget_decision_triggers (
  task_id                       text NOT NULL,
  owner_id                      text NOT NULL,
  initiator_id                  text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  work_chain_id                 text NOT NULL,
  task_revision                 bigint NOT NULL CHECK (task_revision >= 0),
  budget_version                bigint NOT NULL CHECK (budget_version >= 1),
  trigger_sequence              bigint NOT NULL CHECK (trigger_sequence >= 1),
  trigger_id                    text NOT NULL CHECK (trigger_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  idempotency_key               text NOT NULL CHECK (idempotency_key ~ '^[A-Za-z0-9._~-]{8,128}$'),
  request_digest                bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  agent_instance_id             text NOT NULL CHECK (agent_instance_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  agent_generation              bigint NOT NULL CHECK (agent_generation >= 1),
  agent_session_id              text NOT NULL CHECK (agent_session_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  agent_root_session_id         text NOT NULL CHECK (agent_root_session_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  authorization_version         bigint NOT NULL CHECK (authorization_version >= 1),
  lease_owner                   text NOT NULL CHECK (length(lease_owner) BETWEEN 1 AND 255),
  lease_version                 bigint NOT NULL CHECK (lease_version >= 1),
  engine_version                text NOT NULL CHECK (length(engine_version) BETWEEN 1 AND 128),
  profile_version               text NOT NULL CHECK (length(profile_version) BETWEEN 1 AND 128),
  checkpoint_through_sequence   bigint NOT NULL CHECK (checkpoint_through_sequence >= 0),
  checkpoint_digest             bytea NOT NULL CHECK (octet_length(checkpoint_digest) = 32),
  cause                         text NOT NULL CHECK (cause IN ('model_tokens','tool_calls','active_seconds','next_request_admission')),
  admission_dimension           text CHECK (admission_dimension IS NULL OR admission_dimension IN ('model_tokens','tool_calls','active_seconds')),
  state                         text NOT NULL CHECK (state IN ('pending','consumed','superseded')),
  decision_call_id              text CHECK (decision_call_id IS NULL OR decision_call_id ~ '^[A-Za-z0-9._~-]{8,128}$'),
  decision_budget_call_id       text CHECK (decision_budget_call_id IS NULL OR decision_budget_call_id ~ '^[A-Za-z0-9._~-]{8,128}$'),
  decision_request_digest       bytea CHECK (decision_request_digest IS NULL OR octet_length(decision_request_digest) = 32),
  decision_consumed_at          timestamptz,
  created_at                    timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at                    timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, budget_version, trigger_sequence),
  UNIQUE (task_id, budget_version, trigger_id),
  UNIQUE (task_id, budget_version, idempotency_key),
  FOREIGN KEY (task_id, owner_id, budget_version)
    REFERENCES task_budget_decision_reservations(task_id, owner_id, budget_version) ON DELETE CASCADE,
  FOREIGN KEY (task_id, owner_id) REFERENCES task_budget_scopes(task_id, owner_id) ON DELETE CASCADE,
  CHECK (work_chain_id = 'task:' || task_id),
  CHECK (agent_session_id = agent_root_session_id),
  CHECK ((decision_call_id IS NULL) = (decision_budget_call_id IS NULL)),
  CHECK ((decision_call_id IS NULL) = (decision_request_digest IS NULL)),
  CHECK ((decision_call_id IS NULL) = (decision_consumed_at IS NULL)),
  CHECK ((state = 'consumed') = (decision_call_id IS NOT NULL)),
  CHECK ((cause = 'next_request_admission' AND admission_dimension IS NOT NULL) OR
         (cause <> 'next_request_admission' AND admission_dimension IS NULL))
);

CREATE UNIQUE INDEX task_budget_decision_one_pending_trigger
  ON task_budget_decision_triggers(task_id, budget_version)
  WHERE state = 'pending';

CREATE INDEX task_budget_decision_pending_sequence
  ON task_budget_decision_triggers(task_id, budget_version, trigger_sequence)
  WHERE state = 'pending';

CREATE UNIQUE INDEX task_budget_decision_call_identity
  ON task_budget_decision_triggers(owner_id, decision_call_id)
  WHERE decision_call_id IS NOT NULL;

CREATE UNIQUE INDEX task_budget_decision_budget_call_identity
  ON task_budget_decision_triggers(owner_id, decision_budget_call_id)
  WHERE decision_budget_call_id IS NOT NULL;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_budget_decision_triggers) OR
     EXISTS (SELECT 1 FROM task_budget_decision_reservations) THEN
    RAISE EXCEPTION 'cannot roll back Task budget decision reservation or trigger facts';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX task_budget_decision_pending_sequence;
DROP INDEX task_budget_decision_one_pending_trigger;
DROP INDEX task_budget_decision_budget_call_identity;
DROP INDEX task_budget_decision_call_identity;
DROP TABLE task_budget_decision_triggers;
DROP TABLE task_budget_decision_reservations;
