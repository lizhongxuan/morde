-- +goose Up
CREATE TABLE personal_skills (
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  skill_id text NOT NULL CHECK (skill_id ~ '^si_[a-z0-9]{7}$'),
  current_version bigint NOT NULL CHECK (current_version > 0),
  enabled boolean NOT NULL DEFAULT false,
  revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
  name text NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 80),
  description text NOT NULL DEFAULT '' CHECK (octet_length(description) <= 240),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (service_instance_id, owner_id, skill_id)
);

CREATE TABLE personal_skill_versions (
  service_instance_id uuid NOT NULL,
  owner_id text NOT NULL,
  skill_id text NOT NULL,
  version bigint NOT NULL CHECK (version > 0),
  manifest_sha256 bytea NOT NULL CHECK (octet_length(manifest_sha256) = 32),
  package_ciphertext bytea NOT NULL CHECK (octet_length(package_ciphertext) BETWEEN 28 AND 3145728),
  name text NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 80),
  description text NOT NULL DEFAULT '' CHECK (octet_length(description) <= 240),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (service_instance_id, owner_id, skill_id, version),
  FOREIGN KEY (service_instance_id, owner_id, skill_id)
    REFERENCES personal_skills(service_instance_id, owner_id, skill_id) ON DELETE CASCADE
);

ALTER TABLE personal_skills
  ADD CONSTRAINT personal_skills_current_version_fk
  FOREIGN KEY (service_instance_id, owner_id, skill_id, current_version)
  REFERENCES personal_skill_versions(service_instance_id, owner_id, skill_id, version)
  DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE personal_skill_import_previews (
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  preview_id text NOT NULL CHECK (preview_id ~ '^o[a-z0-9]{7}$'),
  idempotency_key text NOT NULL CHECK (idempotency_key ~ '^o[a-z0-9]{7}$'),
  manifest_sha256 bytea NOT NULL CHECK (octet_length(manifest_sha256) = 32),
  file_manifest jsonb NOT NULL CHECK (
    jsonb_typeof(file_manifest) = 'array' AND octet_length(file_manifest::text) BETWEEN 2 AND 16384
  ),
  file_count integer NOT NULL CHECK (file_count BETWEEN 1 AND 32),
  total_bytes bigint NOT NULL CHECK (total_bytes BETWEEN 1 AND 2097152),
  package_ciphertext bytea,
  state text NOT NULL CHECK (state IN ('pending', 'confirmed', 'expired')),
  expires_at timestamptz NOT NULL,
  confirm_key text CHECK (confirm_key IS NULL OR confirm_key ~ '^o[a-z0-9]{7}$'),
  skill_id text CHECK (skill_id IS NULL OR skill_id ~ '^si_[a-z0-9]{7}$'),
  skill_version bigint CHECK (skill_version IS NULL OR skill_version > 0),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (service_instance_id, owner_id, preview_id),
  UNIQUE (service_instance_id, owner_id, idempotency_key),
  FOREIGN KEY (service_instance_id, owner_id, skill_id)
    REFERENCES personal_skills(service_instance_id, owner_id, skill_id) ON DELETE RESTRICT
    DEFERRABLE INITIALLY DEFERRED,
  CHECK (
    (state = 'pending' AND package_ciphertext IS NOT NULL
      AND octet_length(package_ciphertext) BETWEEN 28 AND 3145728
      AND confirm_key IS NULL AND skill_id IS NULL AND skill_version IS NULL)
    OR
    (state = 'confirmed' AND package_ciphertext IS NULL
      AND confirm_key IS NOT NULL AND skill_id IS NOT NULL AND skill_version = 1)
    OR
    (state = 'expired' AND package_ciphertext IS NULL
      AND confirm_key IS NULL AND skill_id IS NULL AND skill_version IS NULL)
  )
);

CREATE INDEX personal_skill_import_previews_expiry
  ON personal_skill_import_previews(service_instance_id, owner_id, expires_at)
  WHERE state = 'pending';

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM personal_skill_import_previews)
     OR EXISTS (SELECT 1 FROM personal_skill_versions)
     OR EXISTS (SELECT 1 FROM personal_skills) THEN
    RAISE EXCEPTION 'cannot remove personal Skill imports while imported data exists';
  END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX personal_skill_import_previews_expiry;
DROP TABLE personal_skill_import_previews;
ALTER TABLE personal_skills DROP CONSTRAINT personal_skills_current_version_fk;
DROP TABLE personal_skill_versions;
DROP TABLE personal_skills;
