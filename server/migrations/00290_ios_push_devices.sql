-- +goose Up
-- The committed notification stream remains the single event source. Each
-- opted-in installation consumes it after its registration high-water mark.
CREATE TABLE ios_push_devices (
  installation_id text PRIMARY KEY,
  owner_id text NOT NULL,
  environment text NOT NULL CHECK (environment IN ('sandbox','production')),
  token_sha256 bytea NOT NULL CHECK (octet_length(token_sha256)=32),
  token_ciphertext bytea NOT NULL CHECK (octet_length(token_ciphertext) BETWEEN 92 AND 540),
  acknowledged_sequence bigint NOT NULL CHECK (acknowledged_sequence >= 0),
  attempt_sequence bigint NOT NULL DEFAULT 0 CHECK (attempt_sequence >= 0),
  attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at timestamptz NOT NULL DEFAULT '-infinity',
  lease_until timestamptz NOT NULL DEFAULT '-infinity',
  lease_version bigint NOT NULL DEFAULT 0 CHECK (lease_version >= 0),
  registered_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (environment, token_sha256),
  FOREIGN KEY (installation_id, owner_id) REFERENCES client_installations(id, owner_id) ON DELETE CASCADE
);
CREATE INDEX ios_push_devices_dispatch ON ios_push_devices(environment, next_attempt_at, installation_id);

-- +goose Down
DROP TABLE ios_push_devices;
