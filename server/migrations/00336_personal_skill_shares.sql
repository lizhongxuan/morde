-- +goose Up
CREATE TABLE personal_skill_shares (
  service_instance_id uuid NOT NULL REFERENCES service_identity(instance_id) ON DELETE RESTRICT,
  owner_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  share_id text NOT NULL CHECK (share_id ~ '^ss_[a-z0-9]{7}$'),
  skill_id text NOT NULL CHECK (skill_id ~ '^si_[a-z0-9]{7}$'),
  skill_version bigint NOT NULL CHECK (skill_version > 0),
  manifest_sha256 bytea NOT NULL CHECK (octet_length(manifest_sha256) = 32),
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  owner_project_member_joined_at timestamptz NOT NULL,
  target_member_id text REFERENCES users(id) ON DELETE CASCADE,
  target_member_joined_at timestamptz,
  state text NOT NULL CHECK (state IN ('active', 'revoked')),
  revision bigint NOT NULL CHECK (revision > 0),
  idempotency_key text NOT NULL CHECK (idempotency_key ~ '^o[a-z0-9]{7}$'),
  request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  revoked_at timestamptz,
  PRIMARY KEY (service_instance_id, owner_id, share_id),
  UNIQUE (service_instance_id, owner_id, idempotency_key),
  FOREIGN KEY (service_instance_id, owner_id, skill_id, skill_version)
    REFERENCES personal_skill_versions(service_instance_id, owner_id, skill_id, version) ON DELETE RESTRICT,
  CHECK ((target_member_id IS NULL) = (target_member_joined_at IS NULL)),
  CHECK (
    (state = 'active' AND revoked_at IS NULL) OR
    (state = 'revoked' AND revoked_at IS NOT NULL AND revoked_at >= created_at)
  )
);

-- One active grant per fixed version and recipient. The empty member target is a project-wide grant.
CREATE UNIQUE INDEX personal_skill_shares_one_active_target
  ON personal_skill_shares(service_instance_id,owner_id,skill_id,skill_version,project_id,
    COALESCE(target_member_id,''))
  WHERE state='active';
CREATE INDEX personal_skill_shares_project_access
  ON personal_skill_shares(service_instance_id,project_id,state,owner_id,skill_id,skill_version);
CREATE INDEX personal_skill_shares_owner_skill_created
  ON personal_skill_shares(service_instance_id,owner_id,skill_id,created_at DESC,share_id DESC);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM personal_skill_shares) THEN
    RAISE EXCEPTION 'cannot remove personal Skill share history while share records exist';
  END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX personal_skill_shares_project_access;
DROP INDEX personal_skill_shares_owner_skill_created;
DROP INDEX personal_skill_shares_one_active_target;
DROP TABLE personal_skill_shares;
