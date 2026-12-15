package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/execution"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/store/postgres/sqlcgen"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func validPendingText(value string) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= 512
}

func normalizeTaskGateWaitScope(scope string) (string, error) {
	if scope == "" {
		return task.WaitScopeWholeTask, nil
	}
	if scope != task.WaitScopeWholeTask && scope != task.WaitScopeStep {
		return "", domain.InvalidArgument("wait_scope", "task gate wait scope is invalid")
	}
	return scope, nil
}

func nonNullBytea(value []byte) []byte {
	if value == nil {
		return []byte{}
	}
	return value
}

// MCP approvals bind connector and grant details in their approval hash. The
// blocked model call has its own name and digest, which must remain immutable
// independently of that approval identity.
func stepApprovalCallBinding(progress app.TaskProgress, pending *task.PendingRequest) (string, []byte, error) {
	if pending.WaitScope != task.WaitScopeStep {
		return "", []byte{}, nil
	}
	if pending.TriggerRule != task.ApprovalTriggerExternalMCPTool {
		return pending.ToolName, pending.RequestHash, nil
	}
	call := progress.ToolCall
	if call == nil || call.CallKey != pending.CallID || pending.TaskRevision == nil || call.TaskRevision != *pending.TaskRevision ||
		(call.ToolName != pending.ToolName && (call.ToolName != "mcp_call" || !strings.HasPrefix(pending.ToolName, "mcp_"))) ||
		len(call.RequestDigest) != sha256.Size {
		return "", nil, domain.InvalidArgument("task_gate", "external MCP approval is not bound to its exact model call")
	}
	return call.ToolName, call.RequestDigest, nil
}

func validateStepTaskGateProgress(progress app.TaskProgress, requestID, waitScope, blockedStepID, callID, toolName string,
	requestHash []byte, revision *int64, operationKey, operationID string) error {
	if waitScope != task.WaitScopeStep {
		if blockedStepID != "" {
			return domain.InvalidArgument("blocked_step_id", "whole-task waits cannot name a blocked step")
		}
		return nil
	}
	if !domain.ValidPendingRequestID(requestID) || !domain.ValidStepID(blockedStepID) || revision == nil || *revision < 0 ||
		callID == "" || len(callID) > 256 || toolName == "" || len(toolName) > 128 || len(requestHash) != sha256.Size ||
		operationKey != app.AgentOperationKey(callID) || (operationID != "" && !domain.ValidOperationID(operationID)) ||
		progress.Status != task.StatusRunning || progress.WaitingReason != "" || progress.Event.Type == "task.waiting_user" ||
		!hasSingleBlockedGateStep(progress.Steps, blockedStepID) {
		return domain.InvalidArgument("task_gate", "step-scoped gate is not bound to the exact blocked Task Step and tool call")
	}
	if call := progress.ToolCall; call != nil && (call.TaskRevision != *revision || call.CallKey != callID ||
		call.ToolName != toolName || !bytes.Equal(call.RequestDigest, requestHash)) {
		return domain.InvalidArgument("task_gate", "step-scoped gate does not match the persisted tool call")
	}
	for _, step := range progress.Steps {
		if step.ID != blockedStepID {
			continue
		}
		if step.TaskRevision != nil && *step.TaskRevision != *revision ||
			step.ToolCallKey != "" && step.ToolCallKey != callID ||
			step.ToolName != "" && step.ToolName != toolName ||
			len(step.RequestDigest) != 0 && !bytes.Equal(step.RequestDigest, requestHash) {
			return domain.InvalidArgument("task_gate", "blocked Task Step has a different call identity")
		}
	}
	return nil
}

func hasSingleBlockedGateStep(steps []task.Step, blockedStepID string) bool {
	matches := 0
	for _, step := range steps {
		if step.ID == blockedStepID {
			matches++
			if step.Status != task.StepWaitingUser {
				return false
			}
		}
	}
	return matches == 1
}

// bindStepTaskGateStep gives a clarification's blocked Task Step the same
// durable call identity that an ordinary TaskToolCallProgress would attach.
// It runs inside CommitTaskProgress after the live Task/Agent fence is locked.
func bindStepTaskGateStep(progress *app.TaskProgress, blockedStepID, callID, toolName string, requestHash []byte,
	agentSessionID string, taskRevision int64) error {
	if progress == nil || agentSessionID == "" || taskRevision < 0 {
		return domain.NewError(domain.CodeConflict, "step-scoped gate Task session is unavailable")
	}
	found := false
	for index := range progress.Steps {
		step := &progress.Steps[index]
		if step.ID != blockedStepID {
			continue
		}
		if found || step.Status != task.StepWaitingUser ||
			(step.AgentSessionID != "" && step.AgentSessionID != agentSessionID) ||
			(step.TaskRevision != nil && *step.TaskRevision != taskRevision) ||
			(step.ToolCallKey != "" && step.ToolCallKey != callID) ||
			(step.ToolName != "" && step.ToolName != toolName) ||
			(len(step.RequestDigest) != 0 && !bytes.Equal(step.RequestDigest, requestHash)) {
			return domain.NewError(domain.CodeConflict, "blocked Task Step identity changed")
		}
		revision := taskRevision
		step.AgentSessionID = agentSessionID
		step.TaskRevision = &revision
		step.ToolCallKey = callID
		step.ToolName = toolName
		step.RequestDigest = append([]byte(nil), requestHash...)
		if step.Attempt < 1 {
			step.Attempt = 1
		}
		found = true
	}
	if !found {
		return domain.NewError(domain.CodeConflict, "blocked Task Step is unavailable")
	}
	return nil
}

func verifyStepTaskGateBindingTx(ctx context.Context, tx pgx.Tx, taskID, stepID, callID, toolName string,
	requestHash []byte, agentSessionID string, taskRevision int64) error {
	var storedRevision pgtype.Int8
	var storedSession, storedCallID, storedToolName, storedStatus string
	var storedHash []byte
	err := tx.QueryRow(ctx, `SELECT task_revision,COALESCE(agent_session_id,''),COALESCE(tool_call_key,''),COALESCE(tool_name,''),
COALESCE(request_digest,''::bytea),status FROM task_steps WHERE task_id=$1 AND id=$2 FOR UPDATE`, taskID, stepID).
		Scan(&storedRevision, &storedSession, &storedCallID, &storedToolName, &storedHash, &storedStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "blocked Task Step is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock blocked Task Step for gate: %w", err)
	}
	if !storedRevision.Valid || storedRevision.Int64 != taskRevision || storedSession != agentSessionID || storedCallID != callID ||
		storedToolName != toolName || !bytes.Equal(storedHash, requestHash) || storedStatus != string(task.StepWaitingUser) {
		return domain.NewError(domain.CodeConflict, "blocked Task Step identity changed")
	}
	return nil
}

func findStepTaskGateOperationIDTx(ctx context.Context, tx pgx.Tx, taskID, operationKey, callID, toolName string,
	requestHash []byte, taskRevision int64, requestedOperationID string) (string, error) {
	rows, err := tx.Query(ctx, `
SELECT id,operation_key,request_hash,COALESCE(task_revision,-1),COALESCE(call_id,''),COALESCE(tool_name,'') FROM task_operations
WHERE task_id=$1 AND operation_key=$2
UNION ALL
SELECT id,operation_key,request_hash,COALESCE(task_revision,-1),COALESCE(call_id,''),tool_name FROM task_mcp_connector_operations
WHERE task_id=$1 AND operation_key=$2`, taskID, operationKey)
	if err != nil {
		return "", fmt.Errorf("read step gate operation binding: %w", err)
	}
	defer rows.Close()
	operationID := ""
	for rows.Next() {
		var id, storedKey, storedCallID, storedToolName string
		var storedHash []byte
		var storedRevision int64
		if err := rows.Scan(&id, &storedKey, &storedHash, &storedRevision, &storedCallID, &storedToolName); err != nil {
			return "", fmt.Errorf("scan step gate operation binding: %w", err)
		}
		if operationID != "" || !domain.ValidOperationID(id) || storedKey != operationKey || storedRevision != taskRevision ||
			storedCallID != callID || storedToolName != toolName || !bytes.Equal(storedHash, requestHash) ||
			(requestedOperationID != "" && requestedOperationID != id) {
			return "", domain.NewError(domain.CodeConflict, "step gate operation identity changed")
		}
		operationID = id
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate step gate operation binding: %w", err)
	}
	if requestedOperationID != "" && operationID != requestedOperationID {
		return "", domain.NewError(domain.CodeConflict, "step gate operation is unavailable")
	}
	return operationID, nil
}

func validClarificationText(value string) bool {
	return strings.TrimSpace(value) != "" && !strings.ContainsRune(value, '\x00') && utf8.ValidString(value) && utf8.RuneCountInString(value) <= 16384
}

func validClarificationQuestion(value string) bool {
	return strings.TrimSpace(value) != "" && !strings.ContainsRune(value, '\x00') && utf8.ValidString(value) && utf8.RuneCountInString(value) <= 4096
}

const taskRootDSHCheckpointClaimPredicate = `(t.checkpoint_through_seq>=0 AND octet_length(t.checkpoint_digest)=32
  AND t.agent_session_id<>'' AND EXISTS (
    SELECT 1 FROM task_agent_sessions root_session
    WHERE root_session.task_id=t.id AND root_session.owner_id=t.owner_id
      AND root_session.session_id=t.agent_session_id AND root_session.parent_session_id IS NULL
      AND root_session.checkpoint_through_seq=t.checkpoint_through_seq
      AND root_session.checkpoint_digest=t.checkpoint_digest
  ))`

const taskHubWorkspaceSyncClaimPredicate = `(t.status='waiting_user' AND t.waiting_reason='task_hub_workspace_sync'
AND ` + taskRootDSHCheckpointClaimPredicate + ` AND EXISTS (
  SELECT 1 FROM task_hub_operations settled
  JOIN task_events wait_event ON wait_event.task_id=t.id AND wait_event.sequence=t.event_seq
  JOIN workspace_sync_sessions sync_session ON sync_session.workspace_id=settled.workspace_id AND sync_session.id=settled.sync_session_id
  WHERE settled.owner_id=t.owner_id AND settled.task_id=t.id AND settled.action='file.put'
    AND settled.status='succeeded' AND settled.sync_stage='cloud_synced'
    AND wait_event.event_type='task.waiting_user'
    AND wait_event.payload#>>'{detail,operation_key}'=settled.operation_key
    AND sync_session.task_id=settled.task_id AND sync_session.task_hub_operation_key=settled.operation_key
    AND sync_session.state='completed' AND sync_session.target_revision=settled.sync_revision
    AND sync_session.replica_id='device:'||settled.target_installation_id
) AND NOT EXISTS (
  SELECT 1 FROM task_hub_operations active
  WHERE active.owner_id=t.owner_id AND active.task_id=t.id AND active.action='file.put'
    AND active.status IN ('prepared','dispatched','unknown')
    AND active.sync_stage IN ('pending','local_applied','sync_pending')
))`

const taskExternalWaitClaimPredicate = `EXISTS (
SELECT 1 FROM task_external_waits wait
WHERE wait.task_id=t.id AND wait.owner_id=t.owner_id AND wait.task_revision=t.current_revision
  AND wait.task_revision=t.desired_revision AND wait.state='ready'
  AND wait.lease_version=t.lease_version AND wait.authorization_version=t.auth_version
  AND wait.agent_instance_id=t.agent_instance_id AND wait.agent_generation=t.agent_generation
  AND wait.agent_session_id=t.agent_session_id
  AND wait.checkpoint_through_sequence=t.checkpoint_through_seq AND wait.checkpoint_digest=t.checkpoint_digest
  AND EXISTS (SELECT 1 FROM task_agent_sessions root_session
    WHERE root_session.task_id=t.id AND root_session.owner_id=t.owner_id
      AND root_session.session_id=wait.agent_session_id AND root_session.parent_session_id IS NULL
      AND root_session.checkpoint_through_seq=wait.checkpoint_through_sequence
      AND root_session.checkpoint_digest=wait.checkpoint_digest)
)`

// A Task created by a conversation tool cannot run until the original Turn
// has closed new dispatch, its own result is present in a persisted DSH
// checkpoint, and every other already-dispatched operation has a receipt.
// Ordinary queued Tasks have no handoff row and retain their existing path.
const taskConversationHandoffClaimPredicate = `NOT EXISTS (
  SELECT 1 FROM conversation_task_handoffs handoff
  WHERE handoff.task_id=t.id AND handoff.owner_id=t.owner_id
    AND NOT (
      EXISTS (
        SELECT 1 FROM conversation_main_agent_tool_calls call
        JOIN conversation_message_routes route ON route.message_id=call.message_id
          AND route.service_instance_id=call.service_instance_id
          AND route.owner_id=call.owner_id AND route.actor_id=call.actor_id
          AND route.conversation_id=call.conversation_id
        JOIN conversation_main_agent_tool_checkpoint_results evidence
          ON evidence.message_id=call.message_id AND evidence.session_id=call.session_id
          AND evidence.call_id=call.call_id AND evidence.rendered_result_digest=call.rendered_result_digest
        JOIN conversation_main_agent_checkpoint_pages page
          ON page.service_instance_id=call.service_instance_id AND page.owner_id=call.owner_id
          AND page.actor_id=call.actor_id AND page.conversation_id=call.conversation_id
          AND page.session_id=call.session_id AND page.digest=evidence.checkpoint_digest
          AND evidence.result_event_sequence BETWEEN page.from_sequence AND page.through_sequence
        WHERE call.message_id=handoff.message_id AND call.session_id=handoff.session_id
          AND call.call_id=handoff.call_id AND call.owner_id=handoff.owner_id
          AND call.actor_id=handoff.actor_id AND call.conversation_id=handoff.conversation_id
          AND call.tool_name='create_task' AND call.state='settled'
          AND call.authorization_version=handoff.authorization_version
          AND call.checkpoint_through_sequence=handoff.checkpoint_through_sequence
          AND evidence.result_event_sequence>handoff.checkpoint_through_sequence
          AND route.execution_version=2 AND route.main_agent_dispatch_closed AND route.state='routed'
          AND EXISTS (SELECT 1 FROM conversation_messages source
            WHERE source.id=handoff.message_id AND source.owner_id=handoff.owner_id
              AND source.actor_id=handoff.actor_id AND source.conversation_id=handoff.conversation_id
              AND source.task_id=handoff.task_id AND source.delivery_status='applied')
      )
      AND NOT EXISTS (
        SELECT 1 FROM conversation_main_agent_tool_calls outstanding
        WHERE outstanding.message_id=handoff.message_id AND outstanding.session_id=handoff.session_id
          AND outstanding.call_id<>handoff.call_id AND outstanding.state IN ('dispatched','unknown')
      )
    )
)`

const taskQueuedClaimPredicate = `(t.status='queued' AND
(t.waiting_reason<>'external_conditions' OR ` + taskExternalWaitClaimPredicate + `)
AND (t.waiting_reason<>'plan_step_waits' OR ` + taskPlanStepWaitReadyClaimPredicate + `)
AND ` + taskConversationHandoffClaimPredicate + `
AND NOT EXISTS (SELECT 1 FROM task_model_recovery_schedules recovery
  WHERE recovery.task_id=t.id AND recovery.owner_id=t.owner_id AND recovery.task_revision=t.current_revision
    AND recovery.state='scheduled' AND recovery.not_before>clock_timestamp()))`

const taskQueueClaimOrder = `ORDER BY
  CASE WHEN t.created_at <= transaction_timestamp() - interval '15 minutes' THEN 0 ELSE 1 END,
  CASE WHEN t.created_at <= transaction_timestamp() - interval '15 minutes' THEN 0
       WHEN t.queue_priority='pinned' THEN 1
       WHEN t.queue_priority='normal' THEN 2
       ELSE 3 END,
  t.created_at, t.id`

// taskSettleActiveTimeAndClearAssignment is embedded into state transitions
// that revoke a Task lease outside CommitTaskProgress. It settles the current
// lease reservation and clears its markers; callers separately persist the
// started attempt interval in the same transaction before using this clause.
const taskSettleActiveTimeAndClearAssignment = `
usage_active_seconds=usage_active_seconds + CASE
  WHEN active_time_accounted_until IS NULL THEN 0
  ELSE GREATEST(0, CEIL(EXTRACT(EPOCH FROM (
    LEAST(clock_timestamp(), COALESCE(lease_expires_at, clock_timestamp())) - active_time_accounted_until
  )))::bigint)
END,
active_time_accounted_until=NULL,
active_time_attempt_started_at=NULL`

// shortcut: the age band is calculated at claim time; profile the eligible-task scan before adding a persisted fairness bucket.

func (s *Store) withTaskSnapshot(ctx context.Context, fn func(pgx.Tx) error) error {
	return withTx(ctx, func(ctx context.Context) (pgx.Tx, error) {
		return s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	}, fn)
}

// taskConversationPrivacyBlockedPredicate mirrors the materialized privacy
// fences but also sees a committed revocation before a Task delivery path has
// copied it to the Task row. A conversation match alone is not sufficient: the
// Task must have a persisted handoff or fixed snapshot reference to that turn.
const taskConversationPrivacyBlockedPredicate = `(
  EXISTS (SELECT 1 FROM main_agent_reply_stages s
    JOIN service_identity i ON i.singleton=true AND i.instance_id=s.service_instance_id
    WHERE s.owner_id=t.owner_id AND s.actor_id=t.initiator_id AND s.conversation_id=t.conversation_id AND s.state='blocked'
      AND (EXISTS (SELECT 1 FROM conversation_task_handoffs handoff
          WHERE handoff.task_id=t.id AND handoff.owner_id=t.owner_id AND handoff.message_id=s.message_id)
        OR EXISTS (SELECT 1 FROM task_events initial
          WHERE initial.task_id=t.id AND initial.sequence=1
            AND initial.payload#>'{conversation_context,message_ids}' @> jsonb_build_array(s.message_id))
        OR EXISTS (SELECT 1 FROM main_agent_reply_stage_deliveries delivery
          WHERE delivery.stage_id=s.stage_id AND EXISTS (SELECT 1 FROM task_events initial
            WHERE initial.task_id=t.id AND initial.sequence=1
              AND initial.payload#>'{conversation_context,message_ids}' @> jsonb_build_array(delivery.message_id)))))
  OR EXISTS (SELECT 1 FROM main_agent_turn_privacy_fences f
    JOIN service_identity i ON i.singleton=true AND i.instance_id=f.service_instance_id
    WHERE f.owner_id=t.owner_id AND f.actor_id=t.initiator_id AND f.conversation_id=t.conversation_id AND f.state='blocked'
      AND (EXISTS (SELECT 1 FROM conversation_task_handoffs handoff
          WHERE handoff.task_id=t.id AND handoff.owner_id=t.owner_id AND handoff.message_id=f.message_id)
        OR EXISTS (SELECT 1 FROM task_events initial
          WHERE initial.task_id=t.id AND initial.sequence=1
            AND initial.payload#>'{conversation_context,message_ids}' @> jsonb_build_array(f.message_id))
        OR EXISTS (SELECT 1 FROM main_agent_reply_stages stage
          JOIN main_agent_reply_stage_deliveries delivery ON delivery.stage_id=stage.stage_id
          WHERE stage.message_id=f.message_id AND stage.owner_id=f.owner_id AND stage.actor_id=f.actor_id
            AND stage.conversation_id=f.conversation_id AND EXISTS (SELECT 1 FROM task_events initial
              WHERE initial.task_id=t.id AND initial.sequence=1
                AND initial.payload#>'{conversation_context,message_ids}' @> jsonb_build_array(delivery.message_id)))))
  OR EXISTS (SELECT 1 FROM main_agent_turn_privacy_revocations e
    JOIN main_agent_turn_privacy_fences f ON f.message_id=e.message_id AND f.service_instance_id=e.service_instance_id
      AND f.owner_id=e.owner_id AND f.actor_id=e.actor_id AND f.conversation_id=e.conversation_id
      AND f.session_id=e.session_id AND f.authorization_version=e.authorization_version
      AND f.authorization_digest=e.authorization_digest
    JOIN service_identity i ON i.singleton=true AND i.instance_id=e.service_instance_id
    WHERE e.owner_id=t.owner_id AND e.actor_id=t.initiator_id AND e.conversation_id=t.conversation_id
      AND f.state IN ('active','blocked')
      AND (EXISTS (SELECT 1 FROM conversation_task_handoffs handoff
          WHERE handoff.task_id=t.id AND handoff.owner_id=t.owner_id AND handoff.message_id=e.message_id)
        OR EXISTS (SELECT 1 FROM task_events initial
          WHERE initial.task_id=t.id AND initial.sequence=1
            AND initial.payload#>'{conversation_context,message_ids}' @> jsonb_build_array(e.message_id))
        OR EXISTS (SELECT 1 FROM main_agent_reply_stages stage
          JOIN main_agent_reply_stage_deliveries delivery ON delivery.stage_id=stage.stage_id
          WHERE stage.message_id=e.message_id AND stage.owner_id=e.owner_id AND stage.actor_id=e.actor_id
            AND stage.conversation_id=e.conversation_id AND EXISTS (SELECT 1 FROM task_events initial
              WHERE initial.task_id=t.id AND initial.sequence=1
                AND initial.payload#>'{conversation_context,message_ids}' @> jsonb_build_array(delivery.message_id)))))
)`

func taskConversationDeliveryBlockedReason(ctx context.Context, tx pgx.Tx, taskID, ownerID string) (string, error) {
	query := `SELECT CASE WHEN t.conversation_delivery_blocked_reason IS NOT NULL
  THEN t.conversation_delivery_blocked_reason
  WHEN ` + taskConversationPrivacyBlockedPredicate + ` THEN 'privacy_context_blocked'
  ELSE '' END FROM tasks t WHERE t.id=$1 AND t.owner_id=$2`
	var reason string
	if err := tx.QueryRow(ctx, query, taskID, ownerID).Scan(&reason); err != nil {
		return "", err
	}
	return reason, nil
}

func loadTaskValidationEvidence(ctx context.Context, tx pgx.Tx, taskID string, revision int64, result string) (*app.TaskValidationEvidenceRecord, error) {
	var sequence int64
	var payload []byte
	var eventRevision pgtype.Int8
	var resultDigest []byte
	err := tx.QueryRow(ctx, `SELECT sequence,payload,task_revision,result_content_sha256
FROM task_events WHERE task_id=$1 AND event_type='task.result' ORDER BY sequence DESC LIMIT 1`, taskID).
		Scan(&sequence, &payload, &eventRevision, &resultDigest)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!eventRevision.Valid || eventRevision.Int64 != revision) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Task validation evidence event: %w", err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields == nil {
		return nil, domain.NewError(domain.CodeInvalidState, "task result event is invalid")
	}
	raw, exists := fields["validation_evidence"]
	if !exists {
		return nil, nil
	}
	var record app.TaskValidationEvidenceRecord
	if json.Unmarshal(raw, &record) != nil || record.TaskRevision != revision || record.EventSequence != sequence || len(resultDigest) != 32 {
		return nil, domain.NewError(domain.CodeInvalidState, "task validation evidence binding is invalid")
	}
	digest := sha256.Sum256([]byte(result))
	if !bytes.Equal(resultDigest, digest[:]) || record.ResultSHA256 != hex.EncodeToString(resultDigest) {
		return nil, domain.NewError(domain.CodeInvalidState, "task validation evidence result has changed")
	}
	if err := app.ValidateTaskValidationEvidenceRecord(result, record); err != nil {
		return nil, domain.NewError(domain.CodeInvalidState, "task validation evidence record is invalid")
	}
	return &record, nil
}

func (s *Store) GetTask(ctx context.Context, id, ownerID string) (app.TaskDetails, error) {
	var result app.TaskDetails
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		queries := sqlcgen.New(tx)
		taskOwnerID, err := taskOwnerIDForActor(ctx, tx, id, ownerID, false, false)
		if err != nil {
			return err
		}
		row, err := queries.GetTask(ctx, sqlcgen.GetTaskParams{ID: id, OwnerID: taskOwnerID})
		if err != nil {
			return storeError("get task", "task", err)
		}
		if !row.ProjectID.Valid && row.InitiatorID != row.OwnerID {
			return domain.NewError(domain.CodeUnauthenticated, "personal task authorization is unavailable")
		}
		conversationDeliveryBlockedReason, err := taskConversationDeliveryBlockedReason(ctx, tx, id, taskOwnerID)
		if err != nil {
			return fmt.Errorf("read Task conversation delivery status: %w", err)
		}
		if conversationDeliveryBlockedReason != "" {
			// The conversation's DSH checkpoint may contain privacy context that
			// has since been revoked. Return only the safe status projection; never
			// decrypt or expose its result, step evidence, or artifacts through the
			// Task detail endpoint.
			row.Result = ""
			row.WaitingReason = "privacy_context_reset_required"
			projected := rowTaskDomain(row)
			projected.ConversationDeliveryBlockedReason = conversationDeliveryBlockedReason
			result = app.TaskDetails{Task: projected, ConversationDeliveryBlockedReason: conversationDeliveryBlockedReason}
			return nil
		}
		if row.Result != "" && s.operationResultSealer.Load() != nil {
			identity := taskAssistantOutputIdentity(taskAssistantOutputKindResult, row.OwnerID, row.ID,
				row.ConversationID, "", row.CurrentStep, row.CurrentRevision)
			opened, found, err := s.readTaskAssistantOutputProjection(ctx, tx, identity, row.Result)
			if err != nil {
				return fmt.Errorf("open protected Task result: %w", err)
			}
			if !found {
				return domain.NewError(domain.CodeInvalidState, "protected Task result is unavailable")
			}
			row.Result = opened
		}
		var observationJSON []byte
		err = tx.QueryRow(ctx, `SELECT observation_spec FROM schedule_runs WHERE task_id=$1 AND observation_spec IS NOT NULL`, id).Scan(&observationJSON)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read scheduled task observation: %w", err)
		}
		var scheduleObservation *schedule.ObservationSpec
		if err == nil {
			var observation schedule.ObservationSpec
			if json.Unmarshal(observationJSON, &observation) != nil || observation.Validate() != nil {
				return domain.NewError(domain.CodeInvalidState, "scheduled task observation is invalid")
			}
			scheduleObservation = &observation
		}
		steps, err := s.listTaskStepsWithActivity(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("list task steps: %w", err)
		}
		if row.Status == string(task.StatusCompleted) && row.CurrentRevision == row.DesiredRevision && row.CurrentStep != "" {
			unfixed, err := queries.HasCurrentTaskUnfixedCandidate(ctx, sqlcgen.HasCurrentTaskUnfixedCandidateParams{
				TaskID: row.ID, TaskRevision: row.CurrentRevision, StepID: row.CurrentStep, Result: row.Result,
			})
			if err != nil {
				return fmt.Errorf("read current Task Workspace candidate state: %w", err)
			}
			if unfixed {
				for index := range steps {
					if steps[index].ID == row.CurrentStep {
						steps[index].Summary = app.TaskUnfixedWorkspaceCandidateSummary
						steps[index].SummaryTruncated = false
						break
					}
				}
			}
		}
		agents, err := listTaskAgentExecutions(ctx, tx, row.ID, row.OwnerID)
		if err != nil {
			return fmt.Errorf("list task Agent executions: %w", err)
		}
		items, err := queries.ListTaskBatchItems(ctx, id)
		if err != nil {
			return fmt.Errorf("list task batch items: %w", err)
		}
		artifacts, err := queries.ListTaskArtifacts(ctx, id)
		if err != nil {
			return fmt.Errorf("list task artifacts: %w", err)
		}
		var pending task.PendingRequest
		var requestHash []byte
		var pendingRevision pgtype.Int8
		var expiresAt, respondedAt, resolutionAckAt pgtype.Timestamptz
		var evidencePointer, triggerRule, rejectionConsequence string
		var blockedStepID string
		var thisCostMicros, totalCostMicros pgtype.Int8
		err = tx.QueryRow(ctx, `SELECT id, task_id, version, wait_scope, COALESCE(blocked_step_id,''), operation_key, operation_id,
kind, title, object, content, impact, call_id, COALESCE(media_preview_operation_id,''), tool_name,
task_revision, request_hash, runtime_generation, runtime_instance_id, control_version, status, decision, created_at, expires_at, responded_at, resolution_ack_at,
COALESCE(evidence_pointer,''), this_cost_micros, total_cost_micros, COALESCE(trigger_rule,''), COALESCE(rejection_consequence,'')
FROM task_pending_requests WHERE task_id=$1 ORDER BY version DESC LIMIT 1`, id).Scan(
			&pending.ID, &pending.TaskID, &pending.Version, &pending.WaitScope, &blockedStepID, &pending.OperationKey, &pending.OperationID,
			&pending.Kind, &pending.Title, &pending.Object, &pending.Content,
			&pending.Impact, &pending.CallID, &pending.MediaPreviewOperationID, &pending.ToolName, &pendingRevision, &requestHash, &pending.RuntimeGeneration,
			&pending.RuntimeInstanceID, &pending.ControlVersion, &pending.Status, &pending.Decision, &pending.CreatedAt, &expiresAt, &respondedAt,
			&resolutionAckAt, &evidencePointer, &thisCostMicros, &totalCostMicros, &triggerRule, &rejectionConsequence)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read latest task pending request: %w", err)
		}
		var pendingRequest *task.PendingRequest
		if err == nil {
			pending.RequestHash = append([]byte(nil), requestHash...)
			pending.BlockedStepID = blockedStepID
			pending.EvidencePointer = evidencePointer
			if thisCostMicros.Valid {
				value := thisCostMicros.Int64
				pending.ThisCostMicros = &value
			}
			if totalCostMicros.Valid {
				value := totalCostMicros.Int64
				pending.TotalCostMicros = &value
			}
			pending.TriggerRule = triggerRule
			pending.RejectionConsequence = rejectionConsequence
			if pendingRevision.Valid {
				revision := pendingRevision.Int64
				pending.TaskRevision = &revision
			}
			if expiresAt.Valid {
				expires := expiresAt.Time
				pending.ExpiresAt = &expires
			}
			if respondedAt.Valid {
				responded := respondedAt.Time
				pending.RespondedAt = &responded
			}
			if resolutionAckAt.Valid {
				acknowledged := resolutionAckAt.Time
				pending.ResolutionAckAt = &acknowledged
			}
			pendingRequest = &pending
		}
		clarificationRows, err := tx.Query(ctx, `SELECT id, task_id, version, model_step_id, wait_scope, task_revision, COALESCE(blocked_step_id,''),
call_id, tool_name, request_hash, operation_key, operation_id, question, questions, status, answer, answer_format, created_at, responded_at, resolution_ack_at
FROM task_clarification_requests WHERE task_id=$1 ORDER BY version`, id)
		if err != nil {
			return fmt.Errorf("list task clarification requests: %w", err)
		}
		clarifications := make([]task.ClarificationRequest, 0)
		for clarificationRows.Next() {
			var clarification task.ClarificationRequest
			var respondedAt, resolutionAckAt pgtype.Timestamptz
			var clarificationRevision pgtype.Int8
			var questionsJSON []byte
			if err := clarificationRows.Scan(&clarification.ID, &clarification.TaskID, &clarification.Version,
				&clarification.ModelStepID, &clarification.WaitScope, &clarificationRevision, &clarification.BlockedStepID,
				&clarification.CallID, &clarification.ToolName, &clarification.RequestHash, &clarification.OperationKey, &clarification.OperationID,
				&clarification.Question, &questionsJSON, &clarification.Status, &clarification.Answer,
				&clarification.AnswerFormat, &clarification.CreatedAt, &respondedAt, &resolutionAckAt); err != nil {
				clarificationRows.Close()
				return fmt.Errorf("scan task clarification request: %w", err)
			}
			if err := json.Unmarshal(questionsJSON, &clarification.Questions); err != nil {
				clarificationRows.Close()
				return fmt.Errorf("decode task clarification questions: %w", err)
			}
			if respondedAt.Valid {
				responded := respondedAt.Time
				clarification.RespondedAt = &responded
			}
			if resolutionAckAt.Valid {
				acknowledged := resolutionAckAt.Time
				clarification.ResolutionAckAt = &acknowledged
			}
			if clarificationRevision.Valid {
				revision := clarificationRevision.Int64
				clarification.TaskRevision = &revision
			}
			clarifications = append(clarifications, clarification)
		}
		if err := clarificationRows.Err(); err != nil {
			clarificationRows.Close()
			return fmt.Errorf("iterate task clarification requests: %w", err)
		}
		clarificationRows.Close()
		stopRequest, stopOperationIDs, err := loadTaskStopState(ctx, tx, id)
		if err != nil {
			return err
		}
		assistantMessage, err := s.readAssistantMessageSnapshot(ctx, tx, row)
		if err != nil {
			return err
		}
		projected := []task.Task{rowTaskDomain(row)}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls WHERE task_id=$1 AND owner_id=$2)`,
			row.ID, row.OwnerID).Scan(&projected[0].InternalTool); err != nil {
			return fmt.Errorf("read internal route tool visibility: %w", err)
		}
		if err := populateTaskRevisionProjection(ctx, tx, projected); err != nil {
			return err
		}
		if err := loadTaskModelRecoveryIntents(ctx, tx, projected); err != nil {
			return err
		}
		var resultMessagePending, resultMessagePublished, currentRevisionStarted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM conversation_result_sources source
 JOIN conversation_result_batches batch ON batch.message_id=source.batch_message_id
 JOIN service_identity instance ON instance.singleton=true AND instance.instance_id=batch.service_instance_id
 WHERE source.task_id=$1 AND source.task_revision=$2 AND source.state='pending' AND batch.state IN ('pending','processing')
), EXISTS (
 SELECT 1 FROM conversation_result_sources source
 JOIN conversation_result_batches batch ON batch.message_id=source.batch_message_id
 JOIN service_identity instance ON instance.singleton=true AND instance.instance_id=batch.service_instance_id
 WHERE source.task_id=$1 AND source.task_revision=$2 AND source.state='published' AND batch.state='published'
), EXISTS (SELECT 1 FROM task_revision_starts started
 WHERE started.task_id=$1 AND started.revision=$2)
`, row.ID, *projected[0].CurrentRevision).Scan(&resultMessagePending, &resultMessagePublished, &currentRevisionStarted); err != nil {
			return fmt.Errorf("read pending Task result message: %w", err)
		}
		var outcomeKind, outcomeMessageID string
		var outcomeContentSHA256 []byte
		err = tx.QueryRow(ctx, `SELECT publication_kind,message_id,content_sha256
FROM task_outcome_publication_slots WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3`,
			row.ID, row.OwnerID, *projected[0].CurrentRevision).Scan(&outcomeKind, &outcomeMessageID, &outcomeContentSHA256)
		var outcome *app.TaskOutcome
		if err == nil {
			var outcomeContent string
			if err := tx.QueryRow(ctx, `SELECT content FROM conversation_messages
WHERE id=$1 AND owner_id=$2 AND conversation_id=$3 AND actor_id=$4 AND role='assistant' AND delivery_status='applied'`,
				outcomeMessageID, row.OwnerID, row.ConversationID, projected[0].InitiatorID).Scan(&outcomeContent); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return domain.NewError(domain.CodeInvalidState, "stored Task outcome message is unavailable")
				}
				return fmt.Errorf("read stored Task outcome message: %w", err)
			}
			digest := sha256.Sum256([]byte(outcomeContent))
			if (outcomeKind != string(app.TaskOutcomeKindStage) && outcomeKind != string(app.TaskOutcomeKindFinal)) ||
				!equalDigest(outcomeContentSHA256, digest[:]) {
				return domain.NewError(domain.CodeInvalidState, "stored Task outcome message does not match its publication slot")
			}
			outcome = &app.TaskOutcome{TaskRevision: *projected[0].CurrentRevision,
				Kind: app.TaskOutcomeKind(outcomeKind), MessageID: outcomeMessageID}
			if outcome.Kind == app.TaskOutcomeKindFinal && row.InitiatorID == ownerID {
				var confirmedAt pgtype.Timestamptz
				confirmationErr := tx.QueryRow(ctx, `SELECT confirmed_at FROM conversation_result_confirmations
WHERE actor_id=$1 AND task_id=$2 AND task_revision=$3 AND message_id=$4`, ownerID, row.ID,
					*projected[0].CurrentRevision, outcomeMessageID).Scan(&confirmedAt)
				if confirmationErr != nil && !errors.Is(confirmationErr, pgx.ErrNoRows) {
					return fmt.Errorf("read Task result confirmation: %w", confirmationErr)
				}
				if confirmedAt.Valid {
					confirmed := confirmedAt.Time
					outcome.ConfirmedAt = &confirmed
				}
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read current Task outcome publication: %w", err)
		}
		dependencies, childJobs, resultReview, validation, err := loadTaskK2Projection(ctx, tx, row.ID, *projected[0].CurrentRevision)
		if err != nil {
			return err
		}
		validationEvidence, err := loadTaskValidationEvidence(ctx, tx, row.ID, *projected[0].CurrentRevision, row.Result)
		if err != nil {
			return err
		}
		plan, planEventSequence, err := latestTaskPlanWithSequence(ctx, tx, row.ID, *projected[0].CurrentRevision)
		if err != nil {
			return err
		}
		var previousRevisionPlan *task.Plan
		if *projected[0].CurrentRevision > 0 {
			previousRevisionPlan, _, err = latestTaskPlanBeforeRevision(ctx, tx, row.ID, *projected[0].CurrentRevision)
			if err != nil {
				return err
			}
		}
		var planEventSequencePointer *int64
		var requirementManifestConfirmation *app.TaskRequirementManifestConfirmation
		var requirementRebaseReview *app.TaskRequirementRebaseReview
		var legacyVerificationPlanPreserved bool
		var currentPlanAuthorized bool
		if plan != nil {
			sequence := planEventSequence
			planEventSequencePointer = &sequence
			// The old plan may remain available while its Agent is stopping,
			// but its confirmation is not current after a user revision is accepted.
			if row.CurrentRevision == row.DesiredRevision {
				authorized, authErr := requireCurrentTaskAuthorizationSnapshot(ctx, tx, row)
				if authErr != nil {
					return authErr
				}
				currentPlanAuthorized = authorized
				if authorized {
					if previousRevisionPlan != nil && previousRevisionPlan.RequirementManifest == nil {
						legacyVerificationPlanPreserved, err = taskKeepsLegacyVerification(ctx, tx, projected[0], plan, previousRevisionPlan)
						if err != nil {
							return err
						}
					}
					if plan.RequirementManifest != nil {
						digest, digestErr := plan.RequirementManifestDigest()
						if digestErr != nil {
							return domain.NewError(domain.CodeInvalidState, "stored task requirement manifest is invalid")
						}
						confirmation, found, confirmationErr := readTaskRequirementManifestConfirmationForPlan(ctx, tx,
							row.OwnerID, row.ID, *projected[0].CurrentRevision, plan.Revision, planEventSequence,
							row.AuthVersion, digest)
						if confirmationErr != nil {
							return confirmationErr
						}
						if found {
							requirementManifestConfirmation = &confirmation
						}
					}
					if previousRevisionPlan != nil && previousRevisionPlan.RequirementManifest != nil && plan.RequirementRebase != nil {
						confirmed, confirmationErr := readTaskRequirementRebaseConfirmationsForPlan(ctx, tx, row.OwnerID, row.ID,
							row.AuthVersion, plan, previousRevisionPlan, planEventSequence)
						if confirmationErr != nil {
							return confirmationErr
						}
						requirementRebaseReview, confirmationErr = app.BuildTaskRequirementRebaseReview(row.ID, ownerID,
							row.AuthVersion, plan, previousRevisionPlan, planEventSequence, confirmed)
						if confirmationErr != nil {
							return confirmationErr
						}
					}
				}
			}
		}
		billing, err := s.taskBilling(ctx, tx, row.ID, projected[0].InitiatorID, projected[0].ProjectID)
		if err != nil {
			return err
		}
		waitingWait, err := readLatestWaitingTaskHarnessWaitInTx(ctx, tx, row.ID)
		if err != nil {
			return err
		}
		var harnessWait *app.TaskHarnessWaitOutcome
		if waitingWait != nil {
			harnessWait = taskHarnessWaitOutcome(*waitingWait)
		}
		var externalWait *app.TaskExternalWaitOutcome
		// Resolve wait details from the current authorized plan, independently of
		// any assertion about the overall completeness of its requirements.
		if currentPlanAuthorized && plan.RequirementManifest != nil &&
			(projected[0].WaitingReason == task.WaitingReasonExternalConditions ||
				projected[0].WaitingReason == task.WaitingReasonExternalConditionsExpired) {
			wait, waitErr := currentTaskExternalWaitForOutcome(ctx, tx, projected[0], row.AuthVersion)
			if waitErr != nil {
				return waitErr
			}
			externalWait, waitErr = app.ProjectTaskExternalWaitOutcome(projected[0], plan, wait)
			if waitErr != nil {
				return domain.NewError(domain.CodeInvalidState, "stored Task external wait is invalid")
			}
		}
		result = app.TaskDetails{
			Task: projected[0], AssistantMessage: assistantMessage, CurrentRevisionStarted: &currentRevisionStarted, Outcome: outcome,
			Dependencies: dependencies, ChildJobs: childJobs, ResultReview: resultReview,
			ValidationEvidence: validationEvidence, Validation: validation,
			ResultMessagePending: resultMessagePending, ResultMessagePublished: resultMessagePublished,
			ScheduleObservation: scheduleObservation, Steps: steps, Agents: agents,
			BatchItems: mapRows(items, taskBatchItemDomain), Artifacts: mapRows(artifacts, taskArtifactDomain),
			PendingRequest: pendingRequest, HarnessWait: harnessWait, ClarificationRequests: clarifications,
			StopRequest: stopRequest, StopOperationIDs: stopOperationIDs, Plan: plan, PreviousRevisionPlan: previousRevisionPlan,
			PlanEventSequence:               planEventSequencePointer,
			RequirementManifestConfirmation: requirementManifestConfirmation, RequirementRebaseReview: requirementRebaseReview,
			LegacyVerificationPlanPreserved: legacyVerificationPlanPreserved,
			ExternalWait:                    externalWait, Billing: &billing,
		}
		return nil
	})
	if err != nil {
		return app.TaskDetails{}, err
	}
	blocked, err := s.confirmTaskConversationPrivacyReads(ctx, ownerID, []string{id})
	if err != nil {
		return app.TaskDetails{}, err
	}
	if reason := blocked[id]; reason != "" {
		projected := result.Task
		projected.Result = ""
		projected.WaitingReason = "privacy_context_reset_required"
		projected.ConversationDeliveryBlockedReason = reason
		result = app.TaskDetails{Task: projected, ConversationDeliveryBlockedReason: reason}
	}
	return result, nil
}

func currentTaskExternalWaitForOutcome(ctx context.Context, tx pgx.Tx, current task.Task, authorizationVersion int64) (*task.TaskWait, error) {
	if current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != *current.DesiredRevision {
		return nil, nil
	}
	if current.Status != task.StatusQueued && current.Status != task.StatusPaused {
		return nil, nil
	}
	wait, err := scanTaskExternalWait(tx.QueryRow(ctx, `SELECT `+taskExternalWaitColumns+` FROM task_external_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND authorization_version=$4 AND state IN ('active','ready','expired')
ORDER BY wait_seq DESC LIMIT 1`, current.ID, current.OwnerID, *current.CurrentRevision, authorizationVersion))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read current Task external wait outcome: %w", err)
	}
	return &wait, nil
}

func (s *Store) listTaskStepsWithActivity(ctx context.Context, tx pgx.Tx, taskID string) ([]task.Step, error) {
	rows, err := tx.Query(ctx, `SELECT s.id,s.task_id,s.sequence,s.attempt_no,COALESCE(s.retry_of_step_id,''),s.kind,s.status,s.title,s.summary,s.summary_truncated,
COALESCE(s.failure_reason,''),s.retryable,s.created_at,COALESCE(s.agent_session_id,''),s.task_revision,COALESCE(s.tool_call_key,''),
COALESCE(s.tool_name,''),s.request_digest,COALESCE(s.phase,''),s.detail_state,
COALESCE(mcp.status,''),COALESCE(mcp.call_id,''),COALESCE(mcp.connector_id,''),COALESCE(mcp.tool_name,''),mcp.request_hash,mcp.task_revision,mcp.result,mcp.updated_at,mcp.evidence_count,
t.owner_id,mcp.id,mcp.operation_key,mcp.result_format,mcp.result_ciphertext,mcp.result_sha256,
EXISTS (SELECT 1 FROM task_agent_instances ai WHERE ai.task_id=t.id AND ai.owner_id=t.owner_id
 AND ai.agent_generation=t.agent_generation AND ai.agent_instance_id=t.agent_instance_id AND ai.agent_session_id=t.agent_session_id
 AND ai.state='stopped' AND ((ai.stop_receipt IS NOT NULL AND ai.stop_receipt_digest=sha256(ai.stop_receipt))
   OR (ai.guardian_stop_attestation IS NOT NULL AND ai.guardian_stop_attestation_digest=sha256(ai.guardian_stop_attestation))))
FROM task_steps s JOIN tasks t ON t.id=s.task_id
LEFT JOIN LATERAL (
 SELECT id,operation_key,status,call_id,connector_id,tool_name,request_hash,task_revision,result,result_format,result_ciphertext,result_sha256,updated_at,count(*) OVER() AS evidence_count
 FROM task_mcp_connector_operations
 WHERE task_id=s.task_id AND owner_id=t.owner_id AND call_id=s.tool_call_key
 ORDER BY updated_at DESC, id DESC LIMIT 1
) mcp ON true
WHERE s.task_id=$1 ORDER BY s.sequence`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	steps := make([]task.Step, 0)
	for rows.Next() {
		var step task.Step
		var revision, mcpTaskRevision, mcpEvidenceCount pgtype.Int8
		var mcpStatus, mcpCallID, mcpConnectorID, mcpToolName pgtype.Text
		var ownerID string
		var mcpOperationID, mcpOperationKey, mcpResultFormat pgtype.Text
		var mcpCiphertext, mcpResultSHA []byte
		var mcpRequestHash []byte
		var mcpResult pgtype.Text
		var mcpUpdatedAt pgtype.Timestamptz
		var agentStopConfirmed bool
		if err := rows.Scan(&step.ID, &step.TaskID, &step.Sequence, &step.Attempt, &step.RetryOfStepID, &step.Kind, &step.Status,
			&step.Title, &step.Summary, &step.SummaryTruncated, &step.FailureReason, &step.Retryable, &step.CreatedAt, &step.AgentSessionID, &revision,
			&step.ToolCallKey, &step.ToolName, &step.RequestDigest, &step.Phase, &step.DetailState,
			&mcpStatus, &mcpCallID, &mcpConnectorID, &mcpToolName, &mcpRequestHash, &mcpTaskRevision, &mcpResult, &mcpUpdatedAt, &mcpEvidenceCount,
			&ownerID, &mcpOperationID, &mcpOperationKey, &mcpResultFormat, &mcpCiphertext, &mcpResultSHA,
			&agentStopConfirmed); err != nil {
			return nil, err
		}
		if revision.Valid {
			value := revision.Int64
			step.TaskRevision = &value
		}
		if step.FailureReason == "connector_rate_limited" {
			step.Retryable = false
			if step.Status == task.StepFailed && mcpEvidenceCount.Valid && mcpEvidenceCount.Int64 == 1 &&
				mcpStatus.Valid && mcpStatus.String == string(task.OperationFailed) &&
				mcpCallID.Valid && mcpCallID.String == step.ToolCallKey && mcpConnectorID.Valid && mcpToolName.Valid &&
				app.IsMCPConnectorOperationToolName(mcpToolName.String, mcpConnectorID.String) && len(mcpRequestHash) == 32 &&
				mcpTaskRevision.Valid && revision.Valid && mcpTaskRevision.Int64 == revision.Int64 &&
				len(step.RequestDigest) == 32 && mcpResult.Valid && mcpOperationID.Valid && mcpOperationKey.Valid && mcpResultFormat.Valid {
				decoded, err := s.decodeOperationResult(operationResultIdentity{Kind: operationResultKindMCP, OwnerID: ownerID,
					TaskID: taskID, OperationID: mcpOperationID.String, OperationKey: mcpOperationKey.String, RequestHash: mcpRequestHash},
					operationResultEnvelope{Format: mcpResultFormat.String, Legacy: mcpResult.String, Ciphertext: mcpCiphertext, SHA256: mcpResultSHA})
				if err != nil {
					return nil, fmt.Errorf("authenticate connector retry evidence: %w", err)
				}
				if seconds, ok := app.MCPConnectorTerminalRetryAfterSeconds(decoded); ok && mcpUpdatedAt.Valid {
					retryAt := mcpUpdatedAt.Time.Add(time.Duration(seconds) * time.Second)
					step.RetryAfterAt = &retryAt
					step.Retryable = agentStopConfirmed && !retryAt.After(time.Now())
				}
			}
		}
		steps = append(steps, step)
	}
	return steps, rows.Err()
}

func listTaskAgentExecutions(ctx context.Context, tx pgx.Tx, taskID, ownerID string) ([]app.TaskAgentExecution, error) {
	rows, err := tx.Query(ctx, `SELECT s.session_id,COALESCE(s.parent_session_id,''),COALESCE(s.step_id,''),COALESCE(s.spawn_key,''),s.display_name,
CASE WHEN s.parent_session_id IS NULL THEN t.current_revision ELSE s.task_revision END,
CASE WHEN s.parent_session_id IS NULL THEN 'main' ELSE 'subagent' END,
CASE WHEN live.valid AND s.activity_generation=t.agent_generation AND s.activity_revision=t.current_revision AND s.activity_sequence IS NOT NULL
  AND (s.parent_session_id IS NULL OR s.task_revision=t.current_revision) THEN s.activity_status ELSE 'unknown' END,
CASE WHEN live.valid AND s.activity_generation=t.agent_generation AND s.activity_revision=t.current_revision AND s.activity_sequence IS NOT NULL
  AND (s.parent_session_id IS NULL OR s.task_revision=t.current_revision) THEN s.activity_observed_at ELSE NULL END,
CASE WHEN live.valid AND s.activity_generation=t.agent_generation AND s.activity_revision=t.current_revision AND s.activity_sequence IS NOT NULL
  AND (s.parent_session_id IS NULL OR s.task_revision=t.current_revision) THEN s.activity_progressed_at ELSE NULL END,
CASE WHEN live.valid AND s.activity_generation=t.agent_generation AND s.activity_revision=t.current_revision AND s.activity_sequence IS NOT NULL
  AND (s.parent_session_id IS NULL OR s.task_revision=t.current_revision) THEN s.activity_phase ELSE NULL END,
CASE WHEN live.valid AND s.activity_generation=t.agent_generation AND s.activity_revision=t.current_revision AND s.activity_sequence IS NOT NULL
  AND (s.parent_session_id IS NULL OR s.task_revision=t.current_revision) THEN s.activity_state ELSE NULL END
FROM task_agent_sessions s JOIN tasks t ON t.id=s.task_id AND t.owner_id=s.owner_id
LEFT JOIN LATERAL (SELECT true AS valid FROM task_agent_instances ai
  WHERE ai.task_id=t.id AND ai.owner_id=t.owner_id AND ai.agent_generation=t.agent_generation
    AND ai.agent_instance_id=t.agent_instance_id AND ai.agent_session_id=t.agent_session_id
    AND ai.lease_owner=t.lease_owner AND ai.lease_version=t.lease_version AND ai.auth_version=t.auth_version
    AND ai.state='active' AND ai.lease_expires_at > clock_timestamp()
    AND t.status='running' AND t.lease_expires_at > clock_timestamp()
    AND (t.auth_kind='schedule_task' OR t.auth_expires_at > clock_timestamp())
  LIMIT 1) live ON true
WHERE s.task_id=$1 AND s.owner_id=$2
ORDER BY (s.parent_session_id IS NULL) DESC,s.created_at,s.session_id`, taskID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := make([]app.TaskAgentExecution, 0)
	for rows.Next() {
		var agent app.TaskAgentExecution
		var status string
		var observedAt, activityProgressedAt pgtype.Timestamptz
		var activityPhase, activityState pgtype.Text
		if err := rows.Scan(&agent.ID, &agent.ParentID, &agent.StepID, &agent.SpawnKey, &agent.DisplayName, &agent.TaskRevision, &agent.Role, &status, &observedAt, &activityProgressedAt, &activityPhase, &activityState); err != nil {
			return nil, err
		}
		agent.Status = status
		if observedAt.Valid {
			value := observedAt.Time
			agent.ObservedAt = &value
		}
		if activityProgressedAt.Valid {
			value := activityProgressedAt.Time
			agent.ActivityProgressedAt = &value
		}
		if activityPhase.Valid && activityState.Valid && validTaskAgentActivityPhase(activityPhase.String) && validTaskAgentActivityState(activityState.String) {
			agent.ActivityPhase, agent.ActivityState = activityPhase.String, activityState.String
		}
		agents = append(agents, agent)
	}
	return agents, rows.Err()
}

func (s *Store) ListTasks(ctx context.Context, ownerID string, filter app.TaskListRequest) (app.TaskPage, error) {
	limit, cursorAt, cursorID, err := pagination(filter.Page.Limit, filter.Page.Cursor)
	if err != nil {
		return app.TaskPage{}, err
	}
	for _, hostID := range filter.HostIDs {
		if !domain.ValidHostID(hostID) {
			return app.TaskPage{}, domain.InvalidArgument("host_ids", "host id is invalid")
		}
	}
	var status string
	if filter.Status != "" {
		if !validTaskStatus(filter.Status) {
			return app.TaskPage{}, domain.InvalidArgument("status", "task status is invalid")
		}
		status = string(filter.Status)
	}
	var rows []sqlcgen.Task
	visibleRows := make([]sqlcgen.Task, 0)
	var items []task.Task
	var k2Projections map[string]app.TaskK2Projection
	err = s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		var err error
		rows, err = sqlcgen.New(tx).ListTasks(ctx, sqlcgen.ListTasksParams{
			OwnerID: ownerID, Column2: filter.HostIDs, Column3: status, Column4: cursorAt, ID: cursorID, Limit: limit + 1,
		})
		if err != nil {
			return fmt.Errorf("list tasks: %w", err)
		}
		for _, row := range rows {
			if !row.ProjectID.Valid && row.InitiatorID != row.OwnerID {
				continue
			}
			visibleRows = append(visibleRows, row)
		}
		items = mapRows(visibleRows, rowTaskDomain)
		if len(items) > 0 {
			ids := make([]string, 0, len(items))
			for _, item := range items {
				ids = append(ids, item.ID)
			}
			blockedQuery := `SELECT t.id,CASE WHEN t.conversation_delivery_blocked_reason IS NOT NULL
  THEN t.conversation_delivery_blocked_reason
  WHEN ` + taskConversationPrivacyBlockedPredicate + ` THEN 'privacy_context_blocked'
  ELSE '' END FROM tasks t WHERE t.id=ANY($1::text[])
AND (t.conversation_delivery_blocked_reason IS NOT NULL OR ` + taskConversationPrivacyBlockedPredicate + `)`
			blockedRows, err := tx.Query(ctx, blockedQuery, ids)
			if err != nil {
				return fmt.Errorf("list blocked Task conversation delivery facts: %w", err)
			}
			blocked := make(map[string]string)
			for blockedRows.Next() {
				var taskID, reason string
				if err := blockedRows.Scan(&taskID, &reason); err != nil {
					blockedRows.Close()
					return fmt.Errorf("read blocked Task conversation delivery fact: %w", err)
				}
				blocked[taskID] = reason
			}
			if err := blockedRows.Err(); err != nil {
				blockedRows.Close()
				return fmt.Errorf("iterate blocked Task conversation delivery facts: %w", err)
			}
			blockedRows.Close()
			for index := range items {
				if blocked[items[index].ID] != "" {
					items[index].ConversationDeliveryBlockedReason = blocked[items[index].ID]
					items[index].Result = ""
					items[index].WaitingReason = "privacy_context_reset_required"
				}
			}
		}
		if err := populateTaskStepCounts(ctx, tx, items); err != nil {
			return err
		}
		if err := populateTaskRevisionProjection(ctx, tx, items); err != nil {
			return err
		}
		projectionItems := items
		if int32(len(projectionItems)) > limit {
			projectionItems = projectionItems[:limit]
		}
		k2Projections, err = loadTaskK2Projections(ctx, tx, projectionItems)
		return err
	})
	if err != nil {
		return app.TaskPage{}, err
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	blocked, err := s.confirmTaskConversationPrivacyReads(ctx, ownerID, ids)
	if err != nil {
		return app.TaskPage{}, err
	}
	for index := range items {
		if reason := blocked[items[index].ID]; reason != "" {
			items[index].ConversationDeliveryBlockedReason = reason
			items[index].Result = ""
			items[index].WaitingReason = "privacy_context_reset_required"
			delete(k2Projections, items[index].ID)
		}
	}
	page := app.TaskPage{Items: items, K2Projections: k2Projections}
	page.NextCursor = nextPageCursor(items, limit, func(value task.Task) (string, time.Time) { return value.ID, value.CreatedAt })
	if int32(len(items)) > limit {
		page.Items = items[:limit]
	}
	return page, nil
}

func populateTaskStepCounts(ctx context.Context, tx pgx.Tx, items []task.Task) error {
	if len(items) == 0 {
		return nil
	}
	taskIDs := make([]string, 0, len(items))
	for _, item := range items {
		taskIDs = append(taskIDs, item.ID)
	}
	rows, err := tx.Query(ctx, `
SELECT task_id,
       count(*) FILTER (WHERE kind <> 'budget')::bigint AS step_count,
       count(*) FILTER (WHERE kind <> 'budget' AND status = 'succeeded')::bigint AS completed_step_count
FROM task_steps
WHERE task_id = ANY($1::text[])
GROUP BY task_id`, taskIDs)
	if err != nil {
		return fmt.Errorf("list task step counts: %w", err)
	}
	defer rows.Close()
	type stepCounts struct {
		total     int64
		completed int64
	}
	countsByTask := make(map[string]stepCounts, len(items))
	for rows.Next() {
		var taskID string
		var counts stepCounts
		if err := rows.Scan(&taskID, &counts.total, &counts.completed); err != nil {
			return fmt.Errorf("scan task step counts: %w", err)
		}
		countsByTask[taskID] = counts
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read task step counts: %w", err)
	}
	for index := range items {
		counts := countsByTask[items[index].ID]
		items[index].StepCount = counts.total
		items[index].CompletedStepCount = counts.completed
	}
	return nil
}

func (s *Store) ListTaskEvents(ctx context.Context, ownerID, taskID string, after int64, limit int32) ([]task.Event, error) {
	page, err := s.taskEventPage(ctx, ownerID, taskID, after, limit)
	return page.Items, err
}

func (s *Store) GetTaskEventPage(ctx context.Context, ownerID, taskID string, after int64, limit int32) (app.TaskEventPage, error) {
	return s.taskEventPage(ctx, ownerID, taskID, after, limit)
}

func (s *Store) taskEventPage(ctx context.Context, ownerID, taskID string, after int64, limit int32) (app.TaskEventPage, error) {
	if after < 0 {
		return app.TaskEventPage{}, domain.InvalidArgument("after", "event cursor must be non-negative")
	}
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 500 {
		return app.TaskEventPage{}, domain.InvalidArgument("limit", "event limit is out of range")
	}
	var result app.TaskEventPage
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		var current int64
		var status string
		var conversationDeliveryBlockedReason string
		var taskOwnerID, initiatorID string
		var projectID pgtype.Text
		var err error
		taskOwnerID, err = taskOwnerIDForActor(ctx, tx, taskID, ownerID, false, false)
		if err != nil {
			return err
		}
		var internalTool bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls WHERE task_id=$1 AND owner_id=$2)`,
			taskID, taskOwnerID).Scan(&internalTool); err != nil {
			return fmt.Errorf("read internal Task event visibility: %w", err)
		}
		if internalTool {
			return missingTaskError()
		}
		eventStateQuery := `SELECT COALESCE(t.host_id, ''), t.status, t.event_seq,t.project_id,t.initiator_id,
CASE WHEN t.conversation_delivery_blocked_reason IS NOT NULL THEN t.conversation_delivery_blocked_reason
  WHEN ` + taskConversationPrivacyBlockedPredicate + ` THEN 'privacy_context_blocked' ELSE '' END
FROM tasks t WHERE t.id=$1 AND t.owner_id=$2`
		err = tx.QueryRow(ctx, eventStateQuery, taskID, taskOwnerID).
			Scan(&result.HostID, &status, &current, &projectID, &initiatorID, &conversationDeliveryBlockedReason)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("read task event state: %w", err)
		}
		if !projectID.Valid && initiatorID != ownerID {
			return domain.NewError(domain.CodeUnauthenticated, "personal task authorization is unavailable")
		}
		result.Status = task.Status(status)
		result.CurrentSequence = current
		result.ConversationDeliveryBlockedReason = conversationDeliveryBlockedReason
		if after > current {
			return domain.InvalidArgument("after", "event cursor is ahead of the task")
		}
		var first int64
		err = tx.QueryRow(ctx, `SELECT COALESCE(min(sequence),0) FROM task_events WHERE task_id=$1`, taskID).Scan(&first)
		if err != nil {
			return fmt.Errorf("read earliest task event: %w", err)
		}
		if current > after && (first == 0 || after < first-1) {
			return domain.NewError(domain.CodeEventCursorExpired, "event cursor has expired")
		}
		rows, err := sqlcgen.New(tx).ListTaskEvents(ctx, sqlcgen.ListTaskEventsParams{TaskID: taskID, Sequence: after, Limit: limit})
		if err != nil {
			return fmt.Errorf("list task events: %w", err)
		}
		result.Items = mapRows(rows, taskEventDomain)
		return nil
	})
	if err != nil {
		return app.TaskEventPage{}, err
	}
	blocked, err := s.confirmTaskConversationPrivacyReads(ctx, ownerID, []string{taskID})
	if err != nil {
		return app.TaskEventPage{}, err
	}
	if reason := blocked[taskID]; reason != "" {
		result.ConversationDeliveryBlockedReason = reason
		for index := range result.Items {
			result.Items[index].Payload = []byte(`{}`)
		}
	}
	return result, nil
}

func (s *Store) AppendAssistantTextDelta(ctx context.Context, delta app.AssistantTextDelta) (task.Event, error) {
	if !domain.ValidTaskID(delta.TaskID) || delta.LeaseOwner == "" || len(delta.LeaseOwner) > 255 || delta.LeaseVersion < 1 ||
		!domain.ValidMessageID(delta.MessageID) || !domain.ValidStepID(delta.TurnID) || delta.Delta == "" ||
		len(delta.Delta) > app.MaxAssistantMessageBytes || !utf8.ValidString(delta.Delta) || strings.ContainsRune(delta.Delta, '\x00') {
		return task.Event{}, domain.InvalidArgument("text_delta", "assistant text delta is invalid")
	}
	var result task.Event
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, initiatorID string
		err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id FROM tasks WHERE id=$1 AND status='running'
AND lease_owner=$2 AND lease_version=$3 AND lease_expires_at > clock_timestamp()
AND current_revision=desired_revision FOR UPDATE`,
			delta.TaskID, delta.LeaseOwner, delta.LeaseVersion).Scan(&ownerID, &initiatorID)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if readErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1)`, delta.TaskID).Scan(&exists); readErr != nil {
				return fmt.Errorf("check task before appending assistant text: %w", readErr)
			}
			if !exists {
				return missingTaskError()
			}
			return taskLeaseConflict()
		}
		if err != nil {
			return fmt.Errorf("lock task before appending assistant text: %w", err)
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: delta.TaskID, OwnerID: ownerID})
		if err != nil {
			return fmt.Errorf("read task authorization before appending assistant text: %w", err)
		}
		if taskRow.InitiatorID != initiatorID {
			return domain.NewError(domain.CodeUnauthenticated, "task initiator is unavailable")
		}
		if taskRow.WorkspaceID.Valid {
			if err := lockTaskWorkspaceForExecution(ctx, tx, taskRow.WorkspaceID.String, taskRow.InitiatorID); err != nil {
				return err
			}
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, initiatorID, &taskRow.ExecutionEpoch)
		if err != nil {
			return err
		}
		if authorized, err := requireCurrentTaskAuthorization(ctx, tx, taskRow); err != nil {
			return err
		} else if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "task text authorization is unavailable")
		}
		if gate.state != execution.StateEnabled {
			return ownerExecutionDisabledError(gate)
		}
		var sequence int64
		err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='running' AND lease_owner=$3 AND lease_version=$4
AND lease_expires_at > clock_timestamp() AND current_revision=desired_revision RETURNING event_seq`,
			delta.TaskID, ownerID, delta.LeaseOwner, delta.LeaseVersion).Scan(&sequence)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskLeaseConflict()
		}
		if err != nil {
			return fmt.Errorf("advance task event sequence for assistant text: %w", err)
		}
		payload, err := json.Marshal(map[string]any{
			"role": "assistant", "message_id": delta.MessageID, "turn_id": delta.TurnID,
			"task_revision": taskRow.CurrentRevision, "done": false,
		})
		if err != nil {
			return fmt.Errorf("encode assistant text metadata: %w", err)
		}
		event := task.Event{TaskID: delta.TaskID, Sequence: sequence, Type: "task.message", Payload: payload}
		if err := insertTaskEvent(ctx, tx, event); err != nil {
			return err
		}
		if _, _, err := s.appendAssistantMessageSnapshot(ctx, tx, delta, ownerID, taskRow.ConversationID, taskRow.CurrentRevision); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT created_at FROM task_events WHERE task_id=$1 AND sequence=$2`, delta.TaskID, sequence).Scan(&event.CreatedAt); err != nil {
			return fmt.Errorf("read assistant text event time: %w", err)
		}
		result = event
		return nil
	})
	return result, err
}

func (s *Store) readAssistantMessageSnapshot(ctx context.Context, tx pgx.Tx, taskRow sqlcgen.Task) (*app.AssistantMessageSnapshot, error) {
	var messageID, turnID, content, rawStatus string
	var sequence, taskRevision, resultEventSequence pgtype.Int8
	var createdAt time.Time
	err := tx.QueryRow(ctx, `SELECT snapshot.message_id, snapshot.turn_id, snapshot.content, snapshot.status,
       COALESCE(snapshot.message_sequence, message.sequence), snapshot.created_at,
       snapshot.task_revision, snapshot.result_event_sequence
FROM task_assistant_message_snapshots snapshot
LEFT JOIN conversation_messages message ON message.id=snapshot.message_id AND message.task_id=snapshot.task_id
  AND message.conversation_id=$2 AND message.owner_id=$3 AND message.role='assistant'
WHERE snapshot.task_id=$1`, taskRow.ID, taskRow.ConversationID, taskRow.OwnerID).
		Scan(&messageID, &turnID, &content, &rawStatus, &sequence, &createdAt, &taskRevision, &resultEventSequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read assistant message snapshot: %w", err)
	}
	if content != "" {
		revision := taskRow.CurrentRevision
		if taskRevision.Valid {
			revision = taskRevision.Int64
		}
		identity := taskAssistantOutputIdentity(taskAssistantOutputKindSnapshot, taskRow.OwnerID, taskRow.ID,
			taskRow.ConversationID, messageID, turnID, revision)
		if s.operationResultSealer.Load() != nil {
			opened, found, err := s.readTaskAssistantOutputProjection(ctx, tx, identity, content)
			if err != nil {
				return nil, fmt.Errorf("open protected assistant message snapshot: %w", err)
			}
			if !found {
				return nil, domain.NewError(domain.CodeInvalidState, "protected assistant message snapshot is unavailable")
			}
			content = opened
		}
	}
	status := app.AssistantMessageStatus(rawStatus)
	switch status {
	case app.AssistantMessageStreaming, app.AssistantMessageCompleted, app.AssistantMessageInterrupted:
	default:
		return nil, domain.NewError(domain.CodeInvalidState, "assistant message snapshot status is invalid")
	}
	// A task may be stopped outside CommitTaskProgress (for example, a user
	// cancellation), or its worker lease may expire before another worker
	// claims it. Never expose unfinished text as live in either case.
	if status == app.AssistantMessageStreaming {
		var activeLease bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(status='running' AND lease_expires_at > clock_timestamp(), false)
FROM tasks WHERE id=$1`, taskRow.ID).Scan(&activeLease); err != nil {
			return nil, fmt.Errorf("check assistant message task lease: %w", err)
		}
		if taskRow.Status != string(task.StatusRunning) || !activeLease {
			status = app.AssistantMessageInterrupted
		}
	}
	message := conversation.Message{
		ID: messageID, ConversationID: taskRow.ConversationID, OwnerID: taskRow.OwnerID,
		Role: conversation.RoleAssistant, Content: content, TaskID: taskRow.ID,
		ModelID: taskRow.ModelID, SourceKind: "task", CreatedAt: createdAt,
	}
	if sequence.Valid {
		message.Sequence = sequence.Int64
	}
	return &app.AssistantMessageSnapshot{Message: message, Status: status,
		TaskRevision: int64Pointer(taskRevision), ResultEventSequence: int64Pointer(resultEventSequence)}, nil
}

func (s *Store) appendAssistantMessageSnapshot(ctx context.Context, tx pgx.Tx, delta app.AssistantTextDelta,
	ownerID, conversationID string, currentRevision int64) (string, app.TaskAssistantOutputRecord, error) {
	var messageID, turnID, content, status string
	var snapshotRevision pgtype.Int8
	err := tx.QueryRow(ctx, `SELECT message_id, turn_id, content, status, task_revision
FROM task_assistant_message_snapshots WHERE task_id=$1 FOR UPDATE`, delta.TaskID).
		Scan(&messageID, &turnID, &content, &status, &snapshotRevision)
	snapshotMissing := errors.Is(err, pgx.ErrNoRows)
	var exactContent string
	if snapshotMissing {
		exactContent = delta.Delta
	} else if err != nil {
		return "", app.TaskAssistantOutputRecord{}, fmt.Errorf("lock assistant message snapshot: %w", err)
	} else if messageID == delta.MessageID {
		if turnID != delta.TurnID || status != string(app.AssistantMessageStreaming) ||
			(snapshotRevision.Valid && snapshotRevision.Int64 != currentRevision) || (!snapshotRevision.Valid && currentRevision != 0) {
			return "", app.TaskAssistantOutputRecord{}, domain.NewError(domain.CodeInvalidState, "assistant message snapshot identity is already finalized")
		}
		identity := taskAssistantOutputIdentity("assistant_snapshot", ownerID, delta.TaskID, conversationID,
			delta.MessageID, delta.TurnID, currentRevision)
		previous, found, readErr := s.readTaskAssistantOutput(ctx, tx, identity, content)
		if readErr != nil {
			return "", app.TaskAssistantOutputRecord{}, readErr
		}
		if !found {
			return "", app.TaskAssistantOutputRecord{}, domain.NewError(domain.CodeInvalidState, "streaming assistant snapshot has no protected source")
		}
		exactContent = previous + delta.Delta
	} else {
		exactContent = delta.Delta
	}
	identity := taskAssistantOutputIdentity("assistant_snapshot", ownerID, delta.TaskID, conversationID,
		delta.MessageID, delta.TurnID, currentRevision)
	record, err := s.sealTaskAssistantOutput(identity, exactContent)
	if err != nil {
		return "", app.TaskAssistantOutputRecord{}, err
	}
	if err := s.saveTaskAssistantOutput(ctx, tx, identity, record); err != nil {
		return "", app.TaskAssistantOutputRecord{}, err
	}
	if snapshotMissing {
		// Re-read the task row state above so a concurrent completion cannot make
		// an old stream snapshot active again.
		if _, err := tx.Exec(ctx, `INSERT INTO task_assistant_message_snapshots
(task_id,message_id,turn_id,content,status,task_revision)
VALUES ($1,$2,$3,$4,'streaming',$5)`, delta.TaskID, delta.MessageID, delta.TurnID, record.Projection, currentRevision); err != nil {
			return "", app.TaskAssistantOutputRecord{}, fmt.Errorf("create assistant message snapshot: %w", err)
		}
	} else if messageID == delta.MessageID {
		if _, err := tx.Exec(ctx, `UPDATE task_assistant_message_snapshots
	SET content=$4,task_revision=COALESCE(task_revision,$5),updated_at=clock_timestamp()
WHERE task_id=$1 AND message_id=$2 AND turn_id=$3 AND status='streaming' AND COALESCE(task_revision,0)=$5`,
			delta.TaskID, delta.MessageID, delta.TurnID, record.Projection, currentRevision); err != nil {
			return "", app.TaskAssistantOutputRecord{}, fmt.Errorf("append assistant message snapshot: %w", err)
		}
	} else {
		if _, err := tx.Exec(ctx, `UPDATE task_assistant_message_snapshots
SET message_id=$2,turn_id=$3,content=$4,status='streaming',message_sequence=NULL,task_revision=$5,result_event_sequence=NULL,
created_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE task_id=$1`, delta.TaskID, delta.MessageID, delta.TurnID, record.Projection, currentRevision); err != nil {
			return "", app.TaskAssistantOutputRecord{}, fmt.Errorf("replace assistant message snapshot: %w", err)
		}
	}
	return exactContent, record, nil
}

func (s *Store) completeAssistantMessageSnapshot(ctx context.Context, tx pgx.Tx, taskID, turnID string,
	currentRevision int64, message conversation.Message, exactContent string) (bool, error) {
	var sequence int64
	var createdAt time.Time
	if err := tx.QueryRow(ctx, `SELECT sequence, created_at FROM conversation_messages
WHERE id=$1 AND conversation_id=$2 AND owner_id=$3 AND task_id=$4`,
		message.ID, message.ConversationID, message.OwnerID, taskID).Scan(&sequence, &createdAt); err != nil {
		return false, fmt.Errorf("read completed assistant message metadata: %w", err)
	}
	var previousID, previousTurn, previousContent, previousStatus string
	var previousRevision pgtype.Int8
	readErr := tx.QueryRow(ctx, `SELECT message_id,turn_id,content,status,task_revision
FROM task_assistant_message_snapshots WHERE task_id=$1 FOR UPDATE`, taskID).
		Scan(&previousID, &previousTurn, &previousContent, &previousStatus, &previousRevision)
	snapshotExists := readErr == nil
	if readErr != nil && !errors.Is(readErr, pgx.ErrNoRows) {
		return false, fmt.Errorf("read assistant snapshot before completion: %w", readErr)
	}
	previousExact := previousContent
	if snapshotExists && previousContent != "" {
		revision := int64(0)
		if previousRevision.Valid {
			revision = previousRevision.Int64
		}
		identity := taskAssistantOutputIdentity("assistant_snapshot", message.OwnerID, taskID,
			message.ConversationID, previousID, previousTurn, revision)
		opened, found, err := s.readTaskAssistantOutput(ctx, tx, identity, previousContent)
		if err != nil {
			return false, err
		}
		if !found {
			return false, domain.NewError(domain.CodeInvalidState, "assistant snapshot has no protected source")
		}
		previousExact = opened
	}
	sameStream := snapshotExists && previousID == message.ID && previousTurn == turnID &&
		(previousRevision.Valid && previousRevision.Int64 == currentRevision || !previousRevision.Valid && currentRevision == 0)
	prefixCompatible := sameStream && previousContent != "" && strings.HasPrefix(exactContent, previousExact)
	if snapshotExists && previousStatus == string(app.AssistantMessageStreaming) && previousContent != "" && !prefixCompatible {
		if _, err := tx.Exec(ctx, `UPDATE task_assistant_message_snapshots SET status='interrupted',updated_at=clock_timestamp()
WHERE task_id=$1 AND message_id=$2 AND turn_id=$3 AND status='streaming'`, taskID, previousID, previousTurn); err != nil {
			return false, fmt.Errorf("preserve interrupted assistant message: %w", err)
		}
		previousStatus = string(app.AssistantMessageInterrupted)
	}
	// An interrupted, nonempty snapshot is replaced only when its authenticated
	// exact source is a prefix of this completion or its old text was archived.
	tag, err := tx.Exec(ctx, `INSERT INTO task_assistant_message_snapshots
(task_id, message_id, turn_id, content, status, message_sequence, created_at, updated_at,task_revision,result_event_sequence)
VALUES ($1,$2,$3,$4,'completed',$5,$6,clock_timestamp(),(SELECT current_revision FROM tasks WHERE id=$1),NULL)
ON CONFLICT (task_id) DO UPDATE SET message_id=EXCLUDED.message_id, turn_id=EXCLUDED.turn_id,
content=EXCLUDED.content, status='completed', message_sequence=EXCLUDED.message_sequence,
created_at=EXCLUDED.created_at, updated_at=clock_timestamp(),task_revision=EXCLUDED.task_revision,result_event_sequence=NULL
WHERE NOT (task_assistant_message_snapshots.status='interrupted' AND task_assistant_message_snapshots.content<>'' AND
 NOT $7::boolean)
 OR EXISTS (SELECT 1 FROM conversation_messages archived
   WHERE archived.id=task_assistant_message_snapshots.message_id AND archived.task_id=task_assistant_message_snapshots.task_id
     AND archived.output_status='interrupted' AND archived.output_task_revision=task_assistant_message_snapshots.task_revision
     AND archived.content=task_assistant_message_snapshots.content)`,
		taskID, message.ID, turnID, message.Content, sequence, createdAt, prefixCompatible)
	if err != nil {
		return false, fmt.Errorf("complete assistant message snapshot: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func interruptAssistantMessageSnapshot(ctx context.Context, tx pgx.Tx, taskID, turnID string, allStreaming bool) error {
	query := `UPDATE task_assistant_message_snapshots SET status='interrupted', updated_at=clock_timestamp()
WHERE task_id=$1 AND status='streaming'`
	args := []any{taskID}
	if !allStreaming {
		query += ` AND turn_id=$2`
		args = append(args, turnID)
	}
	query += ` RETURNING message_id,task_revision`
	var messageID string
	var revision pgtype.Int8
	if err := tx.QueryRow(ctx, query, args...).Scan(&messageID, &revision); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("interrupt assistant message snapshot: %w", err)
	}
	// Older snapshots may predate durable stream messages. If a matching row
	// exists, persist the interruption without changing its identity or text.
	var ownerID, conversationID string
	err := tx.QueryRow(ctx, `UPDATE conversation_messages SET output_status='interrupted'
WHERE id=$1 AND task_id=$2 AND output_status='streaming' AND output_task_revision=$3
RETURNING owner_id,conversation_id`, messageID, taskID, revision).Scan(&ownerID, &conversationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("interrupt assistant stream message: %w", err)
	}
	if err := recordAccountObjectChanges(ctx, tx,
		accountObjectChange{OwnerID: ownerID, ObjectType: "conversation", ObjectID: conversationID, Operation: "upsert"},
		accountObjectChange{OwnerID: ownerID, ObjectType: "message", ObjectID: messageID, Operation: "upsert"},
	); err != nil {
		return err
	}
	return nil
}

func (s *Store) ClaimNextTask(ctx context.Context, worker string, leaseDuration time.Duration) (task.Task, bool, error) {
	return s.claimNextTask(ctx, worker, leaseDuration, 0)
}

// ClaimNextTaskWithOwnerLimit reserves one of the account's active execution
// slots in the same transaction as the Task lease. The owner gate serializes
// claims across Store instances and Portal processes.
func (s *Store) ClaimNextTaskWithOwnerLimit(ctx context.Context, worker string, leaseDuration time.Duration, maxActivePerOwner int) (task.Task, bool, error) {
	if maxActivePerOwner < 1 {
		return task.Task{}, false, domain.InvalidArgument("owner_task_limit", "a positive per-owner task limit is required")
	}
	return s.claimNextTask(ctx, worker, leaseDuration, maxActivePerOwner)
}

const taskExternalWaitColumns = `task_id, owner_id, task_revision, call_id, wait_seq, operation_key,
lease_owner, lease_version, authorization_version, agent_instance_id, agent_generation, agent_session_id,
checkpoint_through_sequence, checkpoint_digest, blocked_requirement_ids, resource_ids, wake_event_types,
recheck_at, expires_at, expiry_action, state, ready_at, created_at, updated_at`

func scanTaskExternalWait(row pgx.Row) (task.TaskWait, error) {
	var value task.TaskWait
	var recheckAt, readyAt pgtype.Timestamptz
	err := row.Scan(&value.TaskID, &value.OwnerID, &value.TaskRevision, &value.CallID, &value.WaitSequence, &value.OperationKey,
		&value.LeaseOwner, &value.LeaseVersion, &value.AuthorizationVersion, &value.AgentInstanceID, &value.AgentGeneration,
		&value.AgentSessionID, &value.CheckpointThroughSequence, &value.CheckpointDigest, &value.BlockedRequirementIDs,
		&value.ResourceIDs, &value.WakeEventTypes, &recheckAt, &value.ExpiresAt, &value.ExpiryAction, &value.State,
		&readyAt, &value.CreatedAt, &value.UpdatedAt)
	if err != nil {
		return task.TaskWait{}, err
	}
	if recheckAt.Valid {
		recheck := recheckAt.Time.UTC()
		value.RecheckAt = &recheck
	}
	if readyAt.Valid {
		ready := readyAt.Time.UTC()
		value.ReadyAt = &ready
	}
	value.ExpiresAt = value.ExpiresAt.UTC()
	value.CreatedAt = value.CreatedAt.UTC()
	value.UpdatedAt = value.UpdatedAt.UTC()
	return value, nil
}

func taskExternalWaitRequestDigest(registration task.TaskWaitRegistration) ([32]byte, error) {
	var recheckAt string
	if registration.RecheckAt != nil {
		recheckAt = registration.RecheckAt.UTC().Format(time.RFC3339Nano)
	}
	canonical := struct {
		TaskID                    string
		OwnerID                   string
		TaskRevision              int64
		CallID                    string
		AuthorizationVersion      int64
		AgentSessionID            string
		CheckpointThroughSequence int64
		CheckpointDigest          []byte
		BlockedRequirementIDs     []string
		ResourceIDs               []string
		WakeEventTypes            []string
		RecheckAt                 string
		ExpiresAt                 string
		ExpiryAction              task.WaitExpiryAction
	}{
		TaskID: registration.TaskID, OwnerID: registration.OwnerID, TaskRevision: registration.TaskRevision, CallID: registration.CallID,
		AuthorizationVersion: registration.AuthorizationVersion, AgentSessionID: registration.AgentSessionID,
		CheckpointThroughSequence: registration.CheckpointThroughSequence,
		CheckpointDigest:          registration.CheckpointDigest, BlockedRequirementIDs: registration.BlockedRequirementIDs,
		ResourceIDs: registration.ResourceIDs, WakeEventTypes: registration.WakeEventTypes,
		RecheckAt: recheckAt, ExpiresAt: registration.ExpiresAt.UTC().Format(time.RFC3339Nano), ExpiryAction: registration.ExpiryAction,
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return [32]byte{}, fmt.Errorf("encode Task wait identity: %w", err)
	}
	return sha256.Sum256(encoded), nil
}

func taskExternalWaitAuthorizationCurrent(ctx context.Context, tx pgx.Tx, taskID, ownerID string) (bool, error) {
	value, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
	if err != nil {
		return false, fmt.Errorf("read Task authorization for external wait: %w", err)
	}
	return requireCurrentTaskAuthorizationSnapshot(ctx, tx, value)
}

func validateTaskExternalWaitPlan(ctx context.Context, tx pgx.Tx, taskID string, taskRevision int64, requirementIDs []string) error {
	plan, err := latestTaskPlan(ctx, tx, taskID, taskRevision)
	if err != nil {
		return err
	}
	if !app.CloudDSHTaskWaitPlanBlocksRequirements(plan, requirementIDs) {
		return domain.NewError(domain.CodeConflict, "Task wait does not match the blocked requirements in the current plan")
	}
	var unsettledChild bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.task_revision=$2 AND s.parent_session_id IS NOT NULL AND st.status<>'succeeded'
)`, taskID, taskRevision).Scan(&unsettledChild); err != nil {
		return fmt.Errorf("check child Agent Sessions before Task wait: %w", err)
	}
	if unsettledChild {
		return domain.NewError(domain.CodeConflict, "Task has unsettled child Agent Sessions")
	}
	return nil
}

// RegisterTaskWait persists a staged wait under the current Task/Agent lease.
// CommitTaskProgress activates it atomically with lease release; a crash before
// that commit leaves the Task running and therefore still recoverable normally.
func (s *Store) RegisterTaskWait(ctx context.Context, input task.TaskWaitRegistration) (task.TaskWait, error) {
	registration, err := input.Normalize()
	if err != nil {
		return task.TaskWait{}, domain.InvalidArgument("task_wait", "Task wait registration is invalid or already expired")
	}
	digest, err := taskExternalWaitRequestDigest(registration)
	if err != nil {
		return task.TaskWait{}, err
	}
	var result task.TaskWait
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, executionLocation, status, leaseOwner, agentInstanceID, agentSessionID string
		var currentRevision, desiredRevision, leaseVersion, authorizationVersion, agentGeneration, checkpointThroughSequence int64
		var leaseExpiresAt time.Time
		var checkpointDigest []byte
		err := tx.QueryRow(ctx, `SELECT owner_id,execution_location,status,lease_owner,lease_version,lease_expires_at,
current_revision,desired_revision,auth_version,agent_instance_id,agent_generation,agent_session_id,
checkpoint_through_seq,checkpoint_digest
FROM tasks WHERE id=$1 FOR UPDATE`, registration.TaskID).Scan(&ownerID, &executionLocation, &status, &leaseOwner, &leaseVersion,
			&leaseExpiresAt, &currentRevision, &desiredRevision, &authorizationVersion, &agentInstanceID, &agentGeneration,
			&agentSessionID, &checkpointThroughSequence, &checkpointDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("read Task fence for wait registration: %w", err)
		}
		if ownerID != registration.OwnerID || executionLocation != "server" || status != string(task.StatusRunning) ||
			leaseOwner != registration.LeaseOwner || leaseVersion != registration.LeaseVersion || !leaseExpiresAt.After(time.Now()) ||
			currentRevision != registration.TaskRevision || desiredRevision != registration.TaskRevision ||
			authorizationVersion != registration.AuthorizationVersion || agentInstanceID != registration.AgentInstanceID ||
			agentGeneration != registration.AgentGeneration || agentSessionID != registration.AgentSessionID ||
			checkpointThroughSequence != registration.CheckpointThroughSequence || !bytes.Equal(checkpointDigest, registration.CheckpointDigest) {
			return taskLeaseConflict()
		}
		authorized, err := taskExternalWaitAuthorizationCurrent(ctx, tx, registration.TaskID, registration.OwnerID)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "Task authorization is unavailable for wait registration")
		}
		var rootThroughSequence int64
		var rootCheckpointDigest []byte
		var parentSessionID pgtype.Text
		if err := tx.QueryRow(ctx, `SELECT checkpoint_through_seq,checkpoint_digest,parent_session_id
FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR SHARE`, registration.TaskID,
			registration.OwnerID, registration.AgentSessionID).Scan(&rootThroughSequence, &rootCheckpointDigest, &parentSessionID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "Task root checkpoint is unavailable for wait registration")
			}
			return fmt.Errorf("read Task root checkpoint for wait registration: %w", err)
		}
		if parentSessionID.Valid || rootThroughSequence != registration.CheckpointThroughSequence ||
			!bytes.Equal(rootCheckpointDigest, registration.CheckpointDigest) {
			return domain.NewError(domain.CodeConflict, "Task root checkpoint changed before wait registration")
		}
		var activeAgent bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_instances WHERE task_id=$1 AND owner_id=$2 AND agent_instance_id=$3
  AND agent_generation=$4 AND agent_session_id=$5 AND lease_owner=$6 AND lease_version=$7 AND auth_version=$8
  AND state='active' AND lease_expires_at>clock_timestamp())`, registration.TaskID, registration.OwnerID,
			registration.AgentInstanceID, registration.AgentGeneration, registration.AgentSessionID,
			registration.LeaseOwner, registration.LeaseVersion, registration.AuthorizationVersion).Scan(&activeAgent); err != nil {
			return fmt.Errorf("check active Task Agent before wait registration: %w", err)
		}
		if !activeAgent {
			return taskLeaseConflict()
		}

		var existingDigest []byte
		var existingState task.WaitState
		err = tx.QueryRow(ctx, `SELECT request_digest,state FROM task_external_waits
WHERE task_id=$1 AND task_revision=$2 AND call_id=$3 FOR UPDATE`, registration.TaskID, registration.TaskRevision,
			registration.CallID).Scan(&existingDigest, &existingState)
		if err == nil {
			if !bytes.Equal(existingDigest, digest[:]) {
				return domain.NewError(domain.CodeIdempotencyConflict, "Task wait call ID was reused with different conditions")
			}
			if existingState == task.WaitStatePrepared {
				if err := validateTaskExternalWaitPlan(ctx, tx, registration.TaskID, registration.TaskRevision, registration.BlockedRequirementIDs); err != nil {
					return err
				}
				tag, err := tx.Exec(ctx, `UPDATE task_external_waits SET lease_owner=$4,lease_version=$5,
agent_instance_id=$6,agent_generation=$7,updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND call_id=$3 AND state='prepared'
  AND authorization_version=$8 AND agent_session_id=$9 AND checkpoint_through_sequence=$10 AND checkpoint_digest=$11`, registration.TaskID,
					registration.TaskRevision, registration.CallID, registration.LeaseOwner, registration.LeaseVersion,
					registration.AgentInstanceID, registration.AgentGeneration, registration.AuthorizationVersion,
					registration.AgentSessionID, registration.CheckpointThroughSequence, registration.CheckpointDigest)
				if err != nil {
					return fmt.Errorf("refresh prepared Task wait lease: %w", err)
				}
				if tag.RowsAffected() != 1 {
					return domain.NewError(domain.CodeConflict, "prepared Task wait fence changed during replay")
				}
			}
			result, err = scanTaskExternalWait(tx.QueryRow(ctx, `SELECT `+taskExternalWaitColumns+` FROM task_external_waits
WHERE task_id=$1 AND task_revision=$2 AND call_id=$3`, registration.TaskID, registration.TaskRevision, registration.CallID))
			if err != nil {
				return fmt.Errorf("read idempotent Task wait registration: %w", err)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read existing Task wait call identity: %w", err)
		}
		if err := validateTaskExternalWaitPlan(ctx, tx, registration.TaskID, registration.TaskRevision, registration.BlockedRequirementIDs); err != nil {
			return err
		}
		var operationKeyExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_external_waits
WHERE task_id=$1 AND task_revision=$2 AND operation_key=$3)`, registration.TaskID, registration.TaskRevision,
			registration.OperationKey).Scan(&operationKeyExists); err != nil {
			return fmt.Errorf("check existing Task wait operation key: %w", err)
		}
		if operationKeyExists {
			return domain.NewError(domain.CodeIdempotencyConflict, "Task wait operation key was reused with different call identity")
		}
		var expiresInFuture bool
		if err := tx.QueryRow(ctx, `SELECT $1::timestamptz>clock_timestamp()`, registration.ExpiresAt).Scan(&expiresInFuture); err != nil {
			return fmt.Errorf("check Task wait expiry: %w", err)
		}
		if !expiresInFuture {
			return domain.InvalidArgument("task_wait.expires_at", "Task wait expiry must be in the future")
		}
		if _, err := tx.Exec(ctx, `UPDATE task_external_waits SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND state IN ('prepared','active','ready') AND task_revision<>$2`, registration.TaskID, registration.TaskRevision); err != nil {
			return fmt.Errorf("supersede old-revision Task waits: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_external_waits SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND state='prepared' AND lease_version<>$3`, registration.TaskID,
			registration.TaskRevision, registration.LeaseVersion); err != nil {
			return fmt.Errorf("supersede abandoned prepared Task waits: %w", err)
		}
		var competing bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_external_waits
WHERE task_id=$1 AND task_revision=$2 AND state='prepared' AND lease_version=$3)`, registration.TaskID,
			registration.TaskRevision, registration.LeaseVersion).Scan(&competing); err != nil {
			return fmt.Errorf("check competing Task wait registration: %w", err)
		}
		if competing {
			return domain.NewError(domain.CodeConflict, "another Task wait is already being committed under this lease")
		}
		var waitSequence int64
		if err := tx.QueryRow(ctx, `SELECT GREATEST(
COALESCE((SELECT MAX(wait_seq) FROM task_external_waits WHERE task_id=$1 AND task_revision=$2),0),
COALESCE((SELECT MAX(wait_seq) FROM task_plan_step_waits WHERE task_id=$1 AND task_revision=$2),0))+1`,
			registration.TaskID, registration.TaskRevision).Scan(&waitSequence); err != nil {
			return fmt.Errorf("allocate Task wait generation: %w", err)
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_external_waits (
task_id,owner_id,task_revision,wait_seq,operation_key,request_digest,lease_owner,lease_version,authorization_version,
agent_instance_id,agent_generation,agent_session_id,checkpoint_through_sequence,checkpoint_digest,
blocked_requirement_ids,resource_ids,wake_event_types,recheck_at,expires_at,expiry_action,state,call_id)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,'prepared',$21)`,
			registration.TaskID, registration.OwnerID, registration.TaskRevision, waitSequence, registration.OperationKey, digest[:],
			registration.LeaseOwner, registration.LeaseVersion, registration.AuthorizationVersion, registration.AgentInstanceID,
			registration.AgentGeneration, registration.AgentSessionID, registration.CheckpointThroughSequence,
			registration.CheckpointDigest, registration.BlockedRequirementIDs, registration.ResourceIDs, registration.WakeEventTypes,
			registration.RecheckAt, registration.ExpiresAt, string(registration.ExpiryAction), registration.CallID)
		if err != nil {
			return fmt.Errorf("persist Task wait registration: %w", err)
		}
		result, err = scanTaskExternalWait(tx.QueryRow(ctx, `SELECT `+taskExternalWaitColumns+` FROM task_external_waits
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, registration.TaskID, registration.TaskRevision, waitSequence))
		if err != nil {
			return fmt.Errorf("read Task wait registration: %w", err)
		}
		return nil
	})
	return result, err
}

func taskWaitRecordedEventTypes(ctx context.Context, tx pgx.Tx, wait task.TaskWait) ([]string, error) {
	var eventTypes []string
	err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(DISTINCT event_type ORDER BY event_type), ARRAY[]::text[])
FROM task_external_wait_events WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`,
		wait.TaskID, wait.TaskRevision, wait.WaitSequence).Scan(&eventTypes)
	if err != nil {
		return nil, fmt.Errorf("read persisted Task wait event types: %w", err)
	}
	if eventTypes == nil {
		eventTypes = []string{}
	}
	return eventTypes, nil
}

// GetTaskWaitByCall retrieves a stable wait identity and the event types that
// were durably recorded for it. Legacy rows without a call ID are not visible
// through this recovery lookup.
func (s *Store) GetTaskWaitByCall(ctx context.Context, taskID, ownerID string, taskRevision int64, callID string) (task.TaskWait, []string, bool, error) {
	if !domain.ValidTaskID(taskID) || !domain.ValidUserID(ownerID) || taskRevision < 0 || !task.ValidTaskWaitCallID(callID) {
		return task.TaskWait{}, nil, false, domain.InvalidArgument("task_wait.call", "Task wait identity is invalid")
	}
	var result task.TaskWait
	var eventTypes []string
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		value, err := scanTaskExternalWait(tx.QueryRow(ctx, `SELECT `+taskExternalWaitColumns+`
FROM task_external_waits WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND call_id=$4`,
			taskID, ownerID, taskRevision, callID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read Task wait by call identity: %w", err)
		}
		eventTypes, err = taskWaitRecordedEventTypes(ctx, tx, value)
		if err != nil {
			return err
		}
		result = value
		found = true
		return nil
	})
	return result, eventTypes, found, err
}

// ConsumeTaskWait returns the pinned wait facts under the current running Task
// lease. A ready wait is consumed atomically; retries return the same persisted
// event and timer facts after the state is already consumed.
func (s *Store) ConsumeTaskWait(ctx context.Context, input task.TaskWaitConsumption) (task.TaskWait, []string, error) {
	if err := input.Validate(); err != nil {
		return task.TaskWait{}, nil, domain.InvalidArgument("task_wait.consume", "Task wait consumption fence is invalid")
	}
	var result task.TaskWait
	var eventTypes []string
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, status, executionLocation, leaseOwner, agentSessionID string
		var currentRevision, desiredRevision, leaseVersion, authorizationVersion, checkpointThroughSequence int64
		var leaseActive bool
		var checkpointDigest []byte
		err := tx.QueryRow(ctx, `SELECT owner_id,status,execution_location,lease_owner,lease_version,
lease_expires_at>clock_timestamp(),current_revision,desired_revision,auth_version,agent_session_id,
checkpoint_through_seq,checkpoint_digest
FROM tasks WHERE id=$1 FOR UPDATE`, input.TaskID).Scan(&ownerID, &status, &executionLocation, &leaseOwner, &leaseVersion,
			&leaseActive, &currentRevision, &desiredRevision, &authorizationVersion, &agentSessionID,
			&checkpointThroughSequence, &checkpointDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("read Task fence before wait consumption: %w", err)
		}
		if ownerID != input.OwnerID || status != string(task.StatusRunning) || executionLocation != "server" ||
			leaseOwner != input.LeaseOwner || leaseVersion != input.LeaseVersion || !leaseActive ||
			currentRevision != input.TaskRevision || desiredRevision != input.TaskRevision ||
			authorizationVersion != input.AuthorizationVersion || agentSessionID != input.RootSessionID {
			return taskLeaseConflict()
		}
		if checkpointThroughSequence != input.CheckpointThroughSequence || !bytes.Equal(checkpointDigest, input.CheckpointDigest) {
			return domain.NewError(domain.CodeConflict, "Task checkpoint changed before wait consumption")
		}
		authorized, err := taskExternalWaitAuthorizationCurrent(ctx, tx, input.TaskID, input.OwnerID)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "Task authorization is unavailable for wait consumption")
		}

		var isRoot bool
		var rootCheckpointThroughSequence int64
		var rootCheckpointDigest []byte
		err = tx.QueryRow(ctx, `SELECT parent_session_id IS NULL,checkpoint_through_seq,checkpoint_digest
FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR SHARE`,
			input.TaskID, input.OwnerID, input.RootSessionID).Scan(&isRoot, &rootCheckpointThroughSequence, &rootCheckpointDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "Task root session is unavailable for wait consumption")
		}
		if err != nil {
			return fmt.Errorf("read Task root checkpoint before wait consumption: %w", err)
		}
		if !isRoot || rootCheckpointThroughSequence != input.CheckpointThroughSequence ||
			!bytes.Equal(rootCheckpointDigest, input.CheckpointDigest) {
			return domain.NewError(domain.CodeConflict, "Task root checkpoint changed before wait consumption")
		}

		value, err := scanTaskExternalWait(tx.QueryRow(ctx, `SELECT `+taskExternalWaitColumns+`
FROM task_external_waits WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND call_id=$4 FOR UPDATE`,
			input.TaskID, input.OwnerID, input.TaskRevision, input.CallID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "Task wait call identity not found")
		}
		if err != nil {
			return fmt.Errorf("read Task wait before consumption: %w", err)
		}
		if value.AuthorizationVersion != input.AuthorizationVersion || value.AgentSessionID != input.RootSessionID ||
			value.CheckpointThroughSequence != input.CheckpointThroughSequence ||
			!bytes.Equal(value.CheckpointDigest, input.CheckpointDigest) {
			return domain.NewError(domain.CodeConflict, "Task wait authorization or pinned checkpoint changed")
		}
		if value.State != task.WaitStateReady && value.State != task.WaitStateConsumed {
			return domain.NewError(domain.CodeInvalidState, "Task wait is not ready for consumption")
		}
		if value.State == task.WaitStateReady {
			if _, err := tx.Exec(ctx, `UPDATE task_external_waits SET state='consumed',updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND call_id=$4 AND state='ready'`,
				input.TaskID, input.OwnerID, input.TaskRevision, input.CallID); err != nil {
				return fmt.Errorf("consume ready Task wait: %w", err)
			}
		}
		result, err = scanTaskExternalWait(tx.QueryRow(ctx, `SELECT `+taskExternalWaitColumns+`
FROM task_external_waits WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND call_id=$4`,
			input.TaskID, input.OwnerID, input.TaskRevision, input.CallID))
		if err != nil {
			return fmt.Errorf("read consumed Task wait snapshot: %w", err)
		}
		eventTypes, err = taskWaitRecordedEventTypes(ctx, tx, result)
		return err
	})
	return result, eventTypes, err
}

// RecordTaskWaitEvent durably deduplicates a wake event. It promotes an active
// wait to ready in the same transaction, and accepts exact retries without
// producing a second wake.
func (s *Store) RecordTaskWaitEvent(ctx context.Context, event task.TaskWaitEvent) (bool, error) {
	if err := event.Validate(); err != nil {
		return false, domain.InvalidArgument("task_wait_event", "Task wait event is invalid")
	}
	var stepWait bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4)`,
		event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence).Scan(&stepWait); err != nil {
		return false, fmt.Errorf("identify Task wait event target: %w", err)
	}
	if stepWait {
		return s.RecordTaskPlanStepWaitEvent(ctx, event)
	}
	var accepted bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, status, waitingReason, conversationID string
		var currentRevision, desiredRevision, taskAuthorizationVersion int64
		err := tx.QueryRow(ctx, `SELECT owner_id,status,waiting_reason,current_revision,desired_revision,auth_version,conversation_id
FROM tasks WHERE id=$1 FOR UPDATE`, event.TaskID).Scan(&ownerID, &status, &waitingReason, &currentRevision, &desiredRevision,
			&taskAuthorizationVersion, &conversationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("read Task before recording wait event: %w", err)
		}
		// Both wait types serialize on the Task row. Never let a concurrent
		// step registration or the same event ID fall through to the old path.
		var stepTarget, stepEvent bool
		if err := tx.QueryRow(ctx, `SELECT
EXISTS(SELECT 1 FROM task_plan_step_waits WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4),
EXISTS(SELECT 1 FROM task_plan_step_wait_events WHERE task_id=$1 AND event_id=$5)`,
			event.TaskID, event.OwnerID, event.TaskRevision, event.WaitSequence, event.EventID).
			Scan(&stepTarget, &stepEvent); err != nil {
			return fmt.Errorf("check step wait event identity: %w", err)
		}
		if stepTarget || stepEvent {
			return domain.NewError(domain.CodeIdempotencyConflict, "Task wait event belongs to a step wait")
		}
		var priorRevision, priorSequence, priorTaskAuthorizationVersion, priorSourceAuthorizationVersion int64
		var priorOwnerID, priorType, priorSourceKind, priorSourceID string
		err = tx.QueryRow(ctx, `SELECT owner_id,task_revision,task_authorization_version,wait_seq,event_type,
source_kind,source_id,source_authorization_version FROM task_external_wait_events
WHERE task_id=$1 AND event_id=$2`, event.TaskID, event.EventID).Scan(&priorOwnerID, &priorRevision,
			&priorTaskAuthorizationVersion, &priorSequence, &priorType, &priorSourceKind, &priorSourceID,
			&priorSourceAuthorizationVersion)
		if err == nil {
			if priorOwnerID != event.OwnerID || priorRevision != event.TaskRevision ||
				priorTaskAuthorizationVersion != event.TaskAuthorizationVersion || priorSequence != event.WaitSequence ||
				priorType != event.EventType || priorSourceKind != string(event.SourceKind) || priorSourceID != event.SourceID ||
				priorSourceAuthorizationVersion != event.SourceAuthorizationVersion {
				return domain.NewError(domain.CodeIdempotencyConflict, "Task wait event ID was reused with different conditions")
			}
			accepted = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read prior Task wait event: %w", err)
		}
		if ownerID != event.OwnerID || taskAuthorizationVersion != event.TaskAuthorizationVersion ||
			currentRevision != event.TaskRevision || desiredRevision != event.TaskRevision {
			return nil
		}
		if event.SourceKind == task.TaskWaitEventSourceWebhook {
			authorized, err := authorizeWebhookTaskWaitEventTx(ctx, tx, event, conversationID)
			if err != nil {
				return err
			}
			if !authorized {
				return nil
			}
		}
		var sourceAuthorizationVersion int64
		err = tx.QueryRow(ctx, `SELECT authorization_version FROM task_wait_event_sources
WHERE owner_id=$1 AND source_kind=$2 AND source_id=$3 AND enabled FOR SHARE`,
			event.OwnerID, string(event.SourceKind), event.SourceID).Scan(&sourceAuthorizationVersion)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && sourceAuthorizationVersion != event.SourceAuthorizationVersion) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read Task wait event source authorization: %w", err)
		}
		var state task.WaitState
		var allowedEventTypes []string
		var notExpired bool
		var leaseOwner string
		var leaseVersion, waitAuthorizationVersion int64
		err = tx.QueryRow(ctx, `SELECT state,wake_event_types,expires_at>clock_timestamp(),lease_owner,lease_version,authorization_version
FROM task_external_waits WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 FOR UPDATE`,
			event.TaskID, event.TaskRevision, event.WaitSequence).Scan(&state, &allowedEventTypes, &notExpired, &leaseOwner,
			&leaseVersion, &waitAuthorizationVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read Task wait before recording event: %w", err)
		}
		if waitAuthorizationVersion != event.TaskAuthorizationVersion ||
			(state != task.WaitStatePrepared && state != task.WaitStateActive && state != task.WaitStateReady) ||
			!notExpired || !containsString(allowedEventTypes, event.EventType) {
			return nil
		}
		if state == task.WaitStatePrepared {
			if status != string(task.StatusRunning) || leaseOwner == "" || leaseVersion < 1 {
				return nil
			}
		} else if status != string(task.StatusQueued) || waitingReason != task.WaitingReasonExternalConditions {
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_external_wait_events (
task_id,owner_id,task_revision,task_authorization_version,wait_seq,event_id,event_type,
source_kind,source_id,source_authorization_version)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, event.TaskID, event.OwnerID, event.TaskRevision,
			event.TaskAuthorizationVersion, event.WaitSequence, event.EventID, event.EventType,
			string(event.SourceKind), event.SourceID, event.SourceAuthorizationVersion); err != nil {
			return fmt.Errorf("persist Task wait event: %w", err)
		}
		if state == task.WaitStateActive {
			if _, err := tx.Exec(ctx, `UPDATE task_external_waits SET state='ready',ready_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='active'`,
				event.TaskID, event.TaskRevision, event.WaitSequence); err != nil {
				return fmt.Errorf("make Task wait eligible after event: %w", err)
			}
		}
		accepted = true
		return nil
	})
	return accepted, err
}

// ClaimDueWait promotes one current wait whose review time or expiry has
// arrived. The worker calls this from its normal poll loop; client liveness is
// not required for due waits to become claimable.
func (s *Store) ClaimDueWait(ctx context.Context) (bool, error) {
	var handled bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var taskID, ownerID, conversationID, status, waitingReason, expiryAction string
		var taskRevision, currentRevision, desiredRevision, waitSequence int64
		var expiresAt time.Time
		var recheckAt pgtype.Timestamptz
		var expired bool
		err := tx.QueryRow(ctx, `SELECT t.id,t.owner_id,t.conversation_id,t.status,t.waiting_reason,t.current_revision,
t.desired_revision,w.task_revision,w.wait_seq,w.expiry_action,w.recheck_at,w.expires_at,(w.expires_at<=clock_timestamp())
FROM task_external_waits w JOIN tasks t ON t.id=w.task_id AND t.owner_id=w.owner_id
WHERE w.state='active' AND (
  t.status<>'queued' OR t.waiting_reason<>'external_conditions' OR t.current_revision<>w.task_revision OR
  t.desired_revision<>w.task_revision OR w.recheck_at<=clock_timestamp() OR w.expires_at<=clock_timestamp()
)
ORDER BY CASE WHEN t.status<>'queued' OR t.waiting_reason<>'external_conditions' OR t.current_revision<>w.task_revision OR
  t.desired_revision<>w.task_revision THEN 0 ELSE 1 END,
  COALESCE(w.recheck_at,w.expires_at),w.expires_at,t.id,w.wait_seq
LIMIT 1 FOR UPDATE OF t SKIP LOCKED`).Scan(&taskID, &ownerID, &conversationID, &status, &waitingReason,
			&currentRevision, &desiredRevision, &taskRevision, &waitSequence, &expiryAction, &recheckAt, &expiresAt, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("select due Task wait: %w", err)
		}
		if status != string(task.StatusQueued) || waitingReason != task.WaitingReasonExternalConditions ||
			currentRevision != taskRevision || desiredRevision != taskRevision {
			_, err := tx.Exec(ctx, `UPDATE task_external_waits SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='active'`, taskID, taskRevision, waitSequence)
			if err != nil {
				return fmt.Errorf("retire stale Task wait: %w", err)
			}
			handled = true
			return nil
		}
		if expired && expiryAction == string(task.WaitExpiryPause) {
			var sequence int64
			err := tx.QueryRow(ctx, `UPDATE tasks SET status='paused',waiting_reason='external_conditions_expired',lease_owner='',
lease_expires_at=NULL,finished_at=NULL,event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='queued' AND waiting_reason='external_conditions'
  AND current_revision=$3 AND desired_revision=$3 AND lease_owner='' AND lease_expires_at IS NULL
RETURNING event_seq`, taskID, ownerID, taskRevision).Scan(&sequence)
			if errors.Is(err, pgx.ErrNoRows) {
				_, err = tx.Exec(ctx, `UPDATE task_external_waits SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='active'`, taskID, taskRevision, waitSequence)
				if err != nil {
					return fmt.Errorf("retire changed expired Task wait: %w", err)
				}
				handled = true
				return nil
			}
			if err != nil {
				return fmt.Errorf("pause Task after external wait expiry: %w", err)
			}
			payload, err := json.Marshal(map[string]any{
				"status": string(task.StatusPaused), "reason": task.WaitingReasonExternalConditionsExpired,
				"task_revision": taskRevision, "wait_seq": waitSequence,
			})
			if err != nil {
				return fmt.Errorf("encode expired Task wait event: %w", err)
			}
			if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.status", Payload: payload}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE task_external_waits SET state='expired',updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='active'`, taskID, taskRevision, waitSequence); err != nil {
				return fmt.Errorf("expire Task wait: %w", err)
			}
			if err := recordAccountObjectChanges(ctx, tx,
				accountObjectChange{OwnerID: ownerID, ObjectType: "task", ObjectID: taskID, Operation: "upsert"},
				accountObjectChange{OwnerID: ownerID, ObjectType: "conversation", ObjectID: conversationID, Operation: "upsert"},
			); err != nil {
				return err
			}
			handled = true
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE task_external_waits SET state='ready',ready_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND state='active'`, taskID, taskRevision, waitSequence)
		if err != nil {
			return fmt.Errorf("make due Task wait eligible: %w", err)
		}
		handled = true
		return nil
	})
	return handled, err
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func (s *Store) claimNextTask(ctx context.Context, worker string, leaseDuration time.Duration, maxActivePerOwner int) (task.Task, bool, error) {
	if worker == "" || len(worker) > 255 || leaseDuration <= 0 {
		return task.Task{}, false, domain.InvalidArgument("lease", "worker and positive lease duration are required")
	}
	leaseMillis := leaseDuration.Milliseconds()
	if leaseMillis < 1 {
		leaseMillis = 1
	}
	var claimed task.Task
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var initiatorID string
		var taskEpoch int64
		err := tx.QueryRow(ctx, `
SELECT t.initiator_id, t.execution_epoch FROM tasks AS t
WHERE (`+taskQueuedClaimPredicate+` OR (t.status='running' AND t.lease_expires_at <= clock_timestamp()) OR
  `+taskHubWorkspaceSyncClaimPredicate+` OR
  (t.status='waiting_user' AND t.waiting_reason='workspace_host_sync' AND `+taskRootDSHCheckpointClaimPredicate+` AND EXISTS (
    SELECT 1 FROM workspace_bindings wb JOIN workspaces w ON w.id=wb.workspace_id
    WHERE wb.host_id=t.host_id AND wb.workspace_id=t.workspace_id
      AND wb.state='active'
      AND wb.sync_state='healthy'
      AND wb.desired_revision>=t.workspace_checkpoint_revision AND wb.applied_revision>=t.workspace_checkpoint_revision
      AND w.state='ready' AND w.deleted_at IS NULL AND w.revision=t.workspace_checkpoint_revision
      AND EXISTS (SELECT 1 FROM hosts h WHERE h.id=t.host_id AND h.state='running' AND h.deleted_at IS NULL
        AND (h.owner_id=t.initiator_id OR EXISTS (SELECT 1 FROM host_members hm
          WHERE hm.host_id=h.id AND hm.owner_id=h.owner_id AND hm.user_id=t.initiator_id
            AND hm.revoked_at IS NULL AND 'desktop:control'=ANY(hm.permissions)))
        AND EXISTS (SELECT 1 FROM host_runtime_heartbeats hb WHERE hb.host_id=h.id AND hb.runtime_generation=h.runtime_generation
          AND hb.last_seen_at > clock_timestamp() - $2::double precision * interval '1 second'))
  )))
  AND t.execution_location='server' AND t.current_revision=t.desired_revision
	  AND NOT EXISTS (SELECT 1 FROM task_dependencies dependency JOIN tasks prerequisite
	    ON prerequisite.id=dependency.dependency_task_id AND prerequisite.owner_id=dependency.owner_id
	      AND prerequisite.conversation_id=dependency.conversation_id AND prerequisite.initiator_id=t.initiator_id
	      AND prerequisite.project_id IS NOT DISTINCT FROM t.project_id
	    WHERE dependency.task_id=t.id AND (prerequisite.status<>'completed'
	      OR prerequisite.current_revision<>dependency.required_revision OR prerequisite.desired_revision<>dependency.required_revision OR prerequisite.result=''))
	  AND ((t.project_id IS NULL AND t.initiator_id=t.owner_id) OR (t.project_id IS NOT NULL AND (t.checkpoint_through_seq>=0 OR EXISTS (
	    SELECT 1 FROM project_members pm JOIN users pu ON pu.id=pm.user_id AND pu.status='approved'
	    WHERE pm.project_id=t.project_id AND pm.user_id=t.initiator_id AND pm.role IN ('member','owner')
	  ))))
  AND ($1::integer = 0 OR (
    SELECT count(*) FROM tasks AS active_task
    WHERE active_task.initiator_id=t.initiator_id AND active_task.status='running'
      AND active_task.id<>t.id
      AND (active_task.lease_expires_at > clock_timestamp() OR EXISTS (
        SELECT 1 FROM task_agent_instances AS agent
        WHERE agent.task_id=active_task.id AND agent.state='active'
      ))
  ) < $1)
  AND EXISTS (
    SELECT 1 FROM owner_execution_controls AS ec
    WHERE ec.owner_id=t.initiator_id AND ec.state='enabled' AND ec.epoch=t.execution_epoch
  )
  AND (t.host_id IS NULL OR (t.project_id IS NOT NULL AND t.checkpoint_through_seq>=0) OR EXISTS (
    SELECT 1 FROM hosts AS h
    WHERE h.id=t.host_id AND h.state<>'deleted' AND h.deleted_at IS NULL
      AND (h.owner_id=t.initiator_id OR EXISTS (SELECT 1 FROM host_members hm
        WHERE hm.host_id=h.id AND hm.owner_id=h.owner_id AND hm.user_id=t.initiator_id
          AND hm.revoked_at IS NULL AND 'desktop:control'=ANY(hm.permissions)))
  ))
  AND (t.workspace_id IS NULL OR (t.project_id IS NOT NULL AND t.checkpoint_through_seq>=0) OR NOT EXISTS (
    SELECT 1 FROM workspace_ownership_transfers transfer
    WHERE transfer.workspace_id=t.workspace_id AND transfer.state IN ('pending','accepting','unknown')
  ))
  AND NOT EXISTS (SELECT 1 FROM task_harness_waits AS w WHERE w.task_id=t.id AND w.state='waiting')
`+taskQueueClaimOrder+`
LIMIT 1`, maxActivePerOwner, host.RuntimeHeartbeatFreshness.Seconds()).Scan(&initiatorID, &taskEpoch)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim next task: %w", err)
		}
		var gate executionGate
		if maxActivePerOwner > 0 {
			gate, err = lockOwnerExecutionControl(ctx, tx, initiatorID, true)
			if err != nil {
				return err
			}
			if gate.state != execution.StateEnabled || gate.epoch != taskEpoch {
				return nil
			}
		} else {
			gate, err = requireOwnerExecutionEnabled(ctx, tx, initiatorID, &taskEpoch)
			if err != nil {
				if domain.CodeOf(err) == domain.CodeConflict {
					return nil
				}
				return err
			}
		}
		var id, taskOwnerID string
		var hostID string
		var projectCheckpointRecovery bool
		var oldVersion int64
		err = tx.QueryRow(ctx, `
SELECT t.id, t.owner_id, COALESCE(t.host_id,''), t.lease_version,
  (t.project_id IS NOT NULL AND t.checkpoint_through_seq>=0) FROM tasks AS t
WHERE t.initiator_id=$1 AND t.execution_epoch=$2
  AND (`+taskQueuedClaimPredicate+` OR (t.status='running' AND t.lease_expires_at <= clock_timestamp()) OR
    `+taskHubWorkspaceSyncClaimPredicate+` OR
    (t.status='waiting_user' AND t.waiting_reason='workspace_host_sync' AND `+taskRootDSHCheckpointClaimPredicate+` AND EXISTS (
      SELECT 1 FROM workspace_bindings wb JOIN workspaces w ON w.id=wb.workspace_id
      WHERE wb.host_id=t.host_id AND wb.workspace_id=t.workspace_id
        AND wb.state='active'
        AND wb.sync_state='healthy'
        AND wb.desired_revision>=t.workspace_checkpoint_revision AND wb.applied_revision>=t.workspace_checkpoint_revision
        AND w.state='ready' AND w.deleted_at IS NULL AND w.revision=t.workspace_checkpoint_revision
        AND EXISTS (SELECT 1 FROM hosts h WHERE h.id=t.host_id AND h.state='running' AND h.deleted_at IS NULL
          AND (h.owner_id=t.initiator_id OR EXISTS (SELECT 1 FROM host_members hm
            WHERE hm.host_id=h.id AND hm.owner_id=h.owner_id AND hm.user_id=t.initiator_id
              AND hm.revoked_at IS NULL AND 'desktop:control'=ANY(hm.permissions)))
          AND EXISTS (SELECT 1 FROM host_runtime_heartbeats hb WHERE hb.host_id=h.id AND hb.runtime_generation=h.runtime_generation
            AND hb.last_seen_at > clock_timestamp() - $3::double precision * interval '1 second'))
    )))
  AND t.execution_location='server' AND t.current_revision=t.desired_revision
	  AND NOT EXISTS (SELECT 1 FROM task_dependencies dependency JOIN tasks prerequisite
	    ON prerequisite.id=dependency.dependency_task_id AND prerequisite.owner_id=dependency.owner_id
	      AND prerequisite.conversation_id=dependency.conversation_id AND prerequisite.initiator_id=t.initiator_id
	      AND prerequisite.project_id IS NOT DISTINCT FROM t.project_id
	    WHERE dependency.task_id=t.id AND (prerequisite.status<>'completed'
	      OR prerequisite.current_revision<>dependency.required_revision OR prerequisite.desired_revision<>dependency.required_revision OR prerequisite.result=''))
	AND ((t.project_id IS NULL AND t.initiator_id=t.owner_id) OR (t.project_id IS NOT NULL AND (t.checkpoint_through_seq>=0 OR EXISTS (
	  SELECT 1 FROM project_members pm JOIN users pu ON pu.id=pm.user_id AND pu.status='approved'
	  WHERE pm.project_id=t.project_id AND pm.user_id=t.initiator_id AND pm.role IN ('member','owner')
	))))
  AND EXISTS (
    SELECT 1 FROM owner_execution_controls AS ec
    WHERE ec.owner_id=t.initiator_id AND ec.state='enabled' AND ec.epoch=t.execution_epoch
  )
  AND (t.host_id IS NULL OR (t.project_id IS NOT NULL AND t.checkpoint_through_seq>=0) OR EXISTS (
    SELECT 1 FROM hosts AS h
    WHERE h.id=t.host_id AND h.state<>'deleted' AND h.deleted_at IS NULL
      AND (h.owner_id=t.initiator_id OR EXISTS (SELECT 1 FROM host_members hm
        WHERE hm.host_id=h.id AND hm.owner_id=h.owner_id AND hm.user_id=t.initiator_id
          AND hm.revoked_at IS NULL AND 'desktop:control'=ANY(hm.permissions)))
  ))
  AND (t.workspace_id IS NULL OR (t.project_id IS NOT NULL AND t.checkpoint_through_seq>=0) OR NOT EXISTS (
    SELECT 1 FROM workspace_ownership_transfers transfer
    WHERE transfer.workspace_id=t.workspace_id AND transfer.state IN ('pending','accepting','unknown')
  ))
  AND NOT EXISTS (SELECT 1 FROM task_harness_waits AS w WHERE w.task_id=t.id AND w.state='waiting')
`+taskQueueClaimOrder+`
LIMIT 1 FOR UPDATE SKIP LOCKED`, initiatorID, gate.epoch, host.RuntimeHeartbeatFreshness.Seconds()).Scan(&id, &taskOwnerID, &hostID, &oldVersion, &projectCheckpointRecovery)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("select and lock candidate task for claim: %w", err)
		}
		if maxActivePerOwner > 0 {
			var active int64
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks AS active_task WHERE initiator_id=$1 AND id<>$2 AND status='running'
AND (lease_expires_at > clock_timestamp() OR EXISTS (
  SELECT 1 FROM task_agent_instances AS agent WHERE agent.task_id=active_task.id AND agent.state='active'
				))`, initiatorID, id).Scan(&active); err != nil {
				return fmt.Errorf("count active owner tasks before claim: %w", err)
			}
			if active >= int64(maxActivePerOwner) {
				return nil
			}
		}
		if hostID != "" && !projectCheckpointRecovery {
			if err := lockTaskTargetHost(ctx, tx, hostID, initiatorID); err != nil {
				if domain.CodeOf(err) == domain.CodeNotFound {
					return nil
				}
				return err
			}
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: id, OwnerID: taskOwnerID})
		if err != nil {
			return fmt.Errorf("read task authorization before claim: %w", err)
		}
		now, err := taskDatabaseClock(ctx, tx)
		if err != nil {
			return err
		}
		activeUsage := taskRow.UsageActiveSeconds
		if taskRow.Status == string(task.StatusRunning) && taskRow.LeaseExpiresAt.Valid && taskRow.ActiveTimeAccountedUntil.Valid &&
			taskRow.ActiveTimeAttemptStartedAt.Valid {
			activeUsage = settleTaskActiveSeconds(activeUsage, int64(taskRow.BudgetActiveSeconds),
				taskRow.ActiveTimeAccountedUntil.Time, taskRow.LeaseExpiresAt.Time, true)
		}
		if activeUsage >= int64(taskRow.BudgetActiveSeconds) {
			if taskRow.Status == string(task.StatusRunning) || taskRow.Status == string(task.StatusQueued) {
				if err := parkTaskForActiveTimeBudget(ctx, tx, taskRow, activeUsage); err != nil {
					return err
				}
			}
			return nil
		}
		var recoveryIntent task.ModelRecoveryIntent
		var hasRecoveryIntent bool
		if taskRow.CurrentRevision >= 0 {
			recoveryIntent, hasRecoveryIntent, err = loadTaskModelRecoveryIntent(ctx, tx, taskRow.ID, taskRow.OwnerID, taskRow.CurrentRevision, false)
			if err != nil {
				return err
			}
		}
		recoveryQueue := taskRow.Status == string(task.StatusQueued) && taskRow.WaitingReason == taskModelRecoveryScheduledReason
		activeRecoveryIntent := hasRecoveryIntent && (recoveryIntent.State == task.ModelRecoveryScheduled || recoveryIntent.State == task.ModelRecoveryAttempting)
		if recoveryQueue || activeRecoveryIntent {
			matches := hasRecoveryIntent && intentMatchesCurrentTaskForClaim(recoveryIntent, rowTaskDomain(taskRow))
			if !matches || recoveryQueue && (recoveryIntent.State != task.ModelRecoveryScheduled || recoveryIntent.EventSequence != taskRow.EventSeq) ||
				taskRow.Status == string(task.StatusQueued) && (!recoveryQueue || recoveryIntent.State != task.ModelRecoveryScheduled) {
				if err := quarantineInvalidTaskModelRecoveryClaim(ctx, tx, taskRow, recoveryIntent, hasRecoveryIntent); err != nil {
					return err
				}
				return nil
			}
		}
		var queueEnteredAt time.Time
		if taskRow.Status == string(task.StatusQueued) {
			if err := tx.QueryRow(ctx, `SELECT COALESCE((
  SELECT created_at FROM task_events
  WHERE task_id=$1 AND event_type='task.status' AND payload->>'status'='queued'
  ORDER BY sequence DESC LIMIT 1
), $2::timestamptz)`, id, taskRow.CreatedAt.Time).Scan(&queueEnteredAt); err != nil {
				return fmt.Errorf("read latest queued task status event: %w", err)
			}
		}
		if taskRow.WorkspaceID.Valid && !projectCheckpointRecovery {
			if err := lockTaskWorkspaceForExecution(ctx, tx, taskRow.WorkspaceID.String, taskRow.InitiatorID); err != nil {
				if domain.CodeOf(err) == domain.CodeWorkspaceBusy || domain.CodeOf(err) == domain.CodeNotFound {
					return nil
				}
				return err
			}
		}
		// A recovered project Task is only claimed here. Its membership,
		// credentials and fixed conversation snapshot are checked together in a
		// second transaction before the executor may start a Runtime. Locking
		// those rows here after the Task would invert the project -> Task order.
		if !taskRow.ProjectID.Valid || taskRow.CheckpointThroughSeq < 0 {
			authorized, err := requireCurrentTaskAuthorization(ctx, tx, taskRow)
			if err != nil {
				return err
			}
			if !authorized {
				if err := requestTaskCancellationForAuthorization(ctx, tx, id, taskOwnerID); err != nil {
					return err
				}
				return nil
			}
		}
		if taskRow.Status == string(task.StatusWaitingUser) && taskRow.WaitingReason == task.WaitingReasonWorkspaceHostSync && !projectCheckpointRecovery {
			ready, err := workspaceTaskHostSyncReady(ctx, tx, taskRow)
			if err != nil {
				return err
			}
			if !ready {
				return nil
			}
		}
		if taskRow.Status == string(task.StatusWaitingUser) && taskRow.WaitingReason == "task_hub_workspace_sync" {
			var ready bool
			if err := tx.QueryRow(ctx, `SELECT `+taskHubWorkspaceSyncClaimPredicate+`
				FROM tasks AS t WHERE t.id=$1 AND t.owner_id=$2`, id, taskOwnerID).Scan(&ready); err != nil {
				return fmt.Errorf("recheck Task Hub Workspace sync before claim: %w", err)
			}
			if !ready {
				return nil
			}
		}
		var conversationContext *task.ConversationContext
		// A personal checkpoint may contain an earlier personal-data proof. The
		// original fixed context must also be restored on lease recovery so the
		// runtime cannot silently skip its privacy validation.
		if taskRow.CheckpointThroughSeq < 0 || (!taskRow.ProjectID.Valid && taskRow.InitiatorID == taskRow.OwnerID) {
			conversationContext, err = readTaskConversationContext(ctx, tx, rowTaskDomain(taskRow), s.operationResultSealer.Load())
			if errors.Is(err, errTaskContextSnapshotUnavailable) {
				const explanation = "此任务的历史上下文无法恢复，请重新发送消息。"
				resultProjection, protectErr := s.appendTaskAssistantResultInTx(ctx, tx, taskOwnerID, taskRow.ID,
					taskRow.ConversationID, taskRow.CurrentRevision, taskRow.CurrentStep, taskRow.Result, explanation)
				if protectErr != nil {
					return fmt.Errorf("protect unavailable conversation snapshot result: %w", protectErr)
				}
				if _, err := tx.Exec(ctx, `UPDATE tasks SET result=$3
WHERE id=$1 AND owner_id=$2`, id, taskOwnerID, resultProjection); err != nil {
					return fmt.Errorf("record unavailable conversation snapshot: %w", err)
				}
				// Reuse the fenced stop path so old processes and uncertain operations settle safely.
				if err := requestTaskCancellationForAuthorization(ctx, tx, id, taskOwnerID); err != nil {
					return err
				}
				if err := markPendingTaskConversationMessagesUnknown(ctx, tx, id, taskOwnerID, ""); err != nil {
					return fmt.Errorf("mark unresolved task messages unknown during snapshot recovery: %w", err)
				}
				sequence, err := incrementTaskEventSequence(ctx, tx, id)
				if err != nil {
					return err
				}
				payload, err := json.Marshal(map[string]string{"status": "cancelling", "reason": "conversation_snapshot_unavailable", "message": explanation})
				if err != nil {
					return fmt.Errorf("encode unavailable conversation snapshot event: %w", err)
				}
				return insertTaskEvent(ctx, tx, task.Event{TaskID: id, Sequence: sequence, Type: "task.status", Payload: payload})
			}
			if err != nil {
				return err
			}
		}
		dependencyResults, err := loadTaskDependencyResultsInTx(ctx, tx, id, taskOwnerID)
		if err != nil {
			return err
		}
		if taskRow.WaitingReason == task.WaitingReasonExternalConditions {
			var consumedSequence int64
			err := tx.QueryRow(ctx, `UPDATE task_external_waits SET state='consumed',updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND state='ready'
  AND lease_version=$4 AND authorization_version=$5 AND agent_instance_id=$6 AND agent_generation=$7
  AND agent_session_id=$8 AND checkpoint_through_sequence=$9 AND checkpoint_digest=$10
RETURNING wait_seq`, id, taskOwnerID, taskRow.CurrentRevision, taskRow.LeaseVersion, taskRow.AuthVersion,
				taskRow.AgentInstanceID, taskRow.AgentGeneration, taskRow.AgentSessionID, taskRow.CheckpointThroughSeq,
				taskRow.CheckpointDigest).Scan(&consumedSequence)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("consume due Task wait before lease claim: %w", err)
			}
		} else if _, err := tx.Exec(ctx, `UPDATE task_external_waits SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND state IN ('prepared','active','ready') AND (task_revision<>$2 OR state IN ('active','ready'))`,
			id, taskRow.CurrentRevision); err != nil {
			return fmt.Errorf("retire Task waits before ordinary lease claim: %w", err)
		}
		found = true
		if oldVersion == int64(^uint64(0)>>1) {
			return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
		}
		newVersion := oldVersion + 1
		if _, err := tx.Exec(ctx, `UPDATE task_operations SET status='unknown', lease_version=$2, updated_at=clock_timestamp() WHERE task_id=$1 AND status='dispatched'`, id, newVersion); err != nil {
			return fmt.Errorf("mark prior dispatched operations unknown: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_operations SET lease_version=$2, updated_at=clock_timestamp() WHERE task_id=$1 AND status='unknown'`, id, newVersion); err != nil {
			return fmt.Errorf("adopt unknown operations: %w", err)
		}
		if err := markTaskPlanAttemptUnknownHostOperationsInTx(ctx, tx, id); err != nil {
			return err
		}
		if oldVersion > 0 {
			if err := interruptAssistantMessageSnapshot(ctx, tx, id, "", true); err != nil {
				return err
			}
		}
		var operationKeys []string
		rows, err := tx.Query(ctx, `SELECT operation_key FROM task_operations WHERE task_id=$1 AND status='unknown' AND lease_version=$2 ORDER BY operation_key`, id, newVersion)
		if err != nil {
			return fmt.Errorf("list outstanding unknown operations: %w", err)
		}
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return fmt.Errorf("read recovered operation: %w", err)
			}
			operationKeys = append(operationKeys, key)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("read recovered operations: %w", err)
		}
		rows.Close()
		remainingSeconds := int64(taskRow.BudgetActiveSeconds) - activeUsage
		claimLeaseMillis := leaseMillis
		if remainingMillis := remainingSeconds * 1000; remainingMillis < claimLeaseMillis {
			claimLeaseMillis = remainingMillis
		}
		if err := closeTaskActiveTimeIntervalInTx(ctx, tx, taskRow.ID, nil); err != nil {
			return err
		}
		var eventSequence int64
		err = tx.QueryRow(ctx, `UPDATE tasks SET status='running', waiting_reason='', lease_owner=$2, lease_version=$3,
usage_active_seconds=$5, active_time_accounted_until=$6, active_time_attempt_started_at=NULL,
lease_expires_at=$6::timestamptz+($4::bigint * interval '1 millisecond'),
runtime_lease_safe_after=GREATEST(COALESCE(runtime_lease_safe_after, '-infinity'::timestamptz), $6::timestamptz+($4::bigint * interval '1 millisecond')),
updated_at=$6,
event_seq=event_seq+1
WHERE id=$1 AND current_revision=desired_revision RETURNING event_seq`, id, worker, newVersion, claimLeaseMillis, activeUsage, now).Scan(&eventSequence)
		if err != nil {
			return fmt.Errorf("set task lease: %w", err)
		}
		statusPayload, err := json.Marshal(map[string]any{"status": string(task.StatusRunning), "lease_version": newVersion})
		if err != nil {
			return fmt.Errorf("encode task claim event: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: id, Sequence: eventSequence, Type: "task.status", Payload: statusPayload}); err != nil {
			return err
		}
		if len(operationKeys) > 0 {
			payload, err := json.Marshal(map[string]any{"status": "unknown", "operation_keys": operationKeys, "requires_reconciliation": true})
			if err != nil {
				return fmt.Errorf("encode operation recovery event: %w", err)
			}
			eventSequence, err = incrementTaskEventSequence(ctx, tx, id)
			if err != nil {
				return err
			}
			if err := insertTaskEvent(ctx, tx, task.Event{
				TaskID: id, Sequence: eventSequence, Type: "task.operation", Payload: payload,
			}); err != nil {
				return err
			}
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: id, OwnerID: taskOwnerID})
		if err != nil {
			return fmt.Errorf("read claimed task: %w", err)
		}
		claimed = rowTaskDomain(row)
		if claimed.ProgressContractVersion < 0 || claimed.ProgressContractVersion > 1 {
			return domain.NewError(domain.CodeInvalidState, "Task progress contract is invalid")
		}
		if hasRecoveryIntent {
			intentCopy := recoveryIntent
			claimed.ModelRecovery = &intentCopy
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls WHERE task_id=$1 AND owner_id=$2)`,
			claimed.ID, claimed.OwnerID).Scan(&claimed.InternalTool); err != nil {
			return fmt.Errorf("read internal route tool claim type: %w", err)
		}
		claimed.QueueEnteredAt = queueEnteredAt
		if _, err := tx.Exec(ctx, `UPDATE conversation_message_variants SET state='running',updated_at=clock_timestamp()
WHERE task_id=$1 AND state IN ('accepted','unknown')`, claimed.ID); err != nil {
			return fmt.Errorf("start accepted conversation variant operation: %w", err)
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_message_variants
WHERE task_id=$1 AND action='regenerate_text' AND state IN ('accepted','running','unknown'))`, claimed.ID).Scan(&claimed.ToolsDisabled); err != nil {
			return fmt.Errorf("read Task text-only variant policy: %w", err)
		}
		claimed.ConversationContext = conversationContext
		claimed.DependencyResults = dependencyResults
		stepRetry, err := loadClaimedStepRetryIntent(ctx, tx, claimed.ID, claimed.CurrentRevision)
		if err != nil {
			return err
		}
		claimed.StepRetry = stepRetry
		return nil
	})
	return claimed, found, err
}

func taskDatabaseClock(ctx context.Context, tx pgx.Tx) (time.Time, error) {
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read Task active-time clock: %w", err)
	}
	return now.UTC(), nil
}

func (s *Store) MarkTaskActiveAttemptStarted(ctx context.Context, value task.Task) error {
	if ctx == nil || value.ID == "" || value.OwnerID == "" || value.Lease.Owner == "" || value.Lease.Version < 1 {
		return domain.InvalidArgument("task", "task lease identity is required to start active-time accounting")
	}
	var taskID string
	err := s.pool.QueryRow(ctx, `WITH attempt_clock AS MATERIALIZED (SELECT clock_timestamp() AS started_at),
marked AS (
UPDATE tasks SET active_time_attempt_started_at=COALESCE(active_time_attempt_started_at,attempt_clock.started_at),
active_time_accounted_until=CASE WHEN active_time_attempt_started_at IS NULL THEN attempt_clock.started_at ELSE active_time_accounted_until END
FROM attempt_clock
WHERE id=$1 AND owner_id=$2 AND status='running' AND lease_owner=$3 AND lease_version=$4
  AND lease_expires_at>clock_timestamp() AND active_time_accounted_until IS NOT NULL
  AND current_revision=desired_revision
RETURNING id,owner_id,lease_version,active_time_attempt_started_at
), recorded AS (
INSERT INTO task_active_time_intervals(task_id,owner_id,lease_version,attempt_id,started_at)
SELECT id,owner_id,lease_version,'lease:'||lease_version::text,active_time_attempt_started_at
FROM marked
ON CONFLICT (task_id,lease_version,attempt_id) DO NOTHING
RETURNING task_id
)
SELECT marked.id FROM marked CROSS JOIN (SELECT count(*) FROM recorded) AS recorded_count`,
		value.ID, value.OwnerID, value.Lease.Owner, value.Lease.Version).Scan(&taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskLeaseConflict()
	}
	if err != nil {
		return fmt.Errorf("mark Task active attempt started: %w", err)
	}
	return nil
}

// closeTaskActiveTimeIntervalInTx records the factual end of the current
// started attempt. Call it in the same transaction before changing or clearing
// a Task's lease/attempt marker. The Task row is locked before the interval row
// is written, preserving the existing Task-before-dependent-row lock order.
func closeTaskActiveTimeIntervalInTx(ctx context.Context, tx pgx.Tx, taskID string, endedAt *time.Time) error {
	_, err := tx.Exec(ctx, `WITH locked_task AS MATERIALIZED (
  SELECT id,owner_id,lease_version,active_time_attempt_started_at,lease_expires_at
  FROM tasks WHERE id=$1 FOR UPDATE
), effective_clock AS MATERIALIZED (
  SELECT LEAST(COALESCE($2::timestamptz,clock_timestamp()),clock_timestamp()) AS now
)
INSERT INTO task_active_time_intervals (
  task_id,owner_id,lease_version,attempt_id,started_at,ended_at,updated_at
)
SELECT locked_task.id,locked_task.owner_id,locked_task.lease_version,
       'lease:'||locked_task.lease_version::text,locked_task.active_time_attempt_started_at,
       GREATEST(locked_task.active_time_attempt_started_at,
                LEAST(effective_clock.now,COALESCE(locked_task.lease_expires_at,effective_clock.now))),
       clock_timestamp()
FROM locked_task CROSS JOIN effective_clock
WHERE locked_task.active_time_attempt_started_at IS NOT NULL AND locked_task.lease_version>0
ON CONFLICT (task_id,lease_version,attempt_id) DO UPDATE
  SET ended_at=GREATEST(COALESCE(task_active_time_intervals.ended_at,EXCLUDED.ended_at),EXCLUDED.ended_at),
      updated_at=clock_timestamp()`, taskID, endedAt)
	if err != nil {
		return fmt.Errorf("close Task active-time interval: %w", err)
	}
	return nil
}

// WorkItemTaskActiveSeconds returns the union of valid T27 activity intervals
// for Tasks explicitly bound to one project work item. Concurrent Task
// intervals overlap only once in this aggregate; per-Task usage remains
// independently accounted. An open attempt is observed only through the
// current lease deadline (or the query clock, whichever comes first).
func (s *Store) WorkItemTaskActiveSeconds(ctx context.Context, projectID, workItemID string) (int64, error) {
	if !project.ValidID(projectID) || !project.ValidID(workItemID) {
		return 0, domain.InvalidArgument("work_item", "project and work-item identity are required")
	}
	const query = `WITH interval_ranges AS (
  SELECT GREATEST(activity_interval.started_at,binding.bound_at) AS starts_at,
         LEAST(COALESCE(activity_interval.ended_at,
                        LEAST(clock_timestamp(),COALESCE(bound_task.lease_expires_at,clock_timestamp()))),
               clock_timestamp()) AS ends_at
  FROM task_budget_work_item_bindings binding
  JOIN task_active_time_intervals activity_interval
    ON activity_interval.task_id=binding.task_id AND activity_interval.owner_id=binding.owner_id
  JOIN tasks bound_task ON bound_task.id=binding.task_id AND bound_task.owner_id=binding.owner_id
  WHERE binding.project_id=$1 AND binding.work_item_id=$2
), valid_ranges AS (
  SELECT starts_at,ends_at FROM interval_ranges WHERE ends_at>starts_at
), ordered_ranges AS (
  SELECT starts_at,ends_at,
         max(ends_at) OVER (ORDER BY starts_at,ends_at ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS previous_end
  FROM valid_ranges
), marked_ranges AS (
  SELECT starts_at,ends_at,
         sum(CASE WHEN previous_end IS NULL OR starts_at>previous_end THEN 1 ELSE 0 END)
           OVER (ORDER BY starts_at,ends_at) AS island_id
  FROM ordered_ranges
), merged_ranges AS (
  SELECT island_id,min(starts_at) AS starts_at,max(ends_at) AS ends_at
  FROM marked_ranges GROUP BY island_id
)
SELECT COALESCE(ceil(sum(extract(epoch FROM (ends_at-starts_at))::numeric)),0)::bigint
FROM merged_ranges`
	var seconds int64
	if err := s.pool.QueryRow(ctx, query, projectID, workItemID).Scan(&seconds); err != nil {
		return 0, fmt.Errorf("aggregate Task active-time intervals for work item: %w", err)
	}
	return seconds, nil
}

func taskEventPayloadWithActiveSeconds(payload []byte, activeSeconds int64) ([]byte, error) {
	fields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(payload, &fields); err != nil || fields == nil {
		return payload, nil
	}
	if _, exists := fields["usage_active_seconds"]; !exists {
		return payload, nil
	}
	encoded, err := json.Marshal(activeSeconds)
	if err != nil {
		return nil, fmt.Errorf("encode Task active-time usage: %w", err)
	}
	fields["usage_active_seconds"] = encoded
	updated, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode Task active-time event: %w", err)
	}
	return updated, nil
}

func settleTaskActiveSeconds(usage, _ int64, accountedUntil, settleUntil time.Time, roundUp bool) int64 {
	if usage < 0 {
		usage = 0
	}
	if !settleUntil.After(accountedUntil) {
		return usage
	}
	elapsed := settleUntil.Sub(accountedUntil)
	seconds := int64(elapsed / time.Second)
	if roundUp && elapsed%time.Second != 0 {
		seconds++
	}
	if seconds > int64(^uint64(0)>>1)-usage {
		return int64(^uint64(0) >> 1)
	}
	return usage + seconds
}

func parkTaskForActiveTimeBudget(ctx context.Context, tx pgx.Tx, current sqlcgen.Task, activeUsage int64) error {
	if err := closeTaskActiveTimeIntervalInTx(ctx, tx, current.ID, nil); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks SET status='waiting_user',waiting_reason='active_time_budget',
usage_active_seconds=$4,active_time_accounted_until=NULL,active_time_attempt_started_at=NULL,lease_owner='',lease_expires_at=NULL,
finished_at=NULL,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status=$6 AND lease_owner=$3 AND lease_version=$5`,
		current.ID, current.OwnerID, current.LeaseOwner, activeUsage, current.LeaseVersion, current.Status); err != nil {
		return fmt.Errorf("park Task after active-time budget exhaustion: %w", err)
	}
	if current.Status == string(task.StatusRunning) && current.CurrentStep != "" {
		var sequence int64
		var kind, title string
		err := tx.QueryRow(ctx, `UPDATE task_steps SET status='unknown',summary='任务达到本次运行时限，尚未完成的部分已暂停。'
WHERE task_id=$1 AND id=$2 AND status='running' RETURNING sequence,kind,title`, current.ID, current.CurrentStep).
			Scan(&sequence, &kind, &title)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("mark Task step interrupted by active-time budget: %w", err)
		}
		if err == nil {
			eventSequence, eventErr := incrementTaskEventSequence(ctx, tx, current.ID)
			if eventErr != nil {
				return eventErr
			}
			payload, marshalErr := json.Marshal(map[string]any{
				"step_id": current.CurrentStep, "sequence": sequence, "kind": kind, "status": "unknown", "title": title,
				"summary": "任务达到本次运行时限，尚未完成的部分已暂停。", "usage_model_tokens_known": current.UsageModelTokens.Valid,
				"usage_active_seconds": activeUsage, "usage_tool_calls": current.UsageToolCalls,
			})
			if marshalErr != nil {
				return fmt.Errorf("encode Task active-time budget step event: %w", marshalErr)
			}
			if current.UsageModelTokens.Valid {
				payload, marshalErr = json.Marshal(map[string]any{
					"step_id": current.CurrentStep, "sequence": sequence, "kind": kind, "status": "unknown", "title": title,
					"summary": "任务达到本次运行时限，尚未完成的部分已暂停。", "usage_model_tokens_known": true,
					"usage_model_tokens": current.UsageModelTokens.Int64, "usage_active_seconds": activeUsage,
					"usage_tool_calls": current.UsageToolCalls,
				})
				if marshalErr != nil {
					return fmt.Errorf("encode Task active-time budget model usage: %w", marshalErr)
				}
			}
			if err := insertTaskEvent(ctx, tx, task.Event{TaskID: current.ID, Sequence: eventSequence, Type: "task.step", Payload: payload}); err != nil {
				return err
			}
		}
	}
	sequence, err := incrementTaskEventSequence(ctx, tx, current.ID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"status": string(task.StatusWaitingUser), "reason": "active_time_budget"})
	if err != nil {
		return fmt.Errorf("encode Task active-time budget wait event: %w", err)
	}
	if err := insertTaskEvent(ctx, tx, task.Event{TaskID: current.ID, Sequence: sequence, Type: "task.waiting_user", Payload: payload}); err != nil {
		return err
	}
	if err := enqueueTaskWaitingUnknownDeliveryInTx(ctx, tx, current.ID, sequence, "task.waiting_user"); err != nil {
		return err
	}
	return interruptAssistantMessageSnapshot(ctx, tx, current.ID, "", true)
}

func (s *Store) RenewTaskLease(ctx context.Context, taskID, worker string, version int64, leaseDuration time.Duration) (task.Task, error) {
	if taskID == "" || worker == "" || version < 1 || leaseDuration <= 0 {
		return task.Task{}, domain.InvalidArgument("lease", "task, worker, version and positive lease duration are required")
	}
	leaseMillis := leaseDuration.Milliseconds()
	if leaseMillis < 1 {
		leaseMillis = 1
	}
	leaseWindow := time.Duration(leaseMillis) * time.Millisecond
	var row sqlcgen.Task
	var authorizationDenied bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, initiatorID string
		if err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id FROM tasks WHERE id=$1`, taskID).Scan(&ownerID, &initiatorID); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("read task owner before lease renewal: %w", err)
		}
		projectWorkspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, taskID, false)
		if err != nil {
			return err
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, initiatorID, nil)
		if err != nil {
			return err
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
		if err != nil {
			return fmt.Errorf("read task authorization before lease renewal: %w", err)
		}
		if taskRow.WorkspaceID.Valid && !taskRow.ProjectID.Valid {
			if err := lockTaskWorkspaceForExecution(ctx, tx, taskRow.WorkspaceID.String, taskRow.InitiatorID); err != nil {
				return err
			}
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, taskRow)
		if err != nil {
			return err
		}
		if !authorized {
			if err := requestTaskCancellationForAuthorization(ctx, tx, taskID, ownerID); err != nil {
				return err
			}
			authorizationDenied = true
			return nil
		}
		var lockedID string
		if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&lockedID); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock Task before active-time settlement: %w", err)
		}
		taskRow, err = sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
		if err != nil {
			return fmt.Errorf("reload Task before active-time settlement: %w", err)
		}
		if taskRow.Status != string(task.StatusRunning) || taskRow.LeaseOwner != worker || taskRow.LeaseVersion != version ||
			!taskRow.LeaseExpiresAt.Valid {
			return taskLeaseConflict()
		}
		now, err := taskDatabaseClock(ctx, tx)
		if err != nil {
			return err
		}
		activeUsage := taskRow.UsageActiveSeconds
		accountedUntil := now
		if taskRow.ActiveTimeAccountedUntil.Valid {
			accountedUntil = taskRow.ActiveTimeAccountedUntil.Time
			activeUsage = settleTaskActiveSeconds(activeUsage, int64(taskRow.BudgetActiveSeconds), accountedUntil, now, false)
			accountedUntil = accountedUntil.Add(time.Duration(activeUsage-taskRow.UsageActiveSeconds) * time.Second)
		}
		if activeUsage >= int64(taskRow.BudgetActiveSeconds) {
			if err := parkTaskForActiveTimeBudget(ctx, tx, taskRow, activeUsage); err != nil {
				return err
			}
			row, err = sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
			if err != nil {
				return fmt.Errorf("read Task parked at active-time budget: %w", err)
			}
			return nil
		}
		remainingSeconds := int64(taskRow.BudgetActiveSeconds) - activeUsage
		newLeaseExpiresAt := now.Add(leaseWindow)
		budgetExpiresAt := accountedUntil.Add(time.Duration(remainingSeconds) * time.Second)
		if budgetExpiresAt.Before(newLeaseExpiresAt) {
			newLeaseExpiresAt = budgetExpiresAt
		}
		if !newLeaseExpiresAt.After(now) {
			if err := parkTaskForActiveTimeBudget(ctx, tx, taskRow, int64(taskRow.BudgetActiveSeconds)); err != nil {
				return err
			}
			row, err = sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
			if err != nil {
				return fmt.Errorf("read Task parked at active-time deadline: %w", err)
			}
			return nil
		}
		var id string
		err = tx.QueryRow(ctx, `UPDATE tasks SET
usage_active_seconds=$6, active_time_accounted_until=$7,
lease_expires_at=$8, runtime_lease_safe_after=GREATEST(COALESCE(runtime_lease_safe_after, '-infinity'::timestamptz), $8),
updated_at=$9
WHERE id=$1 AND owner_id=$4 AND execution_epoch=$5 AND status='running' AND lease_owner=$2 AND lease_version=$3 AND lease_expires_at > $9
RETURNING id, owner_id`, taskID, worker, version, ownerID, gate.epoch, activeUsage, accountedUntil, newLeaseExpiresAt, now).Scan(&id, &row.OwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskLeaseConflict()
		}
		if err != nil {
			return fmt.Errorf("renew task lease: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, projectWorkspaceFence); err != nil {
			return err
		}
		row, err = sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: id, OwnerID: row.OwnerID})
		if err != nil {
			return fmt.Errorf("read renewed task: %w", err)
		}
		return nil
	})
	if err == nil && authorizationDenied {
		return task.Task{}, taskLeaseConflict()
	}
	if err != nil {
		if domain.CodeOf(err) == domain.CodeInvalidState {
			var exists bool
			if readErr := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1)`, taskID).Scan(&exists); readErr == nil && !exists {
				return task.Task{}, missingTaskError()
			}
		}
		return task.Task{}, err
	}
	return rowTaskDomain(row), nil
}

func requireCurrentTaskAuthorization(ctx context.Context, tx pgx.Tx, value sqlcgen.Task) (bool, error) {
	if value.AuthTokenID == "" || value.AuthVersion < 1 {
		return false, nil
	}
	if !domain.ValidUserID(value.InitiatorID) {
		return false, nil
	}
	if projectWorkspaceAuthorizationPermit(ctx, value) {
		return requireCurrentTaskCredentialAuthorization(ctx, tx, value, false)
	}
	projectID, err := lockTaskInitiatorInTx(ctx, tx, value.ID, value.OwnerID, value.InitiatorID)
	if err != nil {
		switch domain.CodeOf(err) {
		case domain.CodeUnauthenticated, domain.CodeForbidden, domain.CodeNotFound:
			return false, nil
		default:
			return false, err
		}
	}
	if value.ProjectID.Valid != (projectID != "") || value.ProjectID.Valid && value.ProjectID.String != projectID {
		return false, nil
	}
	return requireCurrentTaskCredentialAuthorization(ctx, tx, value, true)
}

// Read-only Task snapshots cannot take row locks. Validate the authorization
// against the same repeatable-read snapshot instead of issuing SELECT FOR SHARE;
// write paths continue to use requireCurrentTaskAuthorization for revocation
// serialization.
func requireCurrentTaskAuthorizationSnapshot(ctx context.Context, tx pgx.Tx, value sqlcgen.Task) (bool, error) {
	if value.AuthTokenID == "" || value.AuthVersion < 1 || !domain.ValidUserID(value.InitiatorID) {
		return false, nil
	}
	if !projectWorkspaceAuthorizationPermit(ctx, value) {
		if value.ProjectID.Valid {
			if !project.ValidID(value.ProjectID.String) {
				return false, nil
			}
			var member bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM projects p
 JOIN project_members m ON m.project_id=p.id AND m.user_id=$2 AND m.role IN ('owner','member')
 JOIN users u ON u.id=m.user_id AND u.status='approved'
 WHERE p.id=$1
)`, value.ProjectID.String, value.InitiatorID).Scan(&member)
			if err != nil {
				return false, fmt.Errorf("check Task initiator project membership in read snapshot: %w", err)
			}
			if !member {
				return false, nil
			}
		} else if value.InitiatorID != value.OwnerID {
			return false, nil
		}
	}
	return requireCurrentTaskCredentialAuthorization(ctx, tx, value, false)
}

// A verified project Workspace permit already holds these rows in the outer
// transaction; ordinary callers lock them here as before.
func requireCurrentTaskCredentialAuthorization(ctx context.Context, tx pgx.Tx, value sqlcgen.Task, lockRows bool) (bool, error) {
	lock := ""
	if lockRows {
		lock = " FOR SHARE"
	}
	var approved bool
	err := tx.QueryRow(ctx, `SELECT status='approved' FROM users WHERE id=$1`+lock, value.InitiatorID).Scan(&approved)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !approved {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check task authorization account: %w", err)
	}
	if value.AuthKind == string(identity.KindScheduleTask) {
		if !scheduleTaskScopeStringsValidForHost(value.AuthScopes, value.HostID.Valid) || !schedule.ValidRunID(value.AuthTokenID) ||
			value.AuthClientInstallationID.Valid {
			return false, nil
		}
		var taskHostID any
		if value.HostID.Valid {
			taskHostID = value.HostID.String
		}
		var linked bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM schedule_runs r
  JOIN schedules s ON s.id=r.schedule_id AND s.owner_id=r.owner_id
  JOIN tasks t ON t.id=r.task_id AND t.owner_id=r.owner_id AND t.initiator_id=r.owner_id
  WHERE r.id=$1 AND r.owner_id=$2 AND r.task_id=$3 AND t.auth_kind='schedule_task' AND t.auth_token_id=r.id
    AND t.execution_location='server' AND s.host_id IS NOT DISTINCT FROM t.host_id
    AND t.host_id IS NOT DISTINCT FROM $4::text
)`, value.AuthTokenID, value.InitiatorID, value.ID, taskHostID).Scan(&linked)
		if err != nil {
			return false, fmt.Errorf("check scheduled Task run link: %w", err)
		}
		return linked, nil
	}
	var kind string
	var installationID pgtype.Text
	var expiresAt time.Time
	var revokedAt pgtype.Timestamptz
	err = tx.QueryRow(ctx, `SELECT kind, client_installation_id, expires_at, revoked_at
FROM tokens WHERE id=$1 AND owner_id=$2`+lock, value.AuthTokenID, value.InitiatorID).
		Scan(&kind, &installationID, &expiresAt, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check current task authorization token: %w", err)
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return false, fmt.Errorf("read database time for task authorization: %w", err)
	}
	if value.AuthExpiresAt.Valid && !value.AuthExpiresAt.Time.After(now) || kind != value.AuthKind || !expiresAt.After(now) ||
		kind == string(identity.KindClient) && !installationID.Valid ||
		installationID.Valid != (value.AuthClientInstallationID.String != "") ||
		installationID.Valid && installationID.String != value.AuthClientInstallationID.String {
		return false, nil
	}
	if revokedAt.Valid && (!installationID.Valid || !value.CreatedAt.Time.Before(revokedAt.Time)) {
		return false, nil
	}
	if installationID.Valid {
		var expiresAt pgtype.Timestamptz
		var revokedAt pgtype.Timestamptz
		err := tx.QueryRow(ctx, `SELECT expires_at, revoked_at FROM client_installations
WHERE id=$1 AND owner_id=$2`+lock, installationID.String, value.InitiatorID).Scan(&expiresAt, &revokedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("check current task client installation: %w", err)
		}
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return false, fmt.Errorf("read database time for client installation authorization: %w", err)
		}
		if revokedAt.Valid || !expiresAt.Valid || !expiresAt.Time.After(now) {
			return false, nil
		}
	}
	return true, nil
}

func workspaceTaskHostSyncReady(ctx context.Context, tx pgx.Tx, value sqlcgen.Task) (bool, error) {
	if !value.HostID.Valid || !value.WorkspaceID.Valid || !value.WorkspaceCheckpointRevision.Valid {
		return false, nil
	}
	expectedOwner := value.InitiatorID
	if value.ProjectID.Valid {
		if !value.WorkspaceOwnerID.Valid || value.WorkspaceOwnerID.String == "" {
			return false, nil
		}
		expectedOwner = value.WorkspaceOwnerID.String
	}
	var hostRunning bool
	var runtimeGeneration int64
	if err := tx.QueryRow(ctx, `SELECT state='running' AND deleted_at IS NULL, runtime_generation FROM hosts WHERE id=$1 AND owner_id=$2 FOR SHARE`, value.HostID.String, expectedOwner).
		Scan(&hostRunning, &runtimeGeneration); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("check target Host before resuming Workspace Task: %w", err)
	}
	if !hostRunning {
		return false, nil
	}
	var workspaceOwner, workspaceState string
	var workspaceRevision int64
	if err := tx.QueryRow(ctx, `SELECT owner_id,state,revision FROM workspaces WHERE id=$1 FOR SHARE`, value.WorkspaceID.String).
		Scan(&workspaceOwner, &workspaceState, &workspaceRevision); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("lock Workspace before resuming Workspace Task: %w", err)
	}
	if workspaceOwner != expectedOwner {
		return false, nil
	}
	if err := requireWorkspaceOwnershipTransferNotFrozen(ctx, tx, value.WorkspaceID.String); err != nil {
		if domain.CodeOf(err) == domain.CodeWorkspaceBusy {
			return false, nil
		}
		return false, err
	}
	var bindingState, syncState string
	var desiredRevision, appliedRevision int64
	if err := tx.QueryRow(ctx, `SELECT state, sync_state, desired_revision, applied_revision FROM workspace_bindings
WHERE host_id=$1 AND workspace_id=$2 FOR SHARE`, value.HostID.String, value.WorkspaceID.String).
		Scan(&bindingState, &syncState, &desiredRevision, &appliedRevision); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("lock Host Workspace binding before resuming Task: %w", err)
	}
	var heartbeatFresh bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM host_runtime_heartbeats hb
  WHERE hb.host_id=$1 AND hb.runtime_generation=$2
    AND hb.last_seen_at > clock_timestamp() - $3::double precision * interval '1 second'
)`, value.HostID.String, runtimeGeneration, host.RuntimeHeartbeatFreshness.Seconds()).Scan(&heartbeatFresh); err != nil {
		return false, fmt.Errorf("check Host Runtime heartbeat before resuming Workspace Task: %w", err)
	}
	return workspaceOwner == expectedOwner && workspaceState == string(workspace.StateReady) &&
		workspaceRevision == value.WorkspaceCheckpointRevision.Int64 && bindingState == string(workspace.BindingActive) &&
		syncState == string(workspace.BindingSyncHealthy) &&
		desiredRevision >= value.WorkspaceCheckpointRevision.Int64 && appliedRevision >= value.WorkspaceCheckpointRevision.Int64 && heartbeatFresh, nil
}

func requestTaskCancellationForAuthorization(ctx context.Context, tx pgx.Tx, taskID, ownerID string) error {
	var status task.Status
	var leaseVersion int64
	var safeAfter time.Time
	err := tx.QueryRow(ctx, `SELECT status, lease_version,
GREATEST(COALESCE(runtime_lease_safe_after, '-infinity'::timestamptz),
         COALESCE(lease_expires_at, '-infinity'::timestamptz),
         COALESCE((SELECT max(safe_after) FROM task_stop_requests WHERE task_id=$1 AND status='pending'), '-infinity'::timestamptz),
         clock_timestamp())
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, ownerID).Scan(&status, &leaseVersion, &safeAfter)
	if errors.Is(err, pgx.ErrNoRows) {
		return missingTaskError()
	}
	if err != nil {
		return fmt.Errorf("lock task for authorization cancellation: %w", err)
	}
	if status == task.StatusCompleted || status == task.StatusFailed || status == task.StatusCancelled {
		return nil
	}
	var pendingCancelID string
	err = tx.QueryRow(ctx, `SELECT id FROM task_stop_requests WHERE task_id=$1 AND action='cancel' AND status='pending' FOR UPDATE`, taskID).Scan(&pendingCancelID)
	if err == nil && status == task.StatusCancelling {
		if err := interruptAssistantMessageSnapshot(ctx, tx, taskID, "", true); err != nil {
			return err
		}
		if err := requestActiveTaskAgentChildCancellations(ctx, tx, taskID, ownerID); err != nil {
			return err
		}
		if err := settleStoppedCurrentTaskAgentChildrenIfProven(ctx, tx, taskID, ownerID); err != nil {
			return err
		}
		return cancelPendingTaskRequest(ctx, tx, taskID)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("find pending task authorization cancellation: %w", err)
	}
	if leaseVersion == int64(^uint64(0)>>1) {
		return domain.NewError(domain.CodeInvalidState, "task lease version is exhausted")
	}
	if _, err := tx.Exec(ctx, `UPDATE task_stop_requests SET status='completed', lease_owner='', lease_expires_at=NULL,
completed_at=clock_timestamp(), updated_at=clock_timestamp()
WHERE task_id=$1 AND action='pause' AND status='pending'`, taskID); err != nil {
		return fmt.Errorf("replace task pause with authorization cancellation: %w", err)
	}
	if err := cancelPendingTaskRequest(ctx, tx, taskID); err != nil {
		return err
	}
	requestID, err := domain.NewTaskActionID()
	if err != nil {
		return fmt.Errorf("generate task authorization stop id: %w", err)
	}
	if err := closeTaskActiveTimeIntervalInTx(ctx, tx, taskID, nil); err != nil {
		return err
	}
	var sequence int64
	err = tx.QueryRow(ctx, `UPDATE tasks SET status='cancelling', lease_version=lease_version+1,
`+taskSettleActiveTimeAndClearAssignment+`,lease_owner='', lease_expires_at=NULL, waiting_reason='', finished_at=NULL, event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 RETURNING event_seq`, taskID, ownerID).Scan(&sequence)
	if err != nil {
		return fmt.Errorf("fence task for authorization cancellation: %w", err)
	}
	if err := interruptAssistantMessageSnapshot(ctx, tx, taskID, "", true); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_stop_requests (id, task_id, action, status, safe_after)
VALUES ($1,$2,'cancel','pending',$3)`, requestID, taskID, safeAfter); err != nil {
		return fmt.Errorf("persist task authorization cancellation: %w", err)
	}
	if err := insertTaskStatusEvent(ctx, tx, taskID, sequence, task.StatusCancelling, task.ActionCancel, requestID); err != nil {
		return err
	}
	if err := requestActiveTaskAgentChildCancellations(ctx, tx, taskID, ownerID); err != nil {
		return err
	}
	return settleStoppedCurrentTaskAgentChildrenIfProven(ctx, tx, taskID, ownerID)
}

func stopTasksForAuthorization(ctx context.Context, tx pgx.Tx, actorID, tokenID, installationID string) (int, error) {
	rows, err := tx.Query(ctx, `SELECT t.id,t.owner_id FROM tasks t
WHERE t.initiator_id=$1 AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
  AND (($2::text <> '' AND t.auth_token_id=$2) OR ($3::text <> '' AND t.auth_client_installation_id=$3))
ORDER BY t.id FOR UPDATE OF t`, actorID, tokenID, installationID)
	if err != nil {
		return 0, fmt.Errorf("lock tasks for authorization revocation: %w", err)
	}
	type taskOwner struct{ id, ownerID string }
	ids := make([]taskOwner, 0)
	for rows.Next() {
		var value taskOwner
		if err := rows.Scan(&value.id, &value.ownerID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read task for authorization revocation: %w", err)
		}
		ids = append(ids, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate tasks for authorization revocation: %w", err)
	}
	rows.Close()
	for _, value := range ids {
		if err := requestTaskCancellationForAuthorization(ctx, tx, value.id, value.ownerID); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// Host member revocation is a target-authorization revocation rather than a
// session revocation. Fence only active Tasks started by that member against
// this Host; the caller already holds the Host lock so Agent startup/renewal
// and operation authorization serialize with the revocation.
func stopTasksForHostMemberAuthorization(ctx context.Context, tx pgx.Tx, hostID, actorID string) (int, error) {
	rows, err := tx.Query(ctx, `SELECT t.id,t.owner_id FROM tasks t
WHERE t.host_id=$1 AND t.initiator_id=$2
  AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
ORDER BY t.id FOR UPDATE OF t`, hostID, actorID)
	if err != nil {
		return 0, fmt.Errorf("lock Tasks for Host member authorization revocation: %w", err)
	}
	type taskOwner struct{ id, ownerID string }
	ids := make([]taskOwner, 0)
	for rows.Next() {
		var value taskOwner
		if err := rows.Scan(&value.id, &value.ownerID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read Task for Host member authorization revocation: %w", err)
		}
		ids = append(ids, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate Tasks for Host member authorization revocation: %w", err)
	}
	rows.Close()
	for _, value := range ids {
		if err := requestTaskCancellationForAuthorization(ctx, tx, value.id, value.ownerID); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func (s *Store) CommitTaskProgress(ctx context.Context, progress app.TaskProgress) (task.Event, error) {
	if progress.TaskID == "" || progress.LeaseOwner == "" || progress.LeaseVersion < 1 || !validTaskStatus(progress.Status) {
		return task.Event{}, domain.InvalidArgument("progress", "task progress fields are invalid")
	}
	if err := validateWorkspaceRangeRepeatPauseProgress(progress); err != nil {
		return task.Event{}, err
	}
	if (progress.FreshStartupFence != nil || progress.StoppedRecoveryFence != nil) &&
		(progress.ToolCall != nil || progress.AgentCompletionFence != nil || len(progress.Artifacts) != 0 ||
			progress.PendingRequest != nil || progress.TaskMediaApproval != nil || progress.ClarificationRequest != nil ||
			progress.AssistantMessage != nil || progress.PublishResultMessage || len(progress.ValidationClaims) != 0 ||
			progress.CloudDSHSkillRead != nil || progress.CloudDSHPersonalMutation != nil ||
			progress.CloudDSHPersonalHistoryRead != nil || progress.CloudDSHTaskPlan != nil) {
		return task.Event{}, domain.InvalidArgument("recovery_fence", "recovery diagnostics cannot commit other effects")
	}
	if fence := progress.AgentCompletionFence; fence != nil && ((progress.Status != task.StatusCompleted && progress.Status != task.StatusFailed) ||
		progress.Event.Type != "task.result" ||
		!agentToolAdmissionIdentifier(fence.AgentSessionID) || !agentToolAdmissionIdentifier(fence.AgentInstanceID) ||
		fence.AgentGeneration < 1 || fence.AuthorizationVersion < 1 || fence.CheckpointThroughSequence < 0 ||
		fence.CheckpointThroughSequence > 1<<53-1 || len(fence.CheckpointDigest) != 32) {
		return task.Event{}, domain.InvalidArgument("agent_completion_fence", "Task Agent completion fence is invalid")
	}
	failedOutcomeWithFence := progress.Status == task.StatusFailed &&
		progress.Event.Type == "task.result" && progress.AgentCompletionFence != nil
	if fence := progress.FreshStartupFence; fence != nil {
		var source struct {
			Detail struct {
				Phase  string `json:"phase"`
				Stage  string `json:"recovery_stage"`
				Reason string `json:"recovery_reason"`
			} `json:"detail"`
		}
		if progress.Status != task.StatusFailed || progress.Event.Type != "task.result" ||
			len(progress.Steps) != 1 || progress.Steps[0].Status != task.StepFailed ||
			fence.AuthorizationVersion < 1 || fence.AgentGeneration < 0 || fence.AgentGeneration > 1 ||
			(fence.AgentGeneration == 0 && (fence.AgentInstanceID != "" || fence.AgentSessionID != "")) ||
			(fence.AgentGeneration == 1 && (!agentToolAdmissionIdentifier(fence.AgentInstanceID) || !agentToolAdmissionIdentifier(fence.AgentSessionID))) ||
			json.Unmarshal(progress.Event.Payload, &source) != nil || source.Detail.Phase != "startup" ||
			source.Detail.Stage != app.AgentRecoveryStageCloudDSHStartup || !app.IsCloudDSHFreshStartupFailure(source.Detail.Reason) {
			return task.Event{}, domain.InvalidArgument("fresh_startup_fence", "fresh Task startup failure is invalid")
		}
	}
	if fence := progress.StoppedRecoveryFence; fence != nil {
		var source struct {
			Reason string `json:"reason"`
			Detail struct {
				Phase  string `json:"phase"`
				Stage  string `json:"recovery_stage"`
				Reason string `json:"recovery_reason"`
			} `json:"detail"`
		}
		if progress.FreshStartupFence != nil || progress.AgentCompletionFence != nil ||
			progress.Status != task.StatusWaitingUser || progress.WaitingReason != "dsh_recovery_unresolved" ||
			progress.Event.Type != "task.waiting_user" || len(progress.Steps) != 1 || progress.Steps[0].Status != task.StepUnknown ||
			fence.AuthorizationVersion < 1 || fence.AgentGeneration < 1 || fence.TaskRevision < 0 ||
			!agentToolAdmissionIdentifier(fence.AgentInstanceID) || !agentToolAdmissionIdentifier(fence.AgentSessionID) ||
			fence.CheckpointThroughSequence < -1 || (fence.CheckpointThroughSequence == -1 && len(fence.CheckpointDigest) != 0) ||
			(fence.CheckpointThroughSequence >= 0 && len(fence.CheckpointDigest) != sha256.Size) ||
			json.Unmarshal(progress.Event.Payload, &source) != nil || source.Reason != "dsh_recovery_unresolved" ||
			source.Detail.Phase != "recovery" || source.Detail.Stage != app.AgentRecoveryStageCloudDSHRun ||
			source.Detail.Reason != app.AgentRecoveryReasonRuntimeProtocolMismatch {
			return task.Event{}, domain.InvalidArgument("stopped_recovery_fence", "stopped Task recovery diagnostic is invalid")
		}
	}
	if progress.Usage.ActiveSeconds < 0 || progress.Usage.ToolCalls < 0 ||
		(progress.Usage.ModelTokens != nil && *progress.Usage.ModelTokens < 0) {
		return task.Event{}, domain.InvalidArgument("usage", "task usage must be non-negative")
	}
	if strings.TrimSpace(progress.Event.Type) == "" {
		return task.Event{}, domain.InvalidArgument("event.type", "task event type is required")
	}
	if len(progress.Artifacts) > 0 && ((progress.Status != task.StatusCompleted && !failedOutcomeWithFence) || progress.Event.Type != "task.result") {
		return task.Event{}, domain.InvalidArgument("artifacts", "task artifacts may only be committed with task completion or fenced failure outcome")
	}
	toolStepIndex := 0
	if progress.ToolCall != nil {
		call := progress.ToolCall
		if clarification := progress.ClarificationRequest; len(progress.Steps) == 2 && clarification != nil &&
			clarification.WaitScope == task.WaitScopeStep && clarification.ToolName == "ask_user" && call.ToolName == "ask_user" &&
			clarification.ModelStepID == progress.Steps[0].ID && clarification.BlockedStepID == progress.Steps[1].ID &&
			progress.Steps[0].ID != progress.Steps[1].ID && progress.CurrentStep == progress.Steps[1].ID &&
			progress.Steps[0].Kind == "model" && progress.Steps[0].Status == task.StepSucceeded &&
			progress.Steps[1].Kind == "clarification" && progress.Steps[1].Status == task.StepWaitingUser &&
			progress.Steps[1].Sequence == progress.Steps[0].Sequence+1 && progress.Event.Type == "task.step_waiting_user" {
			toolStepIndex = 1
		} else if len(progress.Steps) != 1 {
			return task.Event{}, domain.InvalidArgument("tool_call", "task tool call progress is invalid")
		}
		if call.AgentSessionID == "" || call.AgentInstanceID == "" || call.AgentGeneration < 1 ||
			call.AuthorizationVersion < 1 || call.TaskRevision < 0 || call.CallKey == "" || len(call.CallKey) > 256 ||
			!utf8.ValidString(call.CallKey) || strings.ContainsRune(call.CallKey, '\x00') || call.ToolName == "" || len(call.ToolName) > 128 ||
			!utf8.ValidString(call.ToolName) || strings.ContainsRune(call.ToolName, '\x00') || len(call.RequestDigest) != 32 ||
			(call.DetailState != "not_recorded" && call.DetailState != "available") || call.Phase == "" || len(call.Phase) > 64 ||
			!utf8.ValidString(call.Phase) || strings.ContainsRune(call.Phase, '\x00') {
			return task.Event{}, domain.InvalidArgument("tool_call", "task tool call progress is invalid")
		}
		if !validTaskToolCallFailureEvidence(*call, progress.Steps[toolStepIndex]) {
			return task.Event{}, domain.InvalidArgument("tool_call.failure", "task tool failure evidence is invalid")
		}
		if call.DetailState == "available" {
			if len(call.DetailCiphertext) < 29 || len(call.DetailCiphertext) > app.MaxTaskStepDetailCiphertextBytes || len(call.DetailSHA256) != 32 ||
				call.DetailSizeBytes < 1 || call.DetailSizeBytes > app.MaxTaskStepDetailPayloadBytes || len(progress.Steps[toolStepIndex].ID) == 0 {
				return task.Event{}, domain.InvalidArgument("tool_call.detail", "task tool detail is invalid")
			}
		} else if len(call.DetailCiphertext) != 0 || len(call.DetailSHA256) != 0 || call.DetailSizeBytes != 0 {
			return task.Event{}, domain.InvalidArgument("tool_call.detail", "unavailable task tool detail must not include a payload")
		}
		if len(call.ContentEvidenceSHA256) != 0 && (len(call.ContentEvidenceSHA256) != 32 || call.DetailState != "available" ||
			(progress.Steps[toolStepIndex].Status != task.StepSucceeded || (call.ToolName != "morde_web_search" && call.ToolName != "morde_web_read"))) {
			return task.Event{}, domain.InvalidArgument("tool_call.content_evidence", "task tool content evidence is invalid")
		}
		step := progress.Steps[toolStepIndex]
		taskRevision := call.TaskRevision
		step.AgentSessionID, step.TaskRevision = call.AgentSessionID, &taskRevision
		step.ToolCallKey, step.ToolName = call.CallKey, call.ToolName
		step.RequestDigest, step.Phase, step.DetailState = append([]byte(nil), call.RequestDigest...), call.Phase, call.DetailState
		step.FailureReason, step.Retryable = call.FailureReason, call.Retryable
		if step.Attempt < 1 {
			step.Attempt = 1
		}
		progress.Steps[toolStepIndex] = step
	}
	requiresPersonalHistoryReadFence := progress.ToolCall != nil && len(progress.Steps) == 1 &&
		progress.Steps[0].Status == task.StepSucceeded && app.IsCloudDSHPersonalHistoryReadTool(progress.ToolCall.ToolName)
	if (progress.CloudDSHPersonalHistoryRead != nil || requiresPersonalHistoryReadFence) &&
		!app.ValidCloudDSHPersonalHistoryReadCommit(progress) {
		return task.Event{}, domain.InvalidArgument("personal_history_read", "personal history read commit is invalid")
	}
	if release := progress.HarnessWaitRelease; release != nil {
		if release.WaitSeq < 1 || progress.Status != task.StatusQueued || progress.WaitingReason != task.WaitingReasonHarnessWait ||
			progress.Event.Type != "task.wait" || progress.PendingRequest != nil || progress.ClarificationRequest != nil ||
			len(progress.Artifacts) != 0 || progress.AssistantMessage != nil || progress.PublishResultMessage ||
			progress.AgentCompletionFence != nil {
			return task.Event{}, domain.InvalidArgument("harness_wait_release", "harness wait release fields are invalid")
		}
	}
	if pending := progress.PendingRequest; pending != nil {
		waitScope, scopeErr := normalizeTaskGateWaitScope(pending.WaitScope)
		if scopeErr != nil {
			return task.Event{}, scopeErr
		}
		pending.WaitScope = waitScope
		hostlessWorkspaceApproval := app.IsHostlessWorkspaceWriteApproval(*pending)
		if !domain.ValidPendingRequestID(pending.ID) || pending.TaskID != progress.TaskID || pending.Version < 1 || pending.Kind != "approval" ||
			pending.Status != task.PendingRequestPending || pending.Decision != "" || len(pending.RequestHash) != 32 ||
			(pending.TaskRevision != nil && *pending.TaskRevision < 0) ||
			pending.RuntimeGeneration < 0 || (!hostlessWorkspaceApproval && pending.RuntimeInstanceID == "") || pending.ControlVersion < 0 || pending.CallID == "" || len(pending.CallID) > 256 ||
			pending.ToolName == "" || len(pending.ToolName) > 128 || !validPendingText(pending.Title) || !validPendingText(pending.Object) ||
			!validPendingText(pending.Content) || !validPendingText(pending.Impact) {
			return task.Event{}, domain.InvalidArgument("pending_request", "pending approval request fields are invalid")
		}
		if pending.WaitScope == task.WaitScopeStep {
			stepToolName, stepDigest, err := stepApprovalCallBinding(progress, pending)
			if err != nil {
				return task.Event{}, err
			}
			if err := validateStepTaskGateProgress(progress, pending.ID, pending.WaitScope, pending.BlockedStepID, pending.CallID,
				stepToolName, stepDigest, pending.TaskRevision, pending.OperationKey, pending.OperationID); err != nil {
				return task.Event{}, err
			}
		} else if progress.Status != task.StatusWaitingUser || progress.WaitingReason != "approval_required" {
			return task.Event{}, domain.InvalidArgument("pending_request", "whole-task approval must wait for the user")
		}
	}
	if media := progress.TaskMediaApproval; media != nil {
		pending := progress.PendingRequest
		if pending == nil || pending.MediaPreviewOperationID != media.OperationID || pending.TaskID != progress.TaskID ||
			!domain.ValidOperationID(media.OperationID) || len(media.RuntimeCallID) < 8 || len(media.RuntimeCallID) > 128 ||
			!utf8.ValidString(media.RuntimeCallID) || strings.ContainsRune(media.RuntimeCallID, '\x00') ||
			len(media.ProviderOperationID) > 256 || !utf8.ValidString(media.ProviderOperationID) ||
			strings.ContainsRune(media.ProviderOperationID, '\x00') || len(media.OperationResult) < 2 || len(media.OperationResult) > 4096 ||
			!utf8.ValidString(media.OperationResult) || !json.Valid([]byte(media.OperationResult)) || !validTaskMediaType(media.MediaType) ||
			media.SizeBytes < 1 || media.SizeBytes > workspace.MaxSyncFileBytes || len(media.SHA256) != 32 ||
			media.ExpiresAt.IsZero() || !media.ExpiresAt.After(time.Now()) {
			return task.Event{}, domain.InvalidArgument("task_media_approval", "task media approval commit fields are invalid")
		}
	} else if progress.PendingRequest != nil && progress.PendingRequest.MediaPreviewOperationID != "" {
		return task.Event{}, domain.InvalidArgument("task_media_approval", "media approval requires its staged object commit")
	}
	if clarification := progress.ClarificationRequest; clarification != nil {
		waitScope, scopeErr := normalizeTaskGateWaitScope(clarification.WaitScope)
		if scopeErr != nil {
			return task.Event{}, scopeErr
		}
		clarification.WaitScope = waitScope
		if progress.PendingRequest != nil || !domain.ValidPendingRequestID(clarification.ID) || clarification.TaskID != progress.TaskID ||
			clarification.Version < 1 || !domain.ValidStepID(clarification.ModelStepID) || clarification.CallID == "" || len(clarification.CallID) > 256 ||
			!validClarificationQuestion(clarification.Question) || clarification.Status != task.ClarificationPending ||
			clarification.Answer != "" || clarification.RespondedAt != nil {
			return task.Event{}, domain.InvalidArgument("clarification_request", "task clarification request fields are invalid")
		}
		if clarification.WaitScope == task.WaitScopeStep {
			if clarification.ToolName != "ask_user" || clarification.CallID == task.RouteFileDeliveryIntentClarificationCallID ||
				clarification.CallID == app.FileDeliveryIntentClarificationCallID || clarification.BatchItemID != "" || clarification.BatchAttempt != 0 {
				return task.Event{}, domain.InvalidArgument("clarification_request", "step-scoped clarification must use ask_user")
			}
			if err := validateStepTaskGateProgress(progress, clarification.ID, clarification.WaitScope, clarification.BlockedStepID,
				clarification.CallID, clarification.ToolName, clarification.RequestHash, clarification.TaskRevision,
				clarification.OperationKey, clarification.OperationID); err != nil {
				return task.Event{}, err
			}
		} else if progress.Status != task.StatusWaitingUser || progress.WaitingReason != "clarification_required" || clarification.BlockedStepID != "" {
			return task.Event{}, domain.InvalidArgument("clarification_request", "whole-task clarification must wait for the user")
		}
		if len(clarification.Questions) > 0 {
			if clarification.CallID == task.RouteFileDeliveryIntentClarificationCallID || clarification.CallID == app.FileDeliveryIntentClarificationCallID {
				return task.Event{}, domain.InvalidArgument("clarification_request", "file delivery clarifications cannot use a structured question group")
			}
			if clarification.BatchItemID != "" || clarification.BatchAttempt != 0 {
				return task.Event{}, domain.InvalidArgument("clarification_request", "batch and file-target clarifications cannot use a structured question group")
			}
			if err := task.ValidateClarificationQuestions(clarification.Questions); err != nil {
				return task.Event{}, domain.InvalidArgument("clarification_request", "structured clarification question group is invalid")
			}
		}
		answerFormat := clarification.AnswerFormat
		if answerFormat == "" {
			if len(clarification.Questions) > 0 {
				answerFormat = task.ClarificationAnswerStructured
			} else {
				answerFormat = task.ClarificationAnswerFreeText
			}
		}
		if (len(clarification.Questions) > 0 && answerFormat != task.ClarificationAnswerStructured) ||
			(len(clarification.Questions) == 0 && answerFormat != task.ClarificationAnswerFreeText) {
			return task.Event{}, domain.InvalidArgument("clarification_request", "clarification answer format does not match its question group")
		}
	}
	eventPayload, err := validateInitialTaskEvent(progress.Event.Type, progress.Event.Payload)
	if err != nil {
		return task.Event{}, err
	}
	completionCandidate, err := parseTaskCompletionWorkspaceCandidate(progress.Event.Type, eventPayload)
	if err != nil {
		return task.Event{}, err
	}
	if completionCandidate != nil && (progress.Status != task.StatusCompleted || progress.AgentCompletionFence == nil ||
		completionCandidate.AgentGeneration != progress.AgentCompletionFence.AgentGeneration) {
		return task.Event{}, domain.InvalidArgument("workspace_candidate", "fixed Task Workspace candidate requires its Agent completion fence")
	}
	if len(progress.ValidationClaims) > 0 {
		if progress.Status != task.StatusCompleted || progress.Event.Type != "task.result" {
			return task.Event{}, domain.InvalidArgument("validation_evidence", "task result evidence requires a completed result event")
		}
		if err := app.ValidateTaskResultClaims(progress.Result, progress.ValidationClaims); err != nil {
			return task.Event{}, err
		}
	}
	if progress.PublishResultMessage && ((progress.Status != task.StatusCompleted && !failedOutcomeWithFence) || progress.Event.Type != "task.result" ||
		progress.AssistantMessage != nil || !domain.ValidStepID(progress.CurrentStep) || strings.TrimSpace(progress.Result) == "" ||
		len(progress.Result) > app.MaxAssistantMessageBytes || !utf8.ValidString(progress.Result) || strings.ContainsRune(progress.Result, '\x00')) {
		return task.Event{}, domain.InvalidArgument("assistant_message", "published task result is invalid")
	}
	if message := progress.AssistantMessage; message != nil {
		if message.Role != conversation.RoleAssistant || message.TaskID != progress.TaskID || message.OwnerID == "" ||
			message.ConversationID == "" || progress.Status != task.StatusRunning || progress.Event.Type != "task.step" ||
			len(message.Content) > app.MaxAssistantReplyBytes || !utf8.ValidString(message.Content) || strings.ContainsRune(message.Content, '\x00') {
			return task.Event{}, domain.InvalidArgument("assistant_message", "assistant message fields are invalid")
		}
		if err := validateMessage(*message); err != nil {
			return task.Event{}, err
		}
	}
	if personalMutation := progress.CloudDSHPersonalMutation; personalMutation != nil {
		if progress.CloudDSHSkillRead != nil || progress.Status != task.StatusRunning || progress.Event.Type != "task.step" ||
			!app.ValidCloudDSHPersonalMutationCommit(*personalMutation) ||
			app.ValidateCloudDSHPersonalMutationEvent(progress.Event.Payload, *personalMutation) != nil {
			return task.Event{}, domain.InvalidArgument("personal_mutation", "personal mutation progress is invalid")
		}
	}
	if plan := progress.CloudDSHTaskPlan; plan != nil {
		call := progress.ToolCall
		if progress.CloudDSHPersonalMutation != nil || progress.CloudDSHSkillRead != nil || progress.Status != task.StatusRunning ||
			progress.Event.Type != "task.plan" || len(progress.Steps) != 1 || call == nil ||
			!app.ValidCloudDSHTaskPlanCommit(*plan) || call.AgentSessionID != plan.AgentSessionID ||
			call.AuthorizationVersion != plan.AuthorizationVersion || call.TaskRevision != plan.Plan.TaskRevision ||
			call.CallKey != plan.CallID || call.ToolName != "morde_task_plan_update" ||
			progress.Steps[0].Status != task.StepSucceeded {
			return task.Event{}, domain.InvalidArgument("task_plan", "task plan progress fields are invalid")
		}
		if err := app.ValidateCloudDSHTaskPlanEventForStep(progress.Event.Payload, *plan, progress.Steps[0].ID, progress.Steps[0].Sequence); err != nil {
			return task.Event{}, err
		}
	} else if progress.Event.Type == "task.plan" {
		return task.Event{}, domain.InvalidArgument("task_plan", "task plan commit is required")
	}
	var result task.Event
	var authorizationDenied bool
	var resolvedValidationClaims []app.TaskValidationEvidenceClaimRecord
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		projectWorkspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, progress.TaskID, false)
		if err != nil && projectWorkspaceFence.projectID != "" &&
			(domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeForbidden) {
			// Serialize against a concurrent re-invite before deciding that the
			// project Task has permanently lost its execution authorization.
			var projectID string
			lockErr := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id=$1 FOR SHARE`, projectWorkspaceFence.projectID).Scan(&projectID)
			if lockErr != nil && !errors.Is(lockErr, pgx.ErrNoRows) {
				return fmt.Errorf("lock project before cancelling unauthorized task: %w", lockErr)
			}
			if lockErr == nil {
				projectWorkspaceFence, err = lockProjectTaskWorkspaceFence(ctx, tx, progress.TaskID, false)
			}
			if errors.Is(lockErr, pgx.ErrNoRows) || err != nil &&
				(domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeForbidden) {
				var ownerID string
				if err := tx.QueryRow(ctx, `SELECT owner_id FROM tasks WHERE id=$1`, progress.TaskID).Scan(&ownerID); err != nil {
					return fmt.Errorf("read owner for unauthorized project Task: %w", err)
				}
				if err := requestTaskCancellationForAuthorization(ctx, tx, progress.TaskID, ownerID); err != nil {
					return err
				}
				authorizationDenied = true
				return nil
			}
		}
		if err != nil {
			return err
		}
		conversationDeliveryBlocked := false
		if message := progress.AssistantMessage; message != nil {
			// Message acceptance locks the conversation first; use the same order so
			// concurrent user and assistant messages cannot deadlock.
			var locked, conversationOwnerID, conversationActorID string
			err := tx.QueryRow(ctx, `SELECT c.id,t.owner_id,t.initiator_id FROM conversations c JOIN tasks t
ON t.conversation_id=c.id AND t.owner_id=c.owner_id
WHERE t.id=$1 AND c.id=$2 AND c.owner_id=$3 FOR UPDATE OF c`,
				progress.TaskID, message.ConversationID, message.OwnerID).Scan(&locked, &conversationOwnerID, &conversationActorID)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.InvalidArgument("assistant_message", "assistant message does not belong to the task")
			}
			if err != nil {
				return fmt.Errorf("lock assistant message conversation: %w", err)
			}
			var blockedReason string
			blockedReason, err = taskConversationDeliveryBlockedReason(ctx, tx, progress.TaskID, conversationOwnerID)
			if err != nil {
				return err
			}
			conversationDeliveryBlocked = blockedReason != ""
		} else if progress.PublishResultMessage {
			var locked, conversationOwnerID, conversationActorID string
			err := tx.QueryRow(ctx, `SELECT c.id,t.owner_id,t.initiator_id FROM conversations c JOIN tasks t
ON t.conversation_id=c.id AND t.owner_id=c.owner_id
WHERE t.id=$1 FOR UPDATE OF c`, progress.TaskID).Scan(&locked, &conversationOwnerID, &conversationActorID)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "task conversation not found")
			}
			if err != nil {
				return fmt.Errorf("lock completed task conversation: %w", err)
			}
			var blockedReason string
			blockedReason, err = taskConversationDeliveryBlockedReason(ctx, tx, progress.TaskID, conversationOwnerID)
			if err != nil {
				return err
			}
			conversationDeliveryBlocked = blockedReason != ""
		}
		var current sqlcgen.Task
		var activeTimeNow time.Time
		err = tx.QueryRow(ctx, `SELECT id, owner_id, conversation_id, project_id, initiator_id, host_id, model_id, objective, status, auth_kind, auth_token_id, auth_scopes, auth_client_installation_id,
budget_active_seconds, budget_tool_calls, budget_model_tokens, usage_active_seconds, usage_tool_calls, usage_model_tokens, lease_owner,
lease_version, lease_expires_at, event_seq, current_step, result, waiting_reason, created_at, updated_at, finished_at, application_id,
execution_location, agent_session_id, auth_version, auth_expires_at, workspace_id, input_revision, workspace_checkpoint_revision,
agent_instance_id,agent_generation,checkpoint_through_seq,checkpoint_digest,
workspace_owner_id,workspace_project_resource_version,active_time_accounted_until,active_time_attempt_started_at,progress_contract_version,clock_timestamp()
FROM tasks WHERE id=$1 FOR UPDATE`, progress.TaskID).Scan(
			&current.ID, &current.OwnerID, &current.ConversationID, &current.ProjectID, &current.InitiatorID, &current.HostID, &current.ModelID, &current.Objective, &current.Status,
			&current.AuthKind, &current.AuthTokenID, &current.AuthScopes, &current.AuthClientInstallationID, &current.BudgetActiveSeconds, &current.BudgetToolCalls,
			&current.BudgetModelTokens, &current.UsageActiveSeconds, &current.UsageToolCalls, &current.UsageModelTokens,
			&current.LeaseOwner, &current.LeaseVersion, &current.LeaseExpiresAt, &current.EventSeq, &current.CurrentStep,
			&current.Result, &current.WaitingReason, &current.CreatedAt, &current.UpdatedAt, &current.FinishedAt, &current.ApplicationID,
			&current.ExecutionLocation, &current.AgentSessionID, &current.AuthVersion, &current.AuthExpiresAt, &current.WorkspaceID, &current.InputRevision, &current.WorkspaceCheckpointRevision,
			&current.AgentInstanceID, &current.AgentGeneration, &current.CheckpointThroughSeq, &current.CheckpointDigest,
			&current.WorkspaceOwnerID, &current.WorkspaceProjectResourceVersion, &current.ActiveTimeAccountedUntil,
			&current.ActiveTimeAttemptStartedAt, &current.ProgressContractVersion, &activeTimeNow)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("lock task for progress: %w", err)
		}
		var internalTool bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls WHERE task_id=$1 AND owner_id=$2)`,
			current.ID, current.OwnerID).Scan(&internalTool); err != nil {
			return fmt.Errorf("read internal route tool completion type: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, progress.TaskID, projectWorkspaceFence); err != nil {
			return err
		}
		if pending := progress.PendingRequest; pending != nil && app.IsHostlessWorkspaceWriteApproval(*pending) &&
			(current.HostID.Valid || current.ExecutionLocation != "server" || !current.WorkspaceID.Valid) {
			return domain.InvalidArgument("pending_request", "Hostless Workspace approval requires a server Task with a Workspace and no Host")
		}
		var leaseValid, revisionReady bool
		var currentRevision int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(lease_expires_at > clock_timestamp(), false),current_revision=desired_revision,current_revision FROM tasks WHERE id=$1`, progress.TaskID).Scan(&leaseValid, &revisionReady, &currentRevision); err != nil {
			return fmt.Errorf("check task lease: %w", err)
		}
		if current.LeaseOwner != progress.LeaseOwner || current.LeaseVersion != progress.LeaseVersion || !leaseValid || !revisionReady || current.Status != string(task.StatusRunning) {
			return taskLeaseConflict()
		}
		if pause := progress.WorkspaceRangeRepeatPause; pause != nil {
			if err := checkWorkspaceRangeRepeatPauseInTx(ctx, tx, current, currentRevision, *pause); err != nil {
				return err
			}
		}
		if fence := progress.FreshStartupFence; fence != nil {
			if current.AuthVersion != fence.AuthorizationVersion || current.AgentGeneration != fence.AgentGeneration ||
				current.AgentInstanceID != fence.AgentInstanceID || current.AgentSessionID != fence.AgentSessionID ||
				current.CheckpointThroughSeq != -1 || len(current.CheckpointDigest) != 0 {
				return domain.NewError(domain.CodeConflict, "fresh Task startup fence changed")
			}
			var proved bool
			// The Task row is locked: no new Agent/model/tool admission can race
			// this proof. An established Agent also needs its exact stop receipt.
			if err := tx.QueryRow(ctx, `SELECT
  CASE WHEN $3=0 THEN NOT EXISTS (SELECT 1 FROM task_agent_instances WHERE task_id=$1 AND owner_id=$2)
  ELSE EXISTS (SELECT 1 FROM task_agent_instances ai WHERE ai.task_id=$1 AND ai.owner_id=$2
    AND ai.agent_generation=$3 AND ai.agent_instance_id=$4 AND ai.agent_session_id=$5
    AND ai.lease_owner=$6 AND ai.lease_version=$7 AND ai.auth_version=$8 AND ai.state='stopped'
    AND ((ai.stop_receipt IS NOT NULL AND ai.stop_receipt_digest=sha256(ai.stop_receipt))
      OR (ai.guardian_stop_attestation IS NOT NULL AND ai.guardian_stop_attestation_digest=sha256(ai.guardian_stop_attestation)))) END
  AND NOT EXISTS (SELECT 1 FROM task_agent_checkpoints WHERE task_id=$1 AND owner_id=$2)
  AND NOT EXISTS (SELECT 1 FROM task_agent_tool_call_admissions WHERE task_id=$1 AND owner_id=$2)
  AND NOT EXISTS (SELECT 1 FROM task_agent_child_cancel_operations WHERE task_id=$1 AND owner_id=$2)
  AND NOT EXISTS (SELECT 1 FROM task_operations WHERE task_id=$1)
  AND NOT EXISTS (SELECT 1 FROM task_hub_operations WHERE task_id=$1 AND owner_id=$2)
  AND NOT EXISTS (SELECT 1 FROM task_mcp_connector_operations WHERE task_id=$1 AND owner_id=$2)
  AND NOT EXISTS (SELECT 1 FROM model_call_ledger WHERE task_id=$1 AND source='task')`,
				current.ID, current.OwnerID, fence.AgentGeneration, fence.AgentInstanceID, fence.AgentSessionID,
				progress.LeaseOwner, progress.LeaseVersion, fence.AuthorizationVersion).Scan(&proved); err != nil {
				return fmt.Errorf("verify fresh Task startup failure: %w", err)
			}
			if !proved {
				return domain.NewError(domain.CodeConflict, "fresh Task startup failure cannot be confirmed")
			}
		}
		if fence := progress.StoppedRecoveryFence; fence != nil {
			if current.AuthVersion != fence.AuthorizationVersion || current.AgentGeneration != fence.AgentGeneration ||
				current.AgentInstanceID != fence.AgentInstanceID || current.AgentSessionID != fence.AgentSessionID ||
				currentRevision != fence.TaskRevision || current.CheckpointThroughSeq != fence.CheckpointThroughSequence ||
				!bytes.Equal(current.CheckpointDigest, fence.CheckpointDigest) {
				return domain.NewError(domain.CodeConflict, "stopped Task recovery fence changed")
			}
			previous, err := lockAgentInstance(ctx, tx, current.ID, current.OwnerID, fence.AgentGeneration)
			if err != nil {
				return err
			}
			if previous.State != "stopped" || !validAgentStopEvidence(previous) ||
				previous.Fence.AgentInstanceID != fence.AgentInstanceID || previous.Fence.AgentSessionID != fence.AgentSessionID ||
				previous.Fence.AuthorizationVersion != fence.AuthorizationVersion {
				return domain.NewError(domain.CodeConflict, "Task Agent stop is unconfirmed")
			}
		}
		if pending := progress.PendingRequest; pending != nil {
			if pending.TaskRevision != nil && *pending.TaskRevision != currentRevision {
				return domain.NewError(domain.CodeConflict, "Task revision changed while creating its approval")
			}
			pending.TaskRevision = &currentRevision
		}
		if clarification := progress.ClarificationRequest; clarification != nil && clarification.WaitScope == task.WaitScopeStep {
			if clarification.TaskRevision == nil || *clarification.TaskRevision != currentRevision {
				return domain.NewError(domain.CodeConflict, "Task revision changed while creating its clarification")
			}
		}
		if release := progress.HarnessWaitRelease; release != nil {
			// Only a Task holding a valid lease that has atomically written
			// this revision's wait record may release from running into
			// the wait-constrained queue. The wait row was written by
			// RegisterTaskWait under the same lease; re-check it here so a
			// stale or superseded generation can never park the Task.
			var waitState, waitLeaseOwner string
			var waitLeaseVersion int64
			err := tx.QueryRow(ctx, `SELECT state, lease_owner, lease_version FROM task_harness_waits
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`, progress.TaskID, currentRevision, release.WaitSeq).
				Scan(&waitState, &waitLeaseOwner, &waitLeaseVersion)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "harness wait record is missing for this revision")
			}
			if err != nil {
				return fmt.Errorf("read harness wait before release: %w", err)
			}
			if waitState != string(app.TaskHarnessWaitStateWaiting) || waitLeaseOwner != progress.LeaseOwner ||
				waitLeaseVersion != progress.LeaseVersion {
				return domain.NewError(domain.CodeConflict, "harness wait record is stale for this revision")
			}
		}
		if progress.TaskMediaApproval != nil && progress.Usage.ToolCalls > int64(current.BudgetToolCalls) {
			return toolCallUsageBudgetExceeded(progress.Usage.ToolCalls, int64(current.BudgetToolCalls))
		}
		currentTask := rowTaskDomain(current)
		// The locked progress query reads revisions separately for the lease
		// fence; use that value instead of the unscanned sqlc row defaults.
		currentTask.CurrentRevision = &currentRevision
		currentTask.DesiredRevision = &currentRevision
		activeSeconds := current.UsageActiveSeconds
		activeSecondsSettled := int64(0)
		var nextActiveTimeAccountedUntil *time.Time
		if current.Status == string(task.StatusRunning) {
			if current.ActiveTimeAccountedUntil.Valid && current.ActiveTimeAttemptStartedAt.Valid {
				elapsed := activeTimeNow.Sub(current.ActiveTimeAccountedUntil.Time)
				if elapsed > 0 {
					activeSecondsSettled = int64(elapsed / time.Second)
				}
				closingActiveInterval := progress.Status != task.StatusRunning
				if closingActiveInterval && elapsed > 0 && elapsed%time.Second != 0 {
					activeSecondsSettled++
				}
				activeSeconds = settleTaskActiveSeconds(activeSeconds, int64(current.BudgetActiveSeconds),
					current.ActiveTimeAccountedUntil.Time, activeTimeNow, closingActiveInterval)
				accountedUntil := current.ActiveTimeAccountedUntil.Time.Add(time.Duration(activeSecondsSettled) * time.Second)
				nextActiveTimeAccountedUntil = &accountedUntil
			} else {
				// A claim reserves a bounded time slice before the Worker starts
				// execution. Releasing or progressing that unstarted claim must
				// not charge active usage; the start marker is the proof that the
				// executor actually began.
				accountedUntil := activeTimeNow
				nextActiveTimeAccountedUntil = &accountedUntil
			}
		}
		if progress.Usage.ActiveSeconds > activeSeconds {
			activeSeconds = progress.Usage.ActiveSeconds
		}
		if progress.Status != task.StatusRunning {
			nextActiveTimeAccountedUntil = nil
		}
		progress.Usage.ActiveSeconds = activeSeconds
		currentTask.Usage.ActiveSeconds = activeSeconds
		eventPayload, err = taskEventPayloadWithActiveSeconds(eventPayload, activeSeconds)
		if err != nil {
			return err
		}
		if fence := progress.AgentCompletionFence; fence != nil {
			if current.ExecutionLocation != "server" || current.AgentSessionID != fence.AgentSessionID ||
				current.AgentInstanceID != fence.AgentInstanceID || current.AgentGeneration != fence.AgentGeneration ||
				current.AuthVersion != fence.AuthorizationVersion {
				return domain.NewError(domain.CodeInvalidState, "cloud dsh completion checkpoint changed")
			}
			if current.CheckpointThroughSeq != fence.CheckpointThroughSequence || !bytes.Equal(current.CheckpointDigest, fence.CheckpointDigest) {
				pendingMessages, err := pendingTaskAgentInputMessages(ctx, tx, current.ID, current.OwnerID, current.InitiatorID,
					current.ProjectID.String, current.ConversationID)
				if err != nil {
					return fmt.Errorf("load pending user messages after Task completion checkpoint changed: %w", err)
				}
				appliedMessages, err := appliedTaskAgentSteersAfterCheckpoint(ctx, tx, app.ModelTaskFence{
					TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
					AgentSessionID: fence.AgentSessionID, AgentRootSessionID: fence.AgentSessionID,
					ThroughSequence: fence.CheckpointThroughSequence,
				}, fence.AgentSessionID, current.CheckpointThroughSeq)
				if err != nil {
					return err
				}
				supersedingMessages := mergeAgentToolSupersedingMessages(pendingMessages, appliedMessages)
				if len(supersedingMessages) != 0 {
					return app.NewTaskInputPendingError(supersedingMessages)
				}
				return domain.NewError(domain.CodeInvalidState, "cloud dsh completion checkpoint changed")
			}
		}
		preserveReconciledToolDetail := false
		if call := progress.ToolCall; call != nil {
			var currentRevision int64
			if err := tx.QueryRow(ctx, `SELECT current_revision FROM tasks WHERE id=$1`, current.ID).Scan(&currentRevision); err != nil {
				return fmt.Errorf("read task revision for tool call: %w", err)
			}
			if currentRevision != call.TaskRevision || current.AgentInstanceID != call.AgentInstanceID || current.AgentGeneration != call.AgentGeneration ||
				current.AgentGeneration < 1 || current.AgentSessionID == "" || current.AuthVersion != call.AuthorizationVersion {
				return domain.NewError(domain.CodeUnauthenticated, "task tool call fence changed")
			}
			var liveInstance bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_agent_instances ai
WHERE ai.task_id=$1 AND ai.owner_id=$2 AND ai.agent_instance_id=$3 AND ai.agent_generation=$4 AND ai.agent_session_id=$5
  AND ai.lease_owner=$6 AND ai.lease_version=$7 AND ai.auth_version=$8 AND ai.state='active'
  AND ai.lease_expires_at > clock_timestamp())`, current.ID, current.OwnerID, call.AgentInstanceID, call.AgentGeneration,
				current.AgentSessionID, progress.LeaseOwner, progress.LeaseVersion, call.AuthorizationVersion).Scan(&liveInstance); err != nil {
				return fmt.Errorf("check live Agent instance for tool call: %w", err)
			}
			if !liveInstance {
				return taskLeaseConflict()
			}
			underRoot, err := agentSessionDescendsFrom(ctx, tx, current.ID, current.OwnerID, call.AgentSessionID, current.AgentSessionID)
			if err != nil {
				return err
			}
			if !underRoot {
				return domain.NewError(domain.CodeUnauthenticated, "tool call Agent session is outside the task execution tree")
			}
			var sessionRevision int64
			if err := tx.QueryRow(ctx, `SELECT task_revision FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3`,
				current.ID, current.OwnerID, call.AgentSessionID).Scan(&sessionRevision); err != nil {
				return domain.NewError(domain.CodeUnauthenticated, "tool call Agent session is unavailable")
			}
			if call.AgentSessionID != current.AgentSessionID && sessionRevision != currentRevision {
				return domain.NewError(domain.CodeUnauthenticated, "tool call Agent session revision changed")
			}
			var existingStepID string
			var existingToolName string
			var existingRevision int64
			var existingDigest []byte
			var existingAttempt int64
			var existingRetryOf string
			var existingStatus task.StepStatus
			var existingDetailState string
			err = tx.QueryRow(ctx, `SELECT id,tool_name,task_revision,request_digest,attempt_no,COALESCE(retry_of_step_id,''),status,detail_state FROM task_steps
WHERE task_id=$1 AND agent_session_id=$2 AND tool_call_key=$3 FOR UPDATE`, current.ID, call.AgentSessionID, call.CallKey).
				Scan(&existingStepID, &existingToolName, &existingRevision, &existingDigest, &existingAttempt, &existingRetryOf, &existingStatus, &existingDetailState)
			if err == nil {
				if existingStepID != progress.Steps[toolStepIndex].ID || existingToolName != call.ToolName || existingRevision != call.TaskRevision ||
					!bytes.Equal(existingDigest, call.RequestDigest) {
					return domain.NewError(domain.CodeIdempotencyConflict, "tool call identity was reused with different inputs")
				}
				progress.Steps[toolStepIndex].Attempt, progress.Steps[toolStepIndex].RetryOfStepID = existingAttempt, existingRetryOf
				// A replay does not measure the original dispatch. Keep the first
				// terminal detail and its duration for the same confirmed outcome.
				preserveReconciledToolDetail = call.Reconciled && (existingDetailState == "available" || existingDetailState == "expired") &&
					existingStatus == progress.Steps[toolStepIndex].Status &&
					(existingStatus == task.StepSucceeded || existingStatus == task.StepFailed)
				if preserveReconciledToolDetail {
					progress.Steps[toolStepIndex].DetailState = existingDetailState
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("read existing task tool call step: %w", err)
			} else if progress.Steps[toolStepIndex].Attempt < 1 {
				progress.Steps[toolStepIndex].Attempt = 1
			}
		}
		if current.WorkspaceID.Valid && !current.ProjectID.Valid {
			if err := lockTaskWorkspaceForExecution(ctx, tx, current.WorkspaceID.String, current.InitiatorID); err != nil {
				return err
			}
		}
		var executionEnabled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM owner_execution_controls ec JOIN tasks t ON t.initiator_id=ec.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND ec.state='enabled' AND ec.epoch=t.execution_epoch
)`, current.ID, current.OwnerID).Scan(&executionEnabled); err != nil {
			return fmt.Errorf("check task initiator execution gate before progress: %w", err)
		}
		if !executionEnabled {
			return taskLeaseConflict()
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, current)
		if err != nil {
			return err
		}
		if !authorized {
			if err := requestTaskCancellationForAuthorization(ctx, tx, current.ID, current.OwnerID); err != nil {
				return err
			}
			authorizationDenied = true
			return nil
		}
		if progress.CloudDSHPersonalHistoryRead != nil {
			if err := requireCloudDSHPersonalHistoryReadFence(ctx, tx, currentTask, currentRevision, progress,
				s.operationResultSealer.Load()); err != nil {
				return err
			}
		}
		if media := progress.TaskMediaApproval; media != nil {
			if err := s.persistTaskMediaApprovalCommit(ctx, tx, current, progress, *media); err != nil {
				return err
			}
		}
		if personalMutation := progress.CloudDSHPersonalMutation; personalMutation != nil {
			existing, found, err := validateCloudDSHPersonalMutationFence(ctx, tx, currentTask, progress, *personalMutation)
			if err != nil {
				return err
			}
			if found {
				result = existing
				return nil
			}
		}
		if skillRead := progress.CloudDSHSkillRead; skillRead != nil {
			if current.ID != skillRead.TaskID || current.OwnerID != skillRead.OwnerID || currentTask.ExecutionLocation != "server" ||
				currentTask.AgentSessionID != skillRead.AgentSessionID ||
				currentTask.Authorization.Version != skillRead.AuthorizationVersion || progress.Status != task.StatusRunning ||
				progress.Event.Type != "task.step" || !validCloudDSHSkillReadCommit(*skillRead) {
				return domain.NewError(domain.CodeInvalidState, "cloud dsh skill authorization or identity changed")
			}
			var authorizationValid bool
			if err := tx.QueryRow(ctx, `SELECT auth_kind='schedule_task' OR auth_expires_at > clock_timestamp() FROM tasks WHERE id=$1`, progress.TaskID).Scan(&authorizationValid); err != nil {
				return fmt.Errorf("check cloud dsh skill authorization expiry: %w", err)
			}
			if !authorizationValid {
				return domain.NewError(domain.CodeUnauthenticated, "cloud dsh skill authorization expired")
			}
			if err := validateCloudDSHSkillReadEvent(progress.Event.Payload, *skillRead); err != nil {
				return err
			}
			if err := validateCloudDSHPersonalSkillReadInTx(ctx, tx, *skillRead); err != nil {
				return err
			}
			existing, found, err := findCloudDSHSkillReadEvent(ctx, tx, progress.TaskID, skillRead.AgentSessionID, skillRead.CallID)
			if err != nil {
				return err
			}
			if found {
				if existing.Type != "task.step" || validateCloudDSHSkillReadEvent(existing.Payload, *skillRead) != nil {
					return domain.NewError(domain.CodeInvalidState, "cloud dsh skill replay fingerprint changed")
				}
				result = existing
				return nil
			}
		}
		if plan := progress.CloudDSHTaskPlan; plan != nil {
			existing, found, err := validateCloudDSHTaskPlanProgress(ctx, tx, currentTask, progress, *plan)
			if err != nil {
				return err
			}
			if found {
				result = existing
				return nil
			}
		}
		var externalWaitSequence int64
		if progress.Status == task.StatusQueued && progress.WaitingReason == task.WaitingReasonExternalConditions {
			if progress.Event.Type != "task.status" {
				return domain.InvalidArgument("task_wait", "external wait must be committed as a task status event")
			}
			var eventFields struct {
				Status       string `json:"status"`
				Reason       string `json:"reason"`
				TaskRevision int64  `json:"task_revision"`
				WaitSeq      int64  `json:"wait_seq"`
				OperationKey string `json:"operation_key"`
			}
			if err := json.Unmarshal(eventPayload, &eventFields); err != nil {
				return domain.InvalidArgument("task_wait", "external wait status event is invalid")
			}
			if eventFields.Status != string(task.StatusQueued) || eventFields.Reason != task.WaitingReasonExternalConditions ||
				eventFields.TaskRevision != currentRevision || eventFields.WaitSeq < 1 || !domain.ValidOperationID(eventFields.OperationKey) {
				return domain.InvalidArgument("task_wait", "external wait status event is invalid")
			}
			var blockedRequirementIDs []string
			err := tx.QueryRow(ctx, `SELECT blocked_requirement_ids FROM task_external_waits
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND operation_key=$5 AND state='prepared'
  AND lease_owner=$6 AND lease_version=$7 AND authorization_version=$8 AND agent_instance_id=$9
  AND agent_generation=$10 AND agent_session_id=$11 AND checkpoint_through_sequence=$12 AND checkpoint_digest=$13

		FOR UPDATE`, current.ID, current.OwnerID, currentRevision, eventFields.WaitSeq, eventFields.OperationKey,
				progress.LeaseOwner, progress.LeaseVersion, current.AuthVersion, current.AgentInstanceID,
				current.AgentGeneration, current.AgentSessionID, current.CheckpointThroughSeq, current.CheckpointDigest).Scan(&blockedRequirementIDs)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeInvalidState, "current Task wait registration or checkpoint is unavailable")
			}
			if err != nil {
				return fmt.Errorf("verify prepared Task wait during progress commit: %w", err)
			}
			var activeAgent, matchingRootCheckpoint bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_instances WHERE task_id=$1 AND owner_id=$2 AND agent_instance_id=$3
  AND agent_generation=$4 AND agent_session_id=$5 AND lease_owner=$6 AND lease_version=$7 AND auth_version=$8
  AND state='active' AND lease_expires_at>clock_timestamp())`, current.ID, current.OwnerID, current.AgentInstanceID,
				current.AgentGeneration, current.AgentSessionID, progress.LeaseOwner, progress.LeaseVersion, current.AuthVersion).Scan(&activeAgent); err != nil {
				return fmt.Errorf("recheck active Agent before committing Task wait: %w", err)
			}
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 AND parent_session_id IS NULL
  AND checkpoint_through_seq=$4 AND checkpoint_digest=$5)`, current.ID, current.OwnerID, current.AgentSessionID,
				current.CheckpointThroughSeq, current.CheckpointDigest).Scan(&matchingRootCheckpoint); err != nil {
				return fmt.Errorf("recheck root checkpoint before committing Task wait: %w", err)
			}
			if !activeAgent || !matchingRootCheckpoint {
				return domain.NewError(domain.CodeConflict, "Task Agent or root checkpoint changed before wait commit")
			}
			if err := validateTaskExternalWaitPlan(ctx, tx, current.ID, currentRevision, blockedRequirementIDs); err != nil {
				return err
			}
			externalWaitSequence = eventFields.WaitSeq
		} else if progress.Status == task.StatusQueued && progress.WaitingReason == task.WaitingReasonExternalConditionsExpired {
			return domain.InvalidArgument("task_wait", "expired Task wait is stored only by the wait scheduler")
		}
		if currentTask.Status != progress.Status && !task.CanTransitionWithReason(currentTask.Status, progress.Status, progress.WaitingReason) {
			conflict := domain.NewError(domain.CodeInvalidState, "task status transition is invalid")
			conflict.Details["status"] = string(currentTask.Status)
			return conflict
		}
		// Admission checks prevent new work from exceeding these allocations.
		// Progress is a factual projection after execution and must still commit
		// provider/tool overages so later accounting and reconciliation can see them.
		var workspaceRuntimeGeneration int64
		if progress.Status == task.StatusCompleted && current.WorkspaceID.Valid {
			authorized, err := requireCurrentTaskAuthorization(ctx, tx, current)
			if err != nil {
				return err
			}
			if !authorized {
				if err := requestTaskCancellationForAuthorization(ctx, tx, progress.TaskID, current.OwnerID); err != nil {
					return err
				}
				authorizationDenied = true
				return nil
			}
			if !current.WorkspaceCheckpointRevision.Valid {
				return domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace checkpoint is unavailable")
			}
			personalHostless := !current.HostID.Valid && !current.ProjectID.Valid
			if personalHostless {
				if current.ExecutionLocation != "server" || current.InitiatorID != current.OwnerID ||
					(current.WorkspaceOwnerID.Valid && current.WorkspaceOwnerID.String != current.OwnerID) ||
					!current.InputRevision.Valid || current.InputRevision.Int64 < 0 ||
					current.WorkspaceCheckpointRevision.Int64 < current.InputRevision.Int64 {
					return domain.NewError(domain.CodeWorkspaceConflict, "personal Task Workspace identity is invalid")
				}
				var inputDigest []byte
				if err := tx.QueryRow(ctx, `SELECT context_digest FROM tasks WHERE id=$1`, current.ID).Scan(&inputDigest); err != nil {
					return fmt.Errorf("read personal Task Workspace input digest: %w", err)
				}
				if len(inputDigest) != sha256.Size {
					return domain.NewError(domain.CodeWorkspaceConflict, "personal Task Workspace input is unavailable")
				}
			}
			expectedWorkspaceOwner := current.InitiatorID
			if current.ProjectID.Valid {
				if !current.WorkspaceOwnerID.Valid {
					return domain.NewError(domain.CodeWorkspaceConflict, "project Workspace owner is unavailable")
				}
				expectedWorkspaceOwner = current.WorkspaceOwnerID.String
			}
			var hostReady bool
			if current.HostID.Valid {
				err = tx.QueryRow(ctx, `SELECT h.state='running' AND h.deleted_at IS NULL AND EXISTS (
  SELECT 1 FROM host_runtime_heartbeats hb WHERE hb.host_id=h.id AND hb.runtime_generation=h.runtime_generation
    AND hb.last_seen_at > clock_timestamp() - $3::double precision * interval '1 second'
), h.runtime_generation FROM hosts AS h WHERE h.id=$1 AND h.owner_id=$2 FOR SHARE`,
					current.HostID.String, expectedWorkspaceOwner, host.RuntimeHeartbeatFreshness.Seconds()).Scan(&hostReady, &workspaceRuntimeGeneration)
				if errors.Is(err, pgx.ErrNoRows) {
					err = nil
				}
				if err != nil {
					return fmt.Errorf("lock target Host before task completion: %w", err)
				}
			}
			var workspaceOwner, workspaceState string
			var workspaceDeleted bool
			var revision int64
			err = tx.QueryRow(ctx, `SELECT owner_id,revision,state,deleted_at IS NOT NULL FROM workspaces WHERE id=$1 FOR SHARE`, current.WorkspaceID.String).
				Scan(&workspaceOwner, &revision, &workspaceState, &workspaceDeleted)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeWorkspaceConflict, "Workspace was removed after this task input was confirmed")
			}
			if err != nil {
				return fmt.Errorf("read Workspace before task completion: %w", err)
			}
			if workspaceOwner != expectedWorkspaceOwner || revision != current.WorkspaceCheckpointRevision.Int64 ||
				personalHostless && (workspaceState != string(workspace.StateReady) || workspaceDeleted) {
				return domain.NewError(domain.CodeWorkspaceConflict, "Workspace changed after this task checkpoint was confirmed")
			}
			if current.HostID.Valid {
				appliedRevision, desiredRevision := int64(-1), int64(-1)
				var bindingOwner, bindingState, syncState string
				err = tx.QueryRow(ctx, `SELECT owner_id,applied_revision, desired_revision,state,sync_state FROM workspace_bindings
WHERE host_id=$1 AND workspace_id=$2 FOR SHARE`, current.HostID.String, current.WorkspaceID.String).
					Scan(&bindingOwner, &appliedRevision, &desiredRevision, &bindingState, &syncState)
				if errors.Is(err, pgx.ErrNoRows) {
					err = nil
				}
				if err != nil {
					return fmt.Errorf("read target Host Workspace binding receipt: %w", err)
				}
				var heartbeatFresh bool
				err = tx.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM host_runtime_heartbeats hb
  WHERE hb.host_id=$1 AND hb.runtime_generation=$2
    AND hb.last_seen_at > clock_timestamp() - $3::double precision * interval '1 second'
)`, current.HostID.String, workspaceRuntimeGeneration, host.RuntimeHeartbeatFreshness.Seconds()).Scan(&heartbeatFresh)
				if err != nil {
					return fmt.Errorf("recheck Host Runtime heartbeat before task completion: %w", err)
				}
				if !hostReady || !heartbeatFresh || bindingOwner != expectedWorkspaceOwner || bindingState != string(workspace.BindingActive) ||
					syncState != string(workspace.BindingSyncHealthy) || desiredRevision < current.WorkspaceCheckpointRevision.Int64 || appliedRevision < current.WorkspaceCheckpointRevision.Int64 {
					progress.Status = task.StatusWaitingUser
					progress.WaitingReason = task.WaitingReasonWorkspaceHostSync
					progress.Result = current.Result
					progress.Artifacts = nil
					progress.Event.Type = "task.waiting_user"
					for i := range progress.Steps {
						if progress.Steps[i].ID == progress.CurrentStep {
							progress.Steps[i].Status = task.StepWaitingUser
							progress.Steps[i].Summary = "Waiting for the target Host to apply the saved Workspace revision."
						}
					}
					eventPayload, err = json.Marshal(map[string]any{
						"status": string(task.StatusWaitingUser), "reason": task.WaitingReasonWorkspaceHostSync,
						"required_revision": current.WorkspaceCheckpointRevision.Int64, "applied_revision": appliedRevision,
					})
					if err != nil {
						return fmt.Errorf("encode Workspace Host sync wait event: %w", err)
					}
				}
			}
		}
		if progress.Status == task.StatusCompleted && progress.Event.Type == "task.result" && completionCandidate != nil {
			if err := verifyTaskCompletionWorkspaceCandidate(ctx, tx, current, currentRevision, progress.CurrentStep, *completionCandidate); err != nil {
				return err
			}
		}
		if progress.Status == task.StatusCompleted {
			if err := requireTaskPlanDAGCompletionInTx(ctx, tx, currentTask); err != nil {
				return err
			}
		}
		if progress.Status != task.StatusCompleted || progress.Event.Type != "task.result" {
			progress.ValidationClaims = nil
		}
		switch progress.Status {
		case task.StatusCompleted:
			pendingMessages, err := pendingTaskAgentInputMessages(ctx, tx, current.ID, current.OwnerID, current.InitiatorID,
				current.ProjectID.String, current.ConversationID)
			if err != nil {
				return fmt.Errorf("load pending user messages before task completion: %w", err)
			}
			if len(pendingMessages) != 0 {
				return app.NewTaskInputPendingError(pendingMessages)
			}
		case task.StatusFailed, task.StatusCancelled:
			if progress.AgentCompletionFence != nil {
				pendingMessages, err := pendingTaskAgentInputMessages(ctx, tx, current.ID, current.OwnerID, current.InitiatorID,
					current.ProjectID.String, current.ConversationID)
				if err != nil {
					return fmt.Errorf("load pending user messages before Task Agent failure: %w", err)
				}
				if len(pendingMessages) != 0 {
					return app.NewTaskInputPendingError(pendingMessages)
				}
			}
			if err := markPendingTaskConversationMessagesUnknown(ctx, tx, current.ID, current.OwnerID, current.ConversationID); err != nil {
				return fmt.Errorf("mark undelivered user messages unknown on Task stop: %w", err)
			}
		}
		observationOutcome, observationConfigured, err := commitScheduleObservation(ctx, tx, progress)
		if err != nil {
			return err
		}
		if observationConfigured && progress.Status == task.StatusCompleted && progress.Event.Type == "task.result" {
			eventPayload, err = addObservationOutcomeToTaskResult(eventPayload, observationOutcome)
			if err != nil {
				return err
			}
		}
		if pending := progress.PendingRequest; pending != nil && pending.WaitScope == task.WaitScopeStep {
			if current.ExecutionLocation != "server" || current.AgentSessionID == "" || pending.TaskRevision == nil || *pending.TaskRevision != currentRevision {
				return domain.NewError(domain.CodeConflict, "step-scoped approval is outside the current server Agent revision")
			}
			if progress.ToolCall != nil && progress.ToolCall.AgentSessionID != current.AgentSessionID {
				return domain.NewError(domain.CodeConflict, "step-scoped approval is outside the Task Agent session")
			}
			stepToolName, stepDigest, err := stepApprovalCallBinding(progress, pending)
			if err != nil {
				return err
			}
			if err := bindStepTaskGateStep(&progress, pending.BlockedStepID, pending.CallID, stepToolName,
				stepDigest, current.AgentSessionID, currentRevision); err != nil {
				return err
			}
		}
		if clarification := progress.ClarificationRequest; clarification != nil && clarification.WaitScope == task.WaitScopeStep {
			if current.ExecutionLocation != "server" || current.AgentSessionID == "" || clarification.TaskRevision == nil ||
				*clarification.TaskRevision != currentRevision {
				return domain.NewError(domain.CodeConflict, "step-scoped clarification is outside the current server Agent revision")
			}
			if progress.ToolCall != nil && progress.ToolCall.AgentSessionID != current.AgentSessionID {
				return domain.NewError(domain.CodeConflict, "step-scoped clarification is outside the Task Agent session")
			}
			if err := bindStepTaskGateStep(&progress, clarification.BlockedStepID, clarification.CallID, clarification.ToolName,
				clarification.RequestHash, current.AgentSessionID, currentRevision); err != nil {
				return err
			}
		}
		if personalMutation := progress.CloudDSHPersonalMutation; personalMutation != nil {
			if err := applyCloudDSHPersonalMutationInTx(ctx, tx, currentTask, *personalMutation, eventPayload); err != nil {
				return err
			}
		}
		stepIDs := make(map[string]struct{}, len(progress.Steps))
		stepSequences := make(map[int64]struct{}, len(progress.Steps))
		if err := assignTaskStepSequences(ctx, tx, progress.TaskID, progress.Steps); err != nil {
			return err
		}
		eventPayload, err = alignTaskStepEventSequence(eventPayload, progress.Steps)
		if err != nil {
			return err
		}
		for index := range progress.Steps {
			step := progress.Steps[index]
			if step.DetailState == "" {
				step.DetailState = "not_recorded"
				progress.Steps[index].DetailState = step.DetailState
			}
			if !domain.ValidStepID(step.ID) || (step.TaskID != "" && step.TaskID != progress.TaskID) || step.Sequence < 1 || step.Kind == "" || !validStepStatus(step.Status) {
				return domain.InvalidArgument("steps", "task step fields are invalid")
			}
			if _, exists := stepIDs[step.ID]; exists {
				return domain.InvalidArgument("steps", "task step ids must be unique")
			}
			if _, exists := stepSequences[step.Sequence]; exists {
				return domain.InvalidArgument("steps", "task step sequences must be unique")
			}
			stepIDs[step.ID] = struct{}{}
			stepSequences[step.Sequence] = struct{}{}
			var childSessionStep bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_sessions WHERE task_id=$1 AND step_id=$2 AND parent_session_id IS NOT NULL
)`, progress.TaskID, step.ID).Scan(&childSessionStep); err != nil {
				return fmt.Errorf("check child Agent Session TaskStep ownership: %w", err)
			}
			if childSessionStep {
				return domain.NewError(domain.CodeForbidden, "task progress cannot change a child Agent Session step")
			}
			if step.FailureReason == "connector_rate_limited" {
				if (progress.ToolCall != nil && (progress.ToolCall.CallKey != step.ToolCallKey || progress.ToolCall.ToolName != step.ToolName ||
					!bytes.Equal(progress.ToolCall.RequestDigest, step.RequestDigest))) || step.Status != task.StepFailed || !step.Retryable ||
					step.Phase != "execute" || !app.IsMCPConnectorStepRetryTool(step.ToolName) {
					return domain.InvalidArgument("tool_call.failure", "connector rate-limit failure is not bound to its Task step")
				}
				if _, err := s.verifiedMCPConnectorRateLimitRetryAt(ctx, tx, current.OwnerID, current.ID, step); err != nil {
					return err
				}
			}
			if step.Attempt < 1 {
				step.Attempt = 1
			}
			result, err := tx.Exec(ctx, `INSERT INTO task_steps
(id,task_id,sequence,kind,status,title,summary,agent_session_id,task_revision,tool_call_key,tool_name,request_digest,phase,detail_state,
 attempt_no,retry_of_step_id,failure_reason,retryable)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
ON CONFLICT (id) DO UPDATE SET status=EXCLUDED.status, title=EXCLUDED.title, summary=EXCLUDED.summary,
 agent_session_id=COALESCE(task_steps.agent_session_id,EXCLUDED.agent_session_id),
 task_revision=COALESCE(task_steps.task_revision,EXCLUDED.task_revision),
 tool_call_key=COALESCE(task_steps.tool_call_key,EXCLUDED.tool_call_key),
 tool_name=COALESCE(task_steps.tool_name,EXCLUDED.tool_name),
 request_digest=COALESCE(task_steps.request_digest,EXCLUDED.request_digest),
phase=CASE WHEN EXCLUDED.agent_session_id IS NOT NULL THEN EXCLUDED.phase ELSE task_steps.phase END,
failure_reason=EXCLUDED.failure_reason,
retryable=EXCLUDED.retryable,
detail_state=CASE WHEN EXCLUDED.agent_session_id IS NOT NULL
  THEN CASE WHEN EXCLUDED.detail_state='not_recorded' AND task_steps.detail_state='available' THEN 'available' ELSE EXCLUDED.detail_state END
  ELSE task_steps.detail_state END
WHERE task_steps.task_id=EXCLUDED.task_id AND task_steps.sequence=EXCLUDED.sequence
 AND (task_steps.agent_session_id IS NULL OR EXCLUDED.agent_session_id IS NULL OR
   (task_steps.agent_session_id=EXCLUDED.agent_session_id AND task_steps.task_revision=EXCLUDED.task_revision
    AND task_steps.tool_call_key=EXCLUDED.tool_call_key AND task_steps.tool_name=EXCLUDED.tool_name
		    AND task_steps.request_digest=EXCLUDED.request_digest AND task_steps.attempt_no=EXCLUDED.attempt_no
		    AND task_steps.retry_of_step_id IS NOT DISTINCT FROM EXCLUDED.retry_of_step_id))`,
				step.ID, progress.TaskID, step.Sequence, step.Kind, string(step.Status), step.Title, step.Summary,
				nullableText(step.AgentSessionID), step.TaskRevision, nullableText(step.ToolCallKey), nullableText(step.ToolName),
				step.RequestDigest, nullableText(step.Phase), step.DetailState, step.Attempt, nullableText(step.RetryOfStepID),
				nullableText(step.FailureReason), step.Retryable)
			if err != nil {
				return fmt.Errorf("persist task step: %w", err)
			}
			if result.RowsAffected() == 0 {
				return domain.NewError(domain.CodeInvalidState, "task step identity changed")
			}
		}
		if call := progress.ToolCall; call != nil && call.DetailState == "available" && !preserveReconciledToolDetail {
			step := progress.Steps[toolStepIndex]
			if _, err := tx.Exec(ctx, `SAVEPOINT task_step_detail_write`); err != nil {
				return fmt.Errorf("start encrypted Task step detail savepoint: %w", err)
			}
			_, detailErr := tx.Exec(ctx, `INSERT INTO task_step_details
(task_id,owner_id,step_id,task_revision,payload_ciphertext,payload_sha256,payload_size_bytes,truncated,content_evidence_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
ON CONFLICT (task_id,step_id) DO UPDATE SET task_revision=EXCLUDED.task_revision,
 payload_ciphertext=EXCLUDED.payload_ciphertext,payload_sha256=EXCLUDED.payload_sha256,
			payload_size_bytes=EXCLUDED.payload_size_bytes,truncated=EXCLUDED.truncated,
 content_evidence_sha256=EXCLUDED.content_evidence_sha256,updated_at=clock_timestamp()`,
				progress.TaskID, current.OwnerID, step.ID, call.TaskRevision, call.DetailCiphertext, call.DetailSHA256,
				call.DetailSizeBytes, call.Truncated, call.ContentEvidenceSHA256)
			if detailErr != nil {
				if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT task_step_detail_write`); err != nil {
					return fmt.Errorf("recover from encrypted Task step detail failure: %w", errors.Join(detailErr, err))
				}
				if _, err := tx.Exec(ctx, `UPDATE task_steps SET detail_state='not_recorded' WHERE task_id=$1 AND id=$2`, progress.TaskID, step.ID); err != nil {
					return fmt.Errorf("mark unavailable encrypted Task step detail: %w", err)
				}
				step.DetailState = "not_recorded"
				progress.Steps[toolStepIndex] = step
				call.DetailState, call.DetailCiphertext, call.DetailSHA256, call.ContentEvidenceSHA256, call.DetailSizeBytes =
					"not_recorded", nil, nil, nil, 0
			} else if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT task_step_detail_write`); err != nil {
				return fmt.Errorf("release encrypted Task step detail savepoint: %w", err)
			}
		}
		if len(progress.Artifacts) > 0 {
			if err := persistTaskProgressArtifacts(ctx, tx, current.OwnerID, progress.TaskID, progress.Artifacts); err != nil {
				return err
			}
		}
		resolvedValidationClaims = nil
		if len(progress.ValidationClaims) > 0 {
			resolvedValidationClaims, err = resolveTaskValidationClaims(ctx, tx, current.OwnerID, progress.TaskID,
				current.ConversationID, current.AgentSessionID, progress.CurrentStep, currentRevision, progress.ValidationClaims)
			if err != nil {
				return err
			}
		}
		if progress.Status == task.StatusCompleted {
			if err := validateTaskRequirementRebaseForCompletion(ctx, tx, current.ID, current.OwnerID,
				currentRevision, current.AuthVersion); err != nil {
				return err
			}
			var unsettledChild bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.parent_session_id IS NOT NULL AND st.status IN ('queued','running','waiting_user','unknown')
)`, progress.TaskID).Scan(&unsettledChild); err != nil {
				return fmt.Errorf("check child Agent Sessions before task completion: %w", err)
			}
			if unsettledChild {
				return domain.NewError(domain.CodeInvalidState, "task has unsettled child Agent Sessions")
			}
		}
		if progress.Status == task.StatusCompleted || (failedOutcomeWithFence && len(progress.Artifacts) > 0) {
			if err := validateCompletedTaskArtifacts(ctx, tx, current.OwnerID, progress.TaskID); err != nil {
				return err
			}
		}
		finished := progress.Status == task.StatusCompleted || progress.Status == task.StatusFailed || progress.Status == task.StatusCancelled
		workspaceCompletionHeartbeatRequired := progress.Status == task.StatusCompleted && current.WorkspaceID.Valid && current.HostID.Valid
		completionHostOwner := current.InitiatorID
		if current.ProjectID.Valid && current.WorkspaceOwnerID.Valid {
			completionHostOwner = current.WorkspaceOwnerID.String
		}
		storedTaskResult := progress.Result
		var taskResultRecord app.TaskAssistantOutputRecord
		if progress.Result != "" {
			identity := taskAssistantOutputIdentity("task_result", current.OwnerID, current.ID, current.ConversationID, "",
				progress.CurrentStep, currentRevision)
			taskResultRecord, err = s.sealTaskAssistantOutput(identity, progress.Result)
			if err != nil {
				return err
			}
			if err := s.saveTaskAssistantOutput(ctx, tx, identity, taskResultRecord); err != nil {
				return err
			}
			storedTaskResult = taskResultRecord.Projection
		}
		if progress.Status != task.StatusRunning {
			if err := closeTaskActiveTimeIntervalInTx(ctx, tx, current.ID, &activeTimeNow); err != nil {
				return err
			}
		}
		var sequence int64
		err = tx.QueryRow(ctx, `WITH completion_clock AS MATERIALIZED (
  -- Align the final Host freshness check with the completion timestamp.
  SELECT clock_timestamp() AS checked_at
)
UPDATE tasks SET status=$4, current_step=$5, result=$6, waiting_reason=$7,
usage_active_seconds=$8, usage_tool_calls=$9,
active_time_accounted_until=$17,
active_time_attempt_started_at=CASE WHEN $4='running' THEN active_time_attempt_started_at ELSE NULL END,
usage_model_tokens=CASE WHEN execution_location='server' THEN usage_model_tokens ELSE $10 END,
lease_owner=CASE WHEN $4='running' THEN lease_owner ELSE '' END,
lease_expires_at=CASE WHEN $4='running' THEN lease_expires_at ELSE NULL END,
finished_at=CASE WHEN $11 AND $12::boolean THEN completion_clock.checked_at WHEN $11 THEN clock_timestamp() WHEN $4='running' THEN NULL ELSE finished_at END,
event_seq=event_seq+1, updated_at=clock_timestamp()

FROM completion_clock
WHERE id=$1 AND lease_owner=$2 AND lease_version=$3
  AND (NOT $12::boolean OR EXISTS (
    SELECT 1 FROM hosts h JOIN host_runtime_heartbeats hb
      ON hb.host_id=h.id AND hb.runtime_generation=h.runtime_generation
    WHERE h.id=$13::text AND h.owner_id=$14::text AND h.runtime_generation=$15::bigint
      AND h.state='running' AND h.deleted_at IS NULL
      AND hb.last_seen_at > completion_clock.checked_at - $16::double precision * interval '1 second'
  ))
RETURNING event_seq`,
			progress.TaskID, progress.LeaseOwner, progress.LeaseVersion, string(progress.Status), progress.CurrentStep,
			storedTaskResult, progress.WaitingReason, progress.Usage.ActiveSeconds, progress.Usage.ToolCalls,
			taskUsageTokens(progress.Usage.ModelTokens), finished, workspaceCompletionHeartbeatRequired,
			current.HostID.String, completionHostOwner, workspaceRuntimeGeneration, host.RuntimeHeartbeatFreshness.Seconds(),
			nextActiveTimeAccountedUntil).Scan(&sequence)
		if errors.Is(err, pgx.ErrNoRows) && workspaceCompletionHeartbeatRequired {
			return domain.NewError(domain.CodeWorkspaceConflict, "Host Runtime heartbeat expired before Workspace Task completion")
		}
		if err != nil {
			return fmt.Errorf("commit task progress: %w", err)
		}
		if err := finalizeTaskModelRecovery(ctx, tx, current, progress.Status, progress.WaitingReason); err != nil {
			return err
		}
		if externalWaitSequence > 0 {
			tag, err := tx.Exec(ctx, `UPDATE task_external_waits SET
state=CASE WHEN EXISTS (SELECT 1 FROM task_external_wait_events event
  WHERE event.task_id=task_external_waits.task_id AND event.task_revision=task_external_waits.task_revision
    AND event.wait_seq=task_external_waits.wait_seq)
  OR recheck_at<=clock_timestamp()
  OR (expires_at<=clock_timestamp() AND expiry_action='resume') THEN 'ready' ELSE 'active' END,
ready_at=CASE WHEN EXISTS (SELECT 1 FROM task_external_wait_events event
  WHERE event.task_id=task_external_waits.task_id AND event.task_revision=task_external_waits.task_revision
    AND event.wait_seq=task_external_waits.wait_seq)
  OR recheck_at<=clock_timestamp()
  OR (expires_at<=clock_timestamp() AND expiry_action='resume') THEN clock_timestamp() ELSE NULL END,
updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND wait_seq=$4 AND state='prepared'
  AND lease_owner=$5 AND lease_version=$6 AND checkpoint_through_sequence=$7 AND checkpoint_digest=$8`,
				progress.TaskID, current.OwnerID, currentRevision, externalWaitSequence, progress.LeaseOwner,
				progress.LeaseVersion, current.CheckpointThroughSeq, current.CheckpointDigest)
			if err != nil {
				return fmt.Errorf("activate committed Task wait: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return domain.NewError(domain.CodeInvalidState, "prepared Task wait changed during progress commit")
			}
		}
		if pending := progress.PendingRequest; pending != nil {
			blockedStepID := pgtype.Text{}
			operationID := pending.OperationID
			stepToolName, stepDigest, err := stepApprovalCallBinding(progress, pending)
			if err != nil {
				return err
			}
			if pending.WaitScope == task.WaitScopeStep {
				if current.ExecutionLocation != "server" || current.AgentSessionID == "" || pending.TaskRevision == nil || *pending.TaskRevision != currentRevision {
					return domain.NewError(domain.CodeConflict, "step-scoped approval is outside the current server Agent revision")
				}
				if err := verifyStepTaskGateBindingTx(ctx, tx, current.ID, pending.BlockedStepID, pending.CallID,
					stepToolName, stepDigest, current.AgentSessionID, currentRevision); err != nil {
					return err
				}
				operationID, err = findStepTaskGateOperationIDTx(ctx, tx, current.ID, pending.OperationKey, pending.CallID,
					pending.ToolName, pending.RequestHash, currentRevision, pending.OperationID)
				if err != nil {
					return err
				}
				pending.OperationID = operationID
				blockedStepID = pgtype.Text{String: pending.BlockedStepID, Valid: true}
			}
			mediaOperationID := pgtype.Text{}
			if pending.MediaPreviewOperationID != "" {
				mediaOperationID = pgtype.Text{String: pending.MediaPreviewOperationID, Valid: true}
			}
			evidencePointer := pgtype.Text{}
			if pending.EvidencePointer != "" {
				evidencePointer = pgtype.Text{String: pending.EvidencePointer, Valid: true}
			}
			thisCostMicros := pgtype.Int8{}
			if pending.ThisCostMicros != nil {
				thisCostMicros = pgtype.Int8{Int64: *pending.ThisCostMicros, Valid: true}
			}
			totalCostMicros := pgtype.Int8{}
			if pending.TotalCostMicros != nil {
				totalCostMicros = pgtype.Int8{Int64: *pending.TotalCostMicros, Valid: true}
			}
			triggerRule := pgtype.Text{}
			if pending.TriggerRule != "" {
				triggerRule = pgtype.Text{String: pending.TriggerRule, Valid: true}
			}
			rejectionConsequence := pgtype.Text{}
			if pending.RejectionConsequence != "" {
				rejectionConsequence = pgtype.Text{String: pending.RejectionConsequence, Valid: true}
			}
			_, err = tx.Exec(ctx, `INSERT INTO task_pending_requests
(id, task_id, version, task_revision, wait_scope, blocked_step_id, operation_key, operation_id,
 kind, title, object, content, impact, call_id, media_preview_operation_id, tool_name, request_hash,
 runtime_generation, runtime_instance_id, control_version, status, expires_at,
 evidence_pointer, this_cost_micros, total_cost_micros, trigger_rule, rejection_consequence, blocked_step_tool_name, blocked_step_request_digest)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,'pending',$21,$22,$23,$24,$25,$26,$27,$28)`,
				pending.ID, pending.TaskID, pending.Version, pending.TaskRevision, pending.WaitScope, blockedStepID, pending.OperationKey, operationID,
				pending.Kind, pending.Title, pending.Object, pending.Content, pending.Impact, pending.CallID, mediaOperationID, pending.ToolName,
				pending.RequestHash, pending.RuntimeGeneration, pending.RuntimeInstanceID, pending.ControlVersion, pending.ExpiresAt,
				evidencePointer, thisCostMicros, totalCostMicros, triggerRule, rejectionConsequence, stepToolName, stepDigest)
			if err != nil {
				return fmt.Errorf("persist task pending request: %w", err)
			}
		}
		if clarification := progress.ClarificationRequest; clarification != nil {
			blockedStepID := pgtype.Text{}
			operationID := clarification.OperationID
			var taskRevision pgtype.Int8
			if clarification.TaskRevision != nil {
				taskRevision = pgtype.Int8{Int64: *clarification.TaskRevision, Valid: true}
			}
			if clarification.WaitScope == task.WaitScopeStep {
				if current.ExecutionLocation != "server" || current.AgentSessionID == "" || clarification.TaskRevision == nil || *clarification.TaskRevision != currentRevision {
					return domain.NewError(domain.CodeConflict, "step-scoped clarification is outside the current server Agent revision")
				}
				var modelStepRevision pgtype.Int8
				if err := tx.QueryRow(ctx, `SELECT task_revision FROM task_steps WHERE task_id=$1 AND id=$2 FOR UPDATE`,
					current.ID, clarification.ModelStepID).Scan(&modelStepRevision); err != nil {
					return domain.NewError(domain.CodeConflict, "clarification model step is unavailable")
				}
				if !modelStepRevision.Valid || modelStepRevision.Int64 != currentRevision {
					return domain.NewError(domain.CodeConflict, "clarification model step revision changed")
				}
				if err := verifyStepTaskGateBindingTx(ctx, tx, current.ID, clarification.BlockedStepID, clarification.CallID,
					clarification.ToolName, clarification.RequestHash, current.AgentSessionID, currentRevision); err != nil {
					return err
				}
				operationID, err = findStepTaskGateOperationIDTx(ctx, tx, current.ID, clarification.OperationKey, clarification.CallID,
					clarification.ToolName, clarification.RequestHash, currentRevision, clarification.OperationID)
				if err != nil {
					return err
				}
				clarification.OperationID = operationID
				blockedStepID = pgtype.Text{String: clarification.BlockedStepID, Valid: true}
			}
			questions := clarification.Questions
			if questions == nil {
				questions = []task.ClarificationQuestion{}
			}
			questionsJSON, marshalErr := json.Marshal(questions)
			if marshalErr != nil {
				return fmt.Errorf("encode task clarification questions: %w", marshalErr)
			}
			answerFormat := clarification.AnswerFormat
			if answerFormat == "" {
				if len(questions) > 0 {
					answerFormat = task.ClarificationAnswerStructured
				} else {
					answerFormat = task.ClarificationAnswerFreeText
				}
			}
			_, err = tx.Exec(ctx, `INSERT INTO task_clarification_requests
(id, task_id, version, model_step_id, wait_scope, task_revision, blocked_step_id, call_id, tool_name, request_hash,
 operation_key, operation_id, question, questions, answer_format, status)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,'pending')`, clarification.ID, clarification.TaskID,
				clarification.Version, clarification.ModelStepID, clarification.WaitScope, taskRevision, blockedStepID,
				clarification.CallID, clarification.ToolName, nonNullBytea(clarification.RequestHash), clarification.OperationKey,
				operationID, clarification.Question, questionsJSON, answerFormat)
			if err != nil {
				return fmt.Errorf("persist task clarification request: %w", err)
			}
		}
		progress.Event.TaskID = progress.TaskID
		progress.Event.Sequence = sequence
		if len(resolvedValidationClaims) > 0 {
			digest := sha256.Sum256([]byte(progress.Result))
			record := app.TaskValidationEvidenceRecord{
				TaskRevision: currentRevision, EventSequence: sequence, ResultSHA256: hex.EncodeToString(digest[:]),
				Claims: resolvedValidationClaims,
			}
			if err := app.ValidateTaskValidationEvidenceRecord(progress.Result, record); err != nil {
				return err
			}
			eventPayload, err = addTaskValidationEvidenceToResult(eventPayload, record)
			if err != nil {
				return err
			}
		}
		progress.Event.Payload = eventPayload
		if err := insertTaskEvent(ctx, tx, progress.Event); err != nil {
			return err
		}
		if progress.Status == task.StatusWaitingUser && progress.Event.Type == "task.waiting_user" {
			if err := enqueueTaskWaitingUnknownDeliveryInTx(ctx, tx, progress.TaskID, sequence, progress.Event.Type); err != nil {
				return err
			}
		}
		publishFailedOutcome := failedOutcomeWithFence && progress.PublishResultMessage && !conversationDeliveryBlocked && !internalTool &&
			strings.TrimSpace(progress.Result) != "" && len(progress.Result) <= app.MaxAssistantMessageBytes &&
			utf8.ValidString(progress.Result) && !strings.ContainsRune(progress.Result, '\x00')
		if (progress.Status == task.StatusFailed && !publishFailedOutcome) || progress.Status == task.StatusCancelled {
			if err := enqueueTaskTerminalDeliveryInTx(ctx, tx, progress.TaskID, sequence, progress.Event.Type); err != nil {
				return err
			}
		}
		if progress.AssistantMessage == nil {
			if progress.Status != task.StatusRunning {
				if err := interruptAssistantMessageSnapshot(ctx, tx, progress.TaskID, "", true); err != nil {
					return err
				}
			} else {
				for _, step := range progress.Steps {
					if step.ID == progress.CurrentStep && (step.Status == task.StepFailed || step.Status == task.StepUnknown || step.Status == task.StepWaitingUser) {
						if err := interruptAssistantMessageSnapshot(ctx, tx, progress.TaskID, step.ID, false); err != nil {
							return err
						}
						break
					}
				}
			}
		}
		if message := progress.AssistantMessage; message != nil {
			if message.OwnerID != current.OwnerID || message.ActorID != current.InitiatorID || message.ConversationID != current.ConversationID {
				return domain.InvalidArgument("assistant_message", "assistant message does not belong to the task")
			}
			messageIdentity := taskAssistantOutputIdentity("assistant_message", current.OwnerID, current.ID,
				current.ConversationID, message.ID, "", currentRevision)
			messageRecord, err := s.sealTaskAssistantOutput(messageIdentity, message.Content)
			if err != nil {
				return err
			}
			if err := s.saveTaskAssistantOutput(ctx, tx, messageIdentity, messageRecord); err != nil {
				return err
			}
			storedMessage := *message
			storedMessage.Content = messageRecord.Projection
			if conversationDeliveryBlocked {
				if err := interruptAssistantMessageSnapshot(ctx, tx, progress.TaskID, progress.CurrentStep, false); err != nil {
					return err
				}
			} else {
				if err := insertMessage(ctx, tx, storedMessage); err != nil {
					return err
				}
				snapshotCompleted, err := s.completeAssistantMessageSnapshot(ctx, tx, progress.TaskID, progress.CurrentStep,
					currentRevision, storedMessage, message.Content)
				if err != nil {
					return err
				}
				if snapshotCompleted {
					snapshotIdentity := taskAssistantOutputIdentity("assistant_snapshot", current.OwnerID, current.ID,
						current.ConversationID, message.ID, progress.CurrentStep, currentRevision)
					snapshotRecord, err := s.sealTaskAssistantOutput(snapshotIdentity, message.Content)
					if err != nil {
						return err
					}
					if err := s.saveTaskAssistantOutput(ctx, tx, snapshotIdentity, snapshotRecord); err != nil {
						return err
					}
				}
				messagePayload, err := json.Marshal(map[string]any{
					"role": "assistant", "message_id": message.ID, "turn_id": progress.CurrentStep,
					"task_revision": currentRevision, "done": true,
				})
				if err != nil {
					return fmt.Errorf("encode completed assistant message event: %w", err)
				}
				var messageSequence int64
				err = tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1, updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$2 AND status='running' AND lease_owner=$3 AND lease_version=$4
AND lease_expires_at > clock_timestamp() RETURNING event_seq`,
					progress.TaskID, current.OwnerID, progress.LeaseOwner, progress.LeaseVersion).Scan(&messageSequence)
				if err != nil {
					return fmt.Errorf("advance task event sequence for assistant message: %w", err)
				}
				if err := insertTaskEvent(ctx, tx, task.Event{
					TaskID: progress.TaskID, Sequence: messageSequence, Type: "task.message", Payload: messagePayload,
				}); err != nil {
					return err
				}
			}
		}
		variantAssistantMessageID := ""
		reviewableResult := !conversationDeliveryBlocked && !internalTool && progress.Status == task.StatusCompleted && progress.Event.Type == "task.result" &&
			strings.TrimSpace(progress.Result) != "" && len(progress.Result) <= app.MaxAssistantMessageBytes &&
			utf8.ValidString(progress.Result) && !strings.ContainsRune(progress.Result, '\x00')
		if reviewableResult || publishFailedOutcome {
			if current.ExecutionLocation != "server" && progress.PublishResultMessage {
				return domain.NewError(domain.CodeInvalidState, "published assistant result requires server execution")
			}
			if _, err := tx.Exec(ctx, `UPDATE task_events SET task_revision=$3,result_content_sha256=sha256(convert_to($4::text,'UTF8'))
WHERE task_id=$1 AND sequence=$2 AND event_type='task.result'`, progress.TaskID, sequence, currentRevision, progress.Result); err != nil {
				return fmt.Errorf("record terminal Task result revision: %w", err)
			}
			if reviewableResult {
				if err := enqueueTaskValidationReviewInTx(ctx, tx, current.OwnerID, progress.TaskID, currentRevision, sequence, progress.Result); err != nil {
					return err
				}
			}
		}
		if progress.PublishResultMessage && (progress.Status == task.StatusCompleted || failedOutcomeWithFence) && !conversationDeliveryBlocked {
			if current.ExecutionLocation != "server" {
				return domain.NewError(domain.CodeInvalidState, "published assistant result requires server execution")
			}
			var taskRevision int64
			var automaticallyRouted bool
			if err := tx.QueryRow(ctx, `SELECT current_revision,EXISTS (
 SELECT 1 FROM conversation_messages m JOIN conversation_message_routes r ON r.message_id=m.id
 WHERE m.task_id=$1 AND m.role='user' AND r.state='routed'
) FROM tasks WHERE id=$1`, progress.TaskID).Scan(&taskRevision, &automaticallyRouted); err != nil {
				return fmt.Errorf("read terminal Task revision: %w", err)
			}
			var continuationOperationID string
			if err := tx.QueryRow(ctx, `SELECT operation_id FROM conversation_message_variants
WHERE task_id=$1 AND action='continue_generation' AND state IN ('accepted','running','unknown')
ORDER BY variant_version DESC LIMIT 1`, progress.TaskID).Scan(&continuationOperationID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("read continuation variant completion policy: %w", err)
			}
			continuingVariant := continuationOperationID != ""
			queued := false
			if progress.Status == task.StatusCompleted && automaticallyRouted && !continuingVariant {
				var err error
				queued, err = s.queueConversationResultInTx(ctx, tx, progress.TaskID, taskRevision, sequence, progress.Result, maxConversationResultWindow)
				if err != nil {
					return err
				}
			}
			if !queued {
				var snapshotID, snapshotTurn, snapshotContent, snapshotStatus string
				var snapshotRevision pgtype.Int8
				snapshotErr := tx.QueryRow(ctx, `SELECT message_id,turn_id,content,status,task_revision FROM task_assistant_message_snapshots
WHERE task_id=$1 FOR UPDATE`, progress.TaskID).Scan(&snapshotID, &snapshotTurn, &snapshotContent, &snapshotStatus, &snapshotRevision)
				if snapshotErr != nil && !errors.Is(snapshotErr, pgx.ErrNoRows) {
					return fmt.Errorf("check completed assistant result: %w", snapshotErr)
				}
				sameRevision := snapshotRevision.Valid && snapshotRevision.Int64 == taskRevision || !snapshotRevision.Valid && taskRevision == 0
				snapshotExactContent := snapshotContent
				if snapshotErr == nil && sameRevision && snapshotContent != "" {
					snapshotIdentity := taskAssistantOutputIdentity("assistant_snapshot", current.OwnerID, current.ID,
						current.ConversationID, snapshotID, snapshotTurn, taskRevision)
					opened, found, readErr := s.readTaskAssistantOutput(ctx, tx, snapshotIdentity, snapshotContent)
					if readErr != nil {
						return readErr
					}
					if !found {
						return domain.NewError(domain.CodeInvalidState, "assistant snapshot has no protected source")
					}
					snapshotExactContent = opened
				}
				alreadySaved := snapshotErr == nil && sameRevision && snapshotStatus == string(app.AssistantMessageCompleted) &&
					snapshotTurn == progress.CurrentStep && snapshotExactContent == progress.Result
				messageID := ""
				if snapshotErr == nil && sameRevision && snapshotStatus == string(app.AssistantMessageInterrupted) &&
					snapshotTurn == progress.CurrentStep && snapshotExactContent != "" && strings.HasPrefix(progress.Result, snapshotExactContent) && domain.ValidMessageID(snapshotID) {
					canCompleteSnapshot := !continuingVariant
					if continuingVariant {
						// A continuation can finish its own streamed vN+1 row, but it
						// must never complete the interrupted assistant row it was
						// created to continue.
						if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_messages
WHERE id=$1 AND task_id=$2 AND variant_operation_id=$3 AND output_task_revision=$4)`,
							snapshotID, progress.TaskID, continuationOperationID, taskRevision).Scan(&canCompleteSnapshot); err != nil {
							return fmt.Errorf("verify continuation assistant version lineage: %w", err)
						}
					}
					if canCompleteSnapshot {
						messageID = snapshotID
					}
				}
				if alreadySaved {
					messageID = snapshotID
				} else if messageID == "" {
					var err error
					messageID, err = domain.NewMessageID()
					if err != nil {
						return err
					}
				}
				messageTaskID := current.ID
				messageSourceKind := ""
				messageDeliveryStatus := conversation.DeliveryStatus("")
				if internalTool {
					messageTaskID = ""
					messageSourceKind = "conversation"
					messageDeliveryStatus = conversation.DeliveryApplied
				}
				messageContent := progress.Result
				var snapshotIdentity app.TaskAssistantOutputIdentity
				var snapshotRecord app.TaskAssistantOutputRecord
				if !internalTool {
					messageIdentity := taskAssistantOutputIdentity("assistant_message", current.OwnerID, current.ID,
						current.ConversationID, messageID, "", taskRevision)
					messageRecord, err := s.sealTaskAssistantOutput(messageIdentity, progress.Result)
					if err != nil {
						return err
					}
					if err := s.saveTaskAssistantOutput(ctx, tx, messageIdentity, messageRecord); err != nil {
						return err
					}
					messageContent = messageRecord.Projection
					snapshotIdentity = taskAssistantOutputIdentity("assistant_snapshot", current.OwnerID, current.ID,
						current.ConversationID, messageID, progress.CurrentStep, taskRevision)
					snapshotRecord, err = s.sealTaskAssistantOutput(snapshotIdentity, progress.Result)
					if err != nil {
						return err
					}
				}
				message := conversation.Message{ID: messageID, ConversationID: current.ConversationID, OwnerID: current.OwnerID,
					ActorID: current.InitiatorID, Role: conversation.RoleAssistant, Content: messageContent, TaskID: messageTaskID, ModelID: current.ModelID,
					SourceKind: messageSourceKind, DeliveryStatus: messageDeliveryStatus}
				if !alreadySaved {
					if messageID == snapshotID && snapshotID != "" {
						updated, err := tx.Exec(ctx, `UPDATE conversation_messages SET content=$1,output_status='completed',output_result_event_sequence=$2
WHERE id=$3 AND task_id=$4 AND conversation_id=$5 AND owner_id=$6 AND actor_id=$7
 AND output_status='interrupted' AND output_task_revision=$8 AND content=$9`,
							messageContent, sequence, messageID, current.ID, current.ConversationID, current.OwnerID,
							current.InitiatorID, taskRevision, snapshotContent)
						if err != nil {
							return fmt.Errorf("complete assistant stream message: %w", err)
						}
						if updated.RowsAffected() != 1 {
							var exists bool
							if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_messages WHERE id=$1)`, messageID).Scan(&exists); err != nil {
								return fmt.Errorf("check legacy assistant snapshot: %w", err)
							}
							if exists {
								return domain.NewError(domain.CodeInvalidState, "assistant stream message changed before completion")
							}
							// A snapshot written before durable stream messages has no
							// conversation row yet; preserve its original identity.
							if err := insertMessage(ctx, tx, message); err != nil {
								return err
							}
						}
					} else if err := insertMessage(ctx, tx, message); err != nil {
						return err
					}
					if !internalTool {
						snapshotCompleted, err := s.completeAssistantMessageSnapshot(ctx, tx, progress.TaskID, progress.CurrentStep,
							taskRevision, message, progress.Result)
						if err != nil {
							return err
						}
						if snapshotCompleted {
							if err := s.saveTaskAssistantOutput(ctx, tx, snapshotIdentity, snapshotRecord); err != nil {
								return err
							}
						}
					}
				}
				variantAssistantMessageID = messageID
				if _, err := tx.Exec(ctx, `UPDATE task_assistant_message_snapshots SET task_revision=$2,result_event_sequence=$3
WHERE task_id=$1 AND message_id=$4 AND status='completed'`, progress.TaskID, taskRevision, sequence, messageID); err != nil {
					return fmt.Errorf("record completed assistant result evidence: %w", err)
				}
				if reviewableResult || publishFailedOutcome {
					publication, err := claimTaskOutcomePublicationSlotInTx(ctx, tx, current.OwnerID, current.ID,
						taskRevision, taskOutcomePublicationFinal, "task_result_event", strconv.FormatInt(sequence, 10), messageID, messageContent)
					if err != nil {
						return err
					}
					switch publication.Disposition {
					case taskOutcomePublicationClaimed:
					case taskOutcomePublicationReplay:
						if publication.MessageID != messageID {
							return domain.NewError(domain.CodeIdempotencyConflict, "Task result publication replay changed its message anchor")
						}
					default:
						return domain.NewError(domain.CodeConflict, "Task result publication slot is owned by another outcome")
					}
				}
				if err := recordAccountObjectChanges(ctx, tx,
					accountObjectChange{OwnerID: current.OwnerID, ObjectType: "conversation", ObjectID: current.ConversationID, Operation: "upsert"},
					accountObjectChange{OwnerID: current.OwnerID, ObjectType: "message", ObjectID: messageID, Operation: "upsert"},
				); err != nil {
					return err
				}
			}
		}
		var createdAt time.Time
		if err := tx.QueryRow(ctx, `SELECT created_at FROM task_events WHERE task_id=$1 AND sequence=$2`, progress.TaskID, sequence).Scan(&createdAt); err != nil {
			return fmt.Errorf("read committed task event time: %w", err)
		}
		if message := progress.AssistantMessage; message != nil && !conversationDeliveryBlocked {
			if err := recordAccountObjectChanges(ctx, tx,
				accountObjectChange{OwnerID: current.OwnerID, ObjectType: "conversation", ObjectID: current.ConversationID, Operation: "upsert"},
				accountObjectChange{OwnerID: current.OwnerID, ObjectType: "message", ObjectID: message.ID, Operation: "upsert"},
			); err != nil {
				return err
			}
		}
		if conversationDeliveryBlocked {
			// Add the safe privacy status event after this progress transaction's
			// own event(s), so its sequence follows the committed work result while
			// the helper atomically records the marker and cross-device change.
			if _, err := markTaskConversationDeliveryBlockedInTx(ctx, tx, current.ID, current.OwnerID); err != nil {
				return err
			}
		}
		if finished {
			variantState := "failed"
			if progress.Status == task.StatusCompleted {
				variantState = "completed"
			}
			if _, err := tx.Exec(ctx, `UPDATE conversation_message_variants SET state=$2,
assistant_message_id=COALESCE(NULLIF($3,''),assistant_message_id),updated_at=clock_timestamp()
WHERE task_id=$1 AND state IN ('accepted','running','unknown')`, progress.TaskID, variantState, variantAssistantMessageID); err != nil {
				return fmt.Errorf("settle conversation variant operation: %w", err)
			}
		}
		result = task.Event{TaskID: progress.TaskID, Sequence: sequence, Type: progress.Event.Type, Payload: eventPayload, CreatedAt: createdAt}
		return nil
	})
	if err == nil && authorizationDenied {
		if progress.CloudDSHPersonalMutation != nil || progress.CloudDSHSkillRead != nil || progress.CloudDSHTaskPlan != nil {
			return task.Event{}, domain.NewError(domain.CodeUnauthenticated, "task authorization is unavailable")
		}
		return task.Event{}, taskLeaseConflict()
	}
	return result, err
}

func validTaskToolCallFailureEvidence(call app.TaskToolCallProgress, step task.Step) bool {
	switch call.FailureReason {
	case "":
		return !call.Retryable
	case "not_dispatched":
		return call.Phase == "prepare" && step.Status == task.StepFailed
	case "connector_rate_limited":
		return call.Retryable && call.Phase == "execute" && step.Status == task.StepFailed &&
			app.IsMCPConnectorStepRetryTool(call.ToolName)
	case "tool_execution_failed":
		return !call.Retryable && call.Phase == "execute" && step.Kind == "tool" && step.Status == task.StepFailed
	case "test_failed":
		// Stamped by the app only for a failed shell run of a test command;
		// same shape as a definitive tool failure, and the E03 gate re-checks
		// the tool name when it reads the record back.
		return !call.Retryable && call.Phase == "execute" && step.Kind == "tool" && step.Status == task.StepFailed
	case "test_passed", "test_suite_passed":
		// Stamped by the app only for a succeeded shell run of a test
		// command (test_suite_passed: the run included a full-suite test
		// command); the E07 gate reads these back as the passing-test
		// record. A succeeded step carries the phase of its status
		// ("succeeded"); the "execute" phase is accepted as well for tool
		// steps committed through the execute path.
		return !call.Retryable && step.Kind == "tool" && step.Status == task.StepSucceeded &&
			(call.Phase == "succeeded" || call.Phase == "execute")
	default:
		return false
	}
}

func (s *Store) persistTaskMediaApprovalCommit(ctx context.Context, tx pgx.Tx, current sqlcgen.Task, progress app.TaskProgress, media app.TaskMediaApprovalCommit) error {
	pending := progress.PendingRequest
	if pending == nil || pending.MediaPreviewOperationID != media.OperationID || pending.TaskID != current.ID ||
		!validTaskMediaStagingCommand(app.CreateTaskMediaStagedObjectCommand{
			TaskID: current.ID, OwnerID: current.OwnerID, OperationID: media.OperationID, RuntimeCallID: media.RuntimeCallID,
			PendingRequestID: pending.ID, PendingRequestVersion: pending.Version, MediaType: media.MediaType,
			SizeBytes: media.SizeBytes, SHA256: media.SHA256, ExpiresAt: media.ExpiresAt,
		}) || len(media.OperationResult) < 2 || len(media.OperationResult) > 4096 ||
		!utf8.ValidString(media.OperationResult) || !json.Valid([]byte(media.OperationResult)) ||
		len(media.ProviderOperationID) > 256 || !utf8.ValidString(media.ProviderOperationID) || strings.ContainsRune(media.ProviderOperationID, '\x00') {
		return domain.InvalidArgument("task_media_approval", "task media approval commit fields are invalid")
	}
	operationKey := app.AgentOperationKey(pending.CallID)
	var operationID, storedKey, status, externalID, operationResult string
	var requestHash []byte
	var leaseVersion int64
	var envelope operationResultEnvelope
	err := tx.QueryRow(ctx, `SELECT id, operation_key, request_hash, lease_version, status, external_id, result, result_format, result_ciphertext, result_sha256
FROM task_operations WHERE task_id=$1 AND operation_key=$2 FOR UPDATE`, current.ID, operationKey).
		Scan(&operationID, &storedKey, &requestHash, &leaseVersion, &status, &externalID, &operationResult, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeInvalidState, "task media operation is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock task media operation: %w", err)
	}
	identity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: current.OwnerID, TaskID: current.ID,
		OperationID: operationID, OperationKey: storedKey, RequestHash: requestHash}
	envelope.Legacy = operationResult
	operationResult, err = s.decodeOperationResult(identity, envelope)
	if err != nil {
		return fmt.Errorf("authenticate task media operation result: %w", err)
	}
	if operationID != media.OperationID || storedKey != operationKey || !bytes.Equal(requestHash, pending.RequestHash) ||
		leaseVersion > progress.LeaseVersion || (status != string(task.OperationDispatched) && status != string(task.OperationUnknown) && status != string(task.OperationSucceeded)) ||
		(externalID != "" && externalID != media.ProviderOperationID) || (operationResult != "" && operationResult != media.OperationResult) {
		return domain.NewError(domain.CodeInvalidState, "task media operation binding changed")
	}
	if status != string(task.OperationSucceeded) {
		envelope, err = s.encodeOperationResult(identity, media.OperationResult)
		if err != nil {
			return err
		}
		updated, err := tx.Exec(ctx, `UPDATE task_operations SET status=$3, external_id=$4, result=$5, result_format=$9, result_ciphertext=$10, result_sha256=$11, lease_version=$6, updated_at=clock_timestamp()
		WHERE id=$1 AND task_id=$2 AND status=$7 AND lease_version=$8`, operationID, current.ID, string(task.OperationSucceeded), media.ProviderOperationID,
			envelope.Legacy, progress.LeaseVersion, status, leaseVersion, envelope.Format, envelope.Ciphertext, envelope.SHA256)
		if err != nil {
			return fmt.Errorf("complete task media operation: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "task media operation changed before approval commit")
		}
		payload, err := json.Marshal(map[string]string{"operation_id": operationID, "operation_key": operationKey, "status": "succeeded"})
		if err != nil {
			return fmt.Errorf("encode task media operation event: %w", err)
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, current.ID)
		if err != nil {
			return err
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: current.ID, Sequence: sequence, Type: "task.operation", Payload: payload}); err != nil {
			return err
		}
	}
	if _, err := sqlcgen.New(tx).CreateTaskMediaStagedObject(ctx, sqlcgen.CreateTaskMediaStagedObjectParams{
		OperationID: media.OperationID, TaskID: current.ID, OwnerID: current.OwnerID, RuntimeCallID: media.RuntimeCallID,
		MediaType: media.MediaType, SizeBytes: media.SizeBytes, Sha256: media.SHA256, ExpiresAt: timestamp(media.ExpiresAt),
		State: string(app.TaskMediaPreviewPending),
	}); err != nil {
		return fmt.Errorf("create task media staged object: %w", err)
	}
	details, err := sqlcgen.New(tx).GetTaskMediaOperationDetails(ctx, sqlcgen.GetTaskMediaOperationDetailsParams{TaskID: current.ID, OperationID: media.OperationID})
	if err != nil {
		return fmt.Errorf("verify committed task media operation: %w", err)
	}
	if details.OwnerID != current.OwnerID || details.InitiatorID != current.InitiatorID || details.RuntimeCallID != media.RuntimeCallID ||
		details.OperationKey != operationKey || !bytes.Equal(details.RequestHash, pending.RequestHash) ||
		details.ProviderOperationID != media.ProviderOperationID || details.OperationStatus != string(task.OperationSucceeded) ||
		details.TokenState != "settled" || !details.InputTokens.Valid || !details.OutputTokens.Valid ||
		details.InputTokens.Int64 < 0 || details.OutputTokens.Int64 < 0 || details.ReservedTokens < 1 ||
		details.InputTokens.Int64 > details.ReservedTokens || details.OutputTokens.Int64 > details.ReservedTokens-details.InputTokens.Int64 ||
		details.MediaType != media.MediaType || details.SizeBytes != media.SizeBytes || !bytes.Equal(details.Sha256, media.SHA256) ||
		details.State != string(app.TaskMediaPreviewPending) {
		return domain.NewError(domain.CodeInvalidState, "task media operation is not settled or its preview binding changed")
	}
	return nil
}

func commitScheduleObservation(ctx context.Context, tx pgx.Tx, progress app.TaskProgress) (schedule.ObservationOutcome, bool, error) {
	if progress.Status != task.StatusCompleted || progress.Event.Type != "task.result" {
		return "", false, nil
	}
	var runID, scheduleID, ownerID, runConfigHash, currentConfigHash, baseline string
	var observationJSON []byte
	var currentTypedRun bool
	err := tx.QueryRow(ctx, `SELECT r.id,r.schedule_id,r.owner_id,r.observation_spec,r.observation_config_hash,s.observation_config_hash,s.baseline_fingerprint,
 (s.status<>'disabled' AND t.host_id IS NOT DISTINCT FROM s.host_id
    AND (r.schedule_version=s.version OR (s.status='completed' AND s.timing->>'kind'='once' AND r.schedule_version=s.version-1)))
FROM schedule_runs r JOIN schedules s ON s.id=r.schedule_id AND s.owner_id=r.owner_id
JOIN tasks t ON t.id=r.task_id AND t.owner_id=r.owner_id
WHERE r.task_id=$1 FOR UPDATE OF r,s`, progress.TaskID).
		Scan(&runID, &scheduleID, &ownerID, &observationJSON, &runConfigHash, &currentConfigHash, &baseline, &currentTypedRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lock scheduled observation state: %w", err)
	}
	if len(observationJSON) == 0 {
		return "", false, nil
	}
	var observation schedule.ObservationSpec
	if json.Unmarshal(observationJSON, &observation) != nil || observation.Validate() != nil {
		return "", false, domain.NewError(domain.CodeInvalidState, "scheduled task observation is invalid")
	}
	outcome := schedule.ObservationUnknown
	fingerprint, isoDate, previousISODate := "", "", ""
	validFingerprint := validScheduleObservationFingerprint(progress.ObservationFingerprint)
	if observation.Field == schedule.ObservationISODate {
		if currentTypedRun {
			definition, err := scanSchedule(tx.QueryRow(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE id=$1 AND owner_id=$2`,
				scheduleID, ownerID))
			if err != nil {
				return "", false, fmt.Errorf("load scheduled date authorization: %w", err)
			}
			currentTypedRun, err = validateScheduleAuthorizationInTx(ctx, tx, ownerID, definition.Authorization)
			if err != nil {
				return "", false, err
			}
		}
		digest := sha256.Sum256([]byte(progress.ObservationISODate))
		validFingerprint = currentTypedRun && schedule.ValidObservationISODate(progress.ObservationISODate) &&
			progress.ObservationFingerprint == hex.EncodeToString(digest[:])
	}
	if validFingerprint {
		fingerprint = progress.ObservationFingerprint
		if runConfigHash != "" && runConfigHash == currentConfigHash && runConfigHash == observation.ConfigHash() {
			if observation.Field == schedule.ObservationISODate {
				isoDate = progress.ObservationISODate
				if baseline != "" {
					err := tx.QueryRow(ctx, `SELECT previous.observation_iso_date
FROM schedule_runs previous
JOIN schedule_runs present ON present.id=$3
JOIN schedules s ON s.id=present.schedule_id AND s.owner_id=present.owner_id
JOIN tasks old_task ON old_task.id=previous.task_id AND old_task.owner_id=previous.owner_id
WHERE previous.schedule_id=$1 AND previous.owner_id=$2 AND previous.scheduled_at<present.scheduled_at
  AND previous.schedule_version=present.schedule_version AND previous.observation_config_hash=$4 AND previous.observation_fingerprint=$5
  AND previous.observation_iso_date<>'' AND old_task.host_id IS NOT DISTINCT FROM s.host_id
ORDER BY previous.scheduled_at DESC, previous.id DESC LIMIT 1`, scheduleID, ownerID, runID, runConfigHash, baseline).Scan(&previousISODate)
					if err != nil && !errors.Is(err, pgx.ErrNoRows) {
						return "", false, fmt.Errorf("read prior verified scheduled date: %w", err)
					}
					digest := sha256.Sum256([]byte(previousISODate))
					if !schedule.ValidObservationISODate(previousISODate) || baseline != hex.EncodeToString(digest[:]) {
						// Fingerprint-only baselines must never invent a readable prior date.
						previousISODate, baseline = "", ""
					}
				}
			}
			switch baseline {
			case "":
				outcome = schedule.ObservationBaseline
			case fingerprint:
				outcome = schedule.ObservationNoChange
			default:
				outcome = schedule.ObservationChanged
			}
			if _, err := tx.Exec(ctx, `UPDATE schedules SET baseline_fingerprint=$2 WHERE id=$1`, scheduleID, fingerprint); err != nil {
				return "", false, fmt.Errorf("advance scheduled observation baseline: %w", err)
			}
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE schedule_runs SET observation_outcome=$2,observation_fingerprint=$3,
observation_iso_date=$4,observation_previous_iso_date=$5,updated_at=clock_timestamp() WHERE id=$1`,
		runID, string(outcome), fingerprint, isoDate, previousISODate); err != nil {
		return "", false, fmt.Errorf("record scheduled observation outcome: %w", err)
	}
	return outcome, true, nil
}

func validScheduleObservationFingerprint(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func addObservationOutcomeToTaskResult(payload []byte, outcome schedule.ObservationOutcome) ([]byte, error) {
	if !outcome.Valid() {
		return nil, domain.NewError(domain.CodeInvalidState, "scheduled observation outcome is invalid")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, fmt.Errorf("decode task result event for observation outcome: %w", err)
	}
	encodedOutcome, err := json.Marshal(outcome)
	if err != nil {
		return nil, fmt.Errorf("encode scheduled observation outcome: %w", err)
	}
	fields["observation_outcome"] = encodedOutcome
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode task result observation outcome: %w", err)
	}
	return encoded, nil
}

type taskValidationEvidenceSourceRecord struct {
	ID           string
	TaskRevision int64
	Sequence     int64
	CallID       string
}

func resolveTaskValidationClaims(ctx context.Context, tx pgx.Tx, ownerID, taskID, conversationID, agentSessionID, resultStepID string,
	revision int64, claims []app.TaskResultClaim) ([]app.TaskValidationEvidenceClaimRecord, error) {
	ids := map[app.TaskValidationEvidenceKind]map[string]struct{}{}
	stepCallIDs := make(map[string]struct{})
	stepCallKinds := make(map[app.TaskValidationEvidenceKind]map[string]struct{})
	artifactCallIDs := make(map[string]struct{})
	addStepCall := func(kind app.TaskValidationEvidenceKind, callID string) {
		stepCallIDs[callID] = struct{}{}
		if stepCallKinds[kind] == nil {
			stepCallKinds[kind] = make(map[string]struct{})
		}
		stepCallKinds[kind][callID] = struct{}{}
	}
	for _, claim := range claims {
		for _, ref := range claim.EvidenceRefs {
			if ref.CallID != "" {
				if ref.Kind == app.TaskValidationEvidenceSideEffect {
					artifactCallIDs[ref.CallID] = struct{}{}
				} else {
					addStepCall(ref.Kind, ref.CallID)
				}
				continue
			}
			if ids[ref.Kind] == nil {
				ids[ref.Kind] = make(map[string]struct{})
			}
			ids[ref.Kind][ref.ID] = struct{}{}
		}
		if comparison := claim.PerformanceComparison; comparison != nil {
			addStepCall(app.TaskValidationEvidenceBaseline, comparison.BaselineCallID)
			addStepCall(app.TaskValidationEvidenceBeforeAfter, comparison.AfterCallID)
		}
	}
	rowsByKind := map[app.TaskValidationEvidenceKind]map[string]taskValidationEvidenceSourceRecord{}
	read := func(kind app.TaskValidationEvidenceKind, query string, args ...any) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		resolved := rowsByKind[kind]
		if resolved == nil {
			resolved = make(map[string]taskValidationEvidenceSourceRecord, len(ids[kind]))
		}
		for rows.Next() {
			var id string
			var taskRevision pgtype.Int8
			var value taskValidationEvidenceSourceRecord
			if err := rows.Scan(&id, &value.Sequence, &taskRevision, &value.CallID); err != nil {
				return err
			}
			if taskRevision.Valid {
				value.TaskRevision = taskRevision.Int64
			} else {
				value.TaskRevision = -1
			}
			value.ID = id
			resolved[id] = value
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rowsByKind[kind] = resolved
		return nil
	}
	idsFor := func(kind app.TaskValidationEvidenceKind) []string {
		result := make([]string, 0, len(ids[kind]))
		for id := range ids[kind] {
			result = append(result, id)
		}
		return result
	}
	sourceIDs := idsFor(app.TaskValidationEvidenceSource)
	filteredSourceIDs := make([]string, 0, len(sourceIDs))
	currentRequested := false
	for _, id := range sourceIDs {
		if id == "current" {
			currentRequested = true
		} else {
			filteredSourceIDs = append(filteredSourceIDs, id)
		}
	}
	if currentRequested {
		var current taskValidationEvidenceSourceRecord
		err := tx.QueryRow(ctx, `SELECT m.id,m.sequence FROM conversation_messages m
WHERE m.task_id=$1 AND m.owner_id=$2 AND m.conversation_id=$3 AND m.role='user' AND m.delivery_status='applied'
  AND COALESCE((SELECT i.expected_revision+1 FROM task_revision_intents i
    WHERE i.task_id=m.task_id AND i.message_id=m.id AND i.state='applied'),0)=$4
		ORDER BY m.sequence DESC LIMIT 1`, taskID, ownerID, conversationID, revision).Scan(&current.ID, &current.Sequence)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("resolve current Task source evidence: %w", err)
		}
		if err == nil {
			current.TaskRevision = revision
			if rowsByKind[app.TaskValidationEvidenceSource] == nil {
				rowsByKind[app.TaskValidationEvidenceSource] = make(map[string]taskValidationEvidenceSourceRecord)
			}
			rowsByKind[app.TaskValidationEvidenceSource]["current"] = current
		}
	}
	if len(filteredSourceIDs) > 0 {
		if err := read(app.TaskValidationEvidenceSource, `SELECT m.id,m.sequence,
CASE WHEN m.role='user' THEN COALESCE((SELECT i.expected_revision+1 FROM task_revision_intents i
  WHERE i.task_id=m.task_id AND i.message_id=m.id AND i.state='applied'),0)
ELSE m.output_task_revision END, ''
FROM conversation_messages m
WHERE m.id=ANY($1::text[]) AND m.task_id=$2 AND m.owner_id=$3 AND m.conversation_id=$4 AND m.delivery_status='applied'`,
			filteredSourceIDs, taskID, ownerID, conversationID); err != nil {
			return nil, fmt.Errorf("resolve Task source evidence: %w", err)
		}
	}
	stepIDs := make([]string, 0)
	currentResultRequested := false
	for _, kind := range []app.TaskValidationEvidenceKind{app.TaskValidationEvidenceBaseline, app.TaskValidationEvidenceAction,
		app.TaskValidationEvidenceResult, app.TaskValidationEvidenceBeforeAfter} {
		for id := range ids[kind] {
			if kind == app.TaskValidationEvidenceResult && id == "current" {
				currentResultRequested = true
				continue
			}
			stepIDs = append(stepIDs, id)
		}
	}
	if len(stepIDs) > 0 {
		if err := read(app.TaskValidationEvidenceAction, `SELECT id,sequence,task_revision,COALESCE(tool_call_key,'')
FROM task_steps WHERE task_id=$1 AND id=ANY($2::text[]) AND detail_state<>'expired'`, taskID, stepIDs); err != nil {
			return nil, fmt.Errorf("resolve Task step evidence: %w", err)
		}
		shared := rowsByKind[app.TaskValidationEvidenceAction]
		for _, kind := range []app.TaskValidationEvidenceKind{app.TaskValidationEvidenceBaseline,
			app.TaskValidationEvidenceResult, app.TaskValidationEvidenceBeforeAfter} {
			rowsByKind[kind] = shared
		}
	}
	if currentResultRequested {
		var value taskValidationEvidenceSourceRecord
		err := tx.QueryRow(ctx, `SELECT id,sequence,$3::bigint,COALESCE(tool_call_key,'')
FROM task_steps WHERE task_id=$1 AND id=$2 AND kind='result' AND (task_revision IS NULL OR task_revision=$3)`,
			taskID, resultStepID, revision).Scan(&value.ID, &value.Sequence, &value.TaskRevision, &value.CallID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("resolve current Task result evidence: %w", err)
		}
		if err == nil {
			if rowsByKind[app.TaskValidationEvidenceResult] == nil {
				rowsByKind[app.TaskValidationEvidenceResult] = make(map[string]taskValidationEvidenceSourceRecord)
			}
			rowsByKind[app.TaskValidationEvidenceResult]["current"] = value
		}
	}
	if len(stepCallIDs) > 0 {
		rows, err := tx.Query(ctx, `SELECT st.id,st.sequence,st.task_revision,COALESCE(st.tool_call_key,''),COALESCE(st.tool_name,''),session.session_id
FROM task_steps st
JOIN task_agent_sessions session ON session.task_id=st.task_id AND session.session_id=st.agent_session_id AND session.owner_id=$2
JOIN task_agent_sessions root ON root.task_id=session.task_id AND root.session_id=$3 AND root.owner_id=$2 AND root.parent_session_id IS NULL
WHERE st.task_id=$1 AND (session.session_id=root.session_id OR session.parent_session_id=root.session_id)
  AND session.task_revision=$4 AND st.task_revision=$4 AND st.tool_call_key IS NOT NULL AND st.detail_state<>'expired'`,
			taskID, ownerID, agentSessionID, revision)
		if err != nil {
			return nil, fmt.Errorf("resolve Task action call evidence: %w", err)
		}
		if rowsByKind[app.TaskValidationEvidenceAction] == nil {
			rowsByKind[app.TaskValidationEvidenceAction] = make(map[string]taskValidationEvidenceSourceRecord)
		}
		delegatedCallIDs := make([]string, 0)
		for rows.Next() {
			var value taskValidationEvidenceSourceRecord
			var taskRevision pgtype.Int8
			var toolName, sessionID string
			if err := rows.Scan(&value.ID, &value.Sequence, &taskRevision, &value.CallID, &toolName, &sessionID); err != nil {
				rows.Close()
				return nil, err
			}
			if taskRevision.Valid {
				value.TaskRevision = taskRevision.Int64
			} else {
				value.TaskRevision = -1
			}
			if sessionID != agentSessionID {
				value.CallID = taskValidationNamespacedDSHCallID(taskID, sessionID, value.CallID)
			}
			for kind := range stepCallKinds {
				if _, requested := stepCallKinds[kind][value.CallID]; requested {
					if rowsByKind[kind] == nil {
						rowsByKind[kind] = make(map[string]taskValidationEvidenceSourceRecord)
					}
					rowsByKind[kind]["call:"+value.CallID] = value
				}
			}
			if toolName == "dsh_delegate" {
				delegatedCallIDs = append(delegatedCallIDs, value.CallID)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if len(delegatedCallIDs) > 0 {
			children, err := tx.Query(ctx, `SELECT st.id,st.sequence,s.task_revision,s.spawn_key
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.parent_session_id=$3 AND s.task_revision=$4
  AND s.spawn_key=ANY($5::text[]) AND st.kind='subagent'`,
				taskID, ownerID, agentSessionID, revision, delegatedCallIDs)
			if err != nil {
				return nil, fmt.Errorf("resolve delegated child Agent evidence: %w", err)
			}
			for children.Next() {
				var value taskValidationEvidenceSourceRecord
				if err := children.Scan(&value.ID, &value.Sequence, &value.TaskRevision, &value.CallID); err != nil {
					children.Close()
					return nil, err
				}
				for kind := range stepCallKinds {
					if _, requested := stepCallKinds[kind][value.CallID]; requested {
						if rowsByKind[kind] == nil {
							rowsByKind[kind] = make(map[string]taskValidationEvidenceSourceRecord)
						}
						rowsByKind[kind]["call:"+value.CallID] = value
					}
				}
			}
			if err := children.Err(); err != nil {
				children.Close()
				return nil, err
			}
			children.Close()
		}
	}
	artifactIDs := idsFor(app.TaskValidationEvidenceSideEffect)
	if len(artifactIDs) > 0 || len(artifactCallIDs) > 0 {
		artifactCalls := make([]string, 0, len(artifactCallIDs))
		for id := range artifactCallIDs {
			artifactCalls = append(artifactCalls, id)
		}
		rows, err := tx.Query(ctx, `SELECT a.id,s.sequence,COALESCE((event.payload->>'task_revision')::bigint,s.task_revision),COALESCE(event.payload->>'source_call_id','')
FROM task_artifacts a JOIN task_steps s ON s.task_id=a.task_id AND s.id=a.step_id
LEFT JOIN LATERAL (
  SELECT e.payload FROM task_events e
  WHERE e.task_id=a.task_id AND e.event_type='task.artifact' AND e.payload->>'artifact_id'=a.id AND e.payload->>'step_id'=a.step_id
  ORDER BY e.sequence DESC LIMIT 1
) event ON TRUE
WHERE a.task_id=$1 AND (a.id=ANY($2::text[]) OR event.payload->>'source_call_id'=ANY($3::text[]))`,
			taskID, artifactIDs, artifactCalls)
		if err != nil {
			return nil, fmt.Errorf("resolve Task side-effect evidence: %w", err)
		}
		resolved := rowsByKind[app.TaskValidationEvidenceSideEffect]
		if resolved == nil {
			resolved = make(map[string]taskValidationEvidenceSourceRecord, len(artifactIDs))
		}
		ambiguousCalls := make(map[string]struct{})
		for rows.Next() {
			var value taskValidationEvidenceSourceRecord
			var taskRevision pgtype.Int8
			if err := rows.Scan(&value.ID, &value.Sequence, &taskRevision, &value.CallID); err != nil {
				rows.Close()
				return nil, err
			}
			if taskRevision.Valid {
				value.TaskRevision = taskRevision.Int64
			} else {
				value.TaskRevision = -1
			}
			resolved[value.ID] = value
			if value.CallID != "" {
				key := "call:" + value.CallID
				if previous, exists := resolved[key]; exists && previous.ID != value.ID {
					delete(resolved, key)
					ambiguousCalls[value.CallID] = struct{}{}
				} else if _, ambiguous := ambiguousCalls[value.CallID]; !ambiguous {
					resolved[key] = value
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		rowsByKind[app.TaskValidationEvidenceSideEffect] = resolved
	}
	resolvedClaims := make([]app.TaskValidationEvidenceClaimRecord, 0, len(claims))
	for index, claim := range claims {
		resolved := app.TaskValidationEvidenceClaimRecord{ID: fmt.Sprintf("c%d", index+1), StartByte: claim.StartByte, EndByte: claim.EndByte,
			EvidenceRefs: make([]app.TaskValidationEvidenceRefRecord, 0, len(claim.EvidenceRefs))}
		seenResolved := make(map[string]struct{}, len(claim.EvidenceRefs))
		for _, ref := range claim.EvidenceRefs {
			lookup := ref.ID
			if ref.CallID != "" {
				lookup = "call:" + ref.CallID
			}
			source, ok := rowsByKind[ref.Kind][lookup]
			if !ok || source.TaskRevision != revision || source.Sequence < 1 {
				return nil, domain.InvalidArgument("validation_evidence", "evidence reference is missing or belongs to another Task revision")
			}
			resolvedKey := string(ref.Kind) + ":" + source.ID
			if _, duplicate := seenResolved[resolvedKey]; duplicate {
				return nil, domain.InvalidArgument("validation_evidence", "evidence reference is duplicated")
			}
			seenResolved[resolvedKey] = struct{}{}
			resolved.EvidenceRefs = append(resolved.EvidenceRefs, app.TaskValidationEvidenceRefRecord{
				Kind: ref.Kind, ID: source.ID, TaskRevision: revision, Sequence: source.Sequence,
				CallID: app.SafeTaskValidationCallID(source.CallID),
			})
		}
		if comparison := claim.PerformanceComparison; comparison != nil {
			baseline, baselineOK := rowsByKind[app.TaskValidationEvidenceBaseline]["call:"+comparison.BaselineCallID]
			after, afterOK := rowsByKind[app.TaskValidationEvidenceBeforeAfter]["call:"+comparison.AfterCallID]
			if !baselineOK || !afterOK || baseline.TaskRevision != revision || after.TaskRevision != revision ||
				baseline.Sequence < 1 || after.Sequence < 1 || baseline.ID == after.ID {
				return nil, domain.InvalidArgument("validation_evidence", "performance comparison references are missing or mismatched")
			}
			resolved.PerformanceComparison = &app.TaskValidationPerformanceComparison{
				Metric: comparison.Metric, Unit: comparison.Unit, Before: comparison.Before, After: comparison.After,
				Delta: comparison.After - comparison.Before, Environment: comparison.Environment,
				BaselineRef: app.TaskValidationEvidenceRefRecord{Kind: app.TaskValidationEvidenceBaseline, ID: baseline.ID,
					TaskRevision: revision, Sequence: baseline.Sequence, CallID: app.SafeTaskValidationCallID(baseline.CallID)},
				AfterRef: app.TaskValidationEvidenceRefRecord{Kind: app.TaskValidationEvidenceBeforeAfter, ID: after.ID,
					TaskRevision: revision, Sequence: after.Sequence, CallID: app.SafeTaskValidationCallID(after.CallID)},
			}
		}
		resolvedClaims = append(resolvedClaims, resolved)
	}
	return resolvedClaims, nil
}

func taskValidationNamespacedDSHCallID(taskID, sessionID, callID string) string {
	digest := sha256.Sum256([]byte("morde-dsh-tool-v1\n" + taskID + "\n" + sessionID + "\n" + callID))
	return "dsh_" + hex.EncodeToString(digest[:])
}

func addTaskValidationEvidenceToResult(payload []byte, record app.TaskValidationEvidenceRecord) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil || fields == nil {
		return nil, domain.InvalidArgument("event.payload", "task result event payload must be an object")
	}
	encodedRecord, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("encode Task validation evidence: %w", err)
	}
	if len(encodedRecord) > app.MaxTaskValidationEvidenceBytes {
		return nil, domain.InvalidArgument("validation_evidence", "task result evidence record exceeds the limit")
	}
	fields["validation_evidence"] = encodedRecord
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode task result event with evidence: %w", err)
	}
	return encoded, nil
}

func (s *Store) CreateOperation(ctx context.Context, value task.Operation, leaseOwner string) (task.Operation, bool, error) {
	if value.WorkspaceCheckpointRevision == nil && value.InputRevision != nil {
		checkpoint := *value.InputRevision
		value.WorkspaceCheckpointRevision = &checkpoint
	}
	if !domain.ValidOperationID(value.ID) || !domain.ValidTaskID(value.TaskID) || value.Key == "" || len(value.Key) > 255 ||
		len(value.RequestHash) != 32 || !domain.ValidHostID(value.HostID) || value.LeaseVersion < 1 ||
		value.RuntimeLeaseVersion < 1 || value.RuntimeInstanceID == "" || leaseOwner == "" ||
		!validTaskOperationIdentityBinding(value) ||
		!validOperationWorkspaceBinding(value.WorkspaceID, value.BindingVersion) ||
		(value.InputRevision != nil && (value.WorkspaceID == "" || *value.InputRevision < 0)) ||
		(value.WorkspaceID == "") != (value.WorkspaceCheckpointRevision == nil) ||
		(value.WorkspaceID != "" && value.InputRevision == nil) ||
		(value.InputRevision != nil && value.WorkspaceCheckpointRevision != nil && *value.WorkspaceCheckpointRevision < *value.InputRevision) {
		return task.Operation{}, false, domain.InvalidArgument("operation", "operation fields are invalid")
	}
	if value.Status != task.OperationPrepared {
		return task.Operation{}, false, domain.InvalidArgument("operation.status", "new operation must be prepared")
	}
	var result task.Operation
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		projectWorkspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, value.TaskID, false)
		if err != nil {
			return err
		}
		var ownerID, initiatorID string
		if err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id FROM tasks WHERE id=$1`, value.TaskID).Scan(&ownerID, &initiatorID); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("read task owner before operation registration: %w", err)
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, initiatorID, nil)
		if err != nil {
			return err
		}
		var row sqlcgen.Task
		var taskEpoch int64
		err = tx.QueryRow(ctx, `SELECT id, owner_id, project_id, initiator_id, conversation_id, host_id, model_id, objective, status, auth_kind, auth_token_id, auth_scopes, auth_client_installation_id,
budget_active_seconds, budget_tool_calls, budget_model_tokens, usage_active_seconds, usage_tool_calls, usage_model_tokens, lease_owner,
lease_version, lease_expires_at, event_seq, current_step, result, waiting_reason, created_at, updated_at, finished_at, execution_epoch, application_id, workspace_id, input_revision, workspace_checkpoint_revision, workspace_owner_id
FROM tasks WHERE id=$1 FOR UPDATE`, value.TaskID).Scan(
			&row.ID, &row.OwnerID, &row.ProjectID, &row.InitiatorID, &row.ConversationID, &row.HostID, &row.ModelID, &row.Objective, &row.Status,
			&row.AuthKind, &row.AuthTokenID, &row.AuthScopes, &row.AuthClientInstallationID, &row.BudgetActiveSeconds, &row.BudgetToolCalls,
			&row.BudgetModelTokens, &row.UsageActiveSeconds, &row.UsageToolCalls, &row.UsageModelTokens,
			&row.LeaseOwner, &row.LeaseVersion, &row.LeaseExpiresAt, &row.EventSeq, &row.CurrentStep,
			&row.Result, &row.WaitingReason, &row.CreatedAt, &row.UpdatedAt, &row.FinishedAt, &taskEpoch, &row.ApplicationID,
			&row.WorkspaceID, &row.InputRevision, &row.WorkspaceCheckpointRevision, &row.WorkspaceOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("lock task for operation: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.TaskID, projectWorkspaceFence); err != nil {
			return err
		}
		ownerID = row.OwnerID
		if row.InitiatorID != initiatorID {
			return domain.NewError(domain.CodeUnauthenticated, "task initiator is unavailable")
		}
		if taskEpoch != gate.epoch {
			return ownerExecutionDisabledError(gate)
		}
		if err := requireCurrentLease(ctx, tx, row, leaseOwner, value.LeaseVersion); err != nil {
			return err
		}
		authorizationRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: value.TaskID, OwnerID: ownerID})
		if err != nil {
			return fmt.Errorf("read task authorization before operation registration: %w", err)
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, authorizationRow)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "task operation authorization is unavailable")
		}
		if value.HostID != row.HostID.String {
			return domain.InvalidArgument("operation.host_id", "operation host does not match task host")
		}
		if err := requireOperationHostFence(ctx, tx, ownerID, value); err != nil {
			return err
		}
		if value.TaskRevision != nil {
			currentRevision, err := requireCurrentTaskRevision(ctx, tx, value.TaskID)
			if err != nil {
				return err
			}
			if *value.TaskRevision != currentRevision {
				return domain.NewError(domain.CodeConflict, "Task revision changed before operation registration")
			}
		}
		if value.ApprovalID != "" {
			if err := requireApprovedTaskOperationBinding(ctx, tx, value, *value.TaskRevision); err != nil {
				return err
			}
		}
		existing, err := s.loadOperationByKey(ctx, tx, value.TaskID, value.Key)
		if err == nil {
			if !equalOperationHash(existing.RequestHash, value.RequestHash) || existing.HostID != value.HostID ||
				existing.WorkspaceID != value.WorkspaceID || existing.BindingVersion != value.BindingVersion ||
				!sameTaskInputRevision(existing.InputRevision, value.InputRevision) ||
				!sameTaskInputRevision(existing.WorkspaceCheckpointRevision, value.WorkspaceCheckpointRevision) ||
				!sameTaskOperationIdentityBinding(existing, value) {
				return idempotencyConflict()
			}
			result, replayed = existing, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read existing task operation: %w", err)
		}
		if err := ensureNoPendingTaskWorkspacePublish(ctx, tx, value.TaskID); err != nil {
			return err
		}
		if value.WorkspaceID != "" {
			if err := requireTaskWorkspaceInputAdmission(ctx, tx, row, value); err != nil {
				return err
			}
		}
		if err := requireRunningTaskApplication(ctx, tx, row); err != nil {
			return err
		}
		envelope, err := s.encodeOperationResult(operationResultIdentity{Kind: operationResultKindHost, OwnerID: ownerID,
			TaskID: value.TaskID, OperationID: value.ID, OperationKey: value.Key, RequestHash: value.RequestHash}, value.Result)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_operations
(id, task_id, operation_key, request_hash, task_revision, call_id, tool_name, approval_id, approval_version, approval_request_hash,
 host_id, workspace_id, binding_version, input_revision, workspace_checkpoint_revision, runtime_generation, runtime_instance_id, control_version, lease_version, runtime_lease_version, status, external_id, result, result_format, result_ciphertext, result_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,'prepared',$21,$22,$23,$24,$25)`,
			value.ID, value.TaskID, value.Key, value.RequestHash, taskUsageTokens(value.TaskRevision), nullableText(value.CallID), nullableText(value.ToolName),
			nullableText(value.ApprovalID), taskUsageTokens(value.ApprovalVersion), value.ApprovalRequestHash, value.HostID, value.WorkspaceID,
			value.BindingVersion, taskUsageTokens(value.InputRevision), taskUsageTokens(value.WorkspaceCheckpointRevision), value.RuntimeGeneration,
			value.RuntimeInstanceID, value.ControlVersion, value.LeaseVersion, value.RuntimeLeaseVersion, value.ExternalID,
			envelope.Legacy, envelope.Format, envelope.Ciphertext, envelope.SHA256)
		if err != nil {
			return fmt.Errorf("create prepared task operation: %w", err)
		}
		payload, err := json.Marshal(map[string]string{"operation_id": value.ID, "operation_key": value.Key, "status": string(task.OperationPrepared)})
		if err != nil {
			return fmt.Errorf("encode operation event: %w", err)
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, value.TaskID)
		if err != nil {
			return err
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: value.TaskID, Sequence: sequence, Type: "task.operation", Payload: payload}); err != nil {
			return err
		}
		result, err = s.loadOperationByKey(ctx, tx, value.TaskID, value.Key)
		if err != nil {
			return fmt.Errorf("read created task operation: %w", err)
		}
		return nil
	})
	return result, replayed, err
}

func (s *Store) UpdateOperation(ctx context.Context, update app.OperationUpdate) (task.Operation, error) {
	if !domain.ValidTaskID(update.TaskID) || update.OperationKey == "" || update.LeaseOwner == "" || update.LeaseVersion < 1 || !validOperationStatus(update.Status) ||
		update.PlanRevision < 0 || (update.PlanRevision == 0) != (update.PlanStepID == "") ||
		(update.PlanStepID != "" && !validTaskPlanStepID(update.PlanStepID)) ||
		(update.Status != task.OperationDispatched && (update.PlanRevision != 0 || update.PlanStepID != "")) ||
		(update.InternalPurpose == "" && len(update.EvidenceSources) != 0) ||
		(update.InternalPurpose != "" && (update.InternalPurpose != app.InternalOperationDispatchPurposeFileEvidenceRead ||
			update.Status != task.OperationDispatched || update.PlanRevision != 0 || update.PlanStepID != "")) {
		return task.Operation{}, domain.InvalidArgument("operation", "operation update fields are invalid")
	}
	if update.InternalPurpose == app.InternalOperationDispatchPurposeFileEvidenceRead {
		if _, err := app.FileEvidenceReadRequestHash(update.OperationKey, update.EvidenceSources); err != nil {
			return task.Operation{}, domain.InvalidArgument("operation.evidence_sources", "internal file evidence source proof is invalid")
		}
	}
	var result task.Operation
	var authorizationDenied bool
	var inputPending bool
	var supersedingMessages []app.AgentConversationMessage
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var projectWorkspaceFence projectTaskWorkspaceFence
		if update.Status != task.OperationUnknown {
			var err error
			projectWorkspaceFence, err = lockProjectTaskWorkspaceFence(ctx, tx, update.TaskID, false)
			if err != nil {
				return err
			}
		}
		var ownerID, initiatorID string
		if err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id FROM tasks WHERE id=$1`, update.TaskID).Scan(&ownerID, &initiatorID); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("read task owner before operation update: %w", err)
		}
		gate, err := requireOwnerExecutionEnabled(ctx, tx, initiatorID, nil)
		if err != nil {
			return err
		}
		var row sqlcgen.Task
		var taskEpoch int64
		err = tx.QueryRow(ctx, `SELECT id, owner_id, project_id, initiator_id, conversation_id, host_id, model_id, objective, status, auth_kind, auth_token_id, auth_scopes, auth_client_installation_id,
budget_active_seconds, budget_tool_calls, budget_model_tokens, usage_active_seconds, usage_tool_calls, usage_model_tokens, lease_owner,
lease_version, lease_expires_at, event_seq, current_step, result, waiting_reason, created_at, updated_at, finished_at, execution_epoch, application_id,
workspace_id, input_revision, workspace_checkpoint_revision, workspace_owner_id
FROM tasks WHERE id=$1 FOR UPDATE`, update.TaskID).Scan(
			&row.ID, &row.OwnerID, &row.ProjectID, &row.InitiatorID, &row.ConversationID, &row.HostID, &row.ModelID, &row.Objective, &row.Status,
			&row.AuthKind, &row.AuthTokenID, &row.AuthScopes, &row.AuthClientInstallationID, &row.BudgetActiveSeconds, &row.BudgetToolCalls,
			&row.BudgetModelTokens, &row.UsageActiveSeconds, &row.UsageToolCalls, &row.UsageModelTokens,
			&row.LeaseOwner, &row.LeaseVersion, &row.LeaseExpiresAt, &row.EventSeq, &row.CurrentStep,
			&row.Result, &row.WaitingReason, &row.CreatedAt, &row.UpdatedAt, &row.FinishedAt, &taskEpoch, &row.ApplicationID,
			&row.WorkspaceID, &row.InputRevision, &row.WorkspaceCheckpointRevision, &row.WorkspaceOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("lock task for operation update: %w", err)
		}
		if update.Status != task.OperationUnknown {
			if err := verifyProjectTaskWorkspaceFence(ctx, tx, update.TaskID, projectWorkspaceFence); err != nil {
				return err
			}
		}
		if row.InitiatorID != initiatorID {
			return domain.NewError(domain.CodeUnauthenticated, "task initiator is unavailable")
		}
		if taskEpoch != gate.epoch {
			return ownerExecutionDisabledError(gate)
		}
		if err := requireCurrentLease(ctx, tx, row, update.LeaseOwner, update.LeaseVersion); err != nil {
			return err
		}
		authorizationRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: update.TaskID, OwnerID: ownerID})
		if err != nil {
			return fmt.Errorf("read task authorization before operation update: %w", err)
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, authorizationRow)
		if err != nil {
			return err
		}
		if !authorized {
			if err := requestTaskCancellationForAuthorization(ctx, tx, update.TaskID, ownerID); err != nil {
				return err
			}
			authorizationDenied = true
			return nil
		}
		operation, err := s.loadOperationByKey(ctx, tx, update.TaskID, update.OperationKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "task operation not found")
		}
		if err != nil {
			return fmt.Errorf("read task operation for update: %w", err)
		}
		adoptingPrepared := operation.Status == task.OperationPrepared && update.Status == task.OperationPrepared
		if operation.LeaseVersion != update.LeaseVersion && !adoptingPrepared {
			return taskLeaseConflict()
		}
		dispatching := operation.Status == task.OperationPrepared && update.Status == task.OperationDispatched
		rearming := operation.Status == task.OperationUnknown && update.Status == task.OperationPrepared
		if !validTaskOperationIdentityBinding(operation) {
			return domain.NewError(domain.CodeInvalidState, "stored task operation binding is incomplete")
		}
		if dispatching && operation.TaskRevision != nil {
			currentRevision, err := requireCurrentTaskRevision(ctx, tx, update.TaskID)
			if err != nil {
				return err
			}
			if *operation.TaskRevision != currentRevision {
				return domain.NewError(domain.CodeConflict, "Task revision changed before operation dispatch")
			}
			if operation.ApprovalID != "" {
				dispatchOperation := operation
				dispatchOperation.RuntimeGeneration = update.RuntimeGeneration
				dispatchOperation.RuntimeInstanceID = update.RuntimeInstanceID
				dispatchOperation.ControlVersion = update.ControlVersion
				if err := requireApprovedTaskOperationBinding(ctx, tx, dispatchOperation, currentRevision); err != nil {
					return err
				}
			}
		}
		if update.RearmAfterNotFound != rearming || update.AdoptPrepared != adoptingPrepared {
			return domain.NewError(domain.CodeInvalidState, "operation rearm requires an explicit confirmed not-found result")
		}
		if adoptingPrepared {
			if operation.LeaseVersion == update.LeaseVersion || update.RuntimeGeneration < 1 || update.RuntimeInstanceID == "" ||
				update.ControlVersion < 0 || update.RuntimeLeaseVersion != update.LeaseVersion || update.ExternalID != "" || update.Result != "" {
				return domain.InvalidArgument("operation.runtime_fence", "prepared adoption requires the current runtime fence and no result")
			}
			adoptFence := operation
			adoptFence.RuntimeGeneration = update.RuntimeGeneration
			adoptFence.RuntimeInstanceID = update.RuntimeInstanceID
			adoptFence.ControlVersion = update.ControlVersion
			if err := requireOperationHostFence(ctx, tx, row.OwnerID, adoptFence); err != nil {
				return err
			}
		}
		if rearming {
			if update.RuntimeGeneration < 1 || update.RuntimeInstanceID == "" || update.ControlVersion < 0 ||
				update.RuntimeLeaseVersion != update.LeaseVersion || update.ExternalID != "" || update.Result != "" {
				return domain.InvalidArgument("operation.runtime_fence", "rearm requires the current exact runtime fence and a cleared result")
			}
			rearmFence := operation
			rearmFence.RuntimeGeneration = update.RuntimeGeneration
			rearmFence.RuntimeInstanceID = update.RuntimeInstanceID
			rearmFence.ControlVersion = update.ControlVersion
			if err := requireOperationHostFence(ctx, tx, row.OwnerID, rearmFence); err != nil {
				return err
			}
		}
		if update.Status == task.OperationDispatched {
			if update.RuntimeGeneration < 1 || update.RuntimeInstanceID == "" || update.ControlVersion < 0 ||
				update.RuntimeLeaseVersion != update.LeaseVersion {
				return domain.InvalidArgument("operation.runtime_fence", "dispatch requires the current runtime fence")
			}
			dispatchFence := operation
			if dispatching {
				dispatchFence.RuntimeGeneration = update.RuntimeGeneration
				dispatchFence.RuntimeInstanceID = update.RuntimeInstanceID
				dispatchFence.ControlVersion = update.ControlVersion
				dispatchFence.RuntimeLeaseVersion = update.RuntimeLeaseVersion
			} else if operation.RuntimeGeneration != update.RuntimeGeneration || operation.RuntimeInstanceID != update.RuntimeInstanceID ||
				operation.ControlVersion != update.ControlVersion || operation.RuntimeLeaseVersion != update.RuntimeLeaseVersion {
				return domain.NewError(domain.CodeInvalidState, "dispatched runtime fence is immutable")
			}
			if err := requireOperationHostFence(ctx, tx, row.OwnerID, dispatchFence); err != nil {
				return err
			}
			// Prepared operations must recheck the Task snapshot at the side-effect boundary.
			if row.WorkspaceID.Valid {
				if err := requireTaskWorkspaceInputAdmission(ctx, tx, row, operation); err != nil {
					return err
				}
			}
		}
		if dispatching {
			supersedingMessages, err = pendingTaskAgentToolMessagesForOperation(ctx, tx, row.ID, row.OwnerID, update.OperationKey)
			if err != nil {
				return err
			}
			if len(supersedingMessages) != 0 {
				if err := persistTaskAgentToolSupersession(ctx, tx, row.ID, row.OwnerID, update.OperationKey, supersedingMessages); err != nil {
					return err
				}
				if err := failPreparedAgentToolOperations(ctx, tx, row.ID, row.OwnerID, update.OperationKey); err != nil {
					return err
				}
				result, err = s.loadOperationByKey(ctx, tx, update.TaskID, update.OperationKey)
				if err != nil {
					return fmt.Errorf("read superseded task operation: %w", err)
				}
				inputPending = true
				return nil
			}
		}
		if adoptingPrepared || rearming || update.Status == task.OperationDispatched {
			if err := requireRunningTaskApplication(ctx, tx, row); err != nil {
				return err
			}
		}
		if update.Status == task.OperationDispatched {
			current := rowTaskDomain(authorizationRow)
			desiredRevision := authorizationRow.DesiredRevision
			current.DesiredRevision = &desiredRevision
			var err error
			if update.InternalPurpose == app.InternalOperationDispatchPurposeFileEvidenceRead {
				err = admitCloudDSHInternalFileEvidenceReadDispatchInTx(s, ctx, tx, current, operation, update.EvidenceSources)
			} else {
				err = admitCloudDSHTaskPlanStepOperationDispatchInTx(ctx, tx, current, operation,
					update.PlanRevision, update.PlanStepID)
			}
			if err != nil {
				return err
			}
		}
		if operation.Status == update.Status && !adoptingPrepared {
			if operation.ExternalID == update.ExternalID && operation.Result == update.Result {
				result = operation
				return nil
			}
			return domain.NewError(domain.CodeInvalidState, "operation result changed after status was committed")
		}
		if !adoptingPrepared && !task.CanTransitionOperation(operation.Status, update.Status) {
			conflict := domain.NewError(domain.CodeInvalidState, "operation status transition is invalid")
			conflict.Details["status"] = string(operation.Status)
			return conflict
		}
		var envelope operationResultEnvelope
		if !adoptingPrepared {
			envelope, err = s.encodeOperationResult(operationResultIdentity{Kind: operationResultKindHost, OwnerID: ownerID,
				TaskID: operation.TaskID, OperationID: operation.ID, OperationKey: operation.Key, RequestHash: operation.RequestHash}, update.Result)
			if err != nil {
				return err
			}
		}
		if adoptingPrepared {
			_, err = tx.Exec(ctx, `UPDATE task_operations SET lease_version=$2, runtime_generation=$3, runtime_instance_id=$4,
control_version=$5, runtime_lease_version=$6, updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$7 AND lease_version=$8 AND status='prepared'`, operation.ID, update.LeaseVersion,
				update.RuntimeGeneration, update.RuntimeInstanceID, update.ControlVersion, update.RuntimeLeaseVersion,
				update.TaskID, operation.LeaseVersion)
		} else if rearming {
			_, err = tx.Exec(ctx, `UPDATE task_operations SET status='prepared', external_id='', result='', result_format=$8, result_ciphertext=$9, result_sha256=$10, lease_version=$2,
runtime_generation=$3, runtime_instance_id=$4, control_version=$5, runtime_lease_version=$6, updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$7 AND lease_version=$2 AND status='unknown'`, operation.ID, update.LeaseVersion,
				update.RuntimeGeneration, update.RuntimeInstanceID, update.ControlVersion, update.RuntimeLeaseVersion, update.TaskID,
				envelope.Format, envelope.Ciphertext, envelope.SHA256)
		} else if dispatching {
			_, err = tx.Exec(ctx, `UPDATE task_operations SET status=$3, external_id=$4, result=$5, result_format=$11, result_ciphertext=$12, result_sha256=$13, lease_version=$6,
runtime_generation=$7, runtime_instance_id=$8, control_version=$9, runtime_lease_version=$10, updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND lease_version=$6 AND status='prepared'`, operation.ID, update.TaskID, string(update.Status), update.ExternalID, envelope.Legacy,
				update.LeaseVersion, update.RuntimeGeneration, update.RuntimeInstanceID, update.ControlVersion, update.RuntimeLeaseVersion,
				envelope.Format, envelope.Ciphertext, envelope.SHA256)
		} else {
			_, err = tx.Exec(ctx, `UPDATE task_operations SET status=$3, external_id=$4, result=$5, result_format=$7, result_ciphertext=$8, result_sha256=$9, lease_version=$6, updated_at=clock_timestamp()
WHERE id=$1 AND task_id=$2 AND lease_version=$6`, operation.ID, update.TaskID, string(update.Status), update.ExternalID, envelope.Legacy, update.LeaseVersion,
				envelope.Format, envelope.Ciphertext, envelope.SHA256)
		}
		if err != nil {
			return fmt.Errorf("update task operation: %w", err)
		}
		if update.Status == task.OperationUnknown {
			if err := markTaskPlanAttemptSourceUnknownInTx(ctx, tx, update.TaskID, planStepExecutionOperation, operation.ID); err != nil {
				return err
			}
		}
		payloadValue := map[string]any{"operation_id": operation.ID, "operation_key": update.OperationKey, "status": string(update.Status)}
		if adoptingPrepared {
			payloadValue["adoption_reason"] = "task_lease_reclaimed_before_dispatch"
		} else if rearming {
			payloadValue["rearm_reason"] = "runtime_operation_not_found"
		}
		payload, err := json.Marshal(payloadValue)
		if err != nil {
			return fmt.Errorf("encode operation event: %w", err)
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, update.TaskID)
		if err != nil {
			return err
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: update.TaskID, Sequence: sequence, Type: "task.operation", Payload: payload}); err != nil {
			return err
		}
		result, err = s.loadOperationByKey(ctx, tx, update.TaskID, update.OperationKey)
		if err != nil {
			return fmt.Errorf("read updated task operation: %w", err)
		}
		return nil
	})
	if err == nil && inputPending {
		return result, app.NewTaskInputPendingError(supersedingMessages)
	}
	if err == nil && authorizationDenied {
		return task.Operation{}, taskLeaseConflict()
	}
	return result, err
}

func rowTaskDomain(row sqlcgen.Task) task.Task { return taskDomain(row) }

func requireCurrentLease(ctx context.Context, tx pgx.Tx, row sqlcgen.Task, owner string, version int64) error {
	if row.Status != string(task.StatusRunning) || row.LeaseOwner != owner || row.LeaseVersion != version {
		return taskLeaseConflict()
	}
	var valid bool
	if err := tx.QueryRow(ctx, `SELECT lease_expires_at > clock_timestamp() AND current_revision=desired_revision FROM tasks WHERE id=$1`, row.ID).Scan(&valid); err != nil {
		return fmt.Errorf("check task operation lease: %w", err)
	}
	if !valid {
		return taskLeaseConflict()
	}
	return nil
}

func taskLeaseConflict() error {
	err := domain.NewError(domain.CodeInvalidState, "task lease is stale or expired")
	err.Details["reason"] = "lease_lost"
	return err
}

func requireOperationHostFence(ctx context.Context, tx pgx.Tx, ownerID string, operation task.Operation) error {
	var initiatorID string
	if err := tx.QueryRow(ctx, `SELECT initiator_id FROM tasks WHERE id=$1 AND owner_id=$2 FOR SHARE`, operation.TaskID, ownerID).
		Scan(&initiatorID); err != nil {
		return domain.NewError(domain.CodeUnauthenticated, "task initiator is unavailable")
	}
	if _, err := lockTaskInitiatorInTx(ctx, tx, operation.TaskID, ownerID, initiatorID); err != nil {
		return err
	}
	return requireTaskAgentHostAuthorizationFence(ctx, tx, operation.TaskID, ownerID, operation)
}

func requireTaskWorkspaceInputAdmission(ctx context.Context, tx pgx.Tx, row sqlcgen.Task, operation task.Operation) error {
	if operation.InputRevision == nil || !row.WorkspaceID.Valid || row.WorkspaceID.String != operation.WorkspaceID ||
		!row.InputRevision.Valid || row.InputRevision.Int64 != *operation.InputRevision ||
		!row.WorkspaceCheckpointRevision.Valid || operation.WorkspaceCheckpointRevision == nil ||
		row.WorkspaceCheckpointRevision.Int64 != *operation.WorkspaceCheckpointRevision {
		return domain.NewError(domain.CodeWorkspaceConflict, "task Workspace input changed before operation admission")
	}
	checkpoint := *operation.WorkspaceCheckpointRevision
	expectedWorkspaceOwner := row.InitiatorID
	if row.ProjectID.Valid {
		if !row.WorkspaceOwnerID.Valid || row.WorkspaceOwnerID.String == "" {
			return domain.NewError(domain.CodeWorkspaceConflict, "project Workspace owner is unavailable")
		}
		expectedWorkspaceOwner = row.WorkspaceOwnerID.String
	}
	var ownerID, state string
	var revision int64
	err := tx.QueryRow(ctx, `SELECT owner_id, state, revision FROM workspaces WHERE id=$1 FOR SHARE`, operation.WorkspaceID).
		Scan(&ownerID, &state, &revision)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (ownerID != expectedWorkspaceOwner || state != string(workspace.StateReady) || revision != checkpoint)) {
		return domain.NewError(domain.CodeWorkspaceConflict, "Workspace changed after this task input was confirmed")
	}
	if err != nil {
		return fmt.Errorf("lock Workspace for task operation admission: %w", err)
	}
	if err := requireWorkspaceOwnershipTransferNotFrozen(ctx, tx, operation.WorkspaceID); err != nil {
		return err
	}
	if err := requireNoPendingWorkspaceLegacyImport(ctx, tx, operation.WorkspaceID); err != nil {
		return err
	}
	// A verified Task publish advances its private view before the Host replica catches up.
	var bindingOwner, bindingState, syncState string
	var bindingVersion int64
	err = tx.QueryRow(ctx, `SELECT owner_id, state, sync_state, binding_version
FROM workspace_bindings WHERE host_id=$1 AND workspace_id=$2 FOR SHARE`, operation.HostID, operation.WorkspaceID).
		Scan(&bindingOwner, &bindingState, &syncState, &bindingVersion)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (bindingOwner != expectedWorkspaceOwner || bindingState != string(workspace.BindingActive) ||
		bindingVersion != operation.BindingVersion || syncState != string(workspace.BindingSyncHealthy))) {
		return domain.NewError(domain.CodeWorkspaceConflict, "Host Workspace no longer matches the task input revision")
	}
	if err != nil {
		return fmt.Errorf("lock Host Workspace binding for task operation admission: %w", err)
	}
	return nil
}

// The Host fence lock is held while checking its managed application state.
func requireRunningTaskApplication(ctx context.Context, tx pgx.Tx, value sqlcgen.Task) error {
	if value.ApplicationID == "" {
		return nil
	}
	var running bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM host_application_launches a JOIN hosts h ON h.id=a.host_id AND h.owner_id=a.owner_id
WHERE a.host_id=$1 AND a.owner_id=$2 AND a.application_id=$3 AND a.status='running'
  AND a.runtime_generation=h.runtime_generation AND a.runtime_instance_id=h.runtime_instance_id
  AND a.control_version=h.control_version)`, value.HostID.String, value.OwnerID, value.ApplicationID).Scan(&running)
	if err != nil {
		return fmt.Errorf("check task application launch: %w", err)
	}
	if !running {
		return domain.NewError(domain.CodeInvalidState, "target application is not running on this Host")
	}
	return nil
}

func incrementTaskEventSequence(ctx context.Context, tx pgx.Tx, taskID string) (int64, error) {
	var sequence int64
	if err := tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1, updated_at=clock_timestamp() WHERE id=$1 RETURNING event_seq`, taskID).Scan(&sequence); err != nil {
		return 0, fmt.Errorf("allocate task event sequence: %w", err)
	}
	return sequence, nil
}

func (s *Store) loadOperationByKey(ctx context.Context, tx pgx.Tx, taskID, operationKey string) (task.Operation, error) {
	var row sqlcgen.TaskOperation
	var ownerID string
	var envelope operationResultEnvelope
	var taskRevision, approvalVersion pgtype.Int8
	var callID, toolName, approvalID pgtype.Text
	var approvalRequestHash []byte
	err := tx.QueryRow(ctx, `SELECT id, task_id, operation_key, request_hash, task_revision, call_id, tool_name, approval_id, approval_version, approval_request_hash,
host_id, workspace_id, binding_version, input_revision, workspace_checkpoint_revision, runtime_generation, runtime_instance_id, control_version, lease_version, runtime_lease_version, status, external_id, result,
result_format, result_ciphertext, result_sha256, (SELECT owner_id FROM tasks WHERE id=task_operations.task_id), created_at, updated_at
FROM task_operations WHERE task_id=$1 AND operation_key=$2`, taskID, operationKey).Scan(
		&row.ID, &row.TaskID, &row.OperationKey, &row.RequestHash,
		&taskRevision, &callID, &toolName, &approvalID, &approvalVersion, &approvalRequestHash,
		&row.HostID, &row.WorkspaceID, &row.BindingVersion,
		&row.InputRevision, &row.WorkspaceCheckpointRevision, &row.RuntimeGeneration, &row.RuntimeInstanceID, &row.ControlVersion,
		&row.LeaseVersion, &row.RuntimeLeaseVersion, &row.Status, &row.ExternalID, &row.Result,
		&envelope.Format, &envelope.Ciphertext, &envelope.SHA256, &ownerID, &row.CreatedAt, &row.UpdatedAt)
	if err != nil {
		return task.Operation{}, err
	}
	envelope.Legacy = row.Result
	row.Result, err = s.decodeOperationResult(operationResultIdentity{Kind: operationResultKindHost, OwnerID: ownerID,
		TaskID: row.TaskID, OperationID: row.ID, OperationKey: row.OperationKey, RequestHash: row.RequestHash}, envelope)
	if err != nil {
		return task.Operation{}, err
	}
	operation := taskOperationDomain(row)
	if taskRevision.Valid {
		value := taskRevision.Int64
		operation.TaskRevision = &value
	}
	if callID.Valid {
		operation.CallID = callID.String
	}
	if toolName.Valid {
		operation.ToolName = toolName.String
	}
	if approvalID.Valid {
		operation.ApprovalID = approvalID.String
	}
	if approvalVersion.Valid {
		value := approvalVersion.Int64
		operation.ApprovalVersion = &value
	}
	operation.ApprovalRequestHash = append([]byte(nil), approvalRequestHash...)
	return operation, nil
}

func validOperationWorkspaceBinding(workspaceID string, bindingVersion int64) bool {
	if workspaceID == "" {
		return bindingVersion == 0
	}
	return domain.ValidWorkspaceID(workspaceID) && bindingVersion > 0
}

func validTaskOperationIdentityBinding(operation task.Operation) bool {
	hasBinding := operation.TaskRevision != nil || operation.CallID != "" || operation.ToolName != "" ||
		operation.ApprovalID != "" || operation.ApprovalVersion != nil || len(operation.ApprovalRequestHash) != 0
	if !hasBinding {
		return true
	}
	if operation.TaskRevision == nil || *operation.TaskRevision < 0 || operation.CallID == "" || len(operation.CallID) > 256 ||
		!utf8.ValidString(operation.CallID) || strings.ContainsRune(operation.CallID, '\x00') ||
		operation.ToolName == "" || len(operation.ToolName) > 128 || !utf8.ValidString(operation.ToolName) ||
		strings.ContainsRune(operation.ToolName, '\x00') || operation.Key != app.AgentOperationKey(operation.CallID) {
		return false
	}
	hasApproval := operation.ApprovalID != "" || operation.ApprovalVersion != nil || len(operation.ApprovalRequestHash) != 0
	if !hasApproval {
		return true
	}
	return domain.ValidPendingRequestID(operation.ApprovalID) && operation.ApprovalVersion != nil && *operation.ApprovalVersion > 0 &&
		len(operation.ApprovalRequestHash) == sha256.Size && bytes.Equal(operation.ApprovalRequestHash, operation.RequestHash)
}

func sameTaskOperationIdentityBinding(a, b task.Operation) bool {
	return sameTaskInputRevision(a.TaskRevision, b.TaskRevision) && a.CallID == b.CallID && a.ToolName == b.ToolName &&
		a.ApprovalID == b.ApprovalID && sameTaskInputRevision(a.ApprovalVersion, b.ApprovalVersion) &&
		bytes.Equal(a.ApprovalRequestHash, b.ApprovalRequestHash)
}

func requireCurrentTaskRevision(ctx context.Context, tx pgx.Tx, taskID string) (int64, error) {
	var currentRevision, desiredRevision int64
	if err := tx.QueryRow(ctx, `SELECT current_revision, desired_revision FROM tasks WHERE id=$1`, taskID).
		Scan(&currentRevision, &desiredRevision); err != nil {
		return 0, fmt.Errorf("read Task revision for operation binding: %w", err)
	}
	if currentRevision < 0 || desiredRevision != currentRevision {
		return 0, taskLeaseConflict()
	}
	return currentRevision, nil
}

func requireApprovedTaskOperationBinding(ctx context.Context, tx pgx.Tx, operation task.Operation, currentRevision int64) error {
	if !validTaskOperationIdentityBinding(operation) || operation.ApprovalID == "" || operation.TaskRevision == nil ||
		*operation.TaskRevision != currentRevision {
		return domain.NewError(domain.CodeForbidden, "task operation approval binding is incomplete or stale")
	}
	var pendingRevision pgtype.Int8
	var pendingCallID, pendingToolName, pendingStatus, pendingDecision, runtimeInstanceID string
	var requestHash []byte
	var runtimeGeneration, controlVersion int64
	var hasResponder, hasResponse, expired bool
	err := tx.QueryRow(ctx, `SELECT task_revision, call_id, tool_name, request_hash, status, decision,
runtime_generation, runtime_instance_id, control_version, responded_by_user_id IS NOT NULL, responded_at IS NOT NULL,
(expires_at IS NOT NULL AND (responded_at IS NULL OR responded_at >= expires_at))
FROM task_pending_requests WHERE task_id=$1 AND id=$2 AND version=$3 FOR UPDATE`,
		operation.TaskID, operation.ApprovalID, *operation.ApprovalVersion).
		Scan(&pendingRevision, &pendingCallID, &pendingToolName, &requestHash, &pendingStatus, &pendingDecision,
			&runtimeGeneration, &runtimeInstanceID, &controlVersion, &hasResponder, &hasResponse, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeForbidden, "task operation approval is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock task operation approval: %w", err)
	}
	if !pendingRevision.Valid || pendingRevision.Int64 != currentRevision || pendingCallID != operation.CallID || pendingToolName != operation.ToolName ||
		!bytes.Equal(requestHash, operation.RequestHash) || !bytes.Equal(requestHash, operation.ApprovalRequestHash) ||
		pendingStatus != string(task.PendingRequestApproved) || pendingDecision != string(task.PendingDecisionApprove) || !hasResponder || !hasResponse || expired ||
		runtimeGeneration != operation.RuntimeGeneration || runtimeInstanceID != operation.RuntimeInstanceID || controlVersion != operation.ControlVersion {
		return domain.NewError(domain.CodeForbidden, "task operation approval does not match the current Host action")
	}
	return nil
}

func validTaskStatus(value task.Status) bool {
	switch value {
	case task.StatusQueued, task.StatusRunning, task.StatusWaitingUser, task.StatusPausing,
		task.StatusPaused, task.StatusCancelling, task.StatusCompleted, task.StatusFailed, task.StatusCancelled:
		return true
	default:
		return false
	}
}

func validStepStatus(value task.StepStatus) bool {
	switch value {
	case task.StepQueued, task.StepRunning, task.StepWaitingUser, task.StepSucceeded, task.StepFailed, task.StepCancelled, task.StepUnknown:
		return true
	default:
		return false
	}
}

func validOperationStatus(value task.OperationStatus) bool {
	switch value {
	case task.OperationPrepared, task.OperationDispatched, task.OperationSucceeded, task.OperationFailed, task.OperationCancelled, task.OperationUnknown:
		return true
	default:
		return false
	}
}

func equalOperationHash(a, b []byte) bool {
	if len(a) != len(b) || len(a) != 32 {
		return false
	}
	var mismatch byte
	for i := range a {
		mismatch |= a[i] ^ b[i]
	}
	return mismatch == 0
}

// RefreshTaskWorkspaceCheckpoint advances a running, leased Task's
// workspace_checkpoint_revision to the Workspace's latest committed revision
// when an independent Task or ordinary Turn has overwritten the Workspace.
// Delivery and settlement still require fresh verification against the
// refreshed revision; old verification evidence from before the overwrite
// remains invalid.
func (s *Store) RefreshTaskWorkspaceCheckpoint(ctx context.Context, ownerID, taskID, leaseOwner string, leaseVersion int64) (int64, bool, error) {
	if s == nil || s.pool == nil || ctx == nil || !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) ||
		strings.TrimSpace(leaseOwner) == "" || leaseVersion < 1 {
		return 0, false, domain.InvalidArgument("workspace_checkpoint", "Task Workspace checkpoint refresh parameters are invalid")
	}
	var currentRevision int64
	var refreshed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		projectWorkspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, taskID, false)
		if err != nil {
			return err
		}
		var lockedOwner, status, lockedLeaseOwner string
		var lockedLeaseVersion, taskRevision, desiredRevision int64
		var leaseActive bool
		var hostID, workspaceID, workspaceOwnerID, projectID pgtype.Text
		var initiatorID string
		var inputRevision, checkpointRevision pgtype.Int8
		err = tx.QueryRow(ctx, `SELECT owner_id, initiator_id, project_id, host_id, status, lease_owner, lease_version,
COALESCE(lease_expires_at > clock_timestamp(), false), workspace_id, workspace_owner_id,
input_revision, workspace_checkpoint_revision, current_revision, desired_revision
FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, taskID, ownerID).Scan(
			&lockedOwner, &initiatorID, &projectID, &hostID, &status, &lockedLeaseOwner, &lockedLeaseVersion,
			&leaseActive, &workspaceID, &workspaceOwnerID, &inputRevision, &checkpointRevision,
			&taskRevision, &desiredRevision)
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("lock Task for Workspace checkpoint refresh: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, taskID, projectWorkspaceFence); err != nil {
			return err
		}
		if status != string(task.StatusRunning) || lockedLeaseOwner != leaseOwner || lockedLeaseVersion != leaseVersion ||
			!leaseActive || taskRevision != desiredRevision {
			return taskLeaseConflict()
		}
		if !workspaceID.Valid || !inputRevision.Valid || !checkpointRevision.Valid ||
			inputRevision.Int64 < 0 || checkpointRevision.Int64 < inputRevision.Int64 {
			return domain.NewError(domain.CodeWorkspaceConflict, "Task Workspace checkpoint is unavailable")
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: lockedOwner})
		if err != nil {
			return storeError("read Task authorization before Workspace checkpoint refresh", "task", err)
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "Task authorization changed before Workspace checkpoint refresh")
		}
		if projectID.Valid && !projectWorkspaceAuthorizationPermit(ctx, row) {
			return domain.NewError(domain.CodeForbidden, "project Workspace authorization changed before checkpoint refresh")
		}
		var pendingPublish bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_workspace_publish_receipts
WHERE task_id=$1 AND state='pending')`, taskID).Scan(&pendingPublish); err != nil {
			return fmt.Errorf("check pending Workspace publish before checkpoint refresh: %w", err)
		}
		if pendingPublish {
			return domain.NewError(domain.CodeWorkspaceBusy, "an unresolved Workspace publish prevents checkpoint refresh")
		}
		if err := ensureNoPendingTaskWorkspacePublishOperation(ctx, tx, taskID); err != nil {
			return err
		}
		expectedWorkspaceOwner := initiatorID
		if projectID.Valid {
			if !workspaceOwnerID.Valid {
				return domain.NewError(domain.CodeWorkspaceConflict, "project Workspace owner is unavailable")
			}
			expectedWorkspaceOwner = workspaceOwnerID.String
		}
		var workspaceOwner, workspaceState string
		var workspaceRevision int64
		var workspaceDeleted bool
		err = tx.QueryRow(ctx, `SELECT owner_id, revision, state, deleted_at IS NOT NULL
FROM workspaces WHERE id=$1 FOR SHARE`, workspaceID.String).Scan(&workspaceOwner, &workspaceRevision, &workspaceState, &workspaceDeleted)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeWorkspaceConflict, "Workspace is unavailable for checkpoint refresh")
		}
		if err != nil {
			return fmt.Errorf("read Workspace for checkpoint refresh: %w", err)
		}
		if workspaceOwner != expectedWorkspaceOwner || workspaceState != string(workspace.StateReady) || workspaceDeleted {
			return domain.NewError(domain.CodeWorkspaceConflict, "Workspace is unavailable for checkpoint refresh")
		}
		if workspaceRevision < checkpointRevision.Int64 || workspaceRevision < inputRevision.Int64 {
			return domain.NewError(domain.CodeWorkspaceConflict, "Workspace revision moved behind Task checkpoint")
		}
		if workspaceRevision == checkpointRevision.Int64 {
			currentRevision = workspaceRevision
			refreshed = false
			return nil
		}
		if hostID.Valid {
			var bindingOwner, bindingState, syncState string
			var desiredBindingRevision, appliedBindingRevision int64
			err = tx.QueryRow(ctx, `SELECT owner_id, state, sync_state, desired_revision, applied_revision
FROM workspace_bindings WHERE host_id=$1 AND workspace_id=$2 FOR SHARE`, hostID.String, workspaceID.String).Scan(
				&bindingOwner, &bindingState, &syncState, &desiredBindingRevision, &appliedBindingRevision)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeWorkspaceConflict, "Host Workspace binding is unavailable for checkpoint refresh")
			}
			if err != nil {
				return fmt.Errorf("read Host Workspace binding for checkpoint refresh: %w", err)
			}
			if bindingOwner != expectedWorkspaceOwner || bindingState != string(workspace.BindingActive) ||
				syncState != string(workspace.BindingSyncHealthy) ||
				desiredBindingRevision < workspaceRevision || appliedBindingRevision < workspaceRevision {
				return domain.NewError(domain.CodeWorkspaceBusy, "Host Workspace binding has not applied the latest Workspace revision yet")
			}
		}
		update, err := tx.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2, updated_at=clock_timestamp()
WHERE id=$1 AND workspace_checkpoint_revision=$3`, taskID, workspaceRevision, checkpointRevision.Int64)
		if err != nil {
			return fmt.Errorf("advance Task Workspace checkpoint: %w", err)
		}
		if update.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "Task Workspace checkpoint changed before refresh")
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, taskID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]int64{
			"previous_revision": checkpointRevision.Int64,
			"current_revision":  workspaceRevision,
		})
		if err != nil {
			return fmt.Errorf("encode Workspace checkpoint refresh event: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{
			TaskID: taskID, Sequence: sequence, Type: "task.workspace_checkpoint_refreshed", Payload: payload,
		}); err != nil {
			return err
		}
		currentRevision = workspaceRevision
		refreshed = true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return currentRevision, refreshed, nil
}

var _ app.TaskStore = (*Store)(nil)
var _ app.TaskWorkspaceCheckpointRefresher = (*Store)(nil)
