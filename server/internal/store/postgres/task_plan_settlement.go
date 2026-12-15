package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// SettleTaskPlanNode records a node completion only from a current, fenced
// Agent and the durable results already bound to this attempt. The caller's
// completion request does not itself prove that work or checks passed.
func (s *Store) SettleTaskPlanNode(ctx context.Context, request app.TaskPlanNodeSettlement) (app.TaskPlanNodeSettlementResult, error) {
	return s.settleTaskPlanNodeWithExpectedAttempt(ctx, request, "")
}

func (s *Store) settleTaskPlanNodeWithExpectedAttempt(ctx context.Context, request app.TaskPlanNodeSettlement,
	expectedAttemptID string) (app.TaskPlanNodeSettlementResult, error) {
	current := request.Task
	if ctx == nil || !validPlanStepIdentity(current, request.PlanRevision, request.PlanStepID) ||
		current.Authorization.Version < 1 || request.ReceiptID == "" || len(request.ReceiptID) > 256 ||
		len(request.ReceiptDigest) != 32 || (expectedAttemptID != "" && !app.ValidTaskPlanAttemptID(expectedAttemptID)) {
		return app.TaskPlanNodeSettlementResult{}, domain.InvalidArgument("task_plan_attempt", "task plan completion identity is invalid")
	}
	references, err := taskPlanSettlementReferences(request)
	if err != nil {
		return app.TaskPlanNodeSettlementResult{}, err
	}
	var result app.TaskPlanNodeSettlementResult
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		// Match the workspace-before-task lock order used by progress commits and
		// workspace publication. The evidence checked below must still belong to
		// the same authorized workspace after the task row is locked.
		workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, current.ID, false)
		if err != nil {
			return err
		}
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, request.PlanRevision, request.PlanStepID,
			current.Authorization.Version, true)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, current.ID, workspaceFence); err != nil {
			return err
		}
		if fence.dagContractVersion != 1 {
			return domain.NewError(domain.CodeUnsupported, "task uses its original plan contract")
		}
		var previousRevision, previousPlan int64
		var previousStep, previousAttempt, previousState string
		var previousDigest []byte
		var previousReady []string
		err = tx.QueryRow(ctx, `SELECT task_revision,plan_revision,plan_step_id,attempt_id,state,receipt_digest,ready_step_ids
FROM task_plan_node_attempts WHERE task_id=$1 AND agent_session_id=$2 AND receipt_id=$3 FOR SHARE`,
			fence.taskID, fence.agentSessionID, request.ReceiptID).
			Scan(&previousRevision, &previousPlan, &previousStep, &previousAttempt, &previousState, &previousDigest, &previousReady)
		if err == nil {
			if previousRevision != fence.taskRevision || previousPlan != fence.planRevision || previousStep != request.PlanStepID ||
				(expectedAttemptID != "" && previousAttempt != expectedAttemptID) ||
				!bytes.Equal(previousDigest, request.ReceiptDigest) {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan completion receipt changed")
			}
			matches, err := taskPlanSettlementOutputsMatch(ctx, tx, previousAttempt, references)
			if err != nil {
				return err
			}
			if !matches || previousState != "succeeded" {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan completion receipt changed")
			}
			result = app.TaskPlanNodeSettlementResult{AttemptID: previousAttempt, State: previousState,
				ReadySteps: previousReady, Replayed: true}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read task plan completion receipt: %w", err)
		}
		var rejectedRevision, rejectedPlan int64
		var rejectedStep string
		var rejectedDigest []byte
		var rejectedArtifacts []string
		var rejectedReferences []byte
		err = tx.QueryRow(ctx, `SELECT task_revision,plan_revision,plan_step_id,receipt_digest,artifact_ids,output_references
FROM task_plan_node_settlement_rejections WHERE task_id=$1 AND agent_session_id=$2 AND receipt_id=$3 FOR SHARE`,
			fence.taskID, fence.agentSessionID, request.ReceiptID).
			Scan(&rejectedRevision, &rejectedPlan, &rejectedStep, &rejectedDigest, &rejectedArtifacts, &rejectedReferences)
		if err == nil {
			var storedReferences []app.TaskPlanOutputReference
			if err := json.Unmarshal(rejectedReferences, &storedReferences); err != nil {
				return domain.NewError(domain.CodeInvalidState, "stored task plan output references are invalid")
			}
			if len(storedReferences) == 0 && len(rejectedArtifacts) > 0 {
				for _, id := range rejectedArtifacts {
					storedReferences = append(storedReferences, app.TaskPlanOutputReference{Kind: "artifact", ID: id})
				}
			}
			if rejectedRevision != fence.taskRevision || rejectedPlan != fence.planRevision || rejectedStep != request.PlanStepID ||
				!bytes.Equal(rejectedDigest, request.ReceiptDigest) ||
				!sameTaskPlanOutputReferences(storedReferences, references) {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan completion receipt changed")
			}
			result = app.TaskPlanNodeSettlementResult{State: "rejected", Replayed: true}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read rejected task plan completion: %w", err)
		}
		// A failed eligibility check must not leave partial output evidence.
		// Roll back to this savepoint before durably recording its rejection.
		attemptTx, err := tx.Begin(ctx)
		if err != nil {
			return fmt.Errorf("start task plan settlement savepoint: %w", err)
		}
		defer func() { _ = attemptTx.Rollback(ctx) }()
		attemptMismatch := false
		settlementErr := func(tx pgx.Tx) error {
			var attemptID, state, agentSessionID, agentInstanceID, leaseOwner string
			var agentGeneration, leaseVersion, authorizationVersion int64
			var receiptID *string
			var receiptDigest []byte
			var readySteps []string
			err = tx.QueryRow(ctx, `SELECT attempt_id,state,agent_session_id,agent_instance_id,agent_generation,
lease_owner,lease_version,authorization_version,receipt_id,receipt_digest,ready_step_ids
FROM task_plan_node_attempts WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3
 AND plan_revision=$4 AND plan_step_id=$5 ORDER BY attempt_no DESC LIMIT 1 FOR UPDATE`, fence.ownerID,
				fence.taskID, fence.taskRevision, fence.planRevision, request.PlanStepID).
				Scan(&attemptID, &state, &agentSessionID, &agentInstanceID, &agentGeneration, &leaseOwner, &leaseVersion,
					&authorizationVersion, &receiptID, &receiptDigest, &readySteps)
			if errors.Is(err, pgx.ErrNoRows) {
				return taskPlanStepBindingConflict(planStepReadinessMissingBinding)
			}
			if err != nil {
				return fmt.Errorf("read task plan attempt for settlement: %w", err)
			}
			if expectedAttemptID != "" && attemptID != expectedAttemptID {
				attemptMismatch = true
				return domain.NewError(domain.CodeConflict, "task plan attempt identity does not match latest attempt")
			}
			if state == "succeeded" {
				if receiptID == nil || *receiptID != request.ReceiptID || !bytes.Equal(receiptDigest, request.ReceiptDigest) {
					return domain.NewError(domain.CodeIdempotencyConflict, "task plan completion receipt changed")
				}
				matches, err := taskPlanSettlementOutputsMatch(ctx, tx, attemptID, references)
				if err != nil {
					return err
				}
				if !matches {
					return domain.NewError(domain.CodeIdempotencyConflict, "task plan completion artifacts changed")
				}
				result = app.TaskPlanNodeSettlementResult{AttemptID: attemptID, State: state, ReadySteps: readySteps, Replayed: true}
				return nil
			}
			if state != "prepared" && state != "running" && state != "unknown" {
				return taskPlanStepBindingConflict(planStepReadinessFailed)
			}
			if agentSessionID != fence.agentSessionID || authorizationVersion != fence.authorizationVersion {
				return taskPlanStepBindingConflict(planStepReadinessUnknown)
			}
			if agentInstanceID != fence.agentInstanceID || agentGeneration != fence.agentGeneration ||
				leaseOwner != fence.leaseOwner || leaseVersion != fence.leaseVersion {
				if err := adoptFinishedTaskPlanAttemptInTx(ctx, tx, fence, request.PlanStepID, attemptID, state,
					agentInstanceID, agentGeneration, leaseOwner, leaseVersion); err != nil {
					return err
				}
			}
			bindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, request.PlanStepID, attemptID)
			if err != nil {
				return err
			}
			if len(bindings) == 0 {
				return taskPlanStepBindingConflict(planStepReadinessMissingBinding)
			}
			var failedChecks []taskPlanStepExecutionBinding
			for _, binding := range bindings {
				if binding.authorizationVersion != fence.authorizationVersion {
					return taskPlanStepBindingConflict(planStepReadinessAuthorization)
				}
				reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, binding)
				if err != nil {
					return err
				}
				if reason == planStepReadinessFailed && binding.kind == planStepExecutionOperation && binding.toolName == "shell_exec" {
					failedChecks = append(failedChecks, binding)
				} else if reason != "" {
					return taskPlanStepBindingConflict(reason)
				}
			}
			step, found := taskPlanStepByID(fence.plan, request.PlanStepID)
			if !found {
				return taskPlanStepBindingConflict(planStepReadinessStepMissing)
			}
			var checkHistory []app.TaskValidationReplayCheckEvidence
			var passedCheck *app.TaskValidationReplayCheckEvidence
			verificationState, verificationRevision, err := s.taskPlanNodeVerificationInTx(ctx, tx, current, fence, step, attemptID,
				&checkHistory, &passedCheck)
			if err != nil {
				return err
			}
			for _, failed := range failedChecks {
				resolved := false
				for _, previous := range checkHistory {
					if passedCheck != nil && previous.CheckID == step.ID && previous.OperationID == failed.executionID &&
						previous.CallID == failed.callID && previous.Status == app.TaskValidationReplayFail &&
						previous.ExitCode != 0 && !previous.TimedOut && previous.RunSequence > 0 &&
						previous.RunSequence < passedCheck.RunSequence && previous.CommandSHA256 == passedCheck.CommandSHA256 &&
						previous.CheckSHA256 == passedCheck.CheckSHA256 && previous.CoverageSHA256 == passedCheck.CoverageSHA256 {
						resolved = true
						break
					}
				}
				if !resolved {
					return taskPlanStepBindingConflict(planStepReadinessFailed)
				}
				if _, err := tx.Exec(ctx, `INSERT INTO task_plan_node_resolved_check_failures
(attempt_id,failed_operation_id,passing_operation_id) VALUES($1,$2,$3)`, attemptID, failed.executionID,
					passedCheck.OperationID); err != nil {
					return fmt.Errorf("record superseded task plan check failure: %w", err)
				}
			}
			if len(references) != len(step.Outputs) {
				return taskPlanStepBindingConflict("output_evidence_missing")
			}
			for index, reference := range references {
				if err := taskPlanRecordOutputReferenceInTx(ctx, tx, fence, attemptID, index, step.Outputs[index], reference); err != nil {
					return err
				}
			}
			var existingAttempt string
			err = tx.QueryRow(ctx, `SELECT attempt_id FROM task_plan_node_attempts
WHERE task_id=$1 AND agent_session_id=$2 AND receipt_id=$3 FOR SHARE`, fence.taskID, fence.agentSessionID,
				request.ReceiptID).Scan(&existingAttempt)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("read task plan settlement receipt: %w", err)
			}
			if err == nil && existingAttempt != attemptID {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan completion receipt was reused")
			}
			if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET state='succeeded',receipt_id=$2,receipt_digest=$3,
