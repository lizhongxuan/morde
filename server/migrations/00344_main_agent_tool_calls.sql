-- +goose Up
-- A handoff closes dispatch for this accepted Turn without ending its route:
-- the main Agent must still receive already-dispatched results and conclude.
ALTER TABLE conversation_message_routes
  ADD COLUMN main_agent_dispatch_closed boolean NOT NULL DEFAULT false,
  ADD COLUMN main_agent_tools_enabled boolean NOT NULL DEFAULT false;

-- A retried Turn must feed DSH exactly the same original message envelope,
-- even if its current context projection or route attempt has changed.
CREATE TABLE conversation_main_agent_turn_inputs (
  message_id text PRIMARY KEY REFERENCES conversation_message_routes(message_id) ON DELETE RESTRICT,
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  conversation_id text NOT NULL,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  input_digest bytea NOT NULL CHECK (octet_length(input_digest) = 32),
  authorization_digest bytea NOT NULL CHECK (octet_length(authorization_digest) = 32),
  envelope_digest bytea NOT NULL CHECK (octet_length(envelope_digest) = 32),
  envelope_ciphertext bytea NOT NULL CHECK (octet_length(envelope_ciphertext) BETWEEN 1 AND 1500000),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT
);

-- A DSH Turn may call the model more than once. Its route stays the owner of
-- every reservation; model_call_ledger and project_budget_ledger remain the
-- accounting authority. Responses are encrypted for restart recovery.
CREATE TABLE conversation_main_agent_model_calls (
  message_id text NOT NULL REFERENCES conversation_message_routes(message_id) ON DELETE RESTRICT,
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  conversation_id text NOT NULL,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  through_sequence bigint NOT NULL CHECK (through_sequence BETWEEN 0 AND 9007199254740991),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  project_id text REFERENCES projects(id) ON DELETE RESTRICT,
  source text NOT NULL DEFAULT 'route' CHECK (source = 'route'),
  call_id text NOT NULL CHECK (length(call_id) BETWEEN 8 AND 128),
  request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  model_id text NOT NULL REFERENCES model_connections(id) ON DELETE RESTRICT,
  model_version timestamptz NOT NULL,
  state text NOT NULL CHECK (state IN ('reserved', 'dispatched', 'settled', 'unknown')),
  dispatch_lease_owner text NOT NULL DEFAULT '',
  dispatch_lease_version bigint NOT NULL DEFAULT 0 CHECK (dispatch_lease_version >= 0),
  response_ciphertext bytea,
  response_digest bytea,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (message_id, session_id, through_sequence),
  UNIQUE (actor_id, call_id),
  FOREIGN KEY (actor_id, source, call_id) REFERENCES model_call_ledger(owner_id, source, call_id) ON DELETE RESTRICT,
  FOREIGN KEY (message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT,
  CHECK ((state = 'settled') = (response_ciphertext IS NOT NULL AND response_digest IS NOT NULL)),
  CHECK (response_digest IS NULL OR octet_length(response_digest) = 32),
  CHECK (response_ciphertext IS NULL OR octet_length(response_ciphertext) BETWEEN 1 AND 1500000),
  CHECK ((state = 'reserved' AND dispatch_lease_owner = '' AND dispatch_lease_version = 0)
      OR (state <> 'reserved' AND dispatch_lease_owner <> '' AND dispatch_lease_version > 0))
);
CREATE UNIQUE INDEX conversation_main_agent_model_one_inflight
  ON conversation_main_agent_model_calls(message_id) WHERE state IN ('reserved', 'dispatched');

-- Only tool requests actually present in a metered model response may be
-- dispatched. Arguments are represented by a digest, not retained in clear.
CREATE TABLE conversation_main_agent_issued_tool_calls (
  message_id text NOT NULL,
  session_id text NOT NULL,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  call_id text NOT NULL CHECK (length(call_id) BETWEEN 1 AND 256),
  model_call_id text NOT NULL CHECK (length(model_call_id) BETWEEN 8 AND 128),
  tool_name text NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 128),
  request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  PRIMARY KEY (message_id, session_id, call_id),
  FOREIGN KEY (actor_id, model_call_id) REFERENCES conversation_main_agent_model_calls(actor_id, call_id) ON DELETE RESTRICT
);

