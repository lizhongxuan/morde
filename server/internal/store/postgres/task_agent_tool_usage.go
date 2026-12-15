package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
)

// reserveTaskAgentToolCallUsage creates the one-call reservation inside the
// same transaction as task-agent admission. The Task row is already locked by
// AdmitAgentToolCall, so concurrent calls cannot overrun its fixed allocation.
func reserveTaskAgentToolCallUsage(ctx context.Context, tx pgx.Tx, call app.ModelToolCall, operationKey string) error {
	if call.TaskFence == nil {
		return domain.InvalidArgument("tool_call_usage", "tool-call usage fence is missing")
	}
	value := *call.TaskFence
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		return domain.InvalidArgument("tool_call_usage", "tool-call usage request is invalid")
	}
	var state, storedSession, workChainID string
	var storedDigest []byte
	var storedRevision int64
	err = tx.QueryRow(ctx, `SELECT state,request_digest,task_revision,agent_session_id,work_chain_id
FROM task_agent_tool_call_usage WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 FOR UPDATE`,
		value.TaskID, value.OwnerID, operationKey).Scan(&state, &storedDigest, &storedRevision, &storedSession, &workChainID)
	existing := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read Task tool-call usage reservation: %w", err)
	}
	if existing {
		if !bytesEqualToolUsageDigest(storedDigest, digest[:]) || storedRevision != value.TaskRevision || storedSession != value.AgentSessionID {
			return domain.NewError(domain.CodeIdempotencyConflict, "tool-call usage key was reused for a different request")
		}
		if state != string(app.AgentToolCallUsageNotDispatched) {
			return nil
		}
	} else {
		var usage, allocation int64
		if err := tx.QueryRow(ctx, `SELECT usage_tool_calls,budget_tool_calls
FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3 FOR UPDATE`,
			value.TaskID, value.OwnerID, value.InitiatorID).Scan(&usage, &allocation); err != nil {
			return fmt.Errorf("read Task tool-call allocation: %w", err)
		}
		var ledgerCalls int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_agent_tool_call_usage
WHERE task_id=$1 AND owner_id=$2 AND state<>'not_dispatched'`, value.TaskID, value.OwnerID).Scan(&ledgerCalls); err != nil {
			return fmt.Errorf("aggregate reserved Task tool calls: %w", err)
		}
		consumed := max(usage, ledgerCalls)
		if usage < 0 || allocation < 1 || consumed >= allocation {
			return toolCallUsageBudgetExceeded(consumed, allocation)
		}
		if err := insertTaskAgentToolCallUsage(ctx, tx, call, operationKey, digest[:], string(app.AgentToolCallUsageReserved),
			string(app.AgentToolUsageEvidenceAdmitted)); err != nil {
			return err
		}
		return captureTaskAgentToolCallWorkItemScope(ctx, tx, value.TaskID, value.OwnerID, operationKey)
	}

	var usage, allocation, ledgerCalls int64
	if err := tx.QueryRow(ctx, `SELECT usage_tool_calls,budget_tool_calls,
(SELECT count(*) FROM task_agent_tool_call_usage WHERE task_id=$1 AND owner_id=$2 AND state<>'not_dispatched')
FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3 FOR UPDATE`, value.TaskID, value.OwnerID, value.InitiatorID).
		Scan(&usage, &allocation, &ledgerCalls); err != nil {
		return fmt.Errorf("read Task tool-call allocation for released reservation: %w", err)
	}
	consumed := max(usage, ledgerCalls)
	if usage < 0 || allocation < 1 || consumed >= allocation {
		return toolCallUsageBudgetExceeded(consumed, allocation)
	}
	if _, err := tx.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state='reserved',evidence=$4,
updated_at=clock_timestamp(),dispatched_at=NULL,settled_at=NULL,not_dispatched_at=NULL,unknown_at=NULL
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND state='not_dispatched'`,
		value.TaskID, value.OwnerID, operationKey, app.AgentToolUsageEvidenceAdmitted); err != nil {
		return fmt.Errorf("re-reserve released Task tool-call usage: %w", err)
	}
	var scopeCaptured bool
	if err := tx.QueryRow(ctx, `SELECT work_item_scope_captured FROM task_agent_tool_call_usage
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, value.TaskID, value.OwnerID, operationKey).Scan(&scopeCaptured); err != nil {
		return fmt.Errorf("read Task tool-call work-item scope capture: %w", err)
	}
	if !scopeCaptured {
		if err := captureTaskAgentToolCallWorkItemScope(ctx, tx, value.TaskID, value.OwnerID, operationKey); err != nil {
			return err
		}
	}
	return nil
}

func insertTaskAgentToolCallUsage(ctx context.Context, tx pgx.Tx, call app.ModelToolCall, operationKey string,
	digest []byte, state, evidence string) error {
	value := *call.TaskFence
	var workChainID string
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT work_chain_id FROM task_budget_scopes
WHERE task_id=$1 AND owner_id=$2),'task:'||$1)`, value.TaskID, value.OwnerID).Scan(&workChainID); err != nil {
		return fmt.Errorf("read Task tool-call work chain: %w", err)
	}
	_, err := tx.Exec(ctx, `INSERT INTO task_agent_tool_call_usage
(task_id,owner_id,initiator_id,operation_key,request_digest,task_revision,agent_session_id,work_chain_id,state,evidence,
 dispatched_at,settled_at,not_dispatched_at,unknown_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,
 CASE WHEN $9='dispatched' THEN clock_timestamp() END,
 CASE WHEN $9='settled' THEN clock_timestamp() END,
 CASE WHEN $9='not_dispatched' THEN clock_timestamp() END,
 CASE WHEN $9='unknown' THEN clock_timestamp() END)`, value.TaskID, value.OwnerID, value.InitiatorID, operationKey,
		digest, value.TaskRevision, value.AgentSessionID, workChainID, state, evidence)
	if err != nil {
		return fmt.Errorf("insert Task tool-call usage: %w", err)
	}
	return nil
}

