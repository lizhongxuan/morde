package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/audit"
	"morde/server/internal/store/postgres/sqlcgen"
)

func (s *Store) CreateMCPConnector(ctx context.Context, value app.MCPConnectorRecord, entry audit.Entry) (app.MCPConnectorRecord, error) {
	if !domain.ValidMCPConnectorID(value.ID) || !domain.ValidUserID(value.OwnerID) || value.Name == "" || value.EndpointURL == "" ||
		value.Revision != 0 || value.Enabled || len(value.CredentialCipher) == 0 && value.CredentialVersion != 0 ||
		len(value.CredentialCipher) > 0 && (len(value.CredentialCipher) < 29 || value.CredentialVersion < 1 || len(value.CredentialCipher) > 32796) {
		return app.MCPConnectorRecord{}, domain.InvalidArgument("connector", "MCP connector fields are invalid")
	}
	auditEntry, err := mcpConnectorAuditParams(value.OwnerID, value.ID, entry)
	if err != nil {
		return app.MCPConnectorRecord{}, err
	}
	var created app.MCPConnectorRecord
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		queries := sqlcgen.New(tx)
		row, err := queries.CreateMCPConnector(ctx, sqlcgen.CreateMCPConnectorParams{
			ID: value.ID, OwnerID: value.OwnerID, Name: value.Name, EndpointUrl: value.EndpointURL,
			CredentialCipher: value.CredentialCipher, CredentialVersion: value.CredentialVersion,
		})
		if err != nil {
			return fmt.Errorf("create MCP connector: %w", err)
		}
		if err := storeMCPGitHubRepository(ctx, tx, value.ID, value.GitHubRepository); err != nil {
			return err
		}
		if _, err := queries.CreateAuditLog(ctx, auditEntry); err != nil {
			return fmt.Errorf("write MCP connector audit: %w", err)
		}
		created = mcpConnectorDomain(row)
		created.GitHubRepository = value.GitHubRepository
		return nil
	})
	if err != nil {
		var postgresErr *pgconn.PgError
		if errors.As(err, &postgresErr) && postgresErr.Code == "23505" {
			return app.MCPConnectorRecord{}, domain.NewError(domain.CodeConflict, "MCP connector name already exists")
		}
		return app.MCPConnectorRecord{}, err
	}
	return created, nil
}

// Fetch scoped metadata and connector revision in the same snapshot so an
// operation never sees an absent or newer repository scope on an older row.
const mcpConnectorScopedSelect = `SELECT c.id,c.owner_id,c.name,c.endpoint_url,c.enabled,c.credential_cipher,
  c.credential_version,c.revision,c.created_at,c.updated_at,COALESCE(scope.repository,'')
FROM mcp_connectors c LEFT JOIN mcp_github_repository_scopes scope ON scope.connector_id=c.id`

type mcpConnectorScanner interface {
	Scan(...any) error
}

func scanScopedMCPConnector(row mcpConnectorScanner) (app.MCPConnectorRecord, error) {
	var data sqlcgen.McpConnector
	var repository string
	if err := row.Scan(&data.ID, &data.OwnerID, &data.Name, &data.EndpointUrl, &data.Enabled,
		&data.CredentialCipher, &data.CredentialVersion, &data.Revision, &data.CreatedAt, &data.UpdatedAt, &repository); err != nil {
		return app.MCPConnectorRecord{}, err
	}
	record := mcpConnectorDomain(data)
	record.GitHubRepository = repository
	return record, nil
}

