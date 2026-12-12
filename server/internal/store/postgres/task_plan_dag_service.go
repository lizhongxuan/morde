package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

// PublishPlan atomically validates and persists a new plan revision as a
// task.plan event + task_steps record under Workspace -> Task lock ordering.
func (s *Store) PublishPlan(ctx context.Context, fence app.DAGFence, expectedPlanRevision int64,
	plan task.Plan) (app.DAGPlanRef, error) {
	if ctx == nil {
		return app.DAGPlanRef{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := fence.Validate(false); err != nil {
		return app.DAGPlanRef{}, err
	}
	if expectedPlanRevision < 0 {
		return app.DAGPlanRef{}, domain.InvalidArgument("task_plan_dag.expected_plan_revision", "expected plan revision cannot be negative")
	}
	if plan.Revision == 0 {
		plan.Revision = expectedPlanRevision + 1
	}
	if plan.CostEstimateState == "" {
		plan.CostEstimateState = "unknown"
	}
	if plan.TaskRevision != fence.TaskRevision {
		return app.DAGPlanRef{}, domain.NewError(domain.CodeConflict, "plan task revision does not match fence")
	}
	if plan.Revision != expectedPlanRevision+1 {
		return app.DAGPlanRef{}, domain.NewError(domain.CodeConflict, "task plan revision is stale")
	}
	plan = normalizeDAGPlanForStore(plan)
	if err := plan.Validate(); err != nil {
		return app.DAGPlanRef{}, domain.InvalidArgument("task_plan_dag.plan", err.Error())
	}
	encodedPlan, err := json.Marshal(plan)
	if err != nil || len(encodedPlan) > 48<<10 {
		return app.DAGPlanRef{}, domain.NewError(domain.CodeResultTooLarge, "task plan exceeds its event limit")
	}
	callID := fence.CallID
	if callID == "" {
		callID = fmt.Sprintf("dag-plan:%s:%d:%d", fence.TaskID, fence.TaskRevision, plan.Revision)
	}
	commit := app.CloudDSHTaskPlanCommit{
		TaskID: fence.TaskID, OwnerID: fence.OwnerID, AgentSessionID: fence.AgentSessionID,
		AuthorizationVersion: fence.AuthorizationVersion, CallID: callID, Plan: plan,
	}
	commit.FingerprintSHA256 = app.CloudDSHTaskPlanFingerprint(commit)
	if !app.ValidCloudDSHTaskPlanCommit(commit) {
		return app.DAGPlanRef{}, domain.InvalidArgument("task_plan_dag.plan", "task plan commit is invalid")
	}

	var ref app.DAGPlanRef
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, false)
		if err != nil {
			return err
		}
		var lockedID string
		if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`,
			fence.TaskID, fence.OwnerID).Scan(&lockedID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return missingTaskError()
			}
			return fmt.Errorf("lock task for DAG plan publication: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, workspaceFence); err != nil {
			return err
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("load task for DAG plan publication: %w", err)
		}
		if row.ExecutionLocation != "server" || row.InitiatorID != fence.InitiatorID {
			return domain.NewError(domain.CodeForbidden, "task execution fence does not match plan publisher")
		}
		if row.Status != string(task.StatusRunning) {
			return taskPlanStepBindingConflict(planStepReadinessTaskNotRunning)
		}
		if row.CurrentRevision != fence.TaskRevision || row.DesiredRevision != fence.TaskRevision {
			return taskPlanStepBindingConflict(planStepReadinessTaskRevisionStale)
		}
		if row.AuthVersion != fence.AuthorizationVersion {
			return taskPlanStepBindingConflict(planStepReadinessAuthorization)
		}
		if row.AgentSessionID != fence.AgentSessionID || row.AgentInstanceID != fence.AgentInstanceID ||
			row.AgentGeneration != fence.AgentGeneration {
			return taskPlanStepBindingConflict(planStepReadinessTaskRevisionStale)
		}
		if err := requireCurrentLease(ctx, tx, row, fence.LeaseOwner, fence.LeaseVersion); err != nil {
			return taskPlanStepBindingConflict(planStepReadinessTaskNotRunning)
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "task authorization is unavailable")
		}
		var authorizationValid bool
		if err := tx.QueryRow(ctx, `SELECT auth_kind='schedule_task' OR auth_expires_at > clock_timestamp()
FROM tasks WHERE id=$1`, fence.TaskID).Scan(&authorizationValid); err != nil {
			return fmt.Errorf("check task plan authorization expiry: %w", err)
		}
		if !authorizationValid {
			return domain.NewError(domain.CodeUnauthenticated, "task authorization is unavailable")
		}

		// Idempotent replay check by call_id before checking monotonic revision.
		if priorPayload, found, err := findCloudDSHTaskPlanEvent(ctx, tx, fence.TaskID, callID); err != nil {
			return err
		} else if found {
			if app.ValidateCloudDSHTaskPlanEvent(priorPayload, commit) != nil {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan call identity was reused")
			}
			var priorEventSeq int64
			if err := tx.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.plan' AND payload #>> '{detail,call_id}'=$2
ORDER BY sequence LIMIT 1`, fence.TaskID, callID).Scan(&priorEventSeq); err != nil {
				return fmt.Errorf("read replayed DAG plan event sequence: %w", err)
			}
			var parsed appTaskPlanEvent
			if err := json.Unmarshal(priorPayload, &parsed); err != nil {
				return domain.NewError(domain.CodeInvalidState, "stored task plan replay event is invalid")
			}
			ref = app.DAGPlanRef{
				TaskID: fence.TaskID, TaskRevision: parsed.TaskRevision, PlanRevision: parsed.PlanRevision,
				EventSeq: priorEventSeq, StepID: parsed.StepID, Replayed: true,
			}
			return nil
		}

		var previousRevision int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX((payload #>> '{plan,revision}')::bigint),0) FROM task_events
WHERE task_id=$1 AND event_type='task.plan' AND payload #>> '{plan,task_revision}'=$2`,
			fence.TaskID, fmt.Sprint(plan.TaskRevision)).Scan(&previousRevision); err != nil {
			return fmt.Errorf("read prior task plan revision: %w", err)
		}
		if previousRevision != expectedPlanRevision || plan.Revision != previousRevision+1 {
			return domain.NewError(domain.CodeConflict, "task plan revision is stale")
		}
		previousPlan, _, err := latestTaskPlanBeforeRevision(ctx, tx, fence.TaskID, plan.TaskRevision)
		if err != nil {
			return err
		}
		if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(plan, previousPlan); err != nil {
			return domain.NewError(domain.CodeInvalidState, "task plan requirement rebase does not match the persisted prior revision")
		}
		current := taskDomain(row)
		if err := validateCloudDSHTaskPlanStageContinuationInTx(ctx, tx, current, plan); err != nil {
			return err
		}

		stepID, err := domain.NewStepID()
		if err != nil {
			return fmt.Errorf("create task plan step ID: %w", err)
		}
		var stepSequence int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`,
			fence.TaskID).Scan(&stepSequence); err != nil {
			return fmt.Errorf("allocate task plan step sequence: %w", err)
		}
		requestDigest := sha256.Sum256(encodedPlan)
		var eventPayload appTaskPlanEvent
		eventPayload.StepID = stepID
		eventPayload.Sequence = stepSequence
		eventPayload.TaskRevision = plan.TaskRevision
		eventPayload.PlanRevision = plan.Revision
		eventPayload.Plan = plan
		eventPayload.Detail.Tool = "morde_task_plan_update"
		eventPayload.Detail.CallID = callID
		eventPayload.Detail.AgentSessionID = fence.AgentSessionID
		eventPayload.Detail.AuthorizationVersion = fence.AuthorizationVersion
		eventPayload.Detail.FingerprintSHA256 = commit.FingerprintSHA256
		encodedEvent, err := json.Marshal(eventPayload)
		if err != nil || len(encodedEvent) > 64<<10 {
			return domain.NewError(domain.CodeResultTooLarge, "task plan event exceeds its limit")
		}
		if err := app.ValidateCloudDSHTaskPlanEventForStep(encodedEvent, commit, stepID, stepSequence); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `INSERT INTO task_steps
(id,task_id,sequence,kind,status,title,summary,agent_session_id,task_revision,tool_call_key,tool_name,request_digest,phase,detail_state,attempt_no,retryable)
VALUES ($1,$2,$3,'tool','succeeded','Update task plan','Saved the current plan revision.',$4,$5,$6,'morde_task_plan_update',$7,'succeeded','not_recorded',1,false)`,
			stepID, fence.TaskID, stepSequence, fence.AgentSessionID, plan.TaskRevision, callID, requestDigest[:]); err != nil {
			return fmt.Errorf("persist DAG plan step: %w", err)
		}
		var eventSeq int64
		if err := tx.QueryRow(ctx, `UPDATE tasks SET current_step=$2,event_seq=event_seq+1,updated_at=clock_timestamp()
WHERE id=$1 AND owner_id=$3 RETURNING event_seq`, fence.TaskID, stepID, fence.OwnerID).Scan(&eventSeq); err != nil {
			return fmt.Errorf("advance task event sequence for DAG plan: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{
			TaskID: fence.TaskID, Sequence: eventSeq, Type: "task.plan", Payload: encodedEvent,
		}); err != nil {
			return err
		}
		if err := recordAccountObjectChanges(ctx, tx,
			accountObjectChange{OwnerID: fence.OwnerID, ObjectType: "task", ObjectID: fence.TaskID, Operation: "upsert"},
			accountObjectChange{OwnerID: fence.OwnerID, ObjectType: "conversation", ObjectID: row.ConversationID, Operation: "upsert"}); err != nil {
			return err
		}
		ref = app.DAGPlanRef{
			TaskID: fence.TaskID, TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision,
			EventSeq: eventSeq, StepID: stepID, Replayed: false,
		}
		return nil
	})
	return ref, err
}

// GetReadySteps evaluates all steps in the current plan and returns the batch
// of unclaimed steps whose upstream dependencies have all settled as succeeded
// with passed required verification, available outputs, and valid authorization.
func (s *Store) GetReadySteps(ctx context.Context, fence app.DAGFence) ([]app.DAGStepView, error) {
	if ctx == nil {
		return nil, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := fence.Validate(false); err != nil {
		return nil, err
	}
	ready := make([]app.DAGStepView, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, false)
		if err != nil {
			return err
		}
		var lockedID string
		if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 AND owner_id=$2 FOR SHARE`,
			fence.TaskID, fence.OwnerID).Scan(&lockedID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return missingTaskError()
			}
			return fmt.Errorf("lock task for ready steps query: %w", err)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, workspaceFence); err != nil {
			return err
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("load task for ready steps query: %w", err)
		}
		if row.InitiatorID != fence.InitiatorID {
			return domain.NewError(domain.CodeForbidden, "task fence initiator does not match")
		}
		if row.Status != string(task.StatusRunning) {
			return taskPlanStepBindingConflict(planStepReadinessTaskNotRunning)
		}
		if row.CurrentRevision != fence.TaskRevision || row.DesiredRevision != fence.TaskRevision {
			return taskPlanStepBindingConflict(planStepReadinessTaskRevisionStale)
		}
		if row.AuthVersion != fence.AuthorizationVersion {
			return taskPlanStepBindingConflict(planStepReadinessAuthorization)
		}
		var dagVersion int16
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM task_plan_dag_contracts
WHERE task_id=$1 AND owner_id=$2),0)`, fence.TaskID, fence.OwnerID).Scan(&dagVersion); err != nil {
			return fmt.Errorf("read task plan DAG contract: %w", err)
		}
		if dagVersion != 0 && dagVersion != 1 {
			return domain.NewError(domain.CodeUnsupported, "task plan DAG contract version is unsupported")
		}
		if dagVersion == 1 && (row.AgentSessionID != fence.AgentSessionID || row.AgentInstanceID != fence.AgentInstanceID ||
			row.AgentGeneration != fence.AgentGeneration) {
			return taskPlanStepBindingConflict(planStepReadinessTaskRevisionStale)
		}
		if err := requireCurrentLease(ctx, tx, row, fence.LeaseOwner, fence.LeaseVersion); err != nil {
			return taskPlanStepBindingConflict(planStepReadinessTaskNotRunning)
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
		if err != nil {
			return err
		}
		if !authorized {
			return taskPlanStepBindingConflict(planStepReadinessAuthorization)
		}

		planRevision := fence.PlanRevision
		if planRevision == 0 {
			latest, err := latestTaskPlan(ctx, tx, fence.TaskID, fence.TaskRevision)
			if err != nil {
				return err
			}
			if latest == nil {
				return nil
			}
			planRevision = latest.Revision
		}
		plan, planStepSeq, err := currentCloudDSHTaskPlanForStep(ctx, tx, fence.TaskID, fence.OwnerID,
			fence.TaskRevision, planRevision, fence.AgentSessionID, fence.AuthorizationVersion)
		if err != nil {
			return err
		}
		latestAttempts, err := loadLatestDAGAttemptsByStepInTx(ctx, tx, fence.OwnerID, fence.TaskID,
			fence.TaskRevision, plan.Revision)
		if err != nil {
			return err
		}
		baseFence := taskPlanStepBindingFence{
			ownerID: fence.OwnerID, taskID: fence.TaskID, taskRevision: fence.TaskRevision,
			planRevision: plan.Revision, authorizationVersion: fence.AuthorizationVersion,
			agentSessionID: fence.AgentSessionID, agentInstanceID: row.AgentInstanceID,
			agentGeneration: row.AgentGeneration, leaseOwner: row.LeaseOwner, leaseVersion: row.LeaseVersion,
			dagContractVersion: dagVersion, plan: plan, planTaskStepSequence: planStepSeq,
		}
		for _, step := range plan.Steps {
			if _, hasAttempt := latestAttempts[step.ID]; hasAttempt {
				// Active, unknown, succeeded, failed or cancelled steps are not
				// returned as unclaimed ready work (failed steps require an
				// explicit evidenced safe-retry ClaimStep).
				continue
			}
			stepFence := baseFence
			stepFence.planStepID = step.ID
			ok, _, err := taskPlanStepDependenciesReadyInTx(ctx, tx, stepFence, step.ID)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			ready = append(ready, app.DAGStepView{
				StepID:             step.ID,
				Title:              step.Title,
				Description:        step.Description,
				DependsOn:          nonNilStrings(step.DependsOn),
				Outputs:            nonNilStrings(step.Outputs),
				CompletionCriteria: nonNilStrings(step.CompletionCriteria),
				Ready:              true,
			})
		}
		return nil
	})
	return ready, err
}

// ClaimStep atomically checks fences, idempotency, upstream dependency
// readiness, and attempt uniqueness before creating (or replaying) a durable
// Attempt. Creating attempt_no > 1 requires explicit SafeRetry evidence AND a
// prior confirmed "failed" Attempt with zero unknown or pending side effects.
func (s *Store) ClaimStep(ctx context.Context, request app.DAGClaimRequest) (app.DAGAttempt, error) {
	if ctx == nil {
		return app.DAGAttempt{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := request.Validate(); err != nil {
		return app.DAGAttempt{}, err
	}
	var claimed app.DAGAttempt
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, request.Fence.TaskID, false)
		if err != nil {
			return err
		}
		current := taskFromDAGFence(request.Fence)
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, request.Fence.PlanRevision,
			request.PlanStepID, request.Fence.AuthorizationVersion, true)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, request.Fence.TaskID, workspaceFence); err != nil {
			return err
		}
		var initiatorID string
		if err := tx.QueryRow(ctx, `SELECT initiator_id FROM tasks WHERE id=$1 AND owner_id=$2`,
			fence.taskID, fence.ownerID).Scan(&initiatorID); err != nil {
			return fmt.Errorf("read task initiator for step claim: %w", err)
		}
		if initiatorID != request.Fence.InitiatorID {
			return domain.NewError(domain.CodeForbidden, "task fence initiator does not match")
		}
		if fence.dagContractVersion != 1 {
			return domain.NewError(domain.CodeUnsupported, "task uses its original plan contract")
		}

		// Idempotent replay check by (task_id, agent_session_id, claim_call_id).
		var existingID, existingStep, existingState, existingInstance, existingLeaseOwner string
		var existingTaskRev, existingPlanRev, existingGen, existingLeaseVer, existingAuthVer int64
		var existingDigest []byte
		err = tx.QueryRow(ctx, `SELECT attempt_id,task_revision,plan_revision,plan_step_id,state,
