package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func (s *Store) AdmitAgentToolCall(ctx context.Context, call app.ModelToolCall, recovering bool) (app.AgentToolCallAdmission, error) {
	if call.TaskFence == nil {
		return app.AgentToolCallAdmission{}, domain.InvalidArgument("tool_call_admission", "tool-call admission fence is missing")
	}
	value := *call.TaskFence
	operationKey := app.AgentOperationKey(call.CallID)
	rootSessionID := value.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = value.AgentSessionID
	}
	if ctx == nil || call.CallID == "" || len(call.CallID) > 256 || call.Name == "" || len(call.Name) > 128 ||
		!domain.ValidTaskID(value.TaskID) || !domain.ValidUserID(value.OwnerID) ||
		!domain.ValidUserID(value.InitiatorID) || !agentToolAdmissionIdentifier(value.AgentInstanceID) ||
		!agentToolAdmissionIdentifier(value.AgentSessionID) || !agentToolAdmissionIdentifier(rootSessionID) ||
		value.AgentGeneration < 1 || value.AuthorizationVersion < 1 || value.LeaseVersion < 1 || value.LeaseOwner == "" ||
		len(value.LeaseOwner) > 255 || value.ThroughSequence < 0 || value.EngineVersion == "" || len(value.EngineVersion) > 128 ||
		value.ProfileVersion == "" || len(value.ProfileVersion) > 128 || !validAgentToolOperationKey(operationKey) {
		return app.AgentToolCallAdmission{}, domain.InvalidArgument("tool_call_admission", "tool-call admission fence is invalid")
	}
	fence := app.AgentInstanceFence{TaskID: value.TaskID, OwnerID: value.OwnerID, InitiatorID: value.InitiatorID,
		AgentInstanceID: value.AgentInstanceID, AgentGeneration: value.AgentGeneration, AgentSessionID: rootSessionID,
		LeaseOwner: value.LeaseOwner, LeaseVersion: value.LeaseVersion, AuthorizationVersion: value.AuthorizationVersion,
		EngineVersion: value.EngineVersion, ProfileVersion: value.ProfileVersion}
	var admission app.AgentToolCallAdmission
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		// Recovery may reconcile a provably dispatched call, or a child that
		// already exists under this exact delegate identity. A merely reserved
		// call still needs the same gate as a fresh dispatch.
		reconciling := false
		if recovering {
			var err error
			reconciling, err = taskSubmissionSourceCallWasDispatched(ctx, tx, call, operationKey)
			if err != nil {
				return err
			}
			if !reconciling && call.Name == "dsh_delegate" {
				_, reconciling, err = agentToolCallDurableState(ctx, tx, value, rootSessionID, operationKey, call)
				if err != nil {
					return err
				}
			}
		}
		if !reconciling {
			if err := lockTaskDispatchPrivacyInTx(ctx, tx, value.TaskID, value.OwnerID, value.InitiatorID); err != nil {
				return err
			}
		}
		current, err := lockAuthorizedAgentTask(ctx, tx, fence)
		if err != nil {
			return err
		}
		if current.InstanceID != value.AgentInstanceID || current.Generation != value.AgentGeneration || current.SessionID != rootSessionID ||
			current.InitiatorID != value.InitiatorID || current.EngineVersion != value.EngineVersion || current.ProfileVersion != value.ProfileVersion {
			return domain.NewError(domain.CodeUnauthenticated, "tool-call admission fence changed")
		}
		if err := lockActiveAgentLease(ctx, tx, fence); err != nil {
			return err
		}
		if err := discardStaleTaskAgentToolResourceWaiters(ctx, tx, value); err != nil {
			return err
		}
		sourceRecord, hasTaskSource, err := loadTaskSubmissionSourceByTask(ctx, tx, value.OwnerID, value.TaskID)
		if err != nil {
			return err
		}
		if hasTaskSource {
			sourceTask := task.Task{ID: value.TaskID, OwnerID: value.OwnerID, InitiatorID: current.InitiatorID,
				ProjectID: current.ProjectID, ConversationID: current.ConversationID, HostID: current.HostID,
				ModelID: current.ModelID, WorkspaceID: current.WorkspaceID}
			if err := sourceRecord.Source.AuthorizeToolCall(sourceTask, call); err != nil {
				return err
			}
			if err := lockActiveTaskSubmissionSourceForToolCall(ctx, tx, sourceRecord.Source); err != nil {
				if !recovering {
					return err
				}
				reconcilesExistingCall, checkErr := taskSubmissionSourceCallWasDispatched(ctx, tx, call, operationKey)
				if checkErr != nil {
					return checkErr
				}
				if !reconcilesExistingCall {
					return err
				}
			}
		}
		if value.AgentSessionID != rootSessionID {
			if err := lockAgentChildSessionActor(ctx, tx, fence, value.AgentSessionID); err != nil {
				return err
			}
			cancelling, err := agentSessionCancellationPending(ctx, tx, value.TaskID, value.OwnerID, value.AgentSessionID)
			if err != nil {
				return err
			}
			if cancelling {
				_, durable, err := agentToolCallDurableState(ctx, tx, value, rootSessionID, operationKey, call)
				if err != nil {
					return err
				}
				if !recovering || !durable {
					return domain.NewError(domain.CodeInvalidState, "Agent Session or ancestor cancellation is pending")
				}
			}
		}
		rootThroughSequence, rootBaselineKnown, err := toolCallRootCheckpointThroughSequence(ctx, tx, value, rootSessionID)
		if err != nil {
			return err
		}

		storedMessages, hasStoredSupersession, err := readTaskAgentToolSupersession(ctx, tx, value, operationKey)
		if err != nil {
			return err
		}
		pending, err := pendingTaskAgentSteers(ctx, tx, value.TaskID, value.OwnerID, value.InitiatorID, current.ProjectID, current.ConversationID)
		if err != nil {
			return err
		}
		appliedFence := value
		appliedFence.ThroughSequence = rootThroughSequence
		applied, err := appliedTaskAgentSteersAfterCheckpoint(ctx, tx, appliedFence, rootSessionID, current.CheckpointThrough)
		if err != nil {
			return err
		}
		pending = mergeAgentToolSupersedingMessages(pending, applied)
		if hasStoredSupersession {
			if err := markTaskAgentToolCallNotDispatched(ctx, tx, call, app.AgentToolUsageEvidenceAdmissionRejected); err != nil {
				return err
			}
			admission = app.AgentToolCallAdmission{Status: app.AgentToolCallSuperseded,
				PendingMessages: mergeAgentToolSupersedingMessages(storedMessages, pending)}
			return nil
		}
		if len(pending) == 0 {
			allowRecoveryRebind, allowGateAdvance := false, false
			if recovering {
				_, dispatchedOrTerminal, err := agentToolCallDurableState(ctx, tx, value, rootSessionID, operationKey, call)
				if err != nil {
					return err
				}
				allowRecoveryRebind = dispatchedOrTerminal
				if !allowRecoveryRebind && call.GateResolution != nil && value.AgentSessionID == rootSessionID {
					allowGateAdvance, err = taskGateResolutionMatchesCall(ctx, tx, value, call, operationKey)
					if err != nil {
						return err
					}
					if !allowGateAdvance {
						return domain.NewError(domain.CodeConflict, "parked tool-call decision is no longer active")
					}
				}
			}
			if err := persistTaskAgentToolCallAdmission(ctx, tx, value, operationKey, rootSessionID,
				rootThroughSequence, allowRecoveryRebind, allowGateAdvance); err != nil {
				return err
			}
			if err := reserveTaskAgentToolCallUsage(ctx, tx, call, operationKey); err != nil {
				return err
			}
			admitted, err := acquireTaskAgentToolResourceClaims(ctx, tx, call, operationKey)
			if err != nil {
				return err
			}
			admission = agentToolResourceClaimAdmission(admitted)
			return nil
		}

		prepared, dispatchedOrTerminal, err := agentToolCallDurableState(ctx, tx, value, rootSessionID, operationKey, call)
		if err != nil {
			return err
		}
		if dispatchedOrTerminal {
			if err := persistTaskAgentToolCallAdmission(ctx, tx, value, operationKey, rootSessionID,
				rootThroughSequence, recovering, false); err != nil {
				return err
			}
			if err := reserveTaskAgentToolCallUsage(ctx, tx, call, operationKey); err != nil {
				return err
			}
			admitted, err := acquireTaskAgentToolResourceClaims(ctx, tx, call, operationKey)
			if err != nil {
				return err
			}
			admission = agentToolResourceClaimAdmission(admitted)
			return nil
		}
		if value.AgentSessionID != rootSessionID && !rootBaselineKnown && len(applied) != 0 {
			// Historical child sessions have no trustworthy mapping from their
			// local checkpoint sequence to the root DSH checkpoint. Persist the
			// conservative fence so any operation final gate also sees the applied
			// steer, then stop this child once instead of repeatedly superseding
			// fresh call IDs forever.
			if err := persistTaskAgentToolCallAdmission(ctx, tx, value, operationKey, rootSessionID,
				rootThroughSequence, false, false); err != nil {
				return err
			}
			if err := markTaskAgentToolCallNotDispatched(ctx, tx, call, app.AgentToolUsageEvidenceAdmissionRejected); err != nil {
				return err
			}
			admission = app.AgentToolCallAdmission{Status: app.AgentToolCallBaselineUnverifiable,
				Reason: "This delegated Agent session predates checkpoint fencing and cannot safely continue after newer user input."}
			return nil
		}
		if err := persistTaskAgentToolSupersession(ctx, tx, value.TaskID, value.OwnerID, operationKey, pending); err != nil {
			return err
		}
		if prepared {
			if err := failPreparedAgentToolOperations(ctx, tx, value.TaskID, value.OwnerID, operationKey); err != nil {
				return err
			}
		}
		if err := markTaskAgentToolCallNotDispatched(ctx, tx, call, app.AgentToolUsageEvidenceAdmissionRejected); err != nil {
			return err
		}
		admission = app.AgentToolCallAdmission{Status: app.AgentToolCallSuperseded, PendingMessages: pending}
		return nil
	})
	return admission, err
}

