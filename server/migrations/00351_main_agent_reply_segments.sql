-- +goose Up
-- The first model admission fixes only authorization and preference versions;
-- neither preference text nor the model input is stored in this fence.
CREATE TABLE main_agent_turn_privacy_fences (
  message_id text PRIMARY KEY REFERENCES conversation_messages(id) ON DELETE CASCADE,
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  conversation_id text NOT NULL,
  project_id text REFERENCES projects(id) ON DELETE RESTRICT,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  agent_id text NOT NULL CHECK (length(agent_id) BETWEEN 1 AND 128),
  agent_generation bigint NOT NULL CHECK (agent_generation > 0),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  authorization_digest bytea NOT NULL CHECK (octet_length(authorization_digest)=32),
  authorization_token_id text NOT NULL CHECK (length(authorization_token_id) BETWEEN 1 AND 128),
  preferences jsonb CHECK (preferences IS NULL OR octet_length(preferences::text) <= 4096),
  state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','completed','blocked')),
  blocked_reason text NOT NULL DEFAULT '' CHECK (blocked_reason IN ('','authorization_changed','privacy_context_changed','integrity_invalid','sensitive_egress_denied')),
  blocked_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (conversation_id,owner_id) REFERENCES conversations(id,owner_id) ON DELETE CASCADE,
  CHECK ((state='blocked') = (blocked_reason<>'' AND blocked_at IS NOT NULL))
);
CREATE INDEX main_agent_turn_privacy_fences_blocked_conversation
  ON main_agent_turn_privacy_fences(service_instance_id,owner_id,actor_id,conversation_id) WHERE state='blocked';

-- The revocation row intentionally has no foreign key to the active fence:
-- appending it must not wait for a model admission holding the fence row.
-- It contains only the identity and authorization digest already in the fence.
CREATE TABLE main_agent_turn_privacy_revocations (
  message_id text NOT NULL,
  service_instance_id uuid NOT NULL,
  owner_id text NOT NULL,
  actor_id text NOT NULL,
  conversation_id text NOT NULL,
  session_id text NOT NULL,
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  authorization_digest bytea NOT NULL CHECK (octet_length(authorization_digest)=32),
  kind text NOT NULL CHECK (kind IN ('preference_changed','memory_setting_changed','token_authorization_changed','project_membership_changed')),
  occurred_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (message_id,kind)
);
CREATE INDEX main_agent_turn_privacy_revocations_conversation
  ON main_agent_turn_privacy_revocations(service_instance_id,owner_id,actor_id,conversation_id);

-- Staged chunks are private until a later evidence-verified publication. Each
-- record is bounded independently; accepted old turns keep their old contract.
CREATE TABLE main_agent_reply_stages (
  stage_id text PRIMARY KEY CHECK (stage_id ~ '^reply_[a-f0-9]{64}$'),
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  conversation_id text NOT NULL,
  message_id text NOT NULL REFERENCES conversation_messages(id) ON DELETE CASCADE,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  agent_id text NOT NULL CHECK (length(agent_id) BETWEEN 1 AND 128),
  agent_generation bigint NOT NULL CHECK (agent_generation > 0),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  project_id text REFERENCES projects(id) ON DELETE RESTRICT,
  checkpoint_through bigint NOT NULL CHECK (checkpoint_through BETWEEN 0 AND 9007199254740991),
  checkpoint_digest bytea NOT NULL CHECK (octet_length(checkpoint_digest)=32),
  source_bytes bigint NOT NULL CHECK (source_bytes > 0),
  source_digest bytea NOT NULL CHECK (octet_length(source_digest)=32),
  state text NOT NULL DEFAULT 'staging' CHECK (state IN ('staging','verified','delivering','delivered','blocked')),
  next_chunk bigint NOT NULL DEFAULT 0 CHECK (next_chunk >= 0),
  total_bytes bigint NOT NULL DEFAULT 0 CHECK (total_bytes >= 0),
  chain_digest bytea NOT NULL CHECK (octet_length(chain_digest)=32),
  next_evidence bigint NOT NULL DEFAULT 0 CHECK (next_evidence >= 0),
  last_evidence_event bigint NOT NULL DEFAULT -1 CHECK (last_evidence_event >= -1),
  final_observed boolean NOT NULL DEFAULT false,
  verified_receipt bytea CHECK (verified_receipt IS NULL OR octet_length(verified_receipt) BETWEEN 29 AND 4096),
  next_delivery_chunk bigint NOT NULL DEFAULT 0 CHECK (next_delivery_chunk >= 0),
  next_delivery_batch bigint NOT NULL DEFAULT 0 CHECK (next_delivery_batch >= 0),
  delivered_bytes bigint NOT NULL DEFAULT 0 CHECK (delivered_bytes >= 0),
  handoff_task_id text REFERENCES tasks(id) ON DELETE RESTRICT,
  preference_fence_ciphertext bytea CHECK (preference_fence_ciphertext IS NULL OR octet_length(preference_fence_ciphertext) BETWEEN 29 AND 4096),
  blocked_reason text NOT NULL DEFAULT '' CHECK (blocked_reason IN ('','authorization_changed','privacy_context_changed','integrity_invalid','sensitive_egress_denied')),
  blocked_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (conversation_id,owner_id) REFERENCES conversations(id,owner_id) ON DELETE CASCADE,
  UNIQUE (message_id,session_id,authorization_version,checkpoint_digest,source_digest),
  CHECK (state IN ('staging','blocked') OR verified_receipt IS NOT NULL),
  CHECK ((state='blocked') = (blocked_reason<>'' AND blocked_at IS NOT NULL)),
  CHECK (next_delivery_chunk <= next_chunk AND delivered_bytes <= total_bytes)
);

