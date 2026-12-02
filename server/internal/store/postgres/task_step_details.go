package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func (s *Store) GetTaskStepDetail(ctx context.Context, actorID, taskID, stepID string) (app.TaskStepDetailRecord, error) {
	var result app.TaskStepDetailRecord
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		ownerID, err := taskOwnerIDForActor(ctx, tx, taskID, actorID, false, false)
		if err != nil {
			return err
		}
		var callID, toolName, phase string
		err = tx.QueryRow(ctx, `SELECT t.id,t.owner_id,st.id,t.event_seq,d.task_revision,d.payload_ciphertext,d.payload_sha256,
d.content_evidence_sha256,d.payload_size_bytes,d.truncated,COALESCE(st.tool_call_key,''),COALESCE(st.tool_name,''),
COALESCE(st.phase,''),st.status
FROM tasks t JOIN task_steps st ON st.task_id=t.id AND st.id=$3
JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id
WHERE t.id=$1 AND t.owner_id=$2`, taskID, ownerID, stepID).Scan(
			&result.TaskID, &result.OwnerID, &result.StepID, &result.EventSequence, &result.TaskRevision,
			&result.Ciphertext, &result.SHA256, &result.ContentEvidenceSHA256, &result.SizeBytes, &result.Truncated,
			&callID, &toolName, &phase, &result.ToolStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "task step detail not found")
		}
		if err != nil {
			return fmt.Errorf("read task step detail: %w", err)
		}
		if !app.ValidDSHModelToolCallID(callID) || toolName == "" || phase == "prepare" {
			return nil
		}
		switch result.ToolStatus {
		case task.StepSucceeded, task.StepFailed, task.StepUnknown:
			result.ToolReceipt, err = readTaskStepToolReceipt(ctx, tx, result, callID, toolName)
		}
		return err
	})
	return result, err
}

// Resolve the receipt in the same snapshot as the step. Its body remains in the
// dispatch journal and is never returned or used as disclosable step text.
func readTaskStepToolReceipt(ctx context.Context, tx pgx.Tx, step app.TaskStepDetailRecord, callID, toolName string) (*app.TaskStepToolReceipt, error) {
	// For a selected connector, the step records mcp_call while dispatch
	// records its approved alias. The approval binds both identities.
	rows, err := tx.Query(ctx, `SELECT source,id,status,
CASE WHEN status=$7 AND status IN ('succeeded','failed') THEN encode(sha256(convert_to(result,'UTF8')),'hex') ELSE '' END
FROM (
  SELECT 'host' AS source,id,status,result FROM task_operations
  WHERE task_id=$1 AND operation_key=$2 AND task_revision=$3 AND call_id=$4 AND tool_name=$5
  UNION ALL
  SELECT 'mcp' AS source,o.id,o.status,o.result FROM task_mcp_connector_operations o
  WHERE o.task_id=$1 AND o.operation_key=$2 AND o.task_revision=$3 AND o.call_id=$4 AND o.owner_id=$6
    AND (o.tool_name=$5 OR ($5='mcp_call' AND EXISTS (
      SELECT 1 FROM task_pending_requests p
      JOIN task_steps st ON st.task_id=p.task_id AND st.id=p.blocked_step_id
      WHERE p.task_id=o.task_id AND p.id=o.approval_id AND p.version=o.approval_version
        AND p.call_id=o.call_id AND p.task_revision=o.task_revision AND p.tool_name=o.tool_name
        AND p.request_hash=o.approval_request_hash AND p.status='approved' AND p.decision='approve'
        AND st.id=$8 AND p.blocked_step_tool_name=st.tool_name AND p.blocked_step_request_digest=st.request_digest
    )))
) receipts
LIMIT 2`, step.TaskID, app.AgentOperationKey(callID), step.TaskRevision, callID, toolName, step.OwnerID, step.ToolStatus, step.StepID)
	if err != nil {
		return nil, fmt.Errorf("read task tool receipt: %w", err)
	}
	type storedReceipt struct {
		view   app.TaskStepToolReceipt
		status task.StepStatus
	}
	values, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (storedReceipt, error) {
		var receipt storedReceipt
		err := row.Scan(&receipt.view.Source, &receipt.view.OperationID, &receipt.status, &receipt.view.ResultSHA256)
		return receipt, err
	})
	if err != nil {
		return nil, fmt.Errorf("scan task tool receipt: %w", err)
	}
	if len(values) != 1 || values[0].status != step.ToolStatus || !domain.ValidOperationID(values[0].view.OperationID) {
		return nil, nil
	}
	return &values[0].view, nil
}

// GetTaskStepToolModelUsage reads the initiator's settled ledger entry for an
// already authorized and decrypted step reference.
func (s *Store) GetTaskStepToolModelUsage(ctx context.Context, actorID, taskID, stepID string,
	ref app.TaskToolModelReference) (*app.TaskStepToolModelUsage, error) {
	value := app.TaskStepToolModelUsage{TaskToolModelReference: ref}
	err := s.pool.QueryRow(ctx, `SELECT l.input_tokens,l.output_tokens
FROM tasks t
JOIN task_steps st ON st.task_id=t.id AND st.id=$3 AND st.task_revision=$6
JOIN task_model_call_responses r ON r.task_id=t.id AND r.task_owner_id=t.owner_id AND r.initiator_id=t.initiator_id
  AND r.agent_session_id=st.agent_session_id AND r.project_id=COALESCE(t.project_id,'')
JOIN model_call_ledger l ON l.owner_id=r.owner_id AND l.source=r.source AND l.call_id=r.call_id AND l.task_id=t.id
  AND l.request_digest=r.request_digest
WHERE t.id=$1 AND t.initiator_id=$2 AND r.owner_id=$2 AND r.source='task' AND r.call_id=$4
  AND encode(r.response_digest,'hex')=$5 AND l.state='settled' AND l.input_tokens IS NOT NULL AND l.output_tokens IS NOT NULL`,
		taskID, actorID, stepID, ref.LedgerCallID, ref.ResponseSHA256, ref.TaskRevision).
		Scan(&value.InputTokens, &value.OutputTokens)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read task tool model usage: %w", err)
	}
	return &value, nil
}