func captureTaskAgentToolCallWorkItemScope(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO task_agent_tool_call_usage_work_items
(task_id,owner_id,operation_key,project_id,work_item_id)
SELECT usage.task_id,usage.owner_id,usage.operation_key,binding.project_id,binding.work_item_id
FROM task_agent_tool_call_usage usage
JOIN task_budget_work_item_bindings binding ON binding.task_id=usage.task_id AND binding.owner_id=usage.owner_id
WHERE usage.task_id=$1 AND usage.owner_id=$2 AND usage.operation_key=$3
ON CONFLICT DO NOTHING`, taskID, ownerID, operationKey); err != nil {
		return fmt.Errorf("capture Task tool-call work-item scope: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE task_agent_tool_call_usage SET work_item_scope_captured=true,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, taskID, ownerID, operationKey); err != nil {
		return fmt.Errorf("mark Task tool-call work-item scope captured: %w", err)
	}
	return nil
}

func toolCallUsageBudgetExceeded(consumed, allocation int64) error {
	err := domain.NewError(domain.CodeQuotaExceeded, "task tool call budget is exhausted")
	err.Details["reason"] = "task_tool_call_budget_exhausted"
	err.Details["task_tool_calls_used"] = consumed
	err.Details["task_tool_calls_budget"] = allocation
	return err
}

func bytesEqualToolUsageDigest(left, right []byte) bool {
	if len(left) != sha256.Size || len(right) != sha256.Size {
		return false
	}
	var difference byte
	for index := range left {
		difference |= left[index] ^ right[index]
	}
	return difference == 0
}

// markTaskAgentToolCallNotDispatched records a server-side proof that an
// admission was rejected before Broker dispatch. A stronger dispatched or
// unknown state is never downgraded by an admission replay.
func markTaskAgentToolCallNotDispatched(ctx context.Context, tx pgx.Tx, call app.ModelToolCall,
	evidence app.AgentToolCallUsageEvidence) error {
	if call.TaskFence == nil {
		return domain.InvalidArgument("tool_call_usage", "tool-call usage fence is missing")
	}
	value := *call.TaskFence
	operationKey := app.AgentOperationKey(call.CallID)
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		return domain.InvalidArgument("tool_call_usage", "tool-call usage request is invalid")
	}
	var state string
	var storedDigest []byte
	var storedRevision int64
	var storedSession string
	err = tx.QueryRow(ctx, `SELECT state,request_digest,task_revision,agent_session_id
FROM task_agent_tool_call_usage WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 FOR UPDATE`,
		value.TaskID, value.OwnerID, operationKey).Scan(&state, &storedDigest, &storedRevision, &storedSession)
	if errors.Is(err, pgx.ErrNoRows) {
		return insertTaskAgentToolCallUsage(ctx, tx, call, operationKey, digest[:], string(app.AgentToolCallUsageNotDispatched), string(evidence))
	}
	if err != nil {
		return fmt.Errorf("read Task tool-call usage before zero-dispatch release: %w", err)
	}
	if !bytesEqualToolUsageDigest(storedDigest, digest[:]) || storedRevision != value.TaskRevision || storedSession != value.AgentSessionID {
		return domain.NewError(domain.CodeIdempotencyConflict, "tool-call usage key was reused for a different request")
	}
	if app.AgentToolCallUsageState(state) == app.AgentToolCallUsageReserved {
		_, err := transitionTaskAgentToolCallUsage(ctx, tx, value.TaskID, value.OwnerID, operationKey, state,
			app.AgentToolCallUsageNotDispatched, evidence)
		return err
	}
	// A previous dispatch or receipt is stronger than this admission-only
	// observation. Keep it accounted until reconciliation proves its outcome.
	return nil
}

// RecordAgentToolCallUsage commits an explicit Worker dispatch/result fact.
// It never increments Task.usage_tool_calls; that projection remains owned by
// the existing Broker commit path and is unioned with this per-call ledger.
func (s *Store) RecordAgentToolCallUsage(ctx context.Context, call app.ModelToolCall,
	next app.AgentToolCallUsageState, evidence app.AgentToolCallUsageEvidence) error {
	if call.TaskFence == nil || ctx == nil || !validAgentToolOperationKey(app.AgentOperationKey(call.CallID)) ||
		call.CallID == "" || call.Name == "" || len(call.Name) > 128 || !validTaskToolUsageState(next) || !validTaskToolUsageEvidence(evidence) {
		return domain.InvalidArgument("tool_call_usage", "tool-call usage update is invalid")
	}
	value := *call.TaskFence
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil || !domain.ValidTaskID(value.TaskID) || !domain.ValidUserID(value.OwnerID) ||
		!domain.ValidUserID(value.InitiatorID) || !agentToolAdmissionIdentifier(value.AgentSessionID) || value.TaskRevision < 0 {
		return domain.InvalidArgument("tool_call_usage", "tool-call usage identity is invalid")
	}
	operationKey := app.AgentOperationKey(call.CallID)
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if next == app.AgentToolCallUsageDispatched {
			var priorState string
			if err := tx.QueryRow(ctx, `SELECT state FROM task_agent_tool_call_usage
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, value.TaskID, value.OwnerID, operationKey).Scan(&priorState); err != nil {
				return fmt.Errorf("read Task tool-call dispatch state: %w", err)
			}
			if priorState == string(app.AgentToolCallUsageReserved) {
				// Acquire conversation before the Task row. A previously
				// dispatched/unknown/settled call still needs reconciliation;
				// it cannot transition back to reserved or become a new call.
				if err := lockTaskDispatchPrivacyInTx(ctx, tx, value.TaskID, value.OwnerID, value.InitiatorID); err != nil {
					return err
				}
			}
		}
		var initiatorID string
		if err := tx.QueryRow(ctx, `SELECT initiator_id FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`,
			value.TaskID, value.OwnerID).Scan(&initiatorID); err != nil {
			return fmt.Errorf("lock Task for tool-call usage update: %w", err)
		}
		if initiatorID != value.InitiatorID {
			return domain.NewError(domain.CodeUnauthenticated, "tool-call usage initiator changed")
		}
		var status, storedSession, admissionInstance, admissionRoot, admissionSession string
		var storedDigest []byte
		var storedRevision int64
		var admissionGeneration, admissionThrough, admissionRootThrough int64
		rootSessionID := value.AgentRootSessionID
		if rootSessionID == "" {
			rootSessionID = value.AgentSessionID
		}
		if err := tx.QueryRow(ctx, `SELECT state,request_digest,task_revision,agent_session_id
FROM task_agent_tool_call_usage WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 FOR UPDATE`,
			value.TaskID, value.OwnerID, operationKey).Scan(&status, &storedDigest, &storedRevision, &storedSession); err != nil {
			return fmt.Errorf("read Task tool-call usage state: %w", err)
		}
		digestMatches := bytesEqualToolUsageDigest(storedDigest, digest[:])
		revisionMatches := storedRevision == value.TaskRevision
		recoveredSettledResult := next == app.AgentToolCallUsageSettled && status == string(app.AgentToolCallUsageSettled) &&
			storedRevision < value.TaskRevision && digestMatches && storedSession == value.AgentSessionID &&
			cloudDSHPersonalWriteToolForUsage(call.Name)
		if !digestMatches || (!revisionMatches && !recoveredSettledResult) || storedSession != value.AgentSessionID {
			return domain.NewError(domain.CodeIdempotencyConflict, "tool-call usage key was reused for a different request")
		}
		admissionErr := tx.QueryRow(ctx, `SELECT agent_instance_id,agent_generation,root_session_id,call_session_id,
through_sequence,root_through_sequence FROM task_agent_tool_call_admissions
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, value.TaskID, value.OwnerID, operationKey).Scan(
			&admissionInstance, &admissionGeneration, &admissionRoot, &admissionSession, &admissionThrough, &admissionRootThrough)
		if errors.Is(admissionErr, pgx.ErrNoRows) {
			admissionSession = ""
		} else if admissionErr != nil {
			return fmt.Errorf("read Task tool-call admission fence for usage: %w", admissionErr)
		}
		sameRootCall := admissionRoot == rootSessionID && admissionSession == value.AgentSessionID &&
			value.AgentSessionID == rootSessionID
		sameRevisionCheckpoint := admissionThrough == value.ThroughSequence && admissionRootThrough == value.ThroughSequence
		recoverySameRevision := storedRevision == value.TaskRevision && sameRevisionCheckpoint &&
			(status == string(app.AgentToolCallUsageDispatched) || status == string(app.AgentToolCallUsageUnknown) ||
				status == string(app.AgentToolCallUsageSettled))
		recoveryRevisedCheckpoint := status == string(app.AgentToolCallUsageSettled) && storedRevision < value.TaskRevision &&
			admissionThrough <= value.ThroughSequence && admissionRootThrough <= value.ThroughSequence
		if admissionSession != "" && sameRootCall && admissionGeneration < value.AgentGeneration && next == app.AgentToolCallUsageSettled &&
			(recoverySameRevision || recoveryRevisedCheckpoint) {
			if err := rebindTaskToolAdmissionForRecoverySettlement(ctx, tx, value, operationKey, rootSessionID,
				admissionInstance, admissionGeneration, admissionThrough, admissionRootThrough); err != nil {
				return err
			}
			admissionInstance, admissionGeneration = value.AgentInstanceID, value.AgentGeneration
			admissionThrough, admissionRootThrough = value.ThroughSequence, value.ThroughSequence
		}
		if admissionSession != "" && (admissionRoot != rootSessionID || admissionSession != value.AgentSessionID ||
			admissionInstance != value.AgentInstanceID || admissionGeneration != value.AgentGeneration ||
			admissionThrough != value.ThroughSequence || value.AgentSessionID == rootSessionID && admissionRootThrough != value.ThroughSequence) {
			return domain.NewError(domain.CodeUnauthenticated, "tool-call usage admission fence changed")
		}
		if admissionSession == "" && next == app.AgentToolCallUsageDispatched {
			return domain.NewError(domain.CodeUnauthenticated, "tool-call usage has no admitted Agent fence")
		}
		if next == app.AgentToolCallUsageDispatched {
			agentFence := app.AgentInstanceFence{TaskID: value.TaskID, OwnerID: value.OwnerID, InitiatorID: value.InitiatorID,
				AgentInstanceID: value.AgentInstanceID, AgentGeneration: value.AgentGeneration, AgentSessionID: rootSessionID,
				LeaseOwner: value.LeaseOwner, LeaseVersion: value.LeaseVersion, AuthorizationVersion: value.AuthorizationVersion,
				EngineVersion: value.EngineVersion, ProfileVersion: value.ProfileVersion}
			current, err := lockAuthorizedAgentTask(ctx, tx, agentFence)
			if err != nil {
				return err
			}
			if current.InstanceID != value.AgentInstanceID || current.Generation != value.AgentGeneration || current.SessionID != rootSessionID ||
				current.InitiatorID != value.InitiatorID || current.EngineVersion != value.EngineVersion || current.ProfileVersion != value.ProfileVersion {
				return domain.NewError(domain.CodeUnauthenticated, "tool-call usage dispatch fence changed")
			}
			if err := lockActiveAgentLease(ctx, tx, agentFence); err != nil {
				return err
			}
		}
		updated, err := transitionTaskAgentToolCallUsage(ctx, tx, value.TaskID, value.OwnerID, operationKey, status, next, evidence)
		if err != nil {
			return err
		}
		_ = updated
		return nil
	})
}

func rebindTaskToolAdmissionForRecoverySettlement(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence,
	operationKey, rootSessionID, previousInstanceID string, previousGeneration, previousThrough, previousRootThrough int64) error {
	fence := app.AgentInstanceFence{TaskID: value.TaskID, OwnerID: value.OwnerID, InitiatorID: value.InitiatorID,
		AgentInstanceID: value.AgentInstanceID, AgentGeneration: value.AgentGeneration, AgentSessionID: rootSessionID,
		LeaseOwner: value.LeaseOwner, LeaseVersion: value.LeaseVersion, AuthorizationVersion: value.AuthorizationVersion,
		EngineVersion: value.EngineVersion, ProfileVersion: value.ProfileVersion}
	current, err := lockAuthorizedAgentTask(ctx, tx, fence)
	if err != nil {
		return err
	}
	if current.InstanceID != value.AgentInstanceID || current.Generation != value.AgentGeneration || current.SessionID != rootSessionID ||
		current.InitiatorID != value.InitiatorID || current.EngineVersion != value.EngineVersion || current.ProfileVersion != value.ProfileVersion {
		return domain.NewError(domain.CodeUnauthenticated, "recovery settlement Agent fence changed")
	}
	if current.CheckpointThrough < value.ThroughSequence {
		return domain.NewError(domain.CodeUnauthenticated, "recovery settlement checkpoint is ahead of the active Task")
	}
	if err := lockActiveAgentLease(ctx, tx, fence); err != nil {
		return err
	}
	updated, err := tx.Exec(ctx, `UPDATE task_agent_tool_call_admissions SET agent_instance_id=$4,agent_generation=$5,
through_sequence=$6,root_through_sequence=$7,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND agent_instance_id=$8 AND agent_generation=$9
  AND root_session_id=$10 AND call_session_id=$10 AND through_sequence=$11 AND root_through_sequence=$12`,
		value.TaskID, value.OwnerID, operationKey, value.AgentInstanceID, value.AgentGeneration, value.ThroughSequence,
		value.ThroughSequence, previousInstanceID, previousGeneration, rootSessionID, previousThrough, previousRootThrough)
	if err != nil {
		return fmt.Errorf("rebind Task tool admission for recovered result: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "Task tool admission changed before recovered result settlement")
	}
	return nil
}

func cloudDSHPersonalWriteToolForUsage(name string) bool {
	switch name {
	case "morde_personal_object_update", "morde_goal_create", "morde_goal_update", "morde_goal_delete":
		return true
	default:
		return false
	}
}

func transitionTaskAgentToolCallUsage(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey,
	current string, next app.AgentToolCallUsageState, evidence app.AgentToolCallUsageEvidence) (bool, error) {
	currentState := app.AgentToolCallUsageState(current)
	allowed := currentState == next ||
		currentState == app.AgentToolCallUsageReserved && (next == app.AgentToolCallUsageDispatched || next == app.AgentToolCallUsageSettled ||
			next == app.AgentToolCallUsageNotDispatched || next == app.AgentToolCallUsageUnknown) ||
		currentState == app.AgentToolCallUsageDispatched && (next == app.AgentToolCallUsageSettled || next == app.AgentToolCallUsageNotDispatched ||
			next == app.AgentToolCallUsageUnknown) ||
		currentState == app.AgentToolCallUsageUnknown && next == app.AgentToolCallUsageSettled ||
		currentState == app.AgentToolCallUsageUnknown && (next == app.AgentToolCallUsageDispatched || next == app.AgentToolCallUsageNotDispatched) ||
		currentState == app.AgentToolCallUsageSettled && next == app.AgentToolCallUsageDispatched
	if !allowed {
		return false, domain.NewError(domain.CodeConflict, "tool-call usage state transition is invalid")
	}
	releaseResourceClaim := next == app.AgentToolCallUsageSettled || next == app.AgentToolCallUsageNotDispatched
	if currentState == next || currentState == app.AgentToolCallUsageUnknown && next == app.AgentToolCallUsageDispatched ||
		currentState == app.AgentToolCallUsageSettled && next == app.AgentToolCallUsageDispatched {
		if releaseResourceClaim {
			if err := releaseTaskAgentToolResourceClaim(ctx, tx, taskID, ownerID, operationKey); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if next == app.AgentToolCallUsageNotDispatched &&
		(currentState == app.AgentToolCallUsageDispatched || currentState == app.AgentToolCallUsageUnknown) &&
		evidence != app.AgentToolUsageEvidenceBrokerSuperseded && evidence != app.AgentToolUsageEvidenceBrokerNotDispatched {
		return false, domain.NewError(domain.CodeForbidden, "dispatched or unknown tool-call usage cannot be released without broker proof")
	}
	_, err := tx.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state=$4,evidence=$5,updated_at=clock_timestamp(),
dispatched_at=CASE WHEN $4='dispatched' THEN clock_timestamp() ELSE dispatched_at END,
settled_at=CASE WHEN $4='settled' THEN clock_timestamp() ELSE settled_at END,
not_dispatched_at=CASE WHEN $4='not_dispatched' THEN clock_timestamp() ELSE not_dispatched_at END,
unknown_at=CASE WHEN $4='unknown' THEN clock_timestamp() ELSE unknown_at END
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, taskID, ownerID, operationKey, next, evidence)
	if err != nil {
		return false, fmt.Errorf("update Task tool-call usage state: %w", err)
	}
	if releaseResourceClaim {
		if err := releaseTaskAgentToolResourceClaim(ctx, tx, taskID, ownerID, operationKey); err != nil {
			return false, err
		}
	}
	return true, nil
}

func releaseTaskAgentToolResourceClaim(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM task_agent_tool_resource_claims
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, taskID, ownerID, operationKey); err != nil {
		return fmt.Errorf("release Task tool resource claim: %w", err)
	}
	return nil
}

func validTaskToolUsageState(value app.AgentToolCallUsageState) bool {
	switch value {
	case app.AgentToolCallUsageDispatched, app.AgentToolCallUsageSettled, app.AgentToolCallUsageNotDispatched, app.AgentToolCallUsageUnknown:
		return true
	default:
		return false
	}
}

func validTaskToolUsageEvidence(value app.AgentToolCallUsageEvidence) bool {
	switch value {
	case app.AgentToolUsageEvidenceWorkerDispatch, app.AgentToolUsageEvidenceWorkerResult,
		app.AgentToolUsageEvidenceWorkerGuard, app.AgentToolUsageEvidenceWorkerCancelled,
		app.AgentToolUsageEvidenceBrokerSuperseded, app.AgentToolUsageEvidenceBrokerNotDispatched, app.AgentToolUsageEvidenceBrokerError,
		app.AgentToolUsageEvidenceOutcomeUnknown:
		return true
	default:
		return false
	}
}

// GetTaskWorkItemToolCallUsage returns each bound Task's full tool-call usage
// for this work item. The Task projection and call ledger are unioned with
// GREATEST, so a Broker's existing usage increment and its ledger receipt count
// only once. The snapshots prevent later links from inheriting earlier calls.
func (s *Store) GetTaskWorkItemToolCallUsage(ctx context.Context, actorID, projectID, workItemID string) (app.TaskWorkItemToolCallUsage, error) {
	if ctx == nil || !domain.ValidUserID(actorID) || !project.ValidID(projectID) || !project.ValidID(workItemID) {
		return app.TaskWorkItemToolCallUsage{}, domain.InvalidArgument("task_work_item_tool_usage", "work-item tool usage scope is invalid")
	}
	var result app.TaskWorkItemToolCallUsage
	result.ProjectID, result.WorkItemID = projectID, workItemID
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := requireProjectWorkItemMember(ctx, tx, actorID, projectID, project.RoleViewer); err != nil {
			return err
		}
		if _, err := loadProjectWorkItem(ctx, tx, projectID, workItemID, false); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `WITH per_task AS (
 SELECT binding.task_id,
        GREATEST(t.usage_tool_calls-binding.baseline_tool_calls,0)::bigint AS projected,
        count(usage.operation_key) FILTER (WHERE usage.state<>'not_dispatched')::bigint AS ledger_total,
        count(usage.operation_key) FILTER (WHERE usage.state='reserved')::bigint AS reserved,
        count(usage.operation_key) FILTER (WHERE usage.state='dispatched')::bigint AS dispatched,
        count(usage.operation_key) FILTER (WHERE usage.state='unknown')::bigint AS unknown
 FROM task_budget_work_item_bindings binding
 JOIN tasks t ON t.id=binding.task_id AND t.owner_id=binding.owner_id
 LEFT JOIN task_agent_tool_call_usage_work_items scoped
   ON scoped.task_id=binding.task_id AND scoped.owner_id=binding.owner_id
  AND scoped.project_id=binding.project_id AND scoped.work_item_id=binding.work_item_id
 LEFT JOIN task_agent_tool_call_usage usage
   ON usage.task_id=scoped.task_id AND usage.owner_id=scoped.owner_id AND usage.operation_key=scoped.operation_key
 WHERE binding.project_id=$1 AND binding.work_item_id=$2
 GROUP BY binding.task_id,t.usage_tool_calls,binding.baseline_tool_calls
), accounted AS (
 SELECT task_id,GREATEST(projected,ledger_total) AS total,reserved,dispatched,unknown
 FROM per_task
)
SELECT COALESCE(sum(total),0)::bigint,
       COALESCE(sum(GREATEST(total-reserved-dispatched-unknown,0)),0)::bigint,
       COALESCE(sum(reserved),0)::bigint,
       COALESCE(sum(dispatched),0)::bigint,
       COALESCE(sum(unknown),0)::bigint
FROM accounted`, projectID, workItemID).Scan(&result.Total, &result.Settled, &result.Reserved, &result.Dispatched, &result.Unknown)
		if err != nil {
			return fmt.Errorf("aggregate project work-item tool-call usage: %w", err)
		}
		return nil
	})
	if err != nil {
		return app.TaskWorkItemToolCallUsage{}, err
	}
	return result, nil
}

var _ app.AgentToolCallUsageStore = (*Store)(nil)
var _ app.TaskWorkItemToolCallUsageReader = (*Store)(nil)