verification_state=$4,verification_workspace_revision=$5,settled_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state IN ('prepared','running','unknown')`, attemptID, request.ReceiptID,
				request.ReceiptDigest, verificationState, verificationRevision); err != nil {
				return fmt.Errorf("settle task plan attempt: %w", err)
			}
			readySteps, err = taskPlanNewlyReadyDependentsInTx(ctx, tx, fence, request.PlanStepID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET ready_step_ids=$2 WHERE attempt_id=$1`, attemptID, readySteps); err != nil {
				return fmt.Errorf("record task plan ready steps: %w", err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO task_plan_node_attempt_wakeups(attempt_id) VALUES($1) ON CONFLICT DO NOTHING`, attemptID); err != nil {
				return fmt.Errorf("queue task plan dependency wake: %w", err)
			}
			result = app.TaskPlanNodeSettlementResult{AttemptID: attemptID, State: "succeeded", ReadySteps: readySteps}
			return nil
		}(attemptTx)
		if settlementErr == nil {
			return attemptTx.Commit(ctx)
		}
		if err := attemptTx.Rollback(ctx); err != nil {
			return fmt.Errorf("roll back rejected task plan completion: %w", err)
		}
		if attemptMismatch || domain.CodeOf(settlementErr) != domain.CodeConflict {
			return settlementErr
		}
		artifacts := request.ArtifactIDs
		if artifacts == nil {
			artifacts = []string{}
		}
		encodedReferences, err := json.Marshal(references)
		if err != nil {
			return fmt.Errorf("encode task plan output references: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_plan_node_settlement_rejections
(task_id,owner_id,task_revision,plan_revision,plan_step_id,agent_session_id,receipt_id,receipt_digest,artifact_ids,output_references)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb)`, fence.taskID, fence.ownerID, fence.taskRevision, fence.planRevision,
			request.PlanStepID, fence.agentSessionID, request.ReceiptID, request.ReceiptDigest, artifacts, encodedReferences); err != nil {
			return fmt.Errorf("record rejected task plan completion: %w", err)
		}
		result = app.TaskPlanNodeSettlementResult{State: "rejected"}
		return nil
	})
	return result, err
}

