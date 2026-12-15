package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/audit"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

// ConfirmTaskStepDetailRead commits the audit and read timestamp only if the
// authorized reader is still disclosing the exact body it opened. Task ->
// step -> detail is also the expiry lock order.
func (s *Store) ConfirmTaskStepDetailRead(ctx context.Context, principal identity.Principal, taskID, stepID string,
	digest []byte, workspaceID string) (bool, error) {
	if ctx == nil || len(digest) != sha256.Size || !domain.ValidTaskID(taskID) || !domain.ValidStepID(stepID) {
		return false, domain.InvalidArgument("task_step_detail", "task step detail read identity is invalid")
	}
	confirmed := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		ownerID, err := taskOwnerIDForActor(ctx, tx, taskID, principal.UserID, false, false)
		if err != nil {
			return err
		}
		if err := lockTaskConversationContentPrivacyInTx(ctx, tx, taskID, ownerID); err != nil {
			return err
		}
		lockedOwner, err := taskOwnerIDForActor(ctx, tx, taskID, principal.UserID, false, true)
		if err != nil {
			return err
		}
		if lockedOwner != ownerID {
			return domain.NewError(domain.CodeConflict, "task owner changed during content read")
		}
		if err := requireTaskConversationContentReadableInTx(ctx, tx, taskID, ownerID); err != nil {
			return err
		}
		var state string
		var stored []byte
		err = tx.QueryRow(ctx, `SELECT st.detail_state,d.payload_sha256
FROM task_steps st JOIN task_step_details d ON d.task_id=st.task_id AND d.step_id=st.id
WHERE st.task_id=$1 AND st.id=$2 AND d.owner_id=$3 FOR UPDATE OF st,d`, taskID, stepID, ownerID).Scan(&state, &stored)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (state != "available" || !bytes.Equal(stored, digest)) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock task step detail read: %w", err)
		}
		if workspaceID != "" {
			var visible bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM tasks t JOIN workspaces w ON w.id=t.workspace_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.workspace_id=$4
 AND w.owner_id=COALESCE(t.workspace_owner_id,t.owner_id) AND w.state='ready' AND w.deleted_at IS NULL
 AND ((t.project_id IS NULL AND w.owner_id=$3) OR (t.project_id IS NOT NULL AND EXISTS (
   SELECT 1 FROM project_members pm JOIN users u ON u.id=pm.user_id AND u.status='approved'
   WHERE pm.project_id=t.project_id AND pm.user_id=$3 AND pm.role IN ('member','owner')
 ))))`, taskID, ownerID, principal.UserID, workspaceID).Scan(&visible); err != nil {
				return fmt.Errorf("recheck task step Workspace visibility: %w", err)
			}
			if !visible {
				return nil
			}
		}
		entry := audit.Entry{ActorID: principal.UserID, ActorKind: audit.ActorKind(principal.Kind),
			Action: audit.ActionTaskStepDetailRead, Target: taskID, Detail: map[string]any{"step_id": stepID}}
		params, err := auditParams(entry)
		if err != nil {
			return err
		}
		if _, err := sqlcgen.New(tx).CreateAuditLog(ctx, params); err != nil {
			return fmt.Errorf("audit task step detail read: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_step_details SET last_read_at=clock_timestamp()
WHERE task_id=$1 AND step_id=$2`, taskID, stepID); err != nil {
			return fmt.Errorf("record task step detail read time: %w", err)
		}
		confirmed = true
		return nil
	})
	return confirmed, err
}

func (s *Store) GetTaskStepDetail(ctx context.Context, actorID, taskID, stepID string) (app.TaskStepDetailRecord, error) {
	var result app.TaskStepDetailRecord
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		ownerID, err := taskOwnerIDForActor(ctx, tx, taskID, actorID, false, false)
		if err != nil {
			return err
		}
		if err := requireTaskConversationContentReadableInTx(ctx, tx, taskID, ownerID); err != nil {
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
		result.ToolName = toolName
		if !app.ValidDSHModelToolCallID(callID) || toolName == "" || phase == "prepare" {
			return nil
		}
		switch result.ToolStatus {
		case task.StepSucceeded, task.StepFailed, task.StepUnknown:
			result.ToolReceipt, err = s.readTaskStepToolReceipt(ctx, tx, result, callID, toolName)
		}
		return err
	})
	return result, err
}

// Callers first establish the Task's actor/owner authorization. A read that
// discloses plaintext must additionally recheck this fact while holding the
// Task row lock, so a concurrent blocker cannot be ignored at confirmation.
func requireTaskConversationContentReadableInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string) error {
	reason, err := taskConversationDeliveryBlockedReason(ctx, tx, taskID, ownerID)
	if err != nil {
		return err
	}
	if reason != "" {
		return app.TaskConversationContentUnavailable()
	}
	return nil
}