func (s *Store) ListMCPConnectors(ctx context.Context, ownerID string) ([]app.MCPConnectorRecord, error) {
	rows, err := s.pool.Query(ctx, mcpConnectorScopedSelect+` WHERE c.owner_id=$1 ORDER BY lower(c.name),c.id`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("list MCP connectors: %w", err)
	}
	defer rows.Close()
	items := make([]app.MCPConnectorRecord, 0)
	for rows.Next() {
		record, err := scanScopedMCPConnector(rows)
		if err != nil {
			return nil, fmt.Errorf("scan MCP connector: %w", err)
		}
		items = append(items, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate MCP connectors: %w", err)
	}
	return items, nil
}

func (s *Store) GetMCPConnector(ctx context.Context, ownerID, id string) (app.MCPConnectorRecord, error) {
	value, err := scanScopedMCPConnector(s.pool.QueryRow(ctx, mcpConnectorScopedSelect+` WHERE c.owner_id=$1 AND c.id=$2`, ownerID, id))
	if err != nil {
		return app.MCPConnectorRecord{}, storeError("get MCP connector", "MCP connector", err)
	}
	return value, nil
}

func storeMCPGitHubRepository(ctx context.Context, tx pgx.Tx, connectorID, repository string) error {
	if repository == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mcp_github_repository_scopes (connector_id,repository)
VALUES ($1,$2) ON CONFLICT (connector_id) DO UPDATE SET repository=EXCLUDED.repository`, connectorID, repository); err != nil {
		return fmt.Errorf("save MCP GitHub repository scope: %w", err)
	}
	return nil
}

func (s *Store) UpdateMCPConnector(ctx context.Context, ownerID string, value app.MCPConnectorRecord, expectedRevision int64, entry audit.Entry) (app.MCPConnectorRecord, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidMCPConnectorID(value.ID) || ownerID != value.OwnerID || expectedRevision < 1 || value.Name == "" || value.EndpointURL == "" ||
		len(value.CredentialCipher) > 0 && (len(value.CredentialCipher) < 29 || value.CredentialVersion < 1 || len(value.CredentialCipher) > 32796) {
		return app.MCPConnectorRecord{}, domain.InvalidArgument("connector", "MCP connector update fields are invalid")
	}
	auditEntry, err := mcpConnectorAuditParams(ownerID, value.ID, entry)
	if err != nil {
		return app.MCPConnectorRecord{}, err
	}
	var updated app.MCPConnectorRecord
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		queries := sqlcgen.New(tx)
		row, err := queries.UpdateMCPConnector(ctx, sqlcgen.UpdateMCPConnectorParams{
			OwnerID: ownerID, ID: value.ID, Name: value.Name, EndpointUrl: value.EndpointURL, Enabled: value.Enabled,
			CredentialCipher: value.CredentialCipher, CredentialVersion: value.CredentialVersion, ExpectedRevision: expectedRevision,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				if _, lookupErr := queries.GetMCPConnector(ctx, sqlcgen.GetMCPConnectorParams{OwnerID: ownerID, ID: value.ID}); lookupErr == nil {
					return domain.NewError(domain.CodeConflict, "MCP connector changed during update")
				} else if errors.Is(lookupErr, pgx.ErrNoRows) {
					return domain.NewError(domain.CodeNotFound, "MCP connector not found")
				} else {
					return fmt.Errorf("check MCP connector update: %w", lookupErr)
				}
			}
			return fmt.Errorf("update MCP connector: %w", err)
		}
		if err := storeMCPGitHubRepository(ctx, tx, value.ID, value.GitHubRepository); err != nil {
			return err
		}
		if err := fenceMCPConnectorOperations(ctx, tx, ownerID, value.ID); err != nil {
			return err
		}
		if _, err := queries.CreateAuditLog(ctx, auditEntry); err != nil {
			return fmt.Errorf("write MCP connector audit: %w", err)
		}
		updated = mcpConnectorDomain(row)
		updated.GitHubRepository = value.GitHubRepository
		return nil
	})
	if err != nil {
		var postgresErr *pgconn.PgError
		if errors.As(err, &postgresErr) && postgresErr.Code == "23505" {
			return app.MCPConnectorRecord{}, domain.NewError(domain.CodeConflict, "MCP connector name already exists")
		}
		return app.MCPConnectorRecord{}, err
	}
	return updated, nil
}

func (s *Store) DeleteMCPConnector(ctx context.Context, ownerID, id string, expectedRevision int64, entry audit.Entry) error {
	if !domain.ValidUserID(ownerID) || !domain.ValidMCPConnectorID(id) || expectedRevision < 1 {
		return domain.InvalidArgument("connector", "MCP connector deletion fields are invalid")
	}
	auditEntry, err := mcpConnectorAuditParams(ownerID, id, entry)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockProjectsUsingMCPConnector(ctx, tx, ownerID, id); err != nil {
			return err
		}
		var currentRevision int64
		if err := tx.QueryRow(ctx, `SELECT revision FROM mcp_connectors WHERE owner_id=$1 AND id=$2 FOR UPDATE`, ownerID, id).
			Scan(&currentRevision); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "MCP connector not found")
		} else if err != nil {
			return fmt.Errorf("lock MCP connector before deletion: %w", err)
		}
		if currentRevision != expectedRevision {
			return domain.NewError(domain.CodeConflict, "MCP connector changed before deletion")
		}
		if err := revokeProjectMCPConnectorOwnerInTx(ctx, tx, ownerID, id); err != nil {
			return err
		}
		queries := sqlcgen.New(tx)
		if _, err := queries.DeleteMCPConnector(ctx, sqlcgen.DeleteMCPConnectorParams{OwnerID: ownerID, ID: id, ExpectedRevision: expectedRevision}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				if _, lookupErr := queries.GetMCPConnector(ctx, sqlcgen.GetMCPConnectorParams{OwnerID: ownerID, ID: id}); lookupErr == nil {
					return domain.NewError(domain.CodeConflict, "MCP connector changed before deletion")
				} else if errors.Is(lookupErr, pgx.ErrNoRows) {
					return domain.NewError(domain.CodeNotFound, "MCP connector not found")
				} else {
					return fmt.Errorf("check MCP connector deletion: %w", lookupErr)
				}
			}
			return storeError("delete MCP connector", "MCP connector", err)
		}
		if err := fenceMCPConnectorOperations(ctx, tx, ownerID, id); err != nil {
			return err
		}
		if _, err := queries.CreateAuditLog(ctx, auditEntry); err != nil {
			return fmt.Errorf("write MCP connector audit: %w", err)
		}
		return nil
	})
}

// Keep connector deletion in the same project-then-connector lock order used
// by project grants so a concurrent grant cannot survive deletion.
func lockProjectsUsingMCPConnector(ctx context.Context, tx pgx.Tx, ownerID, connectorID string) error {
	rows, err := tx.Query(ctx, `SELECT p.id FROM projects p
JOIN project_mcp_connector_grants g ON g.project_id=p.id
WHERE g.connector_owner_id=$1 AND g.connector_id=$2 ORDER BY p.id FOR UPDATE OF p`, ownerID, connectorID)
	if err != nil {
		return fmt.Errorf("lock projects before deleting MCP connector: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			return fmt.Errorf("scan projects before deleting MCP connector: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read projects before deleting MCP connector: %w", err)
	}
	return nil
}

func fenceMCPConnectorOperations(ctx context.Context, tx pgx.Tx, ownerID, connectorID string) error {
	if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET status='cancelled', result='connector changed before dispatch', result_format='legacy', result_ciphertext=NULL, result_sha256=NULL, updated_at=clock_timestamp()
WHERE owner_id=$1 AND connector_id=$2 AND status='prepared'`, ownerID, connectorID); err != nil {
		return fmt.Errorf("cancel prepared MCP operations after connector change: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations
SET cancel_requested=true, result='connector changed while call was in flight', result_format='legacy', result_ciphertext=NULL, result_sha256=NULL, updated_at=clock_timestamp()
WHERE owner_id=$1 AND connector_id=$2 AND status='dispatched'`, ownerID, connectorID); err != nil {
		return fmt.Errorf("request cancellation of in-flight MCP operations after connector change: %w", err)
	}
	return nil
}

func mcpConnectorAuditParams(ownerID, id string, entry audit.Entry) (sqlcgen.CreateAuditLogParams, error) {
	if !domain.ValidUserID(ownerID) || entry.ActorID != ownerID || entry.ActorKind != audit.ActorSession || entry.Target != id ||
		entry.Action != audit.ActionMCPConnectorCreate && entry.Action != audit.ActionMCPConnectorUpdate &&
			entry.Action != audit.ActionMCPConnectorEnable && entry.Action != audit.ActionMCPConnectorDisable &&
			entry.Action != audit.ActionMCPConnectorCredentialRotate && entry.Action != audit.ActionMCPConnectorDelete {
		return sqlcgen.CreateAuditLogParams{}, domain.InvalidArgument("audit", "MCP connector audit entry is invalid")
	}
	return auditParams(entry)
}

func mcpConnectorDomain(row sqlcgen.McpConnector) app.MCPConnectorRecord {
	return app.MCPConnectorRecord{
		ID: row.ID, OwnerID: row.OwnerID, Name: row.Name, EndpointURL: row.EndpointUrl, Enabled: row.Enabled,
		CredentialCipher: append([]byte(nil), row.CredentialCipher...), CredentialVersion: row.CredentialVersion,
		Revision: row.Revision, CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time,
	}
}

var _ app.MCPConnectorStore = (*Store)(nil)