// A completed child can finish just before the original root is stopped.
// The replacement root may settle that same Attempt only after the prior
// process has a valid stop receipt and every bound source has succeeded.
// This update stays inside the settlement savepoint, so failed verification
// or missing output rolls it back together with the proposed completion.
func adoptFinishedTaskPlanAttemptInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	stepID, attemptID, state, oldInstance string, oldGeneration int64, oldLease string, oldLeaseVersion int64) error {
	if state != "running" || oldGeneration < 1 || oldGeneration >= fence.agentGeneration {
		return taskPlanStepBindingConflict(planStepReadinessUnknown)
	}
	old, err := lockAgentInstance(ctx, tx, fence.taskID, fence.ownerID, oldGeneration)
	if err != nil {
		return err
	}
	if old.State != "stopped" || !validAgentStopEvidence(old) || old.Fence.AgentInstanceID != oldInstance ||
		old.Fence.AgentSessionID != fence.agentSessionID || old.Fence.AuthorizationVersion != fence.authorizationVersion ||
		old.Fence.LeaseOwner != oldLease || old.Fence.LeaseVersion != oldLeaseVersion {
		return taskPlanStepBindingConflict(planStepReadinessUnknown)
	}
	current, err := lockAgentInstance(ctx, tx, fence.taskID, fence.ownerID, fence.agentGeneration)
	if err != nil {
		return err
	}
	if current.State != "active" || current.Fence.AgentInstanceID != fence.agentInstanceID ||
		current.Fence.AgentSessionID != fence.agentSessionID || current.Fence.AuthorizationVersion != fence.authorizationVersion ||
		current.Fence.LeaseOwner != fence.leaseOwner || current.Fence.LeaseVersion != fence.leaseVersion ||
		current.Fence.EngineVersion != old.Fence.EngineVersion || current.Fence.ProfileVersion != old.Fence.ProfileVersion {
		return taskPlanStepBindingConflict(planStepReadinessUnknown)
	}
	if err := lockActiveAgentLease(ctx, tx, current.Fence); err != nil {
		return taskPlanStepBindingConflict(planStepReadinessUnknown)
	}
	bindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, stepID, attemptID)
	if err != nil {
		return err
	}
	if len(bindings) == 0 {
		return taskPlanStepBindingConflict(planStepReadinessMissingBinding)
	}
	for _, binding := range bindings {
		if binding.authorizationVersion != fence.authorizationVersion {
			return taskPlanStepBindingConflict(planStepReadinessAuthorization)
		}
		reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, binding)
		if err != nil {
			return err
		}
		if reason != "" {
			return taskPlanStepBindingConflict(reason)
		}
	}
	command, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET agent_instance_id=$2,agent_generation=$3,
