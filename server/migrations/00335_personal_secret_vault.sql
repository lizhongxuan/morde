-- +goose Up
CREATE TABLE personal_secrets (
  id                       text PRIMARY KEY CHECK (id ~ '^v[a-z0-9]{7}$'),
  owner_id                 text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name                     text NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 80 AND name = btrim(name)),
  target_kind              text NOT NULL CHECK (target_kind IN ('host', 'device', 'workspace')),
  target_id                text NOT NULL CHECK (octet_length(target_id) BETWEEN 8 AND 128),
  capability               text NOT NULL,
  purpose                  text NOT NULL CHECK (purpose IN (
    'api_key', 'access_token', 'refresh_token', 'password', 'ssh_private_key', 'signing_secret', 'service_identity'
  )),
  version                  bigint NOT NULL CHECK (version >= 1),
  secret_ciphertext        bytea,
  fingerprint_key_ciphertext bytea,
  created_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  revoked_at               timestamptz,
  UNIQUE (id, owner_id),
  CHECK (
    (target_kind = 'host' AND target_id ~ '^h[a-z0-9]{7}$' AND capability IN (
      'computer.observe', 'computer.operate', 'host.command', 'workspace.read', 'workspace.write', 'workspace.restore'
    )) OR
    (target_kind = 'device' AND target_id ~ '^i[a-z0-9]{7}$' AND capability IN (
      'computer.observe', 'computer.operate', 'workspace.sync'
    )) OR
    (target_kind = 'workspace' AND target_id ~ '^w[a-z0-9]{7}$' AND capability IN (
      'workspace.read', 'workspace.write', 'workspace.restore'
    ))
  ),
  CHECK (
    (revoked_at IS NULL AND secret_ciphertext IS NOT NULL AND fingerprint_key_ciphertext IS NOT NULL
      AND octet_length(secret_ciphertext) BETWEEN 29 AND 32796
      AND octet_length(fingerprint_key_ciphertext) = 60) OR
    (revoked_at IS NOT NULL AND secret_ciphertext IS NULL AND fingerprint_key_ciphertext IS NULL)
  )
);

CREATE INDEX personal_secrets_owner_created_idx
  ON personal_secrets(owner_id, created_at DESC, id);

-- +goose StatementBegin
CREATE FUNCTION enforce_personal_secret_transition() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.owner_id IS DISTINCT FROM OLD.owner_id OR
     NEW.target_kind IS DISTINCT FROM OLD.target_kind OR
     NEW.target_id IS DISTINCT FROM OLD.target_id OR
     NEW.capability IS DISTINCT FROM OLD.capability OR
     NEW.purpose IS DISTINCT FROM OLD.purpose THEN
    RAISE EXCEPTION 'personal secret owner and scope are immutable' USING ERRCODE = '23514';
  END IF;
  IF OLD.revoked_at IS NOT NULL THEN
    RAISE EXCEPTION 'revoked personal secrets are terminal' USING ERRCODE = '23514';
  END IF;
  IF NEW.version <> OLD.version + 1 THEN
    RAISE EXCEPTION 'personal secret version must advance by one' USING ERRCODE = '23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER personal_secrets_transition_guard
  BEFORE UPDATE ON personal_secrets
  FOR EACH ROW EXECUTE FUNCTION enforce_personal_secret_transition();
-- +goose StatementEnd

CREATE TABLE personal_secret_mutations (
  owner_id             text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  idempotency_key      text NOT NULL CHECK (idempotency_key ~ '^[A-Za-z0-9._~-]{8,128}$'),
  secret_id            text NOT NULL,
  mutation_kind        text NOT NULL CHECK (mutation_kind IN ('create', 'rotate', 'revoke')),
  expected_version     bigint NOT NULL CHECK (expected_version >= 0),
  result_version       bigint NOT NULL CHECK (result_version >= 1),
  request_fingerprint  bytea,
  created_at           timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (owner_id, idempotency_key),
  FOREIGN KEY (secret_id, owner_id) REFERENCES personal_secrets(id, owner_id) ON DELETE RESTRICT,
  CHECK (
    (mutation_kind = 'create' AND expected_version = 0 AND result_version = 1) OR
    (mutation_kind IN ('rotate', 'revoke') AND expected_version >= 1
      AND expected_version < 9223372036854775807 AND result_version = expected_version + 1)
  ),
  CHECK (
    (mutation_kind = 'revoke' AND request_fingerprint IS NULL) OR
    (mutation_kind IN ('create', 'rotate') AND
      (request_fingerprint IS NULL OR octet_length(request_fingerprint) = 32))
  )
);

CREATE INDEX personal_secret_mutations_secret_idx
  ON personal_secret_mutations(owner_id, secret_id, created_at);

CREATE TABLE personal_secret_events (
  owner_id        text NOT NULL,
  idempotency_key text NOT NULL,
  secret_id       text NOT NULL,
  action          text NOT NULL CHECK (action IN ('create', 'rotate', 'revoke')),
  name            text NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 80),
  target_kind     text NOT NULL CHECK (target_kind IN ('host', 'device', 'workspace')),
  target_id       text NOT NULL CHECK (octet_length(target_id) BETWEEN 8 AND 128),
  capability      text NOT NULL,
  purpose         text NOT NULL CHECK (purpose IN (
    'api_key', 'access_token', 'refresh_token', 'password', 'ssh_private_key', 'signing_secret', 'service_identity'
  )),
  version         bigint NOT NULL CHECK (version >= 1),
  created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (owner_id, idempotency_key),
  FOREIGN KEY (owner_id, idempotency_key)
    REFERENCES personal_secret_mutations(owner_id, idempotency_key) ON DELETE RESTRICT,
  FOREIGN KEY (secret_id, owner_id)
    REFERENCES personal_secrets(id, owner_id) ON DELETE RESTRICT
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM personal_secrets) OR EXISTS (SELECT 1 FROM personal_secret_events) THEN
    RAISE EXCEPTION 'cannot remove personal secret vault while secret history exists';
  END IF;
END $$;
-- +goose StatementEnd

DROP TABLE personal_secret_events;
DROP INDEX personal_secret_mutations_secret_idx;
DROP TABLE personal_secret_mutations;
DROP TRIGGER personal_secrets_transition_guard ON personal_secrets;
DROP FUNCTION enforce_personal_secret_transition();
DROP INDEX personal_secrets_owner_created_idx;
DROP TABLE personal_secrets;
