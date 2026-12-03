package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
)

// verifyHistoricalMCPConnectorOAuthFlowKeys authenticates even expired flows;
// it neither consumes authorization state nor contacts the provider.
func (s *Store) verifyHistoricalMCPConnectorOAuthFlowKeys(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `SELECT f.id,f.owner_id,f.connector_id,f.connector_revision,f.state_hash,
f.payload_cipher,f.expires_at,c.id IS NOT NULL,COALESCE(c.owner_id,'')
FROM mcp_connector_oauth_flows f LEFT JOIN mcp_connectors c ON c.id=f.connector_id ORDER BY f.id`)
	if err != nil {
		return 0, fmt.Errorf("inspect historical MCP OAuth flow encryption: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var flow app.MCPConnectorOAuthFlow
		var connectorPresent bool
		var connectorOwner string
		if err := rows.Scan(&flow.ID, &flow.OwnerID, &flow.ConnectorID, &flow.ConnectorRevision,
			&flow.StateHash, &flow.PayloadCipher, &flow.ExpiresAt, &connectorPresent, &connectorOwner); err != nil {
			return 0, fmt.Errorf("read historical MCP OAuth flow identity: %w", err)
		}
		if !connectorPresent || connectorOwner != flow.OwnerID || app.VerifyMCPConnectorOAuthFlowKey(s.operationResultSealer.Load(), flow) != nil {
			return 0, operationResultKeyUnverified()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate historical MCP OAuth flow encryption: %w", err)
	}
	return count, nil
}