CREATE UNIQUE INDEX main_agent_reply_one_active_delivery
  ON main_agent_reply_stages(message_id) WHERE state='delivering';

CREATE TABLE main_agent_reply_stage_chunks (
  stage_id text NOT NULL REFERENCES main_agent_reply_stages(stage_id) ON DELETE CASCADE,
  chunk_index bigint NOT NULL CHECK (chunk_index >= 0),
  content_bytes integer NOT NULL CHECK (content_bytes BETWEEN 1 AND 32768),
  content_digest bytea NOT NULL CHECK (octet_length(content_digest)=32),
  ciphertext bytea NOT NULL CHECK (octet_length(ciphertext) BETWEEN 29 AND 32796),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (stage_id,chunk_index)
);

CREATE TABLE main_agent_reply_stage_evidence (
  stage_id text NOT NULL REFERENCES main_agent_reply_stages(stage_id) ON DELETE CASCADE,
  evidence_index bigint NOT NULL CHECK (evidence_index >= 0),
  call_id text NOT NULL CHECK (length(call_id) BETWEEN 1 AND 128),
  model_through bigint NOT NULL CHECK (model_through >= 0),
  event_sequence bigint NOT NULL CHECK (event_sequence > model_through),
  response_digest bytea NOT NULL CHECK (octet_length(response_digest)=32),
  checkpoint_digest bytea NOT NULL CHECK (octet_length(checkpoint_digest)=32),
  kind text NOT NULL CHECK (kind IN ('final','morde_task_text_truncated','morde_task_tool_truncated','morde_task_empty_output_limit')),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (stage_id,evidence_index),
  UNIQUE (stage_id,call_id),
  UNIQUE (stage_id,event_sequence)
);

CREATE TABLE main_agent_reply_stage_deliveries (
  stage_id text NOT NULL REFERENCES main_agent_reply_stages(stage_id) ON DELETE CASCADE,
  batch_index bigint NOT NULL CHECK (batch_index >= 0),
  first_chunk bigint NOT NULL CHECK (first_chunk >= 0),
  next_chunk bigint NOT NULL CHECK (next_chunk > first_chunk),
  content_bytes integer NOT NULL CHECK (content_bytes BETWEEN 1 AND 1048576),
  content_digest bytea NOT NULL CHECK (octet_length(content_digest)=32),
  message_id text NOT NULL REFERENCES conversation_messages(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (stage_id,batch_index),
  UNIQUE (stage_id,first_chunk),
  UNIQUE (message_id)
);

-- +goose Down
-- Dropping staged output would silently lose evidence that may still be
-- waiting for publication; empty installations can safely roll back.
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM main_agent_reply_stages) OR EXISTS (SELECT 1 FROM main_agent_turn_privacy_fences) THEN
    RAISE EXCEPTION 'cannot remove staged main Agent reply output';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE main_agent_reply_stage_deliveries;
DROP TABLE main_agent_reply_stage_evidence;
DROP TABLE main_agent_reply_stage_chunks;
DROP TABLE main_agent_reply_stages;
DROP TABLE main_agent_turn_privacy_revocations;
DROP TABLE main_agent_turn_privacy_fences;