agent_instance_id,agent_generation,lease_owner,lease_version,authorization_version,claim_request_digest
FROM task_plan_node_attempts WHERE task_id=$1 AND agent_session_id=$2 AND claim_call_id=$3 FOR UPDATE`,
			fence.taskID, fence.agentSessionID, request.CallID).Scan(&existingID, &existingTaskRev, &existingPlanRev,
			&existingStep, &existingState, &existingInstance, &existingGen, &existingLeaseOwner, &existingLeaseVer,
			&existingAuthVer, &existingDigest)
		if err == nil {
			if existingTaskRev != fence.taskRevision || existingPlanRev != fence.planRevision ||
				existingStep != request.PlanStepID || !bytes.Equal(existingDigest, request.RequestDigest) {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan claim call identity was reused")
			}
			leaseChanged := existingInstance != fence.agentInstanceID || existingGen != fence.agentGeneration ||
				existingLeaseOwner != fence.leaseOwner || existingLeaseVer != fence.leaseVersion
			if existingAuthVer != fence.authorizationVersion {
				return taskPlanStepBindingConflict(planStepReadinessAuthorization)
			}
			if existingState == "unknown" && (leaseChanged || request.Dispatched) {
				return taskPlanStepBindingConflict(planStepReadinessUnknown)
			}
			if leaseChanged {
				if existingState != "prepared" {
					return taskPlanStepBindingConflict(planStepReadinessUnknown)
				}
				unDispatched, checkErr := taskPlanAttemptUnDispatchedInTx(ctx, tx, fence, request.PlanStepID, existingID)
				if checkErr != nil {
					return checkErr
				}
				if !unDispatched {
					return taskPlanStepBindingConflict(planStepReadinessUnknown)
				}
				if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts
SET agent_instance_id=$2,agent_generation=$3,lease_owner=$4,lease_version=$5,updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state='prepared'`,
					existingID, fence.agentInstanceID, fence.agentGeneration, fence.leaseOwner, fence.leaseVersion); err != nil {
					return fmt.Errorf("adopt undispatched prepared attempt: %w", err)
				}
			}
			if request.Dispatched && existingState == "prepared" {
				if _, err := tx.Exec(ctx, `UPDATE task_plan_node_attempts SET state='running',updated_at=clock_timestamp()
WHERE attempt_id=$1 AND state='prepared'`, existingID); err != nil {
					return fmt.Errorf("mark replayed claimed attempt running: %w", err)
				}
			}
			loaded, loadErr := loadDAGAttemptByIDInTx(ctx, tx, fence.ownerID, fence.taskID, existingID)
			if loadErr != nil {
				return loadErr
			}
			loaded.Replayed = true
			claimed = loaded
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read existing task plan claim call: %w", err)
		}

		// Verify all upstream dependencies are satisfied before claiming.
		ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, request.PlanStepID)
		if err != nil {
			return err
		}
		if !ready {
			return taskPlanStepBindingConflict(reason)
		}

		// Inspect the latest attempt for this step to enforce one-active-attempt
		// and evidenced safe-retry rules.
		var latestID, latestState string
		var latestNo int
		err = tx.QueryRow(ctx, `SELECT attempt_id,attempt_no,state FROM task_plan_node_attempts
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4 AND plan_step_id=$5
ORDER BY attempt_no DESC LIMIT 1 FOR UPDATE`,
			fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, request.PlanStepID).
			Scan(&latestID, &latestNo, &latestState)
		nextAttemptNo := 1
		if err == nil {
			switch latestState {
			case "unknown":
				return taskPlanStepBindingConflict(planStepReadinessUnknown)
			case "prepared", "running":
				return taskPlanStepBindingConflict(planStepReadinessPending)
			case "succeeded":
				return taskPlanStepBindingConflict("already_succeeded")
			case "cancelled":
				return taskPlanStepBindingConflict(planStepReadinessCancelled)
			case "failed":
				if !request.SafeRetry {
					return taskPlanStepBindingConflict(planStepReadinessFailed)
				}
				if request.PriorAttemptID != "" && request.PriorAttemptID != latestID {
					return domain.NewError(domain.CodeConflict, "prior attempt ID does not match latest failed attempt")
				}
				safe, unsafeReason, checkErr := taskPlanAttemptSafeToRetryInTx(ctx, tx, fence, request.PlanStepID, latestID)
				if checkErr != nil {
					return checkErr
				}
				if !safe {
					return taskPlanStepBindingConflict(unsafeReason)
				}
				nextAttemptNo = latestNo + 1
			default:
				return taskPlanStepBindingConflict(planStepReadinessUnknown)
			}
		} else if errors.Is(err, pgx.ErrNoRows) {
			if request.SafeRetry {
				return domain.NewError(domain.CodeConflict, "cannot safe-retry step without a prior failed attempt")
			}
		} else {
			return fmt.Errorf("read latest attempt before claim: %w", err)
		}

		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return fmt.Errorf("create task plan attempt identity: %w", err)
		}
		attemptID := "pa_" + hex.EncodeToString(random[:])
		initialState := string(app.TaskPlanAttemptPrepared)
		if request.Dispatched {
			initialState = string(app.TaskPlanAttemptRunning)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_plan_node_attempts
(attempt_id,owner_id,task_id,task_revision,plan_revision,plan_step_id,attempt_no,state,agent_session_id,
 agent_instance_id,agent_generation,lease_owner,lease_version,authorization_version,claim_call_id,claim_request_digest)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
			attemptID, fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, request.PlanStepID,
			nextAttemptNo, initialState, fence.agentSessionID, fence.agentInstanceID, fence.agentGeneration,
			fence.leaseOwner, fence.leaseVersion, fence.authorizationVersion, request.CallID, request.RequestDigest); err != nil {
			return fmt.Errorf("create claimed task plan attempt: %w", err)
		}
		loaded, err := loadDAGAttemptByIDInTx(ctx, tx, fence.ownerID, fence.taskID, attemptID)
		if err != nil {
			return err
		}
		claimed = loaded
		return nil
	})
	return claimed, err
}