lease_owner=$4,lease_version=$5,updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state='running' AND agent_instance_id=$6 AND agent_generation=$7 AND lease_owner=$8 AND lease_version=$9`,
		attemptID, fence.agentInstanceID, fence.agentGeneration, fence.leaseOwner, fence.leaseVersion,
		oldInstance, oldGeneration, oldLease, oldLeaseVersion)
	if err != nil {
		return fmt.Errorf("adopt completed task plan Attempt: %w", err)
	}
	if command.RowsAffected() != 1 {
		return taskPlanStepBindingConflict(planStepReadinessUnknown)
	}
	return nil
}

func taskPlanNewlyReadyDependentsInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	completedStepID string) ([]string, error) {
	readySteps := make([]string, 0)
	for _, step := range fence.plan.Steps {
		dependent := false
		for _, dependency := range step.DependsOn {
			if dependency == completedStepID {
				dependent = true
				break
			}
		}
		if !dependent {
			continue
		}
		var alreadyClaimed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_node_attempts
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4 AND plan_step_id=$5)`,
			fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, step.ID).Scan(&alreadyClaimed); err != nil {
			return nil, fmt.Errorf("read dependant task plan attempt: %w", err)
		}
		if alreadyClaimed {
			continue
		}
		ready, _, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, step.ID)
		if err != nil {
			return nil, err
		}
		if ready {
			readySteps = append(readySteps, step.ID)
		}
	}
	return readySteps, nil
}

func taskPlanStepByID(plan task.Plan, id string) (task.PlanStep, bool) {
	for _, step := range plan.Steps {
		if step.ID == id {
			return step, true
		}
	}
	return task.PlanStep{}, false
}

func (s *Store) taskPlanNodeVerificationInTx(ctx context.Context, tx pgx.Tx, current task.Task,
	fence taskPlanStepBindingFence, step task.PlanStep, attemptID string, history *[]app.TaskValidationReplayCheckEvidence,
	passed **app.TaskValidationReplayCheckEvidence) (string, pgtype.Int8, error) {
	if step.VerificationApplicability == task.PlanVerificationApplicabilityNotApplicable && step.VerificationCheck == nil {
		return "not_required", pgtype.Int8{}, nil
	}
	if step.VerificationApplicability != task.PlanVerificationApplicabilityCheck || step.VerificationCheck == nil {
		return "", pgtype.Int8{}, taskPlanStepBindingConflict("verification_missing")
	}
	identity := app.TaskValidationReviewClaim{TaskID: fence.taskID, OwnerID: fence.ownerID, InitiatorID: current.InitiatorID,
		ConversationID: current.ConversationID, TaskRevision: fence.taskRevision}
	facts, err := readTaskValidationReplayTask(ctx, tx, identity)
	if err != nil {
		return "", pgtype.Int8{}, err
	}
	replay, err := s.loadTaskPlanCheckReplay(ctx, tx, identity, fence.plan, facts, true, history)
	if err != nil {
		return "", pgtype.Int8{}, err
	}
	if replay == nil || !facts.checkpointRevision.Valid {
		return "", pgtype.Int8{}, taskPlanStepBindingConflict("verification_missing")
	}
	var workspaceRevision int64
	if err := tx.QueryRow(ctx, `SELECT w.revision FROM workspaces w JOIN tasks t ON t.workspace_id=w.id
WHERE t.id=$1 AND t.owner_id=$2 AND w.owner_id=COALESCE(t.workspace_owner_id,t.owner_id)
 AND w.state='ready' AND w.deleted_at IS NULL FOR SHARE OF w`, fence.taskID, fence.ownerID).Scan(&workspaceRevision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", pgtype.Int8{}, taskPlanStepBindingConflict("verification_missing")
		}
		return "", pgtype.Int8{}, fmt.Errorf("read task plan verification Workspace: %w", err)
	}
	if workspaceRevision != facts.checkpointRevision.Int64 {
		return "", pgtype.Int8{}, taskPlanStepBindingConflict("verification_stale")
	}
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, facts.workspaceID, workspaceRevision)
	if err != nil {
		return "", pgtype.Int8{}, err
	}
	workspaceSnapshot, err := taskValidationWorkspaceSnapshotSHA256(files, emptyDirectories, directories)
	if err != nil {
		return "", pgtype.Int8{}, err
	}
	for _, check := range replay.Checks {
		if check.CheckID != step.ID {
			continue
		}
		if check.Status != app.TaskValidationReplayPass || !check.ActualCoverageVerified || check.ExitCode != 0 || check.TimedOut ||
			!validReplayDigest(check.WorkspaceSnapshotSHA256Before) || check.WorkspaceSnapshotSHA256Before != check.WorkspaceSnapshotSHA256After ||
			check.WorkspaceSnapshotSHA256After != workspaceSnapshot ||
			(step.VerificationCheck.Basis == task.PlanVerificationCheckRequired && (!check.RequirementSourceVerified || !replay.RequirementSetVerified)) {
			return "", pgtype.Int8{}, taskPlanStepBindingConflict("verification_not_passed")
		}
		var bound bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_execution_bindings
WHERE attempt_id=$1 AND execution_kind='operation' AND execution_id=$2 AND call_id=$3)`, attemptID,
			check.OperationID, check.CallID).Scan(&bound); err != nil {
			return "", pgtype.Int8{}, fmt.Errorf("verify task plan check attempt binding: %w", err)
		}
		if !bound {
			return "", pgtype.Int8{}, taskPlanStepBindingConflict("verification_not_bound")
		}
		*passed = &check
		return "passed", facts.checkpointRevision, nil
	}
	return "", pgtype.Int8{}, taskPlanStepBindingConflict("verification_missing")
}

func taskPlanCurrentArtifactInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	attemptID, artifactID, expectedOutput string) (string, bool, error) {
	var digest string
	err := tx.QueryRow(ctx, `SELECT a.sha256 FROM task_artifacts a
