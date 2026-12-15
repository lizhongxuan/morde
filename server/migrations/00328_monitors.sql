-- +goose Up
CREATE TABLE monitors (
  id                    text PRIMARY KEY CHECK (id ~ '^n[a-z0-9]{7}$'),
  owner_id              text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  conversation_id       text NOT NULL,
  status                text NOT NULL CHECK (status IN ('enabled', 'paused', 'satisfied', 'expired', 'stopped')),
  condition_json        jsonb NOT NULL CHECK (jsonb_typeof(condition_json) = 'object'),
  policy_json           jsonb NOT NULL CHECK (jsonb_typeof(policy_json) = 'object'),
  action_json           jsonb NOT NULL CHECK (jsonb_typeof(action_json) = 'object'),
  expires_at            timestamptz NOT NULL,
  version               bigint NOT NULL CHECK (version > 0),
  authorization_version bigint NOT NULL CHECK (authorization_version > 0),
  generation            bigint NOT NULL CHECK (generation > 0),
  next_check_at         timestamptz,
  last_observation      jsonb CHECK (last_observation IS NULL OR jsonb_typeof(last_observation) = 'object'),
  lease_owner           text,
  lease_version         bigint NOT NULL DEFAULT 0 CHECK (lease_version >= 0),
  lease_generation      bigint,
  lease_expires_at      timestamptz,
  created_at            timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at            timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (id, owner_id),
  FOREIGN KEY (conversation_id, owner_id) REFERENCES conversations(id, owner_id) ON DELETE CASCADE,
  CHECK ((status = 'enabled' AND next_check_at IS NOT NULL) OR (status <> 'enabled' AND next_check_at IS NULL)),
  CHECK ((lease_owner IS NULL AND lease_generation IS NULL AND lease_expires_at IS NULL) OR
         (lease_owner IS NOT NULL AND length(lease_owner) BETWEEN 1 AND 255 AND lease_generation = generation AND lease_expires_at IS NOT NULL)),
  CHECK (last_observation IS NULL OR octet_length(last_observation::text) <= 2048)
);

CREATE INDEX monitors_due_check ON monitors(next_check_at, id)
  WHERE status = 'enabled';
CREATE INDEX monitors_owner_recent ON monitors(owner_id, created_at DESC, id DESC);

CREATE TABLE monitor_observations (
  monitor_id   text NOT NULL,
  owner_id     text NOT NULL,
  generation   bigint NOT NULL CHECK (generation > 0),
  lease_version bigint NOT NULL CHECK (lease_version > 0),
  outcome      text NOT NULL CHECK (outcome IN ('unknown', 'unsatisfied', 'satisfied', 'uncheckable')),
  reason       text NOT NULL DEFAULT '' CHECK (length(reason) <= 64 AND (reason = '' OR reason ~ '^[a-z][a-z0-9_.-]{0,63}$')),
  evidence     jsonb NOT NULL CHECK (jsonb_typeof(evidence) = 'object' AND octet_length(evidence::text) <= 1024),
  checked_at   timestamptz NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (monitor_id, generation, lease_version),
  FOREIGN KEY (monitor_id, owner_id) REFERENCES monitors(id, owner_id) ON DELETE CASCADE
);

CREATE INDEX monitor_observations_owner_recent ON monitor_observations(owner_id, monitor_id, checked_at DESC);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM monitors) OR EXISTS (SELECT 1 FROM idempotency_keys WHERE operation LIKE 'monitor.%') THEN
    RAISE EXCEPTION 'cannot remove monitor storage while monitor records or idempotency records exist';
  END IF;
END
$$;
-- +goose StatementEnd

DROP TABLE monitor_observations;
DROP TABLE monitors;