// SettleAttempt settles an Attempt into succeeded, failed or cancelled, reusing
// the full verification/output gate for succeeded and explicit non-success
// settlement with wakeup enqueueing for failed/cancelled.
func (s *Store) SettleAttempt(ctx context.Context, request app.DAGSettlementRequest) (app.DAGAttempt, error) {
	if ctx == nil {
		return app.DAGAttempt{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if request.OutcomeState == "" {
		request.OutcomeState = app.TaskPlanAttemptSucceeded
	}
	if err := request.Validate(); err != nil {
		return app.DAGAttempt{}, err
	}
	current, err := s.loadTaskForDAGFence(ctx, request.Fence)
	if err != nil {
		return app.DAGAttempt{}, err
	}
	if request.OutcomeState == app.TaskPlanAttemptFailed || request.OutcomeState == app.TaskPlanAttemptCancelled {
		return s.settleTaskPlanNodeTerminalNonSuccess(ctx, current, request)
	}
	settled, err := s.settleTaskPlanNodeWithExpectedAttempt(ctx, app.TaskPlanNodeSettlement{
		Task:             current,
		PlanRevision:     request.Fence.PlanRevision,
		PlanStepID:       request.PlanStepID,
		ReceiptID:        request.ReceiptID,
		ReceiptDigest:    request.ReceiptDigest,
		ArtifactIDs:      request.ArtifactIDs,
		OutputReferences: request.OutputReferences,
	}, request.AttemptID)
	if err != nil {
		return app.DAGAttempt{}, err
	}
	if settled.State == string(app.TaskPlanAttemptRejected) {
		return app.DAGAttempt{
			AttemptID:            request.AttemptID,
			OwnerID:              request.Fence.OwnerID,
			TaskID:               request.Fence.TaskID,
			TaskRevision:         request.Fence.TaskRevision,
			PlanRevision:         request.Fence.PlanRevision,
			PlanStepID:           request.PlanStepID,
			State:                app.TaskPlanAttemptRejected,
			AgentSessionID:       request.Fence.AgentSessionID,
			AgentInstanceID:      request.Fence.AgentInstanceID,
			AgentGeneration:      request.Fence.AgentGeneration,
			LeaseOwner:           request.Fence.LeaseOwner,
			LeaseVersion:         request.Fence.LeaseVersion,
			AuthorizationVersion: request.Fence.AuthorizationVersion,
			ReceiptID:            request.ReceiptID,
			ReadySteps:           []string{},
			Replayed:             settled.Replayed,
		}, nil
	}
	var attempt app.DAGAttempt
	err = s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		loaded, loadErr := loadDAGAttemptByIDInTx(ctx, tx, request.Fence.OwnerID, request.Fence.TaskID, settled.AttemptID)
		if loadErr != nil {
			return loadErr
		}
		loaded.Replayed = settled.Replayed
		attempt = loaded
		return nil
	})
	return attempt, err
}