JOIN tasks t ON t.id=a.task_id AND t.owner_id=$2
JOIN task_steps st ON st.task_id=a.task_id AND st.id=a.step_id AND st.status='succeeded' AND st.task_revision=$3
JOIN workspaces w ON w.id=a.workspace_id AND w.owner_id=COALESCE(t.workspace_owner_id,t.owner_id)
 AND w.state='ready' AND w.deleted_at IS NULL
JOIN workspace_revision_files f ON f.workspace_id=a.workspace_id AND f.file_path=a.path
 AND f.valid_to_revision IS NULL AND f.kind='file' AND f.size_bytes=a.size_bytes AND f.sha256=a.sha256
WHERE a.id=$4 AND a.task_id=$1 AND a.task_revision=$3 AND a.workspace_id=t.workspace_id
 AND a.workspace_revision IS NOT NULL AND t.workspace_checkpoint_revision IS NOT NULL
 AND a.workspace_revision<=t.workspace_checkpoint_revision AND (a.label=$5 OR a.path=$5)
 AND EXISTS (SELECT 1 FROM task_plan_step_execution_bindings b WHERE b.attempt_id=$6
   AND (b.task_step_id=st.id OR b.child_step_id=st.id OR
        (b.agent_session_id=st.agent_session_id AND b.call_id=st.tool_call_key)))
FOR SHARE OF a,st,w,f`, fence.taskID, fence.ownerID, fence.taskRevision, artifactID, expectedOutput, attemptID).Scan(&digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("verify task plan current output artifact: %w", err)
	}
	return digest, validPlanDigest(digest), nil
}

// taskPlanCompletedNodeReadyInTx rechecks the durable evidence at the moment a
// downstream step is admitted. A saved success cannot outlive revoked source
// facts, a changed verification snapshot or an overwritten output artifact.
func taskPlanCompletedNodeReadyInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	stepID string) (bool, string, error) {
	step, found := taskPlanStepByID(fence.plan, stepID)
	if !found {
		return false, planStepReadinessStepMissing, nil
	}
	var attemptID, state, verificationState string
	var verificationRevision pgtype.Int8
	err := tx.QueryRow(ctx, `SELECT attempt_id,state,verification_state,verification_workspace_revision
FROM task_plan_node_attempts WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3
 AND plan_revision=$4 AND plan_step_id=$5 ORDER BY attempt_no DESC LIMIT 1 FOR SHARE`,
		fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, stepID).
		Scan(&attemptID, &state, &verificationState, &verificationRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, planStepReadinessMissingBinding, nil
	}
	if err != nil {
		return false, "", fmt.Errorf("read completed task plan attempt: %w", err)
	}
	switch state {
	case "unknown":
		return false, planStepReadinessUnknown, nil
	case "failed", "cancelled":
		return false, planStepReadinessFailed, nil
	case "succeeded":
	default:
		return false, "attempt_not_settled", nil
	}
	switch step.VerificationApplicability {
	case task.PlanVerificationApplicabilityNotApplicable:
		if step.VerificationCheck != nil || verificationState != "not_required" || verificationRevision.Valid {
			return false, "verification_missing", nil
		}
	case task.PlanVerificationApplicabilityCheck:
		var currentRevision pgtype.Int8
		var workspaceRevision int64
		if err := tx.QueryRow(ctx, `SELECT t.workspace_checkpoint_revision,w.revision FROM tasks t
