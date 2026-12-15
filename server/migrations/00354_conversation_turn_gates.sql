-- +goose Up
-- A user gate belongs to the accepted Turn and an already prepared, exact
-- DSH tool call. It does not grant permission or change a route's state.
CREATE TABLE conversation_turn_gates (
  id text PRIMARY KEY CHECK (id ~ '^r[a-z0-9]{7}$'),
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  actor_id text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  conversation_id text NOT NULL,
  project_id text REFERENCES projects(id) ON DELETE RESTRICT,
  message_id text NOT NULL REFERENCES conversation_message_routes(message_id) ON DELETE RESTRICT,
  session_id text NOT NULL CHECK (length(session_id) BETWEEN 1 AND 128),
  call_id text NOT NULL CHECK (length(call_id) BETWEEN 1 AND 256),
  model_call_id text NOT NULL CHECK (length(model_call_id) BETWEEN 8 AND 128),
  tool_name text NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 128),
  request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  authorization_digest bytea NOT NULL CHECK (octet_length(authorization_digest) = 32),
  route_input_digest bytea NOT NULL CHECK (octet_length(route_input_digest) = 32),
  actor_execution_epoch bigint NOT NULL CHECK (actor_execution_epoch > 0),
  checkpoint_through_sequence bigint NOT NULL CHECK (checkpoint_through_sequence BETWEEN 0 AND 9007199254740991),
  checkpoint_digest bytea NOT NULL CHECK (octet_length(checkpoint_digest) = 32),
  version bigint NOT NULL CHECK (version > 0),
  kind text NOT NULL CHECK (kind IN ('clarification', 'approval')),
  question text NOT NULL DEFAULT '',
  approval jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(approval) = 'object'),
  host_id text REFERENCES hosts(id) ON DELETE RESTRICT,
  host_owner_id text REFERENCES users(id) ON DELETE RESTRICT,
  host_owner_execution_epoch bigint,
  host_runtime_generation bigint,
  host_runtime_instance_id text,
  host_control_version bigint,
  host_member_grant_version uuid,
  project_host_resource_version bigint,
  status text NOT NULL CHECK (status IN ('pending', 'answered', 'approved', 'rejected', 'expired', 'cancelled')),
  response_ciphertext bytea,
  response_digest bytea,
  expires_at timestamptz,
  responded_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (message_id, version),
  UNIQUE (message_id, session_id, call_id),
  FOREIGN KEY (message_id, owner_id, conversation_id, actor_id)
    REFERENCES conversation_messages(id, owner_id, conversation_id, actor_id) ON DELETE RESTRICT,
  FOREIGN KEY (message_id, session_id, call_id)
    REFERENCES conversation_main_agent_tool_calls(message_id, session_id, call_id) ON DELETE RESTRICT,
  CHECK (expires_at IS NULL OR expires_at > created_at),
  CHECK ((kind = 'clarification' AND question <> '' AND approval = '{}'::jsonb AND host_id IS NULL
          AND host_owner_id IS NULL AND host_owner_execution_epoch IS NULL AND host_runtime_generation IS NULL AND host_runtime_instance_id IS NULL
          AND host_control_version IS NULL AND host_member_grant_version IS NULL AND project_host_resource_version IS NULL
          AND status IN ('pending', 'answered', 'cancelled'))
      OR (kind = 'approval' AND question = '' AND approval <> '{}'::jsonb AND host_id IS NOT NULL
          AND host_owner_id IS NOT NULL AND host_owner_execution_epoch IS NOT NULL AND host_owner_execution_epoch > 0
          AND host_runtime_generation IS NOT NULL AND host_runtime_generation > 0
          AND host_runtime_instance_id IS NOT NULL AND length(host_runtime_instance_id) > 0
          AND host_control_version IS NOT NULL AND host_control_version >= 0
          AND status IN ('pending', 'approved', 'rejected', 'expired', 'cancelled'))),
  CHECK ((status = 'answered' AND response_ciphertext IS NOT NULL AND response_digest IS NOT NULL AND octet_length(response_digest) = 32)
      OR (status <> 'answered' AND response_ciphertext IS NULL AND response_digest IS NULL)),
  CHECK (kind <> 'approval' OR
      ((host_owner_id = actor_id AND host_member_grant_version IS NULL)
       OR (host_owner_id <> actor_id AND host_member_grant_version IS NOT NULL))),
  CHECK (kind <> 'approval' OR
      ((project_id IS NULL AND project_host_resource_version IS NULL)
       OR (project_id IS NOT NULL AND project_host_resource_version IS NOT NULL AND project_host_resource_version > 0))),
  CHECK ((status = 'pending' AND responded_at IS NULL) OR (status <> 'pending' AND responded_at IS NOT NULL)),
  CHECK (response_ciphertext IS NULL OR octet_length(response_ciphertext) BETWEEN 29 AND 65564)
);

CREATE INDEX conversation_turn_gates_active
  ON conversation_turn_gates(service_instance_id, owner_id, actor_id, conversation_id, message_id, version)
  WHERE status = 'pending';

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM conversation_turn_gates) THEN
    RAISE EXCEPTION 'cannot remove persisted Turn user requests';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE conversation_turn_gates;