// GetGraph returns an authorized snapshot of a Task's plan steps, cross-task
// dependencies, active/historical Attempts and computed readiness. Both
// personal owners and approved project members are authorized via
// taskOwnerIDForActor.
func (s *Store) GetGraph(ctx context.Context, principal identity.Principal, taskID string,
	taskRevision int64) (app.DAGGraphView, error) {
	if ctx == nil || !domain.ValidUserID(principal.UserID) || !domain.ValidTaskID(taskID) || taskRevision < 0 {
		return app.DAGGraphView{}, domain.InvalidArgument("task_plan_dag", "task graph identity is invalid")
	}
	if !principal.HasScope(identity.ScopeTaskRead) {
		return app.DAGGraphView{}, domain.NewError(domain.CodeForbidden, "task read scope is required")
	}
	view := app.DAGGraphView{
		TaskID:       taskID,
		TaskRevision: taskRevision,
		Steps:        []app.DAGGraphStepView{},
		ReadySteps:   []string{},
		Dependencies: []app.DAGTaskDependencyView{},
	}
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		ownerID, err := taskOwnerIDForActor(ctx, tx, taskID, principal.UserID, false, false)
		if err != nil {
			return err
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("load task for DAG graph: %w", err)
		}
		var dagVersion int16
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM task_plan_dag_contracts
WHERE task_id=$1 AND owner_id=$2),0)`, taskID, ownerID).Scan(&dagVersion); err != nil {
			return fmt.Errorf("read task plan DAG contract for graph: %w", err)
		}
		view.OwnerID = ownerID
		view.CurrentRevision = row.CurrentRevision
		view.TaskStatus = task.Status(row.Status)
		view.DAGContractVersion = dagVersion

		depRows, err := tx.Query(ctx, `SELECT td.dependency_task_id,td.required_revision,prereq.status,prereq.current_revision