// Share-lock the conversation before Task row locks so a newly dispatched
// model/tool call cannot race a privacy revocation. Only the exact Task's
// persisted inherited context (or its own block fact) can block that Task.
// NOWAIT avoids reverse-order deadlocks with callers holding Workspace locks.
func lockTaskConversationPrivacyInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID, actorID string) (bool, error) {
	if _, err := lockTaskInitiatorInTx(ctx, tx, taskID, ownerID, actorID); err != nil {
		return false, err
	}
	var conversationID string
	err := tx.QueryRow(ctx, `SELECT c.id FROM tasks t JOIN conversations c ON c.id=t.conversation_id AND c.owner_id=t.owner_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.initiator_id=$3 FOR SHARE OF c NOWAIT`, taskID, ownerID, actorID).Scan(&conversationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, domain.NewError(domain.CodeUnauthenticated, "task conversation is unavailable")
	}
	var postgresErr *pgconn.PgError
	if errors.As(err, &postgresErr) && postgresErr.Code == "55P03" {
		return false, domain.NewError(domain.CodeConflict, "task conversation is being updated")
	}
	if err != nil {
		return false, fmt.Errorf("lock task conversation for dispatch: %w", err)
	}
	reason, err := taskConversationDeliveryBlockedReason(ctx, tx, taskID, ownerID)
	return reason != "", err
}

func lockTaskDispatchPrivacyInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID, actorID string) error {
	blocked, err := lockTaskConversationPrivacyInTx(ctx, tx, taskID, ownerID, actorID)
	if err != nil {
		return err
	}
	if blocked {
		return domain.NewError(domain.CodeConflict, "task conversation requires a fresh conversation before further work")
	}
	return nil
}

type taskAgentToolResourceClaimRow struct {
	OperationKey  string
	RequestDigest []byte
	TaskRevision  int64
	SessionID     string
	InstanceID    string
	Generation    int64
	LeaseVersion  int64
	State         string
	UsageState    string
	Claims        []app.AgentToolResourceClaim
	WaitOrder     int64
}

func agentToolResourceClaimAdmission(admitted bool) app.AgentToolCallAdmission {
	if admitted {
		return app.AgentToolCallAdmission{Status: app.AgentToolCallAdmitted}
	}
	return app.AgentToolCallAdmission{Status: app.AgentToolCallQueued,
		Reason: "This tool call is queued behind an operation using the same resource."}
}