JOIN workspaces w ON w.id=t.workspace_id AND w.owner_id=COALESCE(t.workspace_owner_id,t.owner_id)
 AND w.state='ready' AND w.deleted_at IS NULL WHERE t.id=$1 AND t.owner_id=$2 FOR SHARE OF w`,
			fence.taskID, fence.ownerID).Scan(&currentRevision, &workspaceRevision); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, "verification_stale", nil
			}
			return false, "", fmt.Errorf("read task plan verification revision: %w", err)
		}
		if step.VerificationCheck == nil || verificationState != "passed" || !verificationRevision.Valid ||
			!currentRevision.Valid || verificationRevision.Int64 != currentRevision.Int64 || workspaceRevision != currentRevision.Int64 {
			return false, "verification_stale", nil
		}
	default:
		return false, "verification_missing", nil
	}
	bindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, stepID, attemptID)
	if err != nil {
		return false, "", err
	}
	if len(bindings) == 0 {
		return false, planStepReadinessMissingBinding, nil
	}
	for _, binding := range bindings {
		if binding.authorizationVersion != fence.authorizationVersion {
			return false, planStepReadinessAuthorization, nil
		}
		reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, binding)
		if err != nil {
			return false, reason, err
		}
		if reason == planStepReadinessFailed && verificationState == "passed" && binding.kind == planStepExecutionOperation && binding.toolName == "shell_exec" {
			var resolved bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_plan_node_resolved_check_failures r
JOIN task_plan_step_execution_bindings b ON b.attempt_id=r.attempt_id AND b.execution_kind='operation'
 AND b.execution_id=r.failed_operation_id
JOIN task_operations op ON op.id=b.execution_id AND op.task_id=b.task_id AND op.status='failed'
JOIN task_steps st ON st.task_id=b.task_id AND st.task_revision=b.task_revision AND st.agent_session_id=b.agent_session_id
 AND st.tool_call_key=b.call_id AND st.tool_name=b.tool_name AND st.status='failed'
WHERE r.attempt_id=$1 AND r.failed_operation_id=$2)`, attemptID, binding.executionID).Scan(&resolved); err != nil {
				return false, "", fmt.Errorf("read superseded task plan check failure: %w", err)
			}
			if resolved {
				continue
			}
		}
		if reason != "" {
			return false, reason, nil
		}
	}
	rows, err := tx.Query(ctx, `SELECT output_index,kind,id,digest FROM (
SELECT output_index,'artifact' AS kind,artifact_id AS id,content_sha256 AS digest
FROM task_plan_node_attempt_outputs WHERE attempt_id=$1
UNION ALL
SELECT output_index,'child_result' AS kind,child_session_id AS id,encode(result_sha256,'hex') AS digest
FROM task_plan_node_attempt_text_outputs WHERE attempt_id=$1
) outputs ORDER BY output_index`, attemptID)
	if err != nil {
		return false, "", fmt.Errorf("read completed task plan output evidence: %w", err)
	}
	type output struct {
		index  int
		kind   string
		id     string
		digest string
	}
	var outputs []output
	for rows.Next() {
		var value output
		if err := rows.Scan(&value.index, &value.kind, &value.id, &value.digest); err != nil {
			rows.Close()
			return false, "", err
		}
		outputs = append(outputs, value)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, "", err
	}
	if len(outputs) != len(step.Outputs) {
		return false, "output_evidence_missing", nil
	}
	for index, output := range outputs {
		if output.index != index {
			return false, "output_evidence_missing", nil
		}
		switch output.kind {
		case "artifact":
			digest, ok, err := taskPlanCurrentArtifactInTx(ctx, tx, fence, attemptID, output.id, step.Outputs[index])
			if err != nil {
				return false, "", err
			}
			if !ok || digest != output.digest {
				return false, "output_unavailable", nil
			}
		case "child_result":
			digest, ok, err := taskPlanCurrentChildResultInTx(ctx, tx, fence, attemptID, output.id)
			if err != nil {
				return false, "", err
			}
			if !ok || fmt.Sprintf("%x", digest) != output.digest {
				return false, "output_unavailable", nil
			}
		default:
			return false, "output_unavailable", nil
		}
	}
	return true, "", nil
}