FROM task_dependencies td JOIN tasks prereq ON prereq.id=td.dependency_task_id AND prereq.owner_id=td.owner_id
WHERE td.task_id=$1 AND td.owner_id=$2 ORDER BY td.created_at,td.dependency_task_id`, taskID, ownerID)
		if err != nil {
			return fmt.Errorf("load cross-task dependencies for DAG graph: %w", err)
		}
		for depRows.Next() {
			var dep app.DAGTaskDependencyView
			var status string
			if err := depRows.Scan(&dep.DependencyTaskID, &dep.RequiredRevision, &status, &dep.CurrentRevision); err != nil {
				depRows.Close()
				return fmt.Errorf("scan cross-task dependency: %w", err)
			}
			dep.Status = task.Status(status)
			view.Dependencies = append(view.Dependencies, dep)
		}
		if err := depRows.Err(); err != nil {
			depRows.Close()
			return fmt.Errorf("iterate cross-task dependencies: %w", err)
		}
		depRows.Close()

		plan, err := latestTaskPlan(ctx, tx, taskID, taskRevision)
		if err != nil {
			return err
		}
		if plan == nil {
			return nil
		}
		normalizedPlan := normalizeDAGPlanForStore(*plan)
		view.Plan = &normalizedPlan

		attemptsByStep, err := loadAllDAGAttemptsByStepInTx(ctx, tx, ownerID, taskID, taskRevision, normalizedPlan.Revision)
		if err != nil {
			return err
		}

		// Build a read-only evaluation fence when viewing the live revision of
		// a running Task. Historical revisions and non-running Tasks still
		// report all steps, dependencies and Attempts cleanly.
		var evalFence *taskPlanStepBindingFence
		var globalBlockReason string
		if row.Status != string(task.StatusRunning) {
			globalBlockReason = planStepReadinessTaskNotRunning
		} else if taskRevision != row.CurrentRevision || row.CurrentRevision != row.DesiredRevision {
			globalBlockReason = planStepReadinessTaskRevisionStale
		} else if loadedPlan, stepSeq, err := currentCloudDSHTaskPlanForStep(ctx, tx, taskID, ownerID,
			taskRevision, normalizedPlan.Revision, row.AgentSessionID, row.AuthVersion); err == nil {
			evalFence = &taskPlanStepBindingFence{
				ownerID: ownerID, taskID: taskID, taskRevision: taskRevision, planRevision: loadedPlan.Revision,
				authorizationVersion: row.AuthVersion, agentSessionID: row.AgentSessionID,
				agentInstanceID: row.AgentInstanceID, agentGeneration: row.AgentGeneration,
				leaseOwner: row.LeaseOwner, leaseVersion: row.LeaseVersion,
				dagContractVersion: dagVersion, plan: loadedPlan, planTaskStepSequence: stepSeq,
			}
		} else {
			globalBlockReason = planStepReadinessPlanRevisionStale
		}

		for _, step := range normalizedPlan.Steps {
			attempts := attemptsByStep[step.ID]
			if attempts == nil {
				attempts = []app.DAGAttempt{}
			}
			stepView := app.DAGGraphStepView{
				Step:     step,
				Attempts: attempts,
			}
			if globalBlockReason != "" {
				stepView.Ready = false
				stepView.BlockedReason = globalBlockReason
			} else if len(attempts) > 0 {
				latest := attempts[len(attempts)-1]
				stepView.Ready = false
				switch latest.State {
				case app.TaskPlanAttemptSucceeded:
					stepView.BlockedReason = "already_succeeded"
				case app.TaskPlanAttemptUnknown:
					stepView.BlockedReason = planStepReadinessUnknown
				case app.TaskPlanAttemptFailed:
					stepView.BlockedReason = planStepReadinessFailed
				case app.TaskPlanAttemptCancelled:
					stepView.BlockedReason = planStepReadinessCancelled
				default:
					stepView.BlockedReason = planStepReadinessPending
				}
			} else if evalFence != nil {
				stepFence := *evalFence
				stepFence.planStepID = step.ID
				ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, stepFence, step.ID)
				if err != nil {
					return err
				}
				stepView.Ready = ready
				stepView.BlockedReason = reason
				if ready {
					view.ReadySteps = append(view.ReadySteps, step.ID)
				}
			}
			view.Steps = append(view.Steps, stepView)
		}
		return nil
	})
	return view, err
}

func (s *Store) loadTaskForDAGFence(ctx context.Context, fence app.DAGFence) (task.Task, error) {
	current := taskFromDAGFence(fence)
	var conversationID, initiatorID string
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT conversation_id,initiator_id FROM tasks WHERE id=$1 AND owner_id=$2`,
			fence.TaskID, fence.OwnerID).Scan(&conversationID, &initiatorID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return missingTaskError()
			}
			return fmt.Errorf("read task context for DAG settlement: %w", err)
		}
		return nil
	})
	if err != nil {
		return task.Task{}, err
	}
	if initiatorID != fence.InitiatorID {
		return task.Task{}, domain.NewError(domain.CodeForbidden, "task fence initiator does not match")
	}
	current.ConversationID = conversationID
	return current, nil
}

