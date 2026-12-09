-- +goose Up
-- A privacy context change starts a new main Agent DSH session. Keep the
-- initial generation's historical session ID stable; later generations use
-- their generation in the deterministic session identity.
ALTER TABLE conversation_main_agent_session_leases
  ADD COLUMN session_generation bigint NOT NULL DEFAULT 1 CHECK (session_generation > 0);

-- Bind DSH compaction recovery state to the session generation. Existing
-- generation-1 rows retain their legacy session_id and are migrated in place.
ALTER TABLE conversation_summary_heads
  DROP CONSTRAINT conversation_summary_heads_scope_identity_check;
ALTER TABLE conversation_compaction_operations
  DROP CONSTRAINT conversation_compaction_operations_scope_identity_check;

UPDATE conversation_summary_heads SET scope_version=1 WHERE scope_kind='dsh_main_agent' AND scope_version=0;
UPDATE conversation_compaction_operations SET scope_version=1 WHERE scope_kind='dsh_main_agent' AND scope_version=0;

ALTER TABLE conversation_summary_heads
  ADD CONSTRAINT conversation_summary_heads_scope_identity_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0) OR
    (scope_kind = 'dsh_main_agent' AND scope_id ~ '^main_session_[a-f0-9]{40}$' AND scope_version > 0)
  );
ALTER TABLE conversation_compaction_operations
  ADD CONSTRAINT conversation_compaction_operations_scope_identity_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0) OR
    (scope_kind = 'dsh_main_agent' AND scope_id ~ '^main_session_[a-f0-9]{40}$' AND scope_version > 0)
  );

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_main_agent_session_leases WHERE session_generation > 1) OR
     EXISTS (SELECT 1 FROM conversation_summary_heads WHERE scope_kind='dsh_main_agent' AND scope_version > 1) OR
     EXISTS (SELECT 1 FROM conversation_compaction_operations WHERE scope_kind='dsh_main_agent' AND scope_version > 1) THEN
    RAISE EXCEPTION 'cannot remove main Agent privacy session generations after use';
  END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE conversation_summary_heads
  DROP CONSTRAINT conversation_summary_heads_scope_identity_check;
ALTER TABLE conversation_compaction_operations
  DROP CONSTRAINT conversation_compaction_operations_scope_identity_check;

UPDATE conversation_summary_heads SET scope_version=0 WHERE scope_kind='dsh_main_agent' AND scope_version=1;
UPDATE conversation_compaction_operations SET scope_version=0 WHERE scope_kind='dsh_main_agent' AND scope_version=1;

ALTER TABLE conversation_summary_heads
  ADD CONSTRAINT conversation_summary_heads_scope_identity_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0) OR
    (scope_kind = 'dsh_main_agent' AND scope_id ~ '^main_session_[a-f0-9]{40}$' AND scope_version = 0)
  );
ALTER TABLE conversation_compaction_operations
  ADD CONSTRAINT conversation_compaction_operations_scope_identity_check CHECK (
    (scope_kind = 'personal' AND scope_id = '' AND actor_id = owner_id AND scope_version = 0) OR
    (scope_kind = 'project' AND scope_id ~ '^j[a-z0-9]{7}$' AND scope_version > 0) OR
    (scope_kind = 'dsh_main_agent' AND scope_id ~ '^main_session_[a-f0-9]{40}$' AND scope_version = 0)
  );

ALTER TABLE conversation_main_agent_session_leases DROP COLUMN session_generation;