// requireTaskPlanDAGCompletionInTx is called before a current Task publishes
// a successful terminal result. The caller holds the authorized Task row lock
// and acquires the existing project/Workspace fence first. A missing contract
// or a Task with no plan keeps its original completion behavior.
func requireTaskPlanDAGCompletionInTx(ctx context.Context, tx pgx.Tx, current task.Task) error {
	if ctx == nil || tx == nil || !domain.ValidTaskID(current.ID) || !domain.ValidUserID(current.OwnerID) ||
		current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != *current.DesiredRevision {
		return domain.NewError(domain.CodeConflict, "task revision is unavailable for plan completion")
	}
	var version int16
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM task_plan_dag_contracts
WHERE task_id=$1 AND owner_id=$2),0)`, current.ID, current.OwnerID).Scan(&version); err != nil {
		return fmt.Errorf("read Task DAG completion contract: %w", err)
	}
	if version == 0 {
		return nil
	}
	if version != 1 {
		return domain.NewError(domain.CodeUnsupported, "task plan DAG contract version is unsupported")
	}
	plan, err := latestTaskPlan(ctx, tx, current.ID, *current.CurrentRevision)
	if err != nil {
		return err
	}
	if plan == nil {
		return nil
	}
	if plan.HasRemainingStages() {
		failure := domain.NewError(domain.CodeConflict, "task plan still has remaining stages before completion")
		failure.Details["reason"] = "plan_stages_incomplete"
		return failure
	}
	if _, err := loadTaskDependencyResultsInTx(ctx, tx, current.ID, current.OwnerID); err != nil {
		return err
	}
	if len(plan.CarriedStepIDs) > 0 && len(plan.Steps) > 0 {
		baseFence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, plan.Revision, plan.Steps[0].ID,
			current.Authorization.Version, false)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		for _, carriedID := range plan.CarriedStepIDs {
			originFence, found, err := resolveCarriedPlanStepOriginInTx(ctx, tx, baseFence, carriedID)
			if err != nil {
				return err
			}
			if !found {
				failure := domain.NewError(domain.CodeConflict, "task plan has missing carried stage evidence")
				failure.Details["reason"] = planStepReadinessStepMissing
				failure.Details["plan_step_id"] = carriedID
				return failure
			}
			ready, reason, err := taskPlanCompletedNodeReadyInTx(ctx, tx, originFence, carriedID)
			if err != nil {
				return err
			}
			if !ready {
				failure := domain.NewError(domain.CodeConflict, "task plan has stale or unverified carried stage work")
				failure.Details["reason"] = reason
				failure.Details["plan_step_id"] = carriedID
				return failure
			}
		}
	}
	for _, step := range plan.Steps {
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, plan.Revision, step.ID,
			current.Authorization.Version, false)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		ready, reason, err := taskPlanCompletedNodeReadyInTx(ctx, tx, fence, step.ID)
		if err != nil {
			return err
		}
		if !ready {
			failure := domain.NewError(domain.CodeConflict, "task plan has incomplete or unverified work")
			failure.Details["reason"] = reason
			failure.Details["plan_step_id"] = step.ID
			return failure
		}
	}
	return nil
}

// settleTaskPlanNodeTerminalNonSuccess settles an active or reconciled Attempt
// into explicit "failed" or "cancelled" state, verifying fences, receipt
// idempotency and absence of unreconciled unknown side effects, and atomically
// enqueues a downstream wakeup so the parent Task evaluates the failure.
func (s *Store) settleTaskPlanNodeTerminalNonSuccess(ctx context.Context, current task.Task,
	request app.DAGSettlementRequest) (app.DAGAttempt, error) {
	if request.OutcomeState != app.TaskPlanAttemptFailed && request.OutcomeState != app.TaskPlanAttemptCancelled {
		return app.DAGAttempt{}, domain.InvalidArgument("task_plan_attempt", "non-success settlement requires failed or cancelled outcome")
	}
	var settled app.DAGAttempt
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, current.ID, false)
		if err != nil {
			return err
		}
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, request.Fence.PlanRevision, request.PlanStepID,
			current.Authorization.Version, true)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, current.ID, workspaceFence); err != nil {
			return err
		}
		if fence.dagContractVersion != 1 {
			return domain.NewError(domain.CodeUnsupported, "task uses its original plan contract")
		}

		// Check receipt idempotency against attempts table first.
		var prevTaskRev, prevPlanRev int64
		var prevStep, prevAttemptID, prevState string
		var prevDigest []byte
		err = tx.QueryRow(ctx, `SELECT task_revision,plan_revision,plan_step_id,attempt_id,state,receipt_digest