// discardStaleTaskAgentToolResourceWaiters removes only queued calls that are
// still provably reserved and belong to an obsolete Worker fence. A waiter has
// never been dispatched; active claims remain until receipt-based reconciliation.
func discardStaleTaskAgentToolResourceWaiters(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence) error {
	rows, err := tx.Query(ctx, `SELECT c.operation_key FROM task_agent_tool_resource_claims c
JOIN task_agent_tool_call_usage u ON u.task_id=c.task_id AND u.owner_id=c.owner_id AND u.operation_key=c.operation_key
WHERE c.task_id=$1 AND c.owner_id=$2 AND c.state='waiting' AND u.state='reserved'
  AND (c.agent_instance_id<>$3 OR c.agent_generation<>$4 OR c.lease_version<>$5)
ORDER BY c.wait_order FOR UPDATE OF c,u`, value.TaskID, value.OwnerID, value.AgentInstanceID,
		value.AgentGeneration, value.LeaseVersion)
	if err != nil {
		return fmt.Errorf("find stale Task tool resource waiters: %w", err)
	}
	operationKeys := make([]string, 0)
	for rows.Next() {
		var operationKey string
		if err := rows.Scan(&operationKey); err != nil {
			rows.Close()
			return fmt.Errorf("read stale Task tool resource waiter: %w", err)
		}
		operationKeys = append(operationKeys, operationKey)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate stale Task tool resource waiters: %w", err)
	}
	rows.Close()
	for _, operationKey := range operationKeys {
		if _, err := transitionTaskAgentToolCallUsage(ctx, tx, value.TaskID, value.OwnerID, operationKey,
			string(app.AgentToolCallUsageReserved), app.AgentToolCallUsageNotDispatched,
			app.AgentToolUsageEvidenceAdmissionRejected); err != nil {
			return fmt.Errorf("release stale queued Task tool usage: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM task_agent_tool_call_admissions
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, value.TaskID, value.OwnerID, operationKey); err != nil {
			return fmt.Errorf("clear stale queued Task tool admission: %w", err)
		}
	}
	return nil
}

// acquireTaskAgentToolResourceClaims runs after the Task row and usage row are
// locked. The row lock serializes decisions across Portal instances; the claim
// remains durable until a known operation outcome releases it.
func acquireTaskAgentToolResourceClaims(ctx context.Context, tx pgx.Tx, call app.ModelToolCall, operationKey string) (bool, error) {
	if call.TaskFence == nil {
		return false, domain.InvalidArgument("resource_claims", "tool-call resource claim fence is missing")
	}
	value := *call.TaskFence
	var requested []app.AgentToolResourceClaim
	if call.ResourceClaims == nil || *call.ResourceClaims == nil {
		// A missing server-derived scope is an unknown write target. Fail closed
		// by serializing it against every operation in this Task.
		requested = []app.AgentToolResourceClaim{{Kind: "task", ResourceID: value.TaskID}}
	} else {
		requested = *call.ResourceClaims
	}
	canonical, err := app.CanonicalAgentToolResourceClaims(value.TaskID, requested)
	if err != nil {
		return false, err
	}
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		return false, domain.InvalidArgument("resource_claims", "tool-call resource claim request is invalid")
	}
	claimsJSON, err := json.Marshal(canonical)
	if err != nil {
		return false, fmt.Errorf("encode Task tool resource claims: %w", err)
	}
	var usageState string
	if err := tx.QueryRow(ctx, `SELECT state FROM task_agent_tool_call_usage
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 FOR UPDATE`, value.TaskID, value.OwnerID, operationKey).Scan(&usageState); err != nil {
		return false, fmt.Errorf("read Task tool usage before resource claim: %w", err)
	}
	if usageState == string(app.AgentToolCallUsageSettled) {
		// A terminal receipt is reconciliation only; do not reacquire a resource
		// while the Broker returns the already persisted result.
		if _, err := tx.Exec(ctx, `DELETE FROM task_agent_tool_resource_claims
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, value.TaskID, value.OwnerID, operationKey); err != nil {
			return false, fmt.Errorf("release terminal Task tool resource claim: %w", err)
		}
		return true, nil
	}

	rows, err := tx.Query(ctx, `SELECT c.operation_key,c.request_digest,c.task_revision,c.agent_session_id,
c.agent_instance_id,c.agent_generation,c.lease_version,c.state,c.claims,c.wait_order,u.state
FROM task_agent_tool_resource_claims c
JOIN task_agent_tool_call_usage u ON u.task_id=c.task_id AND u.owner_id=c.owner_id AND u.operation_key=c.operation_key
WHERE c.task_id=$1 AND c.owner_id=$2
ORDER BY c.wait_order,c.operation_key FOR UPDATE OF c,u`, value.TaskID, value.OwnerID)
	if err != nil {
		return false, fmt.Errorf("lock Task tool resource claims: %w", err)
	}
	claimsRows := make([]taskAgentToolResourceClaimRow, 0)
	for rows.Next() {
		var row taskAgentToolResourceClaimRow
		var storedClaims []byte
		if err := rows.Scan(&row.OperationKey, &row.RequestDigest, &row.TaskRevision, &row.SessionID,
			&row.InstanceID, &row.Generation, &row.LeaseVersion, &row.State, &storedClaims, &row.WaitOrder, &row.UsageState); err != nil {
			rows.Close()
			return false, fmt.Errorf("read Task tool resource claim: %w", err)
		}
		if (row.State != "active" && row.State != "waiting") || json.Unmarshal(storedClaims, &row.Claims) != nil {
			rows.Close()
			return false, errors.New("stored Task tool resource claim is invalid")
		}
		row.Claims, err = app.CanonicalAgentToolResourceClaims(value.TaskID, row.Claims)
		if err != nil {
			rows.Close()
			return false, fmt.Errorf("validate stored Task tool resource claim: %w", err)
		}
		claimsRows = append(claimsRows, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("iterate Task tool resource claims: %w", err)
	}
	rows.Close()

	var own *taskAgentToolResourceClaimRow
	for index := range claimsRows {
		if claimsRows[index].OperationKey == operationKey {
			own = &claimsRows[index]
			break
		}
	}
	if own != nil {
		if !bytesEqualToolUsageDigest(own.RequestDigest, digest[:]) || own.TaskRevision != value.TaskRevision ||
			own.SessionID != value.AgentSessionID || !taskAgentResourceClaimReplayMatches(own.Claims, canonical, value.TaskID) {
			return false, domain.NewError(domain.CodeIdempotencyConflict, "tool-call resource claim was replayed with different identity or scope")
		}
		if own.State == "active" {
			return true, nil
		}
		if usageState != string(app.AgentToolCallUsageReserved) || own.InstanceID != value.AgentInstanceID ||
			own.Generation != value.AgentGeneration || own.LeaseVersion != value.LeaseVersion {
			return false, domain.NewError(domain.CodeConflict, "queued tool-call resource claim belongs to a stale Worker fence")
		}
		// Preserve a migrated Task-wide claim when the current trusted definition
		// derives a narrower scope. Never rewrite persisted scope during replay.
		if taskAgentLegacyTaskWideClaim(own.Claims, value.TaskID) {
			canonical = own.Claims
			claimsJSON, err = json.Marshal(canonical)
			if err != nil {
				return false, fmt.Errorf("encode legacy Task tool resource claim: %w", err)
			}
		}
	}
	if len(canonical) == 0 && own == nil {
		// An explicitly empty claim list is a server-verified read-only call.
		return true, nil
	}

	blocked := false
	for _, row := range claimsRows {
		if row.OperationKey == operationKey || !agentToolResourceClaimSetsConflict(canonical, row.Claims) {
			continue
		}
		if row.State == "active" && row.UsageState == string(app.AgentToolCallUsageUnknown) {
			return false, domain.NewError(domain.CodeConflict,
				"a conflicting operation has an unknown outcome and must be reconciled before this resource can be used")
		}
		if row.State == "active" || own == nil || row.WaitOrder < own.WaitOrder {
			blocked = true
		}
	}
	if blocked {
		if own == nil {
			_, err := tx.Exec(ctx, `INSERT INTO task_agent_tool_resource_claims
(task_id,owner_id,operation_key,request_digest,task_revision,agent_session_id,agent_instance_id,agent_generation,lease_version,state,claims)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'waiting',$10)`, value.TaskID, value.OwnerID, operationKey, digest[:], value.TaskRevision,
				value.AgentSessionID, value.AgentInstanceID, value.AgentGeneration, value.LeaseVersion, claimsJSON)
			if err != nil {
				return false, fmt.Errorf("queue Task tool resource claim: %w", err)
			}
		}
		return false, nil
	}
	if own == nil {
		_, err := tx.Exec(ctx, `INSERT INTO task_agent_tool_resource_claims
(task_id,owner_id,operation_key,request_digest,task_revision,agent_session_id,agent_instance_id,agent_generation,lease_version,state,claims)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'active',$10)`, value.TaskID, value.OwnerID, operationKey, digest[:], value.TaskRevision,
			value.AgentSessionID, value.AgentInstanceID, value.AgentGeneration, value.LeaseVersion, claimsJSON)
		if err != nil {
			return false, fmt.Errorf("acquire Task tool resource claim: %w", err)
		}
		return true, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE task_agent_tool_resource_claims
SET state='active',updated_at=clock_timestamp(),agent_instance_id=$4,agent_generation=$5,lease_version=$6
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND state='waiting'`,
		value.TaskID, value.OwnerID, operationKey, value.AgentInstanceID, value.AgentGeneration, value.LeaseVersion); err != nil {
		return false, fmt.Errorf("acquire queued Task tool resource claim: %w", err)
	}
	return true, nil
}