// Content confirmation takes the same conversation lock as privacy revocation
// before the Task lock. A concurrent revocation either retries after this read
// or wins first and makes the read fail closed.
func lockTaskConversationContentPrivacyInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string) error {
	var initiatorID string
	if err := tx.QueryRow(ctx, `SELECT initiator_id FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).Scan(&initiatorID); err != nil {
		return fmt.Errorf("read Task conversation actor: %w", err)
	}
	_, err := lockTaskConversationPrivacyInTx(ctx, tx, taskID, ownerID, initiatorID)
	if err != nil {
		return err
	}
	return requireTaskConversationContentReadableInTx(ctx, tx, taskID, ownerID)
}

// Resolve the receipt in the same snapshot as the step. Its body remains in the
// dispatch journal and is never returned or used as disclosable step text.
func (s *Store) readTaskStepToolReceipt(ctx context.Context, tx pgx.Tx, step app.TaskStepDetailRecord, callID, toolName string) (*app.TaskStepToolReceipt, error) {
	// For a selected connector, the step records mcp_call while dispatch
	// records its approved alias. The approval binds both identities.
	rows, err := tx.Query(ctx, `SELECT source,id,status,operation_key,request_hash,result,result_format,result_ciphertext,result_sha256
FROM (
  SELECT 'host' AS source,id,status,operation_key,request_hash,result,result_format,result_ciphertext,result_sha256 FROM task_operations
  WHERE task_id=$1 AND operation_key=$2 AND task_revision=$3 AND call_id=$4 AND tool_name=$5
  UNION ALL
  SELECT 'mcp' AS source,o.id,o.status,o.operation_key,o.request_hash,o.result,o.result_format,o.result_ciphertext,o.result_sha256 FROM task_mcp_connector_operations o
  WHERE o.task_id=$1 AND o.operation_key=$2 AND o.task_revision=$3 AND o.call_id=$4 AND o.owner_id=$6
    AND (o.tool_name=$5 OR ($5='mcp_call' AND EXISTS (
      SELECT 1 FROM task_pending_requests p
      JOIN task_steps st ON st.task_id=p.task_id AND st.id=p.blocked_step_id
      WHERE p.task_id=o.task_id AND p.id=o.approval_id AND p.version=o.approval_version
        AND p.call_id=o.call_id AND p.task_revision=o.task_revision AND p.tool_name=o.tool_name
        AND p.request_hash=o.approval_request_hash AND p.status='approved' AND p.decision='approve'
        AND st.id=$7 AND p.blocked_step_tool_name=st.tool_name AND p.blocked_step_request_digest=st.request_digest
    )))
) receipts
LIMIT 2`, step.TaskID, app.AgentOperationKey(callID), step.TaskRevision, callID, toolName, step.OwnerID, step.StepID)
	if err != nil {
		return nil, fmt.Errorf("read task tool receipt: %w", err)
	}
	type storedReceipt struct {
		view        app.TaskStepToolReceipt
		status      task.StepStatus
		key         string
		requestHash []byte
		envelope    operationResultEnvelope
	}
	values, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (storedReceipt, error) {
		var receipt storedReceipt
		err := row.Scan(&receipt.view.Source, &receipt.view.OperationID, &receipt.status, &receipt.key, &receipt.requestHash,
			&receipt.envelope.Legacy, &receipt.envelope.Format, &receipt.envelope.Ciphertext, &receipt.envelope.SHA256)
		return receipt, err
	})
	if err != nil {
		return nil, fmt.Errorf("scan task tool receipt: %w", err)
	}
	if len(values) != 1 || values[0].status != step.ToolStatus || !domain.ValidOperationID(values[0].view.OperationID) {
		return nil, nil
	}
	if values[0].status == task.StepSucceeded || values[0].status == task.StepFailed {
		receipt := values[0]
		digest, err := s.operationResultReceiptSHA256(operationResultIdentity{Kind: receipt.view.Source, OwnerID: step.OwnerID,
			TaskID: step.TaskID, OperationID: receipt.view.OperationID, OperationKey: receipt.key, RequestHash: receipt.requestHash}, receipt.envelope)
		if err != nil {
			var unavailable *domain.Error
			if receipt.envelope.Format == operationResultFormatLegacy && errors.As(err, &unavailable) &&
				unavailable.Code == domain.CodeInvalidState && unavailable.Details["reason"] == "operation_result_unverified" {
				// An unbackfilled legacy result is not an authenticated checksum.
				// Retain its exact operation identity without claiming a digest.
				return &values[0].view, nil
			}
			return nil, fmt.Errorf("authenticate task tool receipt: %w", err)
		}
		values[0].view.ResultSHA256 = hex.EncodeToString(digest)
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
