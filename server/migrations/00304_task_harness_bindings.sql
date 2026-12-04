-- +goose Up
-- One binding per Task revision (design section 4). The binding is the
-- durable record of what one accepted revision may do: which requirements it
-- must cover, which resources it may touch, and what evidence counts as
-- current. A new revision supersedes the old binding; its requirements and
-- evidence are re-attested from scratch, never copied forward.
CREATE TABLE task_harness_bindings (
  task_id               text NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  task_revision         bigint NOT NULL CHECK (task_revision >= 0),
  contract_version      integer NOT NULL CHECK (contract_version >= 1),
  policy_version        integer NOT NULL CHECK (policy_version >= 1),
  authorization_version bigint NOT NULL CHECK (authorization_version >= 1),
  intent                text NOT NULL DEFAULT '',
  required_outputs      jsonb NOT NULL DEFAULT '[]'::jsonb,
  sources               jsonb NOT NULL DEFAULT '[]'::jsonb,
  allowed_effects       jsonb NOT NULL DEFAULT '[]'::jsonb,
  state                 text NOT NULL CHECK (state IN ('pending','bound','blocked','superseded')),
  binding_digest        bytea NOT NULL CHECK (octet_length(binding_digest) = 32),
  outcome_version       bigint NOT NULL DEFAULT 0 CHECK (outcome_version >= 0),
  created_at            timestamptz NOT NULL DEFAULT now(),
  updated_at            timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (task_id, task_revision)
);

CREATE TABLE task_harness_binding_requirements (
  task_id               text NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  task_revision         bigint NOT NULL CHECK (task_revision >= 0),
  requirement_id        text NOT NULL,
  statement             text NOT NULL,
  source_kind           text NOT NULL,
  source_message_id     text NOT NULL DEFAULT '',
  source_locator_ref    text NOT NULL DEFAULT '',
  source_content_sha256 text NOT NULL DEFAULT '',
  acceptance_check_id   text NOT NULL DEFAULT '',
  coverage_state        text NOT NULL CHECK (coverage_state IN ('pending','covered','uncovered')),
  created_at            timestamptz NOT NULL DEFAULT now(),
  updated_at            timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (task_id, task_revision, requirement_id),
  FOREIGN KEY (task_id, task_revision) REFERENCES task_harness_bindings(task_id, task_revision) ON DELETE CASCADE
);

CREATE TABLE task_harness_binding_resources (
  task_id          text NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  task_revision    bigint NOT NULL CHECK (task_revision >= 0),
  resource_kind    text NOT NULL CHECK (resource_kind IN ('project_workspace','workspace','attachment','host')),
  resource_id      text NOT NULL,
  access_mode      text NOT NULL CHECK (access_mode IN ('read','write','read_write')),
  resource_version bigint,
  resource_digest  text NOT NULL DEFAULT '',
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (task_id, task_revision, resource_kind, resource_id),
  FOREIGN KEY (task_id, task_revision) REFERENCES task_harness_bindings(task_id, task_revision) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE task_harness_binding_resources;
DROP TABLE task_harness_binding_requirements;
DROP TABLE task_harness_bindings;