func taskFromDAGFence(fence app.DAGFence) task.Task {
	rev := fence.TaskRevision
	desired := fence.TaskRevision
	return task.Task{
		ID:                fence.TaskID,
		OwnerID:           fence.OwnerID,
		InitiatorID:       fence.InitiatorID,
		Status:            task.StatusRunning,
		ExecutionLocation: "server",
		CurrentRevision:   &rev,
		DesiredRevision:   &desired,
		AgentSessionID:    fence.AgentSessionID,
		AgentInstanceID:   fence.AgentInstanceID,
		AgentGeneration:   fence.AgentGeneration,
		Lease: task.Lease{
			Owner:   fence.LeaseOwner,
			Version: fence.LeaseVersion,
		},
		Authorization: task.Authorization{
			Version: fence.AuthorizationVersion,
		},
	}
}

func loadDAGAttemptByIDInTx(ctx context.Context, tx pgx.Tx, ownerID, taskID, attemptID string) (app.DAGAttempt, error) {
	var attempt app.DAGAttempt
	var state string
	var receiptID *string
	var verificationRev pgtype.Int8
	var settledAt *time.Time
	err := tx.QueryRow(ctx, `SELECT attempt_id,owner_id,task_id,task_revision,plan_revision,plan_step_id,attempt_no,
state,agent_session_id,agent_instance_id,agent_generation,lease_owner,lease_version,authorization_version,
claim_call_id,receipt_id,verification_state,verification_workspace_revision,ready_step_ids,created_at,updated_at,settled_at
FROM task_plan_node_attempts WHERE owner_id=$1 AND task_id=$2 AND attempt_id=$3`,
		ownerID, taskID, attemptID).Scan(&attempt.AttemptID, &attempt.OwnerID, &attempt.TaskID, &attempt.TaskRevision,
		&attempt.PlanRevision, &attempt.PlanStepID, &attempt.AttemptNo, &state, &attempt.AgentSessionID,
		&attempt.AgentInstanceID, &attempt.AgentGeneration, &attempt.LeaseOwner, &attempt.LeaseVersion,
		&attempt.AuthorizationVersion, &attempt.ClaimCallID, &receiptID, &attempt.VerificationState,
		&verificationRev, &attempt.ReadySteps, &attempt.CreatedAt, &attempt.UpdatedAt, &settledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.DAGAttempt{}, domain.NewError(domain.CodeNotFound, "task plan attempt not found")
	}
	if err != nil {
		return app.DAGAttempt{}, fmt.Errorf("read task plan attempt: %w", err)
	}
	attempt.State = app.TaskPlanAttemptState(state)
	if receiptID != nil {
		attempt.ReceiptID = *receiptID
	}
	if verificationRev.Valid {
		rev := verificationRev.Int64
		attempt.VerificationWorkspaceRevision = &rev
	}
	attempt.SettledAt = settledAt
	attempt.ReadySteps = nonNilStrings(attempt.ReadySteps)
	return attempt, nil
}

