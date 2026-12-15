-- +goose Up
CREATE TABLE event_trigger_delivery_identities (
  trigger_id           text NOT NULL,
  owner_id             text NOT NULL,
  external_delivery_id text NOT NULL CHECK (external_delivery_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$'),
  receipt_id           text NOT NULL CHECK (receipt_id ~ '^o[a-z0-9]{7}$'),
  payload_sha256       bytea NOT NULL CHECK (octet_length(payload_sha256) = 32),
  received_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
  retain_until         timestamptz NOT NULL,
  PRIMARY KEY (trigger_id, external_delivery_id),
  UNIQUE (receipt_id),
  FOREIGN KEY (trigger_id, owner_id) REFERENCES event_triggers(id, owner_id) ON DELETE CASCADE,
  CHECK (retain_until >= received_at + INTERVAL '7 days')
);

CREATE INDEX event_trigger_delivery_identities_hash_idx
  ON event_trigger_delivery_identities(trigger_id, payload_sha256, received_at DESC);
CREATE INDEX event_trigger_delivery_identities_retention_idx
  ON event_trigger_delivery_identities(retain_until, trigger_id, external_delivery_id);

CREATE TABLE event_trigger_delivery_outbox (
  receipt_id            text PRIMARY KEY REFERENCES event_trigger_delivery_identities(receipt_id) ON DELETE CASCADE,
  trigger_id             text NOT NULL,
  owner_id               text NOT NULL,
  trigger_revision       bigint NOT NULL CHECK (trigger_revision > 0),
  secret_version         bigint NOT NULL CHECK (secret_version > 0),
  event_type             text NOT NULL CHECK (event_type ~ '^[a-z][a-z0-9_.:-]{0,95}$'),
  status                 text NOT NULL CHECK (status IN ('pending', 'ignored', 'pending_review', 'processing', 'dispatched', 'failed', 'unknown')),
  payload_ciphertext     bytea,
  payload_expires_at     timestamptz,
  attempts               integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  lease_owner            text NOT NULL DEFAULT '',
  lease_version          bigint NOT NULL DEFAULT 0 CHECK (lease_version >= 0),
  lease_until            timestamptz,
  available_at           timestamptz NOT NULL DEFAULT clock_timestamp(),
  error_code             text NOT NULL DEFAULT '' CHECK (error_code = '' OR error_code ~ '^[a-z][a-z0-9_]{0,63}$'),
  received_at            timestamptz NOT NULL DEFAULT clock_timestamp(),
  dispatched_at          timestamptz,
  created_at             timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at             timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (trigger_id, owner_id) REFERENCES event_triggers(id, owner_id) ON DELETE CASCADE,
  CHECK (
    (payload_ciphertext IS NULL AND payload_expires_at IS NULL) OR
    (payload_ciphertext IS NOT NULL AND octet_length(payload_ciphertext) BETWEEN 28 AND 262172 AND payload_expires_at IS NOT NULL)
  ),
  CHECK (status <> 'ignored' OR payload_ciphertext IS NULL),
  CHECK ((status = 'processing') = (lease_owner <> '' AND lease_until IS NOT NULL)),
  CHECK (status <> 'processing' OR (attempts > 0 AND lease_version > 0)),
  CHECK ((status = 'dispatched') = (dispatched_at IS NOT NULL))
);

CREATE INDEX event_trigger_delivery_outbox_claim_idx
  ON event_trigger_delivery_outbox(available_at, received_at, receipt_id) WHERE status = 'pending';
CREATE INDEX event_trigger_delivery_outbox_expired_lease_idx
  ON event_trigger_delivery_outbox(lease_until, receipt_id) WHERE status = 'processing';
CREATE INDEX event_trigger_delivery_outbox_trigger_status_idx
  ON event_trigger_delivery_outbox(trigger_id, status, received_at DESC);
CREATE INDEX event_trigger_delivery_outbox_payload_expiry_idx
  ON event_trigger_delivery_outbox(payload_expires_at, receipt_id) WHERE payload_ciphertext IS NOT NULL;

CREATE TABLE event_trigger_delivery_quota_guard (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
INSERT INTO event_trigger_delivery_quota_guard(singleton) VALUES (true);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM event_trigger_delivery_outbox) OR
     EXISTS (SELECT 1 FROM event_trigger_delivery_identities) THEN
    RAISE EXCEPTION 'cannot remove webhook delivery receipt or outbox history';
  END IF;
END
$$;
-- +goose StatementEnd

DROP TABLE event_trigger_delivery_quota_guard;
DROP INDEX event_trigger_delivery_outbox_payload_expiry_idx;
DROP INDEX event_trigger_delivery_outbox_trigger_status_idx;
DROP INDEX event_trigger_delivery_outbox_expired_lease_idx;
DROP INDEX event_trigger_delivery_outbox_claim_idx;
DROP TABLE event_trigger_delivery_outbox;
DROP INDEX event_trigger_delivery_identities_retention_idx;
DROP INDEX event_trigger_delivery_identities_hash_idx;
DROP TABLE event_trigger_delivery_identities;