-- Tool dispatch is fenced independently from model usage, with no Task ID.
-- A dispatched but unconfirmed call stays unknown and is never blindly replayed.
CREATE TABLE conversation_main_agent_tool_calls (
  message_id text NOT NULL REFERENCES conversation_message_routes(message_id) ON DELETE RESTRICT,
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  conversation_id text NOT NULL,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  checkpoint_through_sequence bigint NOT NULL CHECK (checkpoint_through_sequence BETWEEN 0 AND 9007199254740991),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  project_id text REFERENCES projects(id) ON DELETE RESTRICT,
  call_id text NOT NULL CHECK (length(call_id) BETWEEN 1 AND 256),
  model_call_id text NOT NULL CHECK (length(model_call_id) BETWEEN 8 AND 128),
  tool_name text NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 128),
  request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  state text NOT NULL CHECK (state IN ('prepared', 'dispatched', 'settled', 'unknown')),
  dispatch_lease_owner text NOT NULL DEFAULT '',
  dispatch_lease_version bigint NOT NULL DEFAULT 0 CHECK (dispatch_lease_version >= 0),
  response_ciphertext bytea,
  response_digest bytea,
  rendered_result_digest bytea,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (message_id, session_id, call_id),
  UNIQUE (service_instance_id, owner_id, actor_id, conversation_id, session_id, call_id),
  FOREIGN KEY (actor_id, model_call_id) REFERENCES conversation_main_agent_model_calls(actor_id, call_id) ON DELETE RESTRICT,
  FOREIGN KEY (message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT,
  CHECK ((state = 'settled') = (response_ciphertext IS NOT NULL AND response_digest IS NOT NULL)),
  CHECK (response_digest IS NULL OR octet_length(response_digest) = 32),
  CHECK ((state = 'settled') = (rendered_result_digest IS NOT NULL)),
  CHECK (rendered_result_digest IS NULL OR octet_length(rendered_result_digest) = 32),
  CHECK (response_ciphertext IS NULL OR octet_length(response_ciphertext) BETWEEN 1 AND 1500000),
  CHECK ((state = 'prepared' AND dispatch_lease_owner = '' AND dispatch_lease_version = 0)
      OR (state <> 'prepared' AND dispatch_lease_owner <> '' AND dispatch_lease_version > 0))
);

-- Facts from a durably stored checkpoint page. A caller must compare the
-- result digest with the tool settlement; sequence advancement alone is not
-- proof that a particular result was incorporated.
CREATE TABLE conversation_main_agent_tool_checkpoint_results (
  message_id text NOT NULL,
  session_id text NOT NULL,
  call_id text NOT NULL,
  result_event_sequence bigint NOT NULL CHECK (result_event_sequence BETWEEN 0 AND 9007199254740991),
  checkpoint_digest bytea NOT NULL CHECK (octet_length(checkpoint_digest) = 32),
  rendered_result_digest bytea NOT NULL CHECK (octet_length(rendered_result_digest) = 32),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (message_id, session_id, call_id),
  FOREIGN KEY (message_id, session_id, call_id)
    REFERENCES conversation_main_agent_tool_calls(message_id, session_id, call_id) ON DELETE RESTRICT
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_main_agent_turn_inputs) OR
     EXISTS (SELECT 1 FROM conversation_main_agent_tool_checkpoint_results) OR
     EXISTS (SELECT 1 FROM conversation_main_agent_tool_calls) OR
     EXISTS (SELECT 1 FROM conversation_main_agent_issued_tool_calls) OR
     EXISTS (SELECT 1 FROM conversation_main_agent_model_calls) OR
     EXISTS (SELECT 1 FROM conversation_message_routes WHERE main_agent_dispatch_closed OR main_agent_tools_enabled) THEN
    RAISE EXCEPTION 'cannot remove main Agent dispatch evidence';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE conversation_main_agent_tool_checkpoint_results;
DROP TABLE conversation_main_agent_tool_calls;
DROP TABLE conversation_main_agent_issued_tool_calls;
DROP TABLE conversation_main_agent_model_calls;
DROP TABLE conversation_main_agent_turn_inputs;
ALTER TABLE conversation_message_routes DROP COLUMN main_agent_dispatch_closed, DROP COLUMN main_agent_tools_enabled;
