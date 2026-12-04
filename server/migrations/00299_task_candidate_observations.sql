-- +goose Up
CREATE TABLE task_candidate_observations (
  id                        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  task_id                   text NOT NULL,
  owner_id                  text NOT NULL,
  observer_id               text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  client_installation_id    text NOT NULL,
  client_platform           text NOT NULL CHECK (client_platform = 'desktop'),
  task_revision             bigint NOT NULL CHECK (task_revision >= 0),
  plan_revision             bigint NOT NULL CHECK (plan_revision > 0),
  requirement_id            text NOT NULL CHECK (requirement_id ~ '^rq_[a-f0-9]{64}$'),
  requirement_manifest_sha256 text NOT NULL CHECK (requirement_manifest_sha256 ~ '^[a-f0-9]{64}$'),
  workspace_id              text NOT NULL,
  workspace_revision        bigint NOT NULL CHECK (workspace_revision >= 0),
  workspace_manifest_sha256 text NOT NULL CHECK (workspace_manifest_sha256 ~ '^[a-f0-9]{64}$'),
  client_event_id           text NOT NULL CHECK (octet_length(client_event_id) BETWEEN 1 AND 128),
  client_build_identity     text NOT NULL CHECK (octet_length(client_build_identity) BETWEEN 1 AND 128
                                AND client_build_identity ~ '^[A-Za-z0-9._:+-]+$'),
  client_build_identity_status text NOT NULL CHECK (client_build_identity_status = 'client_reported_unverified'),
  surface                   text NOT NULL CHECK (octet_length(surface) BETWEEN 1 AND 128),
  input_action              text NOT NULL CHECK (octet_length(input_action) BETWEEN 1 AND 2048),
  expected_postcondition    text NOT NULL CHECK (octet_length(expected_postcondition) BETWEEN 1 AND 2048),
  observed_result           text NOT NULL CHECK (observed_result IN ('pass', 'fail', 'inconclusive')),
  evidence_artifact_id      text REFERENCES task_artifacts(id) ON DELETE RESTRICT,
  evidence_step_id          text,
  source_kind               text NOT NULL CHECK (source_kind = 'user_client_observation'),
  request_sha256            bytea NOT NULL CHECK (octet_length(request_sha256) = 32),
  observed_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (task_id, owner_id) REFERENCES tasks(id, owner_id) ON DELETE CASCADE,
  FOREIGN KEY (client_installation_id, observer_id) REFERENCES client_installations(id, owner_id) ON DELETE RESTRICT,
  FOREIGN KEY (workspace_id, workspace_revision) REFERENCES workspace_revisions(workspace_id, revision) ON DELETE RESTRICT,
  FOREIGN KEY (task_id, evidence_step_id) REFERENCES task_steps(task_id, id) ON DELETE RESTRICT,
  CHECK ((evidence_artifact_id IS NOT NULL) <> (evidence_step_id IS NOT NULL)),
  UNIQUE (task_id, task_revision, plan_revision, requirement_id, client_installation_id, client_event_id),
  UNIQUE (task_id, task_revision, plan_revision, requirement_id, workspace_id, workspace_revision,
          workspace_manifest_sha256, client_installation_id, client_event_id)
);

CREATE INDEX task_candidate_observations_current_candidate
  ON task_candidate_observations(task_id, task_revision, plan_revision, requirement_manifest_sha256, requirement_id,
                                 workspace_id, workspace_revision, workspace_manifest_sha256, observed_at);

-- +goose Down
DROP TABLE task_candidate_observations;