FROM task_plan_node_attempts WHERE task_id=$1 AND agent_session_id=$2 AND receipt_id=$3 FOR SHARE`,
			fence.taskID, fence.agentSessionID, request.ReceiptID).
			Scan(&prevTaskRev, &prevPlanRev, &prevStep, &prevAttemptID, &prevState, &prevDigest)
		if err == nil {
			if prevTaskRev != fence.taskRevision || prevPlanRev != fence.planRevision || prevStep != request.PlanStepID ||
				(request.AttemptID != "" && prevAttemptID != request.AttemptID) ||
				prevState != string(request.OutcomeState) || !bytes.Equal(prevDigest, request.ReceiptDigest) {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan settlement receipt changed")
			}
			loaded, loadErr := loadDAGAttemptByIDInTx(ctx, tx, fence.ownerID, fence.taskID, prevAttemptID)
			if loadErr != nil {
				return loadErr
			}
			loaded.Replayed = true
			settled = loaded
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read task plan non-success settlement receipt: %w", err)
		}

		var rejectedExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_node_settlement_rejections
WHERE task_id=$1 AND agent_session_id=$2 AND receipt_id=$3)`,
			fence.taskID, fence.agentSessionID, request.ReceiptID).Scan(&rejectedExists); err != nil {
			return fmt.Errorf("check settlement rejection ledger: %w", err)
		}
		if rejectedExists {
			return domain.NewError(domain.CodeIdempotencyConflict, "task plan settlement receipt was already rejected")
		}

		var attemptID, state, agentSessionID, agentInstanceID, leaseOwner string
		var agentGeneration, leaseVersion, authorizationVersion int64
		var receiptID *string
		var receiptDigest []byte
		err = tx.QueryRow(ctx, `SELECT attempt_id,state,agent_session_id,agent_instance_id,agent_generation,
lease_owner,lease_version,authorization_version,receipt_id,receipt_digest
FROM task_plan_node_attempts WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3
 AND plan_revision=$4 AND plan_step_id=$5 ORDER BY attempt_no DESC LIMIT 1 FOR UPDATE`,
			fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, request.PlanStepID).
			Scan(&attemptID, &state, &agentSessionID, &agentInstanceID, &agentGeneration,
				&leaseOwner, &leaseVersion, &authorizationVersion, &receiptID, &receiptDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessMissingBinding)
		}
		if err != nil {
			return fmt.Errorf("read task plan attempt for non-success settlement: %w", err)
		}
		if request.AttemptID != "" && attemptID != request.AttemptID {
			return domain.NewError(domain.CodeConflict, "task plan attempt identity does not match latest attempt")
		}
		if state == "succeeded" || state == "failed" || state == "cancelled" {
			if state == string(request.OutcomeState) && receiptID != nil && *receiptID == request.ReceiptID &&
				bytes.Equal(receiptDigest, request.ReceiptDigest) {
				loaded, loadErr := loadDAGAttemptByIDInTx(ctx, tx, fence.ownerID, fence.taskID, attemptID)
				if loadErr != nil {
					return loadErr
				}
				loaded.Replayed = true
				settled = loaded
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "task plan attempt already settled differently")
		}
		if agentSessionID != fence.agentSessionID || authorizationVersion != fence.authorizationVersion {
			return taskPlanStepBindingConflict(planStepReadinessAuthorization)
		}
		if agentInstanceID != fence.agentInstanceID || agentGeneration != fence.agentGeneration ||
			leaseOwner != fence.leaseOwner || leaseVersion != fence.leaseVersion {
			canAdopt := false
			switch state {
			case "prepared":
				ok, checkErr := taskPlanAttemptUnDispatchedInTx(ctx, tx, fence, request.PlanStepID, attemptID)
				if checkErr != nil {
					return checkErr
				}
				canAdopt = ok
			case "running":
				// Allow replacement instance to settle a stopped prior instance
				// only when the prior instance has valid stop evidence.
				old, lockErr := lockAgentInstance(ctx, tx, fence.taskID, fence.ownerID, agentGeneration)
				if lockErr == nil && old.State == "stopped" && validAgentStopEvidence(old) &&
					old.Fence.AgentInstanceID == agentInstanceID && old.Fence.AgentSessionID == fence.agentSessionID &&
					old.Fence.AuthorizationVersion == fence.authorizationVersion &&
					old.Fence.LeaseOwner == leaseOwner && old.Fence.LeaseVersion == leaseVersion &&
					agentGeneration < fence.agentGeneration {
					canAdopt = true
				}
			}
			if !canAdopt {
				return taskPlanStepBindingConflict(planStepReadinessUnknown)
			}
			if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts
SET agent_instance_id=$2,agent_generation=$3,lease_owner=$4,lease_version=$5,updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state IN ('prepared','running')`,
				attemptID, fence.agentInstanceID, fence.agentGeneration, fence.leaseOwner, fence.leaseVersion); err != nil {
				return fmt.Errorf("adopt attempt for non-success settlement: %w", err)
			}
		}

		bindings, err := loadTaskPlanStepAttemptBindings(ctx, tx, fence, request.PlanStepID, attemptID)
		if err != nil {
			return err
		}
		if state == "unknown" && len(bindings) == 0 {
			// An unknown attempt without reconciled source bindings cannot be
			// converted into confirmed failed/cancelled.
			return taskPlanStepBindingConflict(planStepReadinessUnknown)
		}
		for _, binding := range bindings {
			reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, binding)
			if err != nil {
				return err
			}
			if reason == planStepReadinessUnknown {
				return taskPlanStepBindingConflict(planStepReadinessUnknown)
			}
			if reason == planStepReadinessPending {
				if request.OutcomeState == app.TaskPlanAttemptCancelled && state == "prepared" {
					// Undispatched prepared operations may be cancelled with the attempt.
					ok, checkErr := taskPlanAttemptUnDispatchedInTx(ctx, tx, fence, request.PlanStepID, attemptID)
					if checkErr != nil {
						return checkErr
					}
					if ok {
						continue
					}
				}
				return taskPlanStepBindingConflict(planStepReadinessPending)
			}
		}

		tag, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts
SET state=$2,receipt_id=$3,receipt_digest=$4,ready_step_ids='{}',
    settled_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state IN ('prepared','running','unknown')`,
			attemptID, string(request.OutcomeState), request.ReceiptID, request.ReceiptDigest)
		if err != nil {
			return fmt.Errorf("settle task plan attempt as %s: %w", request.OutcomeState, err)
		}
		if tag.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "task plan attempt changed concurrently during settlement")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_plan_node_attempt_wakeups(attempt_id) VALUES($1) ON CONFLICT DO NOTHING`, attemptID); err != nil {
			return fmt.Errorf("queue task plan settlement wakeup: %w", err)
		}
		loaded, err := loadDAGAttemptByIDInTx(ctx, tx, fence.ownerID, fence.taskID, attemptID)
		if err != nil {
			return err
		}
		settled = loaded
		return nil
	})
	return settled, err
}

var _ app.TaskPlanNodeSettlementStore = (*Store)(nil)
