-- A B01 receipt replays already-approved GitHub MCP operations and binds them
-- to the exact Task revision and immutable Workspace input/checkpoint.
-- +goose Up
CREATE TABLE task_github_issue_baselines (
  id                                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  task_id                           text NOT NULL,
  owner_id                          text NOT NULL,
  initiator_id                      text NOT NULL,
  conversation_id                   text NOT NULL,
  task_revision                     bigint NOT NULL CHECK (task_revision >= 0),
  task_authorization_version        bigint NOT NULL CHECK (task_authorization_version > 0),
  connector_id                      text NOT NULL CHECK (connector_id ~ '^k[a-z0-9]{7}$'),
  connector_owner_id                text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  project_id                        text,
  project_grant_version             bigint,
  connector_revision                bigint NOT NULL CHECK (connector_revision > 0),
  credential_version                bigint NOT NULL CHECK (credential_version >= 0),
  grant_version                     bigint NOT NULL CHECK (grant_version > 0),
  tool_schema_sha256                bytea NOT NULL CHECK (octet_length(tool_schema_sha256) = 32),
  repository                        text NOT NULL CHECK (repository ~ '^[a-z0-9][a-z0-9-]*/[a-z0-9_.-]+$'),
  issue_number                      bigint NOT NULL CHECK (issue_number > 0),
  issue_url                         text NOT NULL CHECK (octet_length(issue_url) BETWEEN 1 AND 2048),
  commit_sha                        text NOT NULL CHECK (commit_sha ~ '^[a-f0-9]{40}$'),
  root_tree_sha                     text NOT NULL CHECK (root_tree_sha ~ '^[a-f0-9]{40}$'),
  workspace_id                      text NOT NULL,
  workspace_owner_id                text NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  workspace_project_resource_version bigint NOT NULL DEFAULT 0 CHECK (workspace_project_resource_version >= 0),
  binding_version                   bigint NOT NULL CHECK (binding_version >= 0),
  input_revision                    bigint NOT NULL CHECK (input_revision >= 0),
  checkpoint_revision               bigint NOT NULL CHECK (checkpoint_revision = input_revision),
  workspace_input_sha256            bytea NOT NULL CHECK (octet_length(workspace_input_sha256) = 32),
  workspace_copy_revision           bigint,
  workspace_copy_sha256             bytea,
  workspace_copy_observed           boolean NOT NULL,
  matches_source_content            boolean NOT NULL DEFAULT false,
  receipt                           jsonb NOT NULL CHECK (jsonb_typeof(receipt) = 'object'),
  receipt_sha256                    bytea NOT NULL CHECK (octet_length(receipt_sha256) = 32),
  created_at                        timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY (task_id, owner_id, initiator_id, conversation_id)
    REFERENCES tasks(id, owner_id, initiator_id, conversation_id) ON DELETE CASCADE,
  FOREIGN KEY (workspace_id, workspace_owner_id)
    REFERENCES workspaces(id, owner_id) ON DELETE RESTRICT,
  FOREIGN KEY (workspace_id, input_revision)
    REFERENCES workspace_revisions(workspace_id, revision) ON DELETE RESTRICT,
  FOREIGN KEY (workspace_id, checkpoint_revision)
    REFERENCES workspace_revisions(workspace_id, revision) ON DELETE RESTRICT,
  FOREIGN KEY (workspace_id, workspace_copy_revision)
    REFERENCES workspace_revisions(workspace_id, revision) ON DELETE RESTRICT,
  CHECK ((project_id IS NULL AND project_grant_version IS NULL) OR
         (project_id IS NOT NULL AND project_grant_version > 0)),
  CHECK ((project_id IS NULL AND workspace_project_resource_version = 0) OR
         (project_id IS NOT NULL AND workspace_project_resource_version > 0)),
  CHECK ((workspace_copy_observed AND workspace_copy_revision = checkpoint_revision AND
          workspace_copy_sha256 IS NOT NULL AND octet_length(workspace_copy_sha256) = 32) OR
         (NOT workspace_copy_observed AND workspace_copy_revision IS NULL AND workspace_copy_sha256 IS NULL)),
  CHECK (NOT matches_source_content OR
         (workspace_copy_observed AND workspace_copy_sha256 = workspace_input_sha256)),
  UNIQUE (task_id, task_revision, receipt_sha256)
);

CREATE INDEX task_github_issue_baselines_current
  ON task_github_issue_baselines(task_id, task_revision, repository, issue_number, created_at DESC);

CREATE TABLE task_github_issue_baseline_operations (
  baseline_id                bigint NOT NULL REFERENCES task_github_issue_baselines(id) ON DELETE CASCADE,
  ordinal                    integer NOT NULL CHECK (ordinal BETWEEN 0 AND 34),
  operation_kind             text NOT NULL CHECK (operation_kind IN ('issue','commit','tree','source')),
  source_path                text NOT NULL DEFAULT '',
  operation_id               text NOT NULL REFERENCES task_mcp_connector_operations(id) ON DELETE RESTRICT,
  call_id                    text NOT NULL CHECK (octet_length(call_id) BETWEEN 1 AND 256),
  tool_name                  text NOT NULL CHECK (octet_length(tool_name) BETWEEN 1 AND 128),
  request_sha256             bytea NOT NULL CHECK (octet_length(request_sha256) = 32),
  approval_id                text NOT NULL,
  approval_version           bigint NOT NULL CHECK (approval_version > 0),
  approval_request_sha256    bytea NOT NULL CHECK (octet_length(approval_request_sha256) = 32),
  result_sha256              bytea NOT NULL CHECK (octet_length(result_sha256) = 32),
  PRIMARY KEY (baseline_id, ordinal),
  UNIQUE (baseline_id, operation_kind, source_path),
  UNIQUE (baseline_id, operation_id),
  CHECK ((operation_kind = 'source' AND source_path <> '') OR
         (operation_kind <> 'source' AND source_path = ''))
);

CREATE INDEX task_github_issue_baseline_operations_source
  ON task_github_issue_baseline_operations(operation_id, baseline_id);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_github_issue_baselines) THEN
    RAISE EXCEPTION 'cannot remove persisted GitHub Issue baseline evidence';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX task_github_issue_baseline_operations_source;
DROP TABLE task_github_issue_baseline_operations;
DROP INDEX task_github_issue_baselines_current;
DROP TABLE task_github_issue_baselines;
