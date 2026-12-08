-- +goose Up
ALTER TABLE conversation_message_routes
  ADD COLUMN execution_version smallint NOT NULL DEFAULT 2 CHECK (execution_version > 0);

-- DSH main Agent context compaction uses the existing encrypted model-call
-- recovery ledger under a session-scoped identity. It does not publish a
-- conversation-summary version or share the personal/project summary head.
ALTER TABLE conversation_summary_heads
  DROP CONSTRAINT conversation_summary_heads_scope_kind_check,
  DROP CONSTRAINT conversation_summary_heads_check,
  DROP CONSTRAINT IF EXISTS conversation_summary_heads_scope_identity_check,
  ADD CONSTRAINT conversation_summary_heads_scope_kind_check
    CHECK (scope_kind IN ('personal', 'project', 'dsh_main_agent')),
  ADD CONSTRAINT conversation_summary_heads_scope_identity_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0) OR
    (scope_kind = 'dsh_main_agent' AND scope_id ~ '^main_session_[a-f0-9]{40}$' AND scope_version = 0)
  );

ALTER TABLE conversation_compaction_operations
  DROP CONSTRAINT conversation_compaction_operations_state_check,
  DROP CONSTRAINT conversation_compaction_operations_check,
  DROP CONSTRAINT IF EXISTS conversation_compaction_operations_scope_kind_check,
  DROP CONSTRAINT IF EXISTS conversation_compaction_operations_scope_identity_check,
  ADD CONSTRAINT conversation_compaction_operations_scope_kind_check
    CHECK (scope_kind IN ('personal', 'project', 'dsh_main_agent')),
  ADD CONSTRAINT conversation_compaction_operations_state_check
    CHECK (state IN ('claimed', 'checkpointed', 'unknown', 'committed', 'failed', 'cancelled', 'expired', 'invalidated', 'runtime_applied')),
  ADD CONSTRAINT conversation_compaction_operations_scope_identity_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0) OR
    (scope_kind = 'dsh_main_agent' AND scope_id ~ '^main_session_[a-f0-9]{40}$' AND scope_version = 0)
  );

-- A Worker from the previous message handler cannot safely retain a route
-- lease across the DSH main Agent cutover. Return in-flight messages to the
-- durable queue and fence every old claim.
UPDATE conversation_message_routes
SET execution_version=2,
    state='pending',
    lease_owner='',
    lease_expires_at=NULL,
    lease_version=lease_version+1,
    updated_at=clock_timestamp()
WHERE state IN ('pending','processing');

CREATE TABLE conversation_main_agent_session_leases (
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  conversation_id text NOT NULL,
  active_message_id text,
  lease_owner text NOT NULL DEFAULT '',
  lease_version bigint NOT NULL DEFAULT 0 CHECK (lease_version >= 0),
  lease_expires_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (service_instance_id, owner_id, actor_id, conversation_id),
  FOREIGN KEY (conversation_id, owner_id)
    REFERENCES conversations(id, owner_id) ON DELETE RESTRICT,
  FOREIGN KEY (active_message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT,
  CHECK ((active_message_id IS NULL) = (lease_owner = '')),
  CHECK ((lease_owner = '') = (lease_expires_at IS NULL)),
  CHECK (active_message_id IS NULL OR lease_version > 0),
  CHECK (lease_owner = '' OR length(lease_owner) BETWEEN 1 AND 128)
);

CREATE TABLE conversation_main_agent_checkpoint_heads (
  service_instance_id uuid NOT NULL,
  owner_id text NOT NULL,
  actor_id text NOT NULL,
  conversation_id text NOT NULL,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  agent_id text NOT NULL CHECK (length(agent_id) BETWEEN 1 AND 128),
  generation bigint NOT NULL CHECK (generation > 0),
  through_sequence bigint NOT NULL DEFAULT -1 CHECK (through_sequence BETWEEN -1 AND 9007199254740991),
  digest bytea NOT NULL DEFAULT '' CHECK (octet_length(digest) IN (0,32)),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (service_instance_id, owner_id, actor_id, conversation_id, session_id),
  FOREIGN KEY (service_instance_id, owner_id, actor_id, conversation_id)
    REFERENCES conversation_main_agent_session_leases(service_instance_id, owner_id, actor_id, conversation_id)
    ON DELETE RESTRICT,
  CHECK ((through_sequence = -1) = (octet_length(digest) = 0))
);

CREATE TABLE conversation_main_agent_checkpoint_pages (
  service_instance_id uuid NOT NULL,
  owner_id text NOT NULL,
  actor_id text NOT NULL,
  conversation_id text NOT NULL,
  session_id text NOT NULL,
  from_sequence bigint NOT NULL CHECK (from_sequence BETWEEN 0 AND 9007199254740991),
  through_sequence bigint NOT NULL CHECK (through_sequence BETWEEN from_sequence AND 9007199254740991),
  digest bytea NOT NULL CHECK (octet_length(digest) = 32),
  ciphertext bytea NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 1500000),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (service_instance_id, owner_id, actor_id, conversation_id, session_id, from_sequence),
  FOREIGN KEY (service_instance_id, owner_id, actor_id, conversation_id, session_id)
    REFERENCES conversation_main_agent_checkpoint_heads(service_instance_id, owner_id, actor_id, conversation_id, session_id)
    ON DELETE RESTRICT
);

-- +goose Down
-- Losing persisted DSH session history would make accepted turns unrecoverable.
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_main_agent_checkpoint_pages)
     OR EXISTS (SELECT 1 FROM conversation_main_agent_checkpoint_heads) THEN
    RAISE EXCEPTION 'cannot remove persisted main Agent checkpoints after use';
  END IF;
  IF EXISTS (SELECT 1 FROM conversation_compaction_operations WHERE scope_kind='dsh_main_agent') OR
     EXISTS (SELECT 1 FROM conversation_summary_heads WHERE scope_kind='dsh_main_agent') THEN
    RAISE EXCEPTION 'cannot remove main Agent compaction recovery records after use';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE conversation_main_agent_checkpoint_pages;
DROP TABLE conversation_main_agent_checkpoint_heads;
DROP TABLE conversation_main_agent_session_leases;
ALTER TABLE conversation_compaction_operations
  DROP CONSTRAINT conversation_compaction_operations_scope_kind_check,
  DROP CONSTRAINT conversation_compaction_operations_state_check,
  DROP CONSTRAINT conversation_compaction_operations_scope_identity_check,
  ADD CONSTRAINT conversation_compaction_operations_scope_kind_check CHECK (scope_kind IN ('personal', 'project')),
  ADD CONSTRAINT conversation_compaction_operations_state_check
    CHECK (state IN ('claimed', 'checkpointed', 'unknown', 'committed', 'failed', 'cancelled', 'expired', 'invalidated')),
  ADD CONSTRAINT conversation_compaction_operations_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0)
  );
ALTER TABLE conversation_summary_heads
  DROP CONSTRAINT conversation_summary_heads_scope_kind_check,
  DROP CONSTRAINT conversation_summary_heads_scope_identity_check,
  ADD CONSTRAINT conversation_summary_heads_scope_kind_check CHECK (scope_kind IN ('personal', 'project')),
  ADD CONSTRAINT conversation_summary_heads_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0)
  );
ALTER TABLE conversation_message_routes DROP COLUMN execution_version;