func taskAgentResourceClaimReplayMatches(stored, requested []app.AgentToolResourceClaim, taskID string) bool {
	if sameTaskAgentToolResourceClaims(stored, requested) {
		return true
	}
	return taskAgentLegacyTaskWideClaim(stored, taskID) && agentToolResourceClaimSetIsCoveredBy(stored, requested)
}

func taskAgentLegacyTaskWideClaim(claims []app.AgentToolResourceClaim, taskID string) bool {
	return len(claims) == 1 && claims[0] == (app.AgentToolResourceClaim{Kind: "task", ResourceID: taskID})
}

func agentToolResourceClaimSetIsCoveredBy(broad, narrow []app.AgentToolResourceClaim) bool {
	for _, claim := range narrow {
		covered := false
		for _, candidate := range broad {
			if candidate.Kind == "task" || candidate == claim || candidate.Kind == "workspace" &&
				claim.Kind == "workspace_path" && candidate.ResourceID == claim.ResourceID {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func sameTaskAgentToolResourceClaims(left, right []app.AgentToolResourceClaim) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func agentToolResourceClaimSetsConflict(left, right []app.AgentToolResourceClaim) bool {
	for _, leftClaim := range left {
		for _, rightClaim := range right {
			if app.AgentToolResourceClaimsConflict(leftClaim, rightClaim) {
				return true
			}
		}
	}
	return false
}

func taskGateResolutionMatchesCall(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence, call app.ModelToolCall, operationKey string) (bool, error) {
	gate := call.GateResolution
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil || !domain.ValidPendingRequestID(gate.RequestID) || gate.RequestVersion < 1 ||
		!domain.ValidStepID(gate.StepID) || gate.TaskRevision < 0 || gate.TaskRevision != value.TaskRevision ||
		gate.CallID != call.CallID || gate.ToolName != call.Name || !bytes.Equal(gate.RequestHash, digest[:]) ||
		gate.OperationKey != operationKey {
		return false, domain.InvalidArgument("tool_call_admission", "parked tool-call recovery binding is invalid")
	}
	var pinned bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM task_steps step JOIN tasks t ON t.id=step.task_id
  WHERE step.task_id=$1 AND t.owner_id=$2 AND t.current_revision=$3 AND t.desired_revision=$3
    AND step.id=$4 AND step.agent_session_id=$5 AND step.task_revision=$3 AND step.status='waiting_user'
    AND step.tool_call_key=$6 AND step.tool_name=$7 AND step.request_digest=$8
    AND (
      ($13='approval' AND EXISTS (
        SELECT 1 FROM task_pending_requests p
        WHERE p.task_id=step.task_id AND p.blocked_step_id=step.id AND p.id=$9 AND p.version=$10
          AND p.task_revision=$3 AND p.wait_scope='step' AND p.call_id=$6 AND p.blocked_step_tool_name=$7
          AND p.blocked_step_request_digest=$8 AND p.operation_key=$11 AND p.operation_id=$12
          AND p.status IN ('approved','rejected','expired') AND p.resolution_ack_at IS NULL
      )) OR ($13='clarification' AND EXISTS (
        SELECT 1 FROM task_clarification_requests c
        WHERE c.task_id=step.task_id AND c.blocked_step_id=step.id AND c.id=$9 AND c.version=$10
          AND c.task_revision=$3 AND c.wait_scope='step' AND c.call_id=$6 AND c.tool_name=$7
          AND c.request_hash=$8 AND c.operation_key=$11 AND c.operation_id=$12
          AND c.status='answered' AND c.resolution_ack_at IS NULL
      ))
    )
)`, value.TaskID, value.OwnerID, gate.TaskRevision, gate.StepID, value.AgentSessionID, call.CallID,
		call.Name, digest[:], gate.RequestID, gate.RequestVersion, operationKey, gate.OperationID, gate.RequestKind).Scan(&pinned); err != nil {
		return false, fmt.Errorf("verify parked tool-call recovery binding: %w", err)
	}
	return pinned, nil
}

func agentSessionCancellationPending(ctx context.Context, tx pgx.Tx, taskID, ownerID, sessionID string) (bool, error) {
	var cancelling bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE lineage(session_id,parent_session_id,cancel_requested_at,path) AS (
 SELECT session_id,parent_session_id,cancel_requested_at,ARRAY[session_id] FROM task_agent_sessions
 WHERE task_id=$1 AND owner_id=$2 AND session_id=$3
 UNION ALL
 SELECT p.session_id,p.parent_session_id,p.cancel_requested_at,l.path || p.session_id
 FROM task_agent_sessions p JOIN lineage l ON p.session_id=l.parent_session_id
 WHERE p.task_id=$1 AND p.owner_id=$2 AND NOT p.session_id=ANY(l.path)
)
SELECT EXISTS(SELECT 1 FROM lineage WHERE cancel_requested_at IS NOT NULL)`, taskID, ownerID, sessionID).Scan(&cancelling)
	if err != nil {
		return false, fmt.Errorf("read Agent Session cancellation ancestry: %w", err)
	}
	return cancelling, nil
}

func agentToolCallDurableState(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence, rootSessionID, operationKey string,
	call app.ModelToolCall) (bool, bool, error) {
	prepared, durable, err := agentToolOperationLedgerState(ctx, tx, value.TaskID, value.OwnerID, operationKey)
	if err != nil {
		return false, false, err
	}
	if call.Name == "morde_workspace_read_range" && !durable {
		// This bounded read and its no-dispatch denial settle as Task Steps.
		// They have no external operation ledger to rebind on recovery.
		durable, err = workspaceRangeReadWasSettled(ctx, tx, value, rootSessionID, call)
		if err != nil {
			return false, false, err
		}
	}
	if call.Name == "morde_task_plan_update" && !durable && value.AgentSessionID == rootSessionID {
		durable, err = taskPlanUpdateCallWasSettled(ctx, tx, value, rootSessionID, operationKey, call)
		if err != nil {
			return false, false, err
		}
	}
	if call.Name == "dsh_delegate" {
		digest, err := agentDelegateRequestHash(call.Arguments)
		if err != nil {
			return false, false, domain.NewError(domain.CodeInvalidState, "delegated Agent call arguments are invalid")
		}
		rows, err := tx.Query(ctx, `SELECT spawn_key,request_hash FROM task_agent_sessions
WHERE task_id=$1 AND owner_id=$2 AND parent_session_id=$3 AND task_revision=$4`, value.TaskID, value.OwnerID, value.AgentSessionID, value.TaskRevision)
		if err != nil {
			return false, false, fmt.Errorf("read durable delegated Agent session: %w", err)
		}
		for rows.Next() {
			var spawnKey string
			var requestHash []byte
			if err := rows.Scan(&spawnKey, &requestHash); err != nil {
				rows.Close()
				return false, false, fmt.Errorf("scan durable delegated Agent session: %w", err)
			}
			if value.AgentSessionID != rootSessionID {
				spawnKey = app.AgentSessionToolCallID(value.TaskID, value.AgentSessionID, spawnKey)
			}
			if spawnKey != call.CallID {
				continue
			}
			if !bytes.Equal(digest[:], requestHash) {
				rows.Close()
				return false, false, domain.NewError(domain.CodeIdempotencyConflict, "delegated Agent call changed its arguments")
			}
			durable = true
			break
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return false, false, fmt.Errorf("iterate durable delegated Agent sessions: %w", err)
		}
		rows.Close()
	}
	if call.Name == "dsh_job_cancel" {
		var arguments struct {
			JobID string `json:"job_id"`
		}
		if json.Unmarshal([]byte(call.Arguments), &arguments) == nil && arguments.JobID != "" {
			var durableSessionID string
			lookupErr := tx.QueryRow(ctx, `SELECT session_id FROM task_agent_child_cancel_operations
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, value.TaskID, value.OwnerID, operationKey).Scan(&durableSessionID)
			if lookupErr != nil && !errors.Is(lookupErr, pgx.ErrNoRows) {
				return false, false, fmt.Errorf("read durable delegated Agent cancellation: %w", lookupErr)
			}
			if lookupErr == nil {
				if durableSessionID != arguments.JobID {
					return false, false, domain.NewError(domain.CodeIdempotencyConflict, "background job cancel call was reused for a different job")
				}
				durable = true
			}
		}
	}
	return prepared, durable, nil
}

// Child creation stores the ordinary delegate payload together with optional
// plan selectors in a structured hash. Reconstruct that same identity for
// admission recovery; a changed step, revision or business argument cannot
// reuse the prior child.
func agentDelegateRequestHash(arguments string) ([32]byte, error) {
	var fields map[string]json.RawMessage
	if len(arguments) == 0 || len(arguments) > 64<<10 || json.Unmarshal([]byte(arguments), &fields) != nil || fields == nil {
		return [32]byte{}, errors.New("delegation arguments are invalid")
	}
	stepRaw, hasStep := fields["morde_plan_step_id"]
	revisionRaw, hasRevision := fields["morde_plan_revision"]
	if !hasStep && !hasRevision {
		return sha256.Sum256([]byte(arguments)), nil
	}
	var stepID string
	var planRevision int64
	if !hasStep || !hasRevision || json.Unmarshal(stepRaw, &stepID) != nil || json.Unmarshal(revisionRaw, &planRevision) != nil ||
		stepID == "" || planRevision < 1 {
		return [32]byte{}, errors.New("delegation plan identity is invalid")
	}
	delete(fields, "morde_plan_step_id")
	delete(fields, "morde_plan_revision")
	business, err := json.Marshal(fields)
	if err != nil {
		return [32]byte{}, err
	}
	identity, err := json.Marshal(struct {
		Arguments    json.RawMessage `json:"arguments"`
		PlanStepID   string          `json:"morde_plan_step_id"`
		PlanRevision int64           `json:"morde_plan_revision"`
	}{Arguments: business, PlanStepID: stepID, PlanRevision: planRevision})
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(identity), nil
}

// A plan update is a local, persisted operation with its own exact receipt,
// not a generic indication that an arbitrary tool was safe to replay. Only
// the original successful call in this unchanged Task/plan may advance a
// root admission after a proven stop and replacement Agent generation.
func taskPlanUpdateCallWasSettled(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence,
	rootSessionID, operationKey string, call app.ModelToolCall) (bool, error) {
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		return false, err
	}
	var payload []byte
	var oldInstance string
	var oldGeneration, oldThrough int64
	err = tx.QueryRow(ctx, `SELECT event.payload,admission.agent_instance_id,admission.agent_generation,admission.through_sequence
FROM task_agent_tool_call_admissions admission
JOIN task_agent_tool_call_usage usage ON usage.task_id=admission.task_id AND usage.owner_id=admission.owner_id
 AND usage.operation_key=admission.operation_key
JOIN tasks t ON t.id=admission.task_id AND t.owner_id=admission.owner_id
JOIN task_events event ON event.task_id=t.id AND event.event_type='task.plan'
JOIN task_steps step ON step.task_id=t.id AND step.id=event.payload->>'step_id'
JOIN task_agent_checkpoints checkpoint ON checkpoint.task_id=t.id AND checkpoint.owner_id=t.owner_id
 AND checkpoint.agent_session_id=$3 AND checkpoint.agent_root_session_id=$3
 AND checkpoint.through_seq=t.checkpoint_through_seq AND checkpoint.digest=t.checkpoint_digest
WHERE admission.task_id=$1 AND admission.owner_id=$2 AND admission.operation_key=$4
 AND admission.root_session_id=$3 AND admission.call_session_id=$3 AND admission.agent_generation<$5
 AND admission.through_sequence<=$6 AND admission.root_through_sequence=admission.through_sequence
 AND usage.task_revision=$7 AND usage.agent_session_id=$3 AND usage.request_digest=$8 AND usage.state='settled'
 AND t.current_revision=$7 AND t.desired_revision=$7 AND t.checkpoint_through_seq=$6
 AND checkpoint.auth_version=$9 AND checkpoint.engine_version=$10 AND checkpoint.profile_version=$11
 AND event.payload #>> '{detail,tool}'='morde_task_plan_update' AND event.payload #>> '{detail,call_id}'=$12
 AND event.payload #>> '{detail,agent_session_id}'=$3 AND event.payload #>> '{detail,authorization_version}'=$9::text
 AND event.payload #>> '{plan,task_revision}'=$7::text AND event.payload->>'sequence'=step.sequence::text
 AND step.agent_session_id=$3 AND step.task_revision=$7 AND step.tool_call_key=$12
 AND step.tool_name='morde_task_plan_update' AND step.request_digest=$8 AND step.status='succeeded'
ORDER BY event.sequence LIMIT 1`, value.TaskID, value.OwnerID, rootSessionID, operationKey, value.AgentGeneration,
		value.ThroughSequence, value.TaskRevision, digest[:], value.AuthorizationVersion, value.EngineVersion, value.ProfileVersion,
		call.CallID).Scan(&payload, &oldInstance, &oldGeneration, &oldThrough)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find persisted task plan recovery receipt: %w", err)
	}
	old, err := lockAgentInstance(ctx, tx, value.TaskID, value.OwnerID, oldGeneration)
	if err != nil {
		return false, err
	}
	if old.State != "stopped" || !validAgentStopEvidence(old) || old.Fence.AgentInstanceID != oldInstance ||
		old.Fence.AgentSessionID != rootSessionID || old.Fence.AuthorizationVersion != value.AuthorizationVersion ||
		old.Fence.EngineVersion != value.EngineVersion || old.Fence.ProfileVersion != value.ProfileVersion || oldThrough > value.ThroughSequence {
		return false, nil
	}
	plan, err := app.ReadCloudDSHTaskPlanReceipt(payload, value.TaskID, value.OwnerID, rootSessionID, call.CallID)
	if err != nil || plan.TaskRevision != value.TaskRevision {
		return false, nil
	}
	current, err := latestTaskPlan(ctx, tx, value.TaskID, value.TaskRevision)
	if err != nil {
		return false, err
	}
	return current != nil && reflect.DeepEqual(*current, plan), nil
}

func agentToolAdmissionIdentifier(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') && char != '_' && char != '-' {
			return false
		}
	}
	return true
}

func validAgentToolOperationKey(value string) bool {
	if len(value) != len("agent:")+sha256.Size*2 || !strings.HasPrefix(value, "agent:") {
		return false
	}
	decoded, err := hex.DecodeString(strings.TrimPrefix(value, "agent:"))
	return err == nil && len(decoded) == sha256.Size
}

func pendingTaskAgentSteers(ctx context.Context, tx pgx.Tx, taskID, ownerID, initiatorID, projectID, conversationID string) ([]app.AgentConversationMessage, error) {
	return pendingTaskAgentMessages(ctx, tx, taskID, ownerID, initiatorID, projectID, conversationID, true)
}

func pendingTaskAgentInputMessages(ctx context.Context, tx pgx.Tx, taskID, ownerID, initiatorID, projectID, conversationID string) ([]app.AgentConversationMessage, error) {
	return pendingTaskAgentMessages(ctx, tx, taskID, ownerID, initiatorID, projectID, conversationID, false)
}

func pendingTaskAgentMessages(ctx context.Context, tx pgx.Tx, taskID, ownerID, initiatorID, projectID, conversationID string, steersOnly bool) ([]app.AgentConversationMessage, error) {
	modePredicate := "delivery_mode IN ('steer','followup')"
	if steersOnly {
		modePredicate = "delivery_mode='steer'"
	}
	rows, err := tx.Query(ctx, `SELECT id,content,sequence,delivery_mode FROM conversation_messages
WHERE task_id=$1 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND role='user'
	 AND source_kind<>'task_result_review' AND delivery_status='pending' AND `+modePredicate+`
ORDER BY sequence`, taskID, ownerID, initiatorID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("read pending Task inputs for tool admission: %w", err)
	}
	messageValues := make([]app.AgentConversationMessage, 0, 4)
	for rows.Next() {
		var message app.AgentConversationMessage
		var mode string
		if err := rows.Scan(&message.ID, &message.Content, &message.Sequence, &mode); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan pending Task input for tool admission: %w", err)
		}
		message.Mode = app.AgentMessageDeliveryMode(mode)
		messageValues = append(messageValues, message)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read pending Task inputs for tool admission: %w", err)
	}
	rows.Close()
	serviceInstanceID, err := serviceInstanceIDInTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	for index := range messageValues {
		message := &messageValues[index]
		if projectID != "" {
			message.AttachmentIDs, err = loadProjectCheckpointAttachmentIDs(ctx, tx, serviceInstanceID, projectID,
				ownerID, initiatorID, conversationID, message.ID)
		} else {
			message.AttachmentIDs, err = loadConversationMessageAttachmentIDs(ctx, tx, serviceInstanceID, ownerID, conversationID, message.ID)
		}
		if err != nil {
			return nil, fmt.Errorf("load pending Task input attachments for tool admission: %w", err)
		}
	}
	return messageValues, nil
}

func pendingTaskAgentSteersForLockedTask(ctx context.Context, tx pgx.Tx, taskID, ownerID string) ([]app.AgentConversationMessage, error) {
	var initiatorID, projectID, conversationID string
	if err := tx.QueryRow(ctx, `SELECT initiator_id,COALESCE(project_id,''),conversation_id FROM tasks
WHERE id=$1 AND owner_id=$2`, taskID, ownerID).Scan(&initiatorID, &projectID, &conversationID); err != nil {
		return nil, fmt.Errorf("read Task scope for pending steer gate: %w", err)
	}
	return pendingTaskAgentSteers(ctx, tx, taskID, ownerID, initiatorID, projectID, conversationID)
}

func pendingTaskAgentToolMessagesForOperation(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey string) ([]app.AgentConversationMessage, error) {
	pending, err := pendingTaskAgentSteersForLockedTask(ctx, tx, taskID, ownerID)
	if err != nil {
		return nil, err
	}
	var initiatorID, taskRootSessionID, admissionRootSessionID, callSessionID string
	var throughSequence, rootThroughSequence int64
	err = tx.QueryRow(ctx, `SELECT task.initiator_id,task.agent_session_id,admission.root_session_id,
admission.call_session_id,admission.through_sequence,admission.root_through_sequence
FROM task_agent_tool_call_admissions admission
JOIN tasks task ON task.id=admission.task_id AND task.owner_id=admission.owner_id
WHERE admission.task_id=$1 AND admission.owner_id=$2 AND admission.operation_key=$3`,
		taskID, ownerID, operationKey).Scan(&initiatorID, &taskRootSessionID, &admissionRootSessionID,
		&callSessionID, &throughSequence, &rootThroughSequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return pending, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Task tool-call admission fence before dispatch: %w", err)
	}
	if taskRootSessionID == "" || admissionRootSessionID != taskRootSessionID || callSessionID == "" ||
		throughSequence < 0 || rootThroughSequence < -1 || callSessionID == admissionRootSessionID && throughSequence != rootThroughSequence {
		return nil, domain.NewError(domain.CodeUnauthenticated, "tool-call admission root fence changed")
	}
	if callSessionID != admissionRootSessionID {
		cancelling, err := agentSessionCancellationPending(ctx, tx, taskID, ownerID, callSessionID)
		if err != nil {
			return nil, err
		}
		if cancelling {
			return nil, domain.NewError(domain.CodeInvalidState, "Agent Session or ancestor cancellation is pending")
		}
		var persistedRootThrough int64
		if err := tx.QueryRow(ctx, `SELECT root_checkpoint_through_seq FROM task_agent_sessions
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 AND parent_session_id IS NOT NULL`, taskID, ownerID, callSessionID).
			Scan(&persistedRootThrough); err != nil {
			return nil, domain.NewError(domain.CodeUnauthenticated, "tool-call child session root fence is unavailable")
		}
		if persistedRootThrough != rootThroughSequence {
			return nil, domain.NewError(domain.CodeUnauthenticated, "tool-call child session root fence changed")
		}
	}
	fence := app.ModelTaskFence{TaskID: taskID, OwnerID: ownerID, InitiatorID: initiatorID,
		AgentSessionID: admissionRootSessionID, AgentRootSessionID: admissionRootSessionID, ThroughSequence: rootThroughSequence}
	var currentThrough int64
	if err := tx.QueryRow(ctx, `SELECT checkpoint_through_seq FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).Scan(&currentThrough); err != nil {
		return nil, fmt.Errorf("read current Task checkpoint before tool dispatch: %w", err)
	}
	applied, err := appliedTaskAgentSteersAfterCheckpoint(ctx, tx, fence, admissionRootSessionID, currentThrough)
	if err != nil {
		return nil, err
	}
	return mergeAgentToolSupersedingMessages(pending, applied), nil
}

func appliedTaskAgentSteersAfterCheckpoint(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence,
	rootSessionID string, currentCheckpointThrough int64) ([]app.AgentConversationMessage, error) {
	if value.ThroughSequence < -1 || currentCheckpointThrough <= value.ThroughSequence || rootSessionID == "" {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT message.id FROM conversation_messages message
JOIN task_agent_message_deliveries delivery ON delivery.message_id=message.id
WHERE message.task_id=$1 AND message.owner_id=$2 AND message.actor_id=$3 AND message.role='user'
  AND message.source_kind<>'task_result_review' AND message.delivery_status='applied' AND message.delivery_mode='steer'
  AND delivery.task_id=$1 AND delivery.owner_id=$2 AND delivery.initiator_id=$3
  AND delivery.session_id=$4 AND delivery.mode='steer'
  AND delivery.claimed_checkpoint_through_seq>$5
ORDER BY message.sequence,message.id`, value.TaskID, value.OwnerID, value.InitiatorID, rootSessionID, value.ThroughSequence)
	if err != nil {
		return nil, fmt.Errorf("read applied Task steers after tool-call checkpoint: %w", err)
	}
	ids := make([]string, 0, 4)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan applied Task steer after tool-call checkpoint: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read applied Task steers after tool-call checkpoint: %w", err)
	}
	rows.Close()
	if len(ids) == 0 {
		return nil, nil
	}
	return loadTaskAgentToolMessagesByIDs(ctx, tx, value, ids, true)
}

func toolCallRootCheckpointThroughSequence(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence, rootSessionID string) (int64, bool, error) {
	if value.AgentSessionID == rootSessionID {
		return value.ThroughSequence, true, nil
	}
	var rootThroughSequence int64
	var baselineKnown bool
	if err := tx.QueryRow(ctx, `SELECT root_checkpoint_through_seq,root_checkpoint_baseline_known FROM task_agent_sessions
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 AND parent_session_id IS NOT NULL`,
		value.TaskID, value.OwnerID, value.AgentSessionID).Scan(&rootThroughSequence, &baselineKnown); err != nil {
		return 0, false, fmt.Errorf("read child Agent root checkpoint baseline: %w", err)
	}
	if rootThroughSequence < -1 {
		return 0, false, domain.NewError(domain.CodeInvalidState, "child Agent root checkpoint baseline is invalid")
	}
	return rootThroughSequence, baselineKnown, nil
}

func persistTaskAgentToolCallAdmission(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence,
	operationKey, rootSessionID string, rootThroughSequence int64, allowRecoveryRebind, allowGateAdvance bool) error {
	_, err := tx.Exec(ctx, `INSERT INTO task_agent_tool_call_admissions
	(task_id,owner_id,operation_key,agent_instance_id,agent_generation,root_session_id,call_session_id,through_sequence,root_through_sequence)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (task_id,operation_key) DO NOTHING`,
		value.TaskID, value.OwnerID, operationKey, value.AgentInstanceID, value.AgentGeneration,
		rootSessionID, value.AgentSessionID, value.ThroughSequence, rootThroughSequence)
	if err != nil {
		return fmt.Errorf("persist Task tool-call admission fence: %w", err)
	}
	var storedInstance, storedRoot, storedSession string
	var storedGeneration, storedThrough int64
	var storedRootThroughSequence int64
	if err := tx.QueryRow(ctx, `SELECT agent_instance_id,agent_generation,root_session_id,call_session_id,through_sequence,root_through_sequence
FROM task_agent_tool_call_admissions WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 FOR UPDATE`,
		value.TaskID, value.OwnerID, operationKey).Scan(&storedInstance, &storedGeneration, &storedRoot, &storedSession, &storedThrough, &storedRootThroughSequence); err != nil {
		return fmt.Errorf("read persisted Task tool-call admission fence: %w", err)
	}
	checkpointChanged := storedThrough != value.ThroughSequence || storedRootThroughSequence != rootThroughSequence
	recoveryRebind := allowRecoveryRebind && storedGeneration < value.AgentGeneration
	if allowGateAdvance && value.ThroughSequence >= storedThrough && rootThroughSequence >= storedRootThroughSequence {
		recoveryRebind = true
	}
	if storedRoot != rootSessionID || storedSession != value.AgentSessionID || checkpointChanged && !recoveryRebind ||
		storedGeneration > value.AgentGeneration ||
		storedGeneration == value.AgentGeneration && storedInstance != value.AgentInstanceID {
		return domain.NewError(domain.CodeIdempotencyConflict, "tool-call admission key was reused with a different session fence")
	}
	if storedGeneration < value.AgentGeneration || checkpointChanged && recoveryRebind {
		query := `UPDATE task_agent_tool_call_admissions SET agent_instance_id=$4,agent_generation=$5,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND agent_generation<=$5`
		arguments := []any{value.TaskID, value.OwnerID, operationKey, value.AgentInstanceID, value.AgentGeneration}
		if recoveryRebind {
			query = `UPDATE task_agent_tool_call_admissions SET agent_instance_id=$4,agent_generation=$5,through_sequence=$6,
root_through_sequence=$7,updated_at=clock_timestamp() WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND agent_generation<=$5`
			arguments = append(arguments, value.ThroughSequence, rootThroughSequence)
		}
		if _, err := tx.Exec(ctx, query, arguments...); err != nil {
			return fmt.Errorf("rebind Task tool-call admission fence: %w", err)
		}
	}
	return nil
}

func readTaskAgentToolSupersession(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence, operationKey string) ([]app.AgentConversationMessage, bool, error) {
	rows, err := tx.Query(ctx, `SELECT message_id FROM task_agent_tool_supersessions
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 ORDER BY position`, value.TaskID, value.OwnerID, operationKey)
	if err != nil {
		return nil, false, fmt.Errorf("read superseded Task tool call messages: %w", err)
	}
	ids := make([]string, 0, 4)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, false, fmt.Errorf("scan superseded Task tool call message: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, false, fmt.Errorf("read superseded Task tool call messages: %w", err)
	}
	rows.Close()
	if len(ids) == 0 {
		return nil, false, nil
	}
	messages, err := loadTaskAgentToolMessagesByIDs(ctx, tx, value, ids, true)
	if err != nil {
		return nil, false, err
	}
	return messages, true, nil
}

func loadTaskAgentToolMessagesByIDs(ctx context.Context, tx pgx.Tx, value app.ModelTaskFence, ids []string, allowApplied bool) ([]app.AgentConversationMessage, error) {
	var projectID, conversationID string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(project_id,''),conversation_id FROM tasks WHERE id=$1 AND owner_id=$2`,
		value.TaskID, value.OwnerID).Scan(&projectID, &conversationID); err != nil {
		return nil, fmt.Errorf("read Task scope for superseding messages: %w", err)
	}
	serviceInstanceID, err := serviceInstanceIDInTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	statusPredicate := "delivery_status='pending'"
	if allowApplied {
		statusPredicate = "delivery_status IN ('pending','applied')"
	}
	messages := make([]app.AgentConversationMessage, 0, len(ids))
	for _, id := range ids {
		var message app.AgentConversationMessage
		var actorID, mode string
		query := `SELECT id,content,sequence,actor_id,delivery_mode FROM conversation_messages
WHERE id=$1 AND task_id=$2 AND owner_id=$3 AND conversation_id=$4 AND role='user'
 AND source_kind<>'task_result_review' AND ` + statusPredicate + ` AND delivery_mode='steer'`
		if err := tx.QueryRow(ctx, query, id, value.TaskID, value.OwnerID, conversationID).
			Scan(&message.ID, &message.Content, &message.Sequence, &actorID, &mode); errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.NewError(domain.CodeConflict, "superseding Task message is no longer available")
		} else if err != nil {
			return nil, fmt.Errorf("read superseding Task message: %w", err)
		}
		if actorID != value.InitiatorID || mode != string(app.AgentMessageDeliverySteer) {
			return nil, domain.NewError(domain.CodeUnauthenticated, "superseding Task message is outside the actor scope")
		}
		message.Mode = app.AgentMessageDeliverySteer
		if projectID != "" {
			message.AttachmentIDs, err = loadProjectCheckpointAttachmentIDs(ctx, tx, serviceInstanceID, projectID,
				value.OwnerID, value.InitiatorID, conversationID, id)
		} else {
			message.AttachmentIDs, err = loadConversationMessageAttachmentIDs(ctx, tx, serviceInstanceID, value.OwnerID, conversationID, id)
		}
		if err != nil {
			return nil, fmt.Errorf("load superseding Task message attachments: %w", err)
		}
		messages = append(messages, message)
	}
	return messages, nil
}

func mergeAgentToolSupersedingMessages(left, right []app.AgentConversationMessage) []app.AgentConversationMessage {
	byID := make(map[string]app.AgentConversationMessage, len(left)+len(right))
	for _, message := range left {
		byID[message.ID] = message
	}
	for _, message := range right {
		byID[message.ID] = message
	}
	result := make([]app.AgentConversationMessage, 0, len(byID))
	for _, message := range byID {
		result = append(result, message)
	}
	for i := 0; i < len(result); i++ {
		for j := i + 1; j < len(result); j++ {
			if result[j].Sequence < result[i].Sequence {
				result[i], result[j] = result[j], result[i]
			}
		}
	}
	return result
}

func persistTaskAgentToolSupersession(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey string,
	messages []app.AgentConversationMessage) error {
	if len(messages) == 0 {
		return domain.NewError(domain.CodeInvalidState, "superseding Task message snapshot is empty")
	}
	for position, message := range messages {
		if message.Mode != app.AgentMessageDeliverySteer || message.ID == "" || message.Sequence < 1 {
			return domain.NewError(domain.CodeInvalidState, "superseding Task message snapshot is invalid")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_agent_tool_supersessions(task_id,owner_id,operation_key,message_id,position)
VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, taskID, ownerID, operationKey, message.ID, position); err != nil {
			return fmt.Errorf("persist superseded Task tool call message: %w", err)
		}
	}
	var storedIDs []string
	rows, err := tx.Query(ctx, `SELECT message_id FROM task_agent_tool_supersessions
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 ORDER BY position`, taskID, ownerID, operationKey)
	if err != nil {
		return fmt.Errorf("verify superseded Task tool call messages: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scan superseded Task tool call message: %w", err)
		}
		storedIDs = append(storedIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("verify superseded Task tool call messages: %w", err)
	}
	rows.Close()
	if len(storedIDs) != len(messages) {
		return domain.NewError(domain.CodeIdempotencyConflict, "tool-call supersession key was reused for different messages")
	}
	for index := range messages {
		if storedIDs[index] != messages[index].ID {
			return domain.NewError(domain.CodeIdempotencyConflict, "tool-call supersession key was reused for different messages")
		}
	}
	return nil
}

func agentToolOperationLedgerState(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey string) (prepared, dispatchedOrTerminal bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT
EXISTS(SELECT 1 FROM task_operations WHERE task_id=$1 AND operation_key=$3 AND status='prepared') OR
EXISTS(SELECT 1 FROM task_mcp_connector_operations WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND status='prepared') OR
EXISTS(SELECT 1 FROM task_hub_operations WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND status='prepared') OR
EXISTS(SELECT 1 FROM task_workspace_publish_receipts WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND state='pending'),
EXISTS(SELECT 1 FROM task_operations WHERE task_id=$1 AND operation_key=$3 AND status<>'prepared') OR
EXISTS(SELECT 1 FROM task_mcp_connector_operations WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND status<>'prepared') OR
EXISTS(SELECT 1 FROM task_hub_operations WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND status<>'prepared') OR
EXISTS(SELECT 1 FROM task_workspace_publish_receipts WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND state<>'pending')`,
		taskID, ownerID, operationKey).Scan(&prepared, &dispatchedOrTerminal); err != nil {
		return false, false, fmt.Errorf("read durable tool-call ledger state: %w", err)
	}
	return prepared, dispatchedOrTerminal, nil
}

func taskSubmissionSourceCallWasDispatched(ctx context.Context, tx pgx.Tx, call app.ModelToolCall, operationKey string) (bool, error) {
	if call.TaskFence == nil {
		return false, domain.InvalidArgument("tool_call_admission", "Task source recovery fence is missing")
	}
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		return false, domain.InvalidArgument("tool_call_admission", "Task source recovery request is invalid")
	}
	value := call.TaskFence
	var dispatched bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM task_agent_tool_call_usage
  WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND request_digest=$4
    AND task_revision=$5 AND agent_session_id=$6 AND state IN ('dispatched','settled','unknown')
)`, value.TaskID, value.OwnerID, operationKey, digest[:], value.TaskRevision, value.AgentSessionID).Scan(&dispatched); err != nil {
		return false, fmt.Errorf("verify dispatched Task source tool call: %w", err)
	}
	return dispatched, nil
}

func failPreparedAgentToolOperations(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey string) error {
	var operationID string
	updatedErr := tx.QueryRow(ctx, `UPDATE task_operations SET status='failed',external_id='',result=$3,result_format='legacy',result_ciphertext=NULL,result_sha256=NULL,updated_at=clock_timestamp()
WHERE task_id=$1 AND operation_key=$2 AND status='prepared' RETURNING id`, taskID, operationKey,
		app.TaskAgentToolSupersededOperationResult).Scan(&operationID)
	if updatedErr != nil && !errors.Is(updatedErr, pgx.ErrNoRows) {
		return fmt.Errorf("mark prepared Task operation superseded: %w", updatedErr)
	}
	if updatedErr == nil {
		payload, err := json.Marshal(map[string]any{"operation_id": operationID, "operation_key": operationKey,
			"status": string(task.OperationFailed), "reason": "task_input_superseded"})
		if err != nil {
			return fmt.Errorf("encode superseded Task operation event: %w", err)
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.operation", Payload: payload}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE task_mcp_connector_operations SET status='failed',result=$4,result_format='legacy',result_ciphertext=NULL,result_sha256=NULL,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND status='prepared'`, taskID, ownerID, operationKey,
		app.TaskAgentToolSupersededOperationResult); err != nil {
		return fmt.Errorf("mark prepared MCP operation superseded: %w", err)
	}
	markerHash := sha256.Sum256([]byte(app.TaskAgentToolSupersededOperationResult))
	if _, err := tx.Exec(ctx, `UPDATE task_hub_operations SET status='failed',result_hash=$4,updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND status='prepared'`, taskID, ownerID, operationKey, markerHash[:]); err != nil {
		return fmt.Errorf("mark prepared Hub operation superseded: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM task_file_fetches
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND status='queued'`, taskID, ownerID, operationKey); err != nil {
		return fmt.Errorf("remove undispatched Task file fetch: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE task_workspace_publish_receipts SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3 AND state='pending'`, taskID, ownerID, operationKey); err != nil {
		return fmt.Errorf("mark pending Task Workspace publish superseded: %w", err)
	}
	return nil
}
