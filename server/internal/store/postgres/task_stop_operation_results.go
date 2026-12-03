package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

func (s *Store) markDispatchedMCPUnknownForStop(ctx context.Context, tx pgx.Tx, taskID string) error {
	rows, err := tx.Query(ctx, `SELECT id,owner_id,operation_key,request_hash,result,result_format,result_ciphertext,result_sha256
FROM task_mcp_connector_operations WHERE task_id=$1 AND status='dispatched' ORDER BY id FOR UPDATE`, taskID)
	if err != nil {
		return fmt.Errorf("lock dispatched connector operations during stop: %w", err)
	}
	type stoppedOperation struct {
		identity operationResultIdentity
		envelope operationResultEnvelope
	}
	var operations []stoppedOperation
	for rows.Next() {
		var operation stoppedOperation
		operation.identity.Kind = operationResultKindMCP
		operation.identity.TaskID = taskID
		if err := rows.Scan(&operation.identity.OperationID, &operation.identity.OwnerID, &operation.identity.OperationKey,
			&operation.identity.RequestHash, &operation.envelope.Legacy, &operation.envelope.Format,
			&operation.envelope.Ciphertext, &operation.envelope.SHA256); err != nil {
			rows.Close()
			return fmt.Errorf("read dispatched connector operation during stop: %w", err)
		}
		operations = append(operations, operation)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate dispatched connector operations during stop: %w", err)
	}
	for _, operation := range operations {
		result, err := s.decodeOperationResult(operation.identity, operation.envelope)
		if err != nil {
			return fmt.Errorf("authenticate connector result during stop: %w", err)
		}
		envelope := operation.envelope
		if result == "" {
			envelope, err = s.encodeOperationResult(operation.identity, "MCP call outcome could not be confirmed during task stop recovery")
			if err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations SET status='unknown',result=$3,
result_format=$4,result_ciphertext=$5,result_sha256=$6,updated_at=clock_timestamp()
WHERE task_id=$1 AND id=$2 AND status='dispatched'`, taskID, operation.identity.OperationID, envelope.Legacy,
			envelope.Format, envelope.Ciphertext, envelope.SHA256); err != nil {
			return fmt.Errorf("mark dispatched connector operation unknown during stop: %w", err)
		}
	}
	return nil
}
