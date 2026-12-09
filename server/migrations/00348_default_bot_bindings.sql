-- +goose Up
-- A Bot is a configuration identity; Task, Attempt and session facts remain
-- in their existing tables. Lock writers while backfilling the default scope.
LOCK TABLE conversations, tasks, task_plan_node_attempts IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE conversations ADD COLUMN bot_scope_key text
  GENERATED ALWAYS AS (COALESCE(project_id,'')) STORED;
ALTER TABLE conversations ADD CONSTRAINT conversations_id_owner_bot_scope_unique
  UNIQUE (id,owner_id,bot_scope_key);

CREATE TABLE bot_profiles (
  id text PRIMARY KEY CHECK (id ~ '^bot_[a-f0-9]{32}$'),
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  project_id text REFERENCES projects(id) ON DELETE RESTRICT,
  scope_key text GENERATED ALWAYS AS (COALESCE(project_id,'')) STORED,
  is_default boolean NOT NULL DEFAULT false,
  state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','disabled')),
  current_version bigint NOT NULL DEFAULT 1 CHECK (current_version > 0),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (id,owner_id,scope_key)
);
CREATE UNIQUE INDEX bot_profiles_one_default_per_scope ON bot_profiles(owner_id,scope_key) WHERE is_default;

CREATE TABLE bot_profile_versions (
  bot_id text NOT NULL REFERENCES bot_profiles(id) ON DELETE CASCADE,
  version bigint NOT NULL CHECK (version > 0),
  display_name text NOT NULL CHECK (char_length(display_name) BETWEEN 1 AND 80),
  description text NOT NULL DEFAULT '' CHECK (char_length(description) <= 4000),
  model_id text REFERENCES model_connections(id) ON DELETE RESTRICT,
  approval_mode text NOT NULL DEFAULT 'ask' CHECK (approval_mode='ask'),
  created_by text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (bot_id,version)
);
ALTER TABLE bot_profiles ADD CONSTRAINT bot_profiles_current_version_fkey
  FOREIGN KEY (id,current_version) REFERENCES bot_profile_versions(bot_id,version)
  DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE conversation_bot_bindings (
  conversation_id text PRIMARY KEY,
  owner_id text NOT NULL,
  scope_key text NOT NULL,
  bot_id text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (conversation_id,owner_id,bot_id),
  FOREIGN KEY (conversation_id,owner_id,scope_key)
    REFERENCES conversations(id,owner_id,bot_scope_key) ON DELETE CASCADE,
  FOREIGN KEY (bot_id,owner_id,scope_key)
    REFERENCES bot_profiles(id,owner_id,scope_key) ON DELETE RESTRICT
);

CREATE TABLE task_bot_bindings (
  task_id text PRIMARY KEY,
  owner_id text NOT NULL,
  conversation_id text NOT NULL,
  bot_id text NOT NULL,
  profile_version bigint NOT NULL CHECK (profile_version > 0),
  -- Existing execution and new default identities keep the previous runtime
  -- contract until the separately verified Bot execution path is enabled.
  execution_contract text NOT NULL DEFAULT 'legacy' CHECK (execution_contract='legacy'),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (task_id,owner_id,conversation_id)
    REFERENCES tasks(id,owner_id,conversation_id) ON DELETE CASCADE,
  FOREIGN KEY (conversation_id,owner_id,bot_id)
    REFERENCES conversation_bot_bindings(conversation_id,owner_id,bot_id) ON DELETE CASCADE,
  FOREIGN KEY (bot_id,profile_version)
    REFERENCES bot_profile_versions(bot_id,version) ON DELETE RESTRICT
);

INSERT INTO bot_profiles(id,owner_id,project_id,is_default)
SELECT 'bot_'||replace(gen_random_uuid()::text,'-',''),scope.owner_id,scope.project_id,true
FROM (SELECT DISTINCT owner_id,project_id FROM conversations) scope;

INSERT INTO bot_profile_versions(bot_id,version,display_name,created_by)
SELECT id,1,'默认助手',owner_id FROM bot_profiles;

INSERT INTO conversation_bot_bindings(conversation_id,owner_id,scope_key,bot_id)
SELECT c.id,c.owner_id,c.bot_scope_key,b.id FROM conversations c
JOIN bot_profiles b ON b.owner_id=c.owner_id AND b.scope_key=c.bot_scope_key AND b.is_default;

INSERT INTO task_bot_bindings(task_id,owner_id,conversation_id,bot_id,profile_version)
SELECT t.id,t.owner_id,t.conversation_id,b.bot_id,1 FROM tasks t
JOIN conversation_bot_bindings b ON b.conversation_id=t.conversation_id AND b.owner_id=t.owner_id;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM bot_profiles WHERE NOT is_default OR state<>'active' OR current_version<>1)
     OR EXISTS (SELECT 1 FROM bot_profile_versions WHERE version<>1 OR approval_mode<>'ask'
       OR display_name<>'默认助手' OR description<>'' OR model_id IS NOT NULL)
     OR EXISTS (SELECT 1 FROM conversation_bot_bindings binding JOIN bot_profiles profile ON profile.id=binding.bot_id
       WHERE NOT profile.is_default)
     OR EXISTS (SELECT 1 FROM task_bot_bindings WHERE execution_contract<>'legacy') THEN
    RAISE EXCEPTION 'cannot remove configured Bot identity or execution bindings';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE task_bot_bindings;
DROP TABLE conversation_bot_bindings;
ALTER TABLE bot_profiles DROP CONSTRAINT bot_profiles_current_version_fkey;
DROP TABLE bot_profile_versions;
DROP TABLE bot_profiles;
ALTER TABLE conversations DROP CONSTRAINT conversations_id_owner_bot_scope_unique;
ALTER TABLE conversations DROP COLUMN bot_scope_key;