func loadLatestDAGAttemptsByStepInTx(ctx context.Context, tx pgx.Tx, ownerID, taskID string,
	taskRevision, planRevision int64) (map[string]app.DAGAttempt, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (plan_step_id)
attempt_id,owner_id,task_id,task_revision,plan_revision,plan_step_id,attempt_no,state,agent_session_id,
agent_instance_id,agent_generation,lease_owner,lease_version,authorization_version,claim_call_id,receipt_id,
verification_state,verification_workspace_revision,ready_step_ids,created_at,updated_at,settled_at
FROM task_plan_node_attempts
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
ORDER BY plan_step_id, attempt_no DESC`, ownerID, taskID, taskRevision, planRevision)
	if err != nil {
		return nil, fmt.Errorf("read latest attempts by step: %w", err)
	}
	defer rows.Close()
	result := make(map[string]app.DAGAttempt)
	for rows.Next() {
		attempt, err := scanDAGAttemptRow(rows)
		if err != nil {
			return nil, err
		}
		result[attempt.PlanStepID] = attempt
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate latest attempts by step: %w", err)
	}
	return result, nil
}

func loadAllDAGAttemptsByStepInTx(ctx context.Context, tx pgx.Tx, ownerID, taskID string,
	taskRevision, planRevision int64) (map[string][]app.DAGAttempt, error) {
	rows, err := tx.Query(ctx, `SELECT
attempt_id,owner_id,task_id,task_revision,plan_revision,plan_step_id,attempt_no,state,agent_session_id,
agent_instance_id,agent_generation,lease_owner,lease_version,authorization_version,claim_call_id,receipt_id,
verification_state,verification_workspace_revision,ready_step_ids,created_at,updated_at,settled_at
FROM task_plan_node_attempts
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
ORDER BY plan_step_id, attempt_no ASC`, ownerID, taskID, taskRevision, planRevision)
	if err != nil {
		return nil, fmt.Errorf("read all attempts by step: %w", err)
	}
	defer rows.Close()
	result := make(map[string][]app.DAGAttempt)
	for rows.Next() {
		attempt, err := scanDAGAttemptRow(rows)
		if err != nil {
			return nil, err
		}
		result[attempt.PlanStepID] = append(result[attempt.PlanStepID], attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate all attempts by step: %w", err)
	}
	return result, nil
}

func scanDAGAttemptRow(rows pgx.Rows) (app.DAGAttempt, error) {
	var attempt app.DAGAttempt
	var state string
	var receiptID *string
	var verificationRev pgtype.Int8
	var settledAt *time.Time
	if err := rows.Scan(&attempt.AttemptID, &attempt.OwnerID, &attempt.TaskID, &attempt.TaskRevision,
		&attempt.PlanRevision, &attempt.PlanStepID, &attempt.AttemptNo, &state, &attempt.AgentSessionID,
		&attempt.AgentInstanceID, &attempt.AgentGeneration, &attempt.LeaseOwner, &attempt.LeaseVersion,
		&attempt.AuthorizationVersion, &attempt.ClaimCallID, &receiptID, &attempt.VerificationState,
		&verificationRev, &attempt.ReadySteps, &attempt.CreatedAt, &attempt.UpdatedAt, &settledAt); err != nil {
		return app.DAGAttempt{}, fmt.Errorf("scan task plan attempt: %w", err)
	}
	attempt.State = app.TaskPlanAttemptState(state)
	if receiptID != nil {
		attempt.ReceiptID = *receiptID
	}
	if verificationRev.Valid {
		rev := verificationRev.Int64
		attempt.VerificationWorkspaceRevision = &rev
	}
	attempt.SettledAt = settledAt
	attempt.ReadySteps = nonNilStrings(attempt.ReadySteps)
	return attempt, nil
}

func normalizeDAGPlanForStore(plan task.Plan) task.Plan {
	steps := make([]task.PlanStep, len(plan.Steps))
	for i, step := range plan.Steps {
		if step.Status == "" {
			step.Status = task.PlanStepPending
		}
		step.DependsOn = nonNilStrings(step.DependsOn)
		step.Outputs = nonNilStrings(step.Outputs)
		step.CompletionCriteria = nonNilStrings(step.CompletionCriteria)
		steps[i] = step
	}
	plan.Steps = steps
	return plan
}

var _ app.DAGStore = (*Store)(nil)
var _ app.DAGService = (*Store)(nil)
