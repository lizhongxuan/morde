-- +goose Up
CREATE TABLE mcp_github_repository_scopes (
  connector_id text PRIMARY KEY REFERENCES mcp_connectors(id) ON DELETE CASCADE,
  repository text NOT NULL CHECK (
    repository ~ '^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?/[a-z0-9_.-]{1,100}$'
    AND split_part(repository, '/', 2) NOT IN ('.', '..')
  )
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM mcp_github_repository_scopes) THEN
    RAISE EXCEPTION 'remove scoped GitHub connectors before downgrading the repository authorization policy';
  END IF;
END;
$$;
-- +goose StatementEnd
DROP TABLE mcp_github_repository_scopes;
