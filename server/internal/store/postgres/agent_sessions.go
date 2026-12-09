package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

const maxAgentChildSessionsPerTask = 16

func (s *Store) CreateAgentChildSession(ctx context.Context, request app.AgentChildSessionCreate) (app.AgentChildSession, bool, error) {
	fence := request.Fence
	if err := fence.Validate(); err != nil || request.ParentSessionID == "" ||
		request.SessionID == "" || request.SessionID == request.ParentSessionID || request.StepID == "" ||
		request.SpawnKey == "" || len(request.RequestHash) != 32 || request.Title == "" ||
		(request.PlanStepID == "") != (request.PlanRevision == 0) ||
		(request.PlanStepID != "" && (request.PlanRevision < 1 || !validTaskPlanStepID(request.PlanStepID))) ||
		!validStoredAgentToolNames(request.AllowedTools) || request.MaxChildren < 0 ||
		request.MaxChildren > app.AgentChildSessionMaxPerParentLimit {
		return app.AgentChildSession{}, false, domain.InvalidArgument("child_session", "child session fields are invalid")
	}
	toolNames := append([]string{}, request.AllowedTools...)
	allowedTools, err := json.Marshal(toolNames)
	if err != nil {
		return app.AgentChildSession{}, false, fmt.Errorf("encode child tool allowlist: %w", err)
	}
	var result app.AgentChildSession
	var replayed bool
	var inputPending bool
	var supersedingMessages []app.AgentConversationMessage
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if err != nil {
			return storeError("load child session Task plan fence", "task", err)
		}
		currentTask := taskDomain(taskRow)
		taskRevision := int64(0)
		if currentTask.CurrentRevision != nil {
			taskRevision = *currentTask.CurrentRevision
		}
		planFence, err := taskPlanChildBindingFenceInTx(ctx, tx, currentTask, request)
		if err != nil {
			return err
		}
		var parentOfParent, parentStepID string
		if request.RootCheckpointThroughSequence < -1 {
			return domain.InvalidArgument("child_session", "child root checkpoint baseline is invalid")
		}
		var parentRootThroughSequence int64
		var parentRootBaselineKnown, parentCancelRequested bool
		var parentAllowedTools []byte
		if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,''),COALESCE(step_id,''),root_checkpoint_through_seq,root_checkpoint_baseline_known,allowed_tools,cancel_requested_at IS NOT NULL FROM task_agent_sessions
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`, fence.TaskID, fence.OwnerID, request.ParentSessionID).
			Scan(&parentOfParent, &parentStepID, &parentRootThroughSequence, &parentRootBaselineKnown, &parentAllowedTools, &parentCancelRequested); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "parent Agent Session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock parent Agent Session: %w", err)
		}
		if request.ParentSessionID == fence.AgentSessionID {
			if parentOfParent != "" {
				return domain.NewError(domain.CodeUnauthenticated, "root Agent Session is unavailable")
			}
		} else {
			underRoot, err := agentSessionDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, request.ParentSessionID, fence.AgentSessionID)
			if err != nil {
				return fmt.Errorf("verify child parent ancestry: %w", err)
			}
			if parentOfParent == "" || !underRoot {
				return domain.NewError(domain.CodeUnauthenticated, "parent Agent Session is outside the active agent tree")
			}
			if parentOfParent != fence.AgentSessionID {
				return domain.NewError(domain.CodeInvalidState, "Agent Session delegation depth is exceeded")
			}
			var parentTools []string
			if err := json.Unmarshal(parentAllowedTools, &parentTools); err != nil || !validStoredAgentToolNames(parentTools) {
				return errors.New("stored parent Agent tool allowlist is invalid")
			}
			allowedByParent := make(map[string]struct{}, len(parentTools))
			for _, name := range parentTools {
				allowedByParent[name] = struct{}{}
			}
			for _, name := range toolNames {
				if _, ok := allowedByParent[name]; !ok {
					return domain.NewError(domain.CodeForbidden, "child Agent tool exceeds the parent allowlist")
				}
			}
			var parentStepStatus string
			if err := tx.QueryRow(ctx, `SELECT status FROM task_steps WHERE task_id=$1 AND id=$2 FOR UPDATE`,
				fence.TaskID, parentStepID).Scan(&parentStepStatus); err != nil {
				return fmt.Errorf("lock parent Agent TaskStep: %w", err)
			}
			if parentStepStatus != string(task.StepRunning) {
				return domain.NewError(domain.CodeInvalidState, "parent Agent Session is not running")
			}
		}
		var existingStepID string
		var existingRequestHash, existingAllowedTools []byte
		if err := tx.QueryRow(ctx, `SELECT s.task_id,s.session_id,s.parent_session_id,s.spawn_key,s.display_name,s.step_id,s.checkpoint_through_seq,s.root_checkpoint_through_seq,s.checkpoint_digest,s.allowed_tools,
s.is_background,s.cancel_requested_at IS NOT NULL,
st.sequence,st.kind,st.status,st.title,st.summary,st.created_at,st.summary_truncated,s.task_revision,COALESCE(s.result_bytes,0),COALESCE(s.result_sha256,''::bytea)
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.parent_session_id=$3 AND s.spawn_key=$4
			FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, request.ParentSessionID, request.SpawnKey).Scan(
			&result.TaskID, &result.SessionID, &result.ParentSessionID, &result.SpawnKey, &result.DisplayName, &existingStepID, &result.CheckpointThrough, &result.RootCheckpointThroughSequence, &result.CheckpointDigest, &existingAllowedTools,
			&result.Background, &result.CancelRequested,
			&result.Step.Sequence, &result.Step.Kind, &result.Step.Status, &result.Step.Title, &result.Step.Summary,
			&result.Step.CreatedAt, &result.Step.SummaryTruncated, &result.TaskRevision, &result.ResultBytes, &result.ResultSHA256); err == nil {
			if err := tx.QueryRow(ctx, `SELECT request_hash FROM task_agent_sessions WHERE task_id=$1 AND session_id=$2`,
				fence.TaskID, result.SessionID).Scan(&existingRequestHash); err != nil {
				return fmt.Errorf("read existing child request hash: %w", err)
			}
			if !bytes.Equal(existingRequestHash, request.RequestHash) {
				return domain.NewError(domain.CodeIdempotencyConflict, "child spawn key was reused with different arguments")
			}
			if err := json.Unmarshal(existingAllowedTools, &result.AllowedTools); err != nil || !validStoredAgentToolNames(result.AllowedTools) {
				return errors.New("stored child tool allowlist is invalid")
			}
			if !sameAgentToolNames(result.AllowedTools, toolNames) {
				return domain.NewError(domain.CodeIdempotencyConflict, "child spawn key changed its tool allowlist")
			}
			if result.Background != request.Background {
				return domain.NewError(domain.CodeIdempotencyConflict, "child spawn key changed its execution mode")
			}
			if result.RootCheckpointThroughSequence != request.RootCheckpointThroughSequence {
				return domain.NewError(domain.CodeIdempotencyConflict, "child spawn key changed its root checkpoint baseline")
			}
			result.Step.ID, result.Step.TaskID = existingStepID, fence.TaskID
			if planFence != nil {
				binding := taskPlanStepExecutionBinding{kind: planStepExecutionChild, executionID: result.SessionID,
					agentSessionID: request.ParentSessionID, callID: request.SpawnKey, childStepID: existingStepID,
					authorizationVersion: currentTask.Authorization.Version}
				if err := verifyTaskPlanStepExecutionSource(ctx, tx, *planFence, &binding); err != nil {
					return err
				}
				if err := requireExistingTaskPlanStepOperationBindingInTx(ctx, tx, *planFence, request.PlanStepID, binding); err != nil {
					return err
				}
			}
			replayed = true
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read existing child Agent Session: %w", err)
		}
		// Check dependencies only after looking up the spawn identity. Reusing a
		// spawn key with changed plan metadata must fail as an idempotency conflict
		// even when the newly selected step is not currently ready.
		if planFence != nil {
			ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, *planFence, request.PlanStepID)
			if err != nil {
				return err
			}
			if !ready {
				return taskPlanStepBindingConflict(reason)
			}
		}
		if parentCancelRequested {
			return domain.NewError(domain.CodeInvalidState, "parent Agent Session cancellation is pending")
		}
		if request.RootCheckpointThroughSequence != parentRootThroughSequence {
			return domain.NewError(domain.CodeConflict, "child root checkpoint baseline changed before spawn")
		}
		operationCallID := request.SpawnKey
		if request.ParentSessionID != fence.AgentSessionID {
			operationCallID = app.AgentSessionToolCallID(fence.TaskID, request.ParentSessionID, request.SpawnKey)
		}
		operationKey := app.AgentOperationKey(operationCallID)
		storedMessages, hasStoredSupersession, err := readTaskAgentToolSupersession(ctx, tx,
			app.ModelTaskFence{TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID}, operationKey)
		if err != nil {
			return err
		}
		if hasStoredSupersession {
			inputPending = true
			supersedingMessages = storedMessages
			return nil
		}
		supersedingMessages, err = pendingTaskAgentToolMessagesForOperation(ctx, tx, fence.TaskID, fence.OwnerID, operationKey)
		if err != nil {
			return err
		}
		if len(supersedingMessages) != 0 {
			if err := persistTaskAgentToolSupersession(ctx, tx, fence.TaskID, fence.OwnerID, operationKey, supersedingMessages); err != nil {
				return err
			}
			inputPending = true
			return nil
		}
		if !parentRootBaselineKnown {
			return domain.NewError(domain.CodeInvalidState, "parent Agent Session has no trustworthy root checkpoint baseline")
		}
		var childCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_agent_sessions WHERE task_id=$1 AND parent_session_id IS NOT NULL`,
			fence.TaskID).Scan(&childCount); err != nil {
			return fmt.Errorf("count child Agent Sessions: %w", err)
		}
		if childCount >= maxAgentChildSessionsPerTask {
			return domain.NewError(domain.CodeQuotaExceeded, "Task child Agent limit exceeded")
		}
		if request.MaxChildren > 0 {
			var siblingCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND parent_session_id=$3`,
				fence.TaskID, fence.OwnerID, request.ParentSessionID).Scan(&siblingCount); err != nil {
				return fmt.Errorf("count sibling child Agent Sessions: %w", err)
			}
			if siblingCount >= request.MaxChildren {
				return domain.NewError(domain.CodeQuotaExceeded, "parent Agent child limit exceeded")
			}
		}
		var lastSequence int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0) FROM task_steps WHERE task_id=$1`, fence.TaskID).Scan(&lastSequence); err != nil {
			return fmt.Errorf("read last TaskStep sequence: %w", err)
		}
		if lastSequence == math.MaxInt64 {
			return domain.NewError(domain.CodeInvalidState, "TaskStep sequence is exhausted")
		}
		sequence := lastSequence + 1
		displayName := fmt.Sprintf("SUBAGENT %02d", childCount+1)
		if err := tx.QueryRow(ctx, `INSERT INTO task_steps(id,task_id,sequence,kind,status,title,summary)
VALUES ($1,$2,$3,'subagent','running',$4,$5) RETURNING created_at`, request.StepID, fence.TaskID, sequence, request.Title, request.Summary).Scan(&result.Step.CreatedAt); err != nil {
			return fmt.Errorf("create child TaskStep: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_agent_sessions(task_id,owner_id,session_id,parent_session_id,step_id,spawn_key,request_hash,allowed_tools,is_background,task_revision,root_checkpoint_through_seq,root_checkpoint_baseline_known,display_name)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,(SELECT current_revision FROM tasks WHERE id=$1),$10,true,$11)`, fence.TaskID, fence.OwnerID, request.SessionID, request.ParentSessionID,
			request.StepID, request.SpawnKey, request.RequestHash, string(allowedTools), request.Background, request.RootCheckpointThroughSequence, displayName); err != nil {
			return fmt.Errorf("create child Agent Session: %w", err)
		}
		result.DisplayName = displayName
		if planFence != nil {
			binding := taskPlanStepExecutionBinding{kind: planStepExecutionChild, executionID: request.SessionID,
				agentSessionID: request.ParentSessionID, callID: request.SpawnKey, childStepID: request.StepID,
				authorizationVersion: currentTask.Authorization.Version}
			if err := verifyTaskPlanStepExecutionSource(ctx, tx, *planFence, &binding); err != nil {
				return err
			}
			if err := persistTaskPlanStepExecutionBindingInTx(ctx, tx, *planFence, request.PlanStepID, binding, true); err != nil {
				return err
			}
		}
		sequenceNumber, err := incrementTaskEventSequence(ctx, tx, fence.TaskID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]string{"phase": "subagent_started", "step_id": request.StepID,
			"session_id": request.SessionID, "parent_session_id": request.ParentSessionID})
		if err != nil {
			return fmt.Errorf("encode child session event: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: fence.TaskID, Sequence: sequenceNumber,
			Type: "task.step", Payload: payload}); err != nil {
			return err
		}
		result = app.AgentChildSession{TaskID: fence.TaskID, SessionID: request.SessionID, ParentSessionID: request.ParentSessionID, SpawnKey: request.SpawnKey, DisplayName: displayName,
			TaskRevision: taskRevision,
			Step: task.Step{ID: request.StepID, TaskID: fence.TaskID, Sequence: sequence, Kind: "subagent", Status: task.StepRunning,
				Title: request.Title, Summary: request.Summary, CreatedAt: result.Step.CreatedAt},
			CheckpointThrough: -1, RootCheckpointThroughSequence: request.RootCheckpointThroughSequence,
			AllowedTools: toolNames, Background: request.Background}
		return nil
	})
	if err == nil && inputPending {
		return app.AgentChildSession{}, false, app.NewTaskInputPendingError(supersedingMessages)
	}
	return result, replayed, err
}

func taskPlanChildBindingFenceInTx(ctx context.Context, tx pgx.Tx, current task.Task,
	request app.AgentChildSessionCreate) (*taskPlanStepBindingFence, error) {
	if request.PlanStepID == "" {
		if current.CurrentRevision == nil {
			return nil, nil
		}
		plan, err := latestTaskPlan(ctx, tx, current.ID, *current.CurrentRevision)
		if err != nil {
			return nil, err
		}
		if plan != nil {
			return nil, taskPlanStepBindingConflict(planStepReadinessStepMissing)
		}
		return nil, nil
	}
	fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, request.PlanRevision, request.PlanStepID,
		current.Authorization.Version, true)
	if err != nil {
		return nil, err
	}
	if blocked != "" {
		return nil, taskPlanStepBindingConflict(blocked)
	}
	return &fence, nil
}

func (s *Store) GetAgentChildSession(ctx context.Context, fence app.AgentInstanceFence, actorSessionID, sessionID string) (app.AgentChildSession, error) {
	if err := fence.Validate(); err != nil || sessionID == "" || sessionID == fence.AgentSessionID {
		return app.AgentChildSession{}, domain.InvalidArgument("child_session", "child session identity is invalid")
	}
	var result app.AgentChildSession
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, actorSessionID); err != nil {
			return err
		}
		var parentSessionID string
		var stepStatus string
		var allowedTools []byte
		if err := tx.QueryRow(ctx, `SELECT s.task_id,s.session_id,s.parent_session_id,s.spawn_key,s.display_name,s.checkpoint_through_seq,s.root_checkpoint_through_seq,s.checkpoint_digest,s.allowed_tools,
s.is_background,s.cancel_requested_at IS NOT NULL,
st.id,st.sequence,st.kind,st.status,st.title,st.summary,st.created_at,st.summary_truncated,s.task_revision,COALESCE(s.result_bytes,0),COALESCE(s.result_sha256,''::bytea)
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3
FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, sessionID).Scan(
			&result.TaskID, &result.SessionID, &parentSessionID, &result.SpawnKey, &result.DisplayName, &result.CheckpointThrough, &result.RootCheckpointThroughSequence, &result.CheckpointDigest, &allowedTools,
			&result.Background, &result.CancelRequested,
			&result.Step.ID, &result.Step.Sequence, &result.Step.Kind, &stepStatus, &result.Step.Title, &result.Step.Summary,
			&result.Step.CreatedAt, &result.Step.SummaryTruncated, &result.TaskRevision, &result.ResultBytes, &result.ResultSHA256); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent Session is unavailable")
		} else if err != nil {
			return fmt.Errorf("read child Agent Session: %w", err)
		}
		underActor, err := agentSessionStrictlyDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, sessionID, actorSessionID)
		if err != nil {
			return fmt.Errorf("verify child Agent Session ancestry: %w", err)
		}
		if !underActor {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent Session is outside the actor's subtree")
		}
		result.ParentSessionID, result.Step.TaskID = parentSessionID, result.TaskID
		result.Step.Status = task.StepStatus(stepStatus)
		if err := json.Unmarshal(allowedTools, &result.AllowedTools); err != nil || !validStoredAgentToolNames(result.AllowedTools) {
			return errors.New("stored child tool allowlist is invalid")
		}
		return nil
	})
	return result, err
}

func (s *Store) ListAgentChildSessions(ctx context.Context, fence app.AgentInstanceFence, actorSessionID string) ([]app.AgentChildSession, error) {
	if err := fence.Validate(); err != nil || actorSessionID == "" {
		return nil, domain.InvalidArgument("child_session", "child session fence is invalid")
	}
	result := make([]app.AgentChildSession, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, actorSessionID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT s.task_id,s.session_id,s.parent_session_id,s.spawn_key,s.display_name,s.checkpoint_through_seq,s.root_checkpoint_through_seq,s.checkpoint_digest,s.allowed_tools,
s.is_background,s.cancel_requested_at IS NOT NULL,
st.id,st.sequence,st.kind,st.status,st.title,st.summary,st.created_at,st.summary_truncated,s.task_revision,COALESCE(s.result_bytes,0),COALESCE(s.result_sha256,''::bytea)
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.parent_session_id=$3
ORDER BY st.sequence FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, actorSessionID)
		if err != nil {
			return fmt.Errorf("list child Agent Sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var child app.AgentChildSession
			var status string
			var allowedTools []byte
			if err := rows.Scan(&child.TaskID, &child.SessionID, &child.ParentSessionID, &child.SpawnKey, &child.DisplayName, &child.CheckpointThrough, &child.RootCheckpointThroughSequence, &child.CheckpointDigest,
				&allowedTools, &child.Background, &child.CancelRequested, &child.Step.ID, &child.Step.Sequence, &child.Step.Kind,
				&status, &child.Step.Title, &child.Step.Summary, &child.Step.CreatedAt, &child.Step.SummaryTruncated, &child.TaskRevision, &child.ResultBytes, &child.ResultSHA256); err != nil {
				return fmt.Errorf("scan child Agent Session: %w", err)
			}
			child.Step.TaskID, child.Step.Status = child.TaskID, task.StepStatus(status)
			if err := json.Unmarshal(allowedTools, &child.AllowedTools); err != nil || !validStoredAgentToolNames(child.AllowedTools) {
				return errors.New("stored child Agent tool allowlist is invalid")
			}
			result = append(result, child)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate child Agent Sessions: %w", err)
		}
		return nil
	})
	return result, err
}

func (s *Store) RequestAgentChildSessionCancel(ctx context.Context, fence app.AgentInstanceFence, actorSessionID, sessionID, operationKey string) (app.AgentChildSession, bool, error) {
	if err := fence.Validate(); err != nil || actorSessionID == "" || sessionID == "" || sessionID == fence.AgentSessionID ||
		actorSessionID == sessionID || !validAgentToolOperationKey(operationKey) {
		return app.AgentChildSession{}, false, domain.InvalidArgument("child_session", "background job cancellation is invalid")
	}
	var result app.AgentChildSession
	var replayed bool
	var inputPending bool
	var supersedingMessages []app.AgentConversationMessage
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, actorSessionID); err != nil {
			return err
		}
		var parentSessionID, stepStatus string
		var allowedTools []byte
		if err := tx.QueryRow(ctx, `SELECT s.task_id,s.session_id,s.parent_session_id,s.spawn_key,s.display_name,s.checkpoint_through_seq,s.root_checkpoint_through_seq,s.checkpoint_digest,s.allowed_tools,
s.is_background,s.cancel_requested_at IS NOT NULL,
st.id,st.sequence,st.kind,st.status,st.title,st.summary,st.created_at,st.summary_truncated,s.task_revision,COALESCE(s.result_bytes,0),COALESCE(s.result_sha256,''::bytea)
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3
FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, sessionID).Scan(
			&result.TaskID, &result.SessionID, &parentSessionID, &result.SpawnKey, &result.DisplayName, &result.CheckpointThrough, &result.RootCheckpointThroughSequence, &result.CheckpointDigest, &allowedTools,
			&result.Background, &result.CancelRequested, &result.Step.ID, &result.Step.Sequence, &result.Step.Kind, &stepStatus,
			&result.Step.Title, &result.Step.Summary, &result.Step.CreatedAt, &result.Step.SummaryTruncated, &result.TaskRevision, &result.ResultBytes, &result.ResultSHA256); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "background Agent Session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock background Agent Session for cancellation: %w", err)
		}
		underActor, err := agentSessionStrictlyDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, sessionID, actorSessionID)
		if err != nil {
			return fmt.Errorf("verify background Agent Session ancestry: %w", err)
		}
		if !underActor {
			return domain.NewError(domain.CodeUnauthenticated, "background Agent Session is outside the actor's subtree")
		}
		result.ParentSessionID, result.Step.TaskID, result.Step.Status = parentSessionID, result.TaskID, task.StepStatus(stepStatus)
		if err := json.Unmarshal(allowedTools, &result.AllowedTools); err != nil || !validStoredAgentToolNames(result.AllowedTools) {
			return errors.New("stored background Agent tool allowlist is invalid")
		}
		if !result.Background {
			return domain.NewError(domain.CodeInvalidState, "Agent Session is not a background job")
		}
		mappedSessionID, mappingErr := taskAgentChildCancelOperationSession(ctx, tx, fence.TaskID, fence.OwnerID, operationKey)
		if mappingErr != nil && !errors.Is(mappingErr, pgx.ErrNoRows) {
			return mappingErr
		}
		if mappingErr == nil {
			if mappedSessionID != sessionID {
				return domain.NewError(domain.CodeIdempotencyConflict, "background job cancel call was reused for a different job")
			}
			replayed = true
			return nil
		}
		storedMessages, hasStoredSupersession, err := readTaskAgentToolSupersession(ctx, tx,
			app.ModelTaskFence{TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID}, operationKey)
		if err != nil {
			return err
		}
		if hasStoredSupersession {
			inputPending = true
			supersedingMessages = storedMessages
			return nil
		}
		if actorSessionID != fence.AgentSessionID {
			cancelling, err := agentSessionCancellationPending(ctx, tx, fence.TaskID, fence.OwnerID, actorSessionID)
			if err != nil {
				return err
			}
			if cancelling {
				return domain.NewError(domain.CodeInvalidState, "Agent Session or ancestor cancellation is pending")
			}
		}
		if result.CancelRequested {
			if err := persistTaskAgentChildCancelOperation(ctx, tx, fence.TaskID, fence.OwnerID, operationKey, sessionID); err != nil {
				return err
			}
			replayed = true
			return nil
		}
		supersedingMessages, err = pendingTaskAgentToolMessagesForOperation(ctx, tx, fence.TaskID, fence.OwnerID, operationKey)
		if err != nil {
			return err
		}
		if len(supersedingMessages) != 0 {
			if err := persistTaskAgentToolSupersession(ctx, tx, fence.TaskID, fence.OwnerID, operationKey, supersedingMessages); err != nil {
				return err
			}
			inputPending = true
			return nil
		}
		if result.Step.Status != task.StepRunning {
			return domain.NewError(domain.CodeInvalidState, "background Agent Session is terminal")
		}
		if _, err := tx.Exec(ctx, `UPDATE task_agent_sessions SET cancel_requested_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 AND cancel_requested_at IS NULL`, fence.TaskID, fence.OwnerID, sessionID); err != nil {
			return fmt.Errorf("request background Agent cancellation: %w", err)
		}
		if err := persistTaskAgentChildCancelOperation(ctx, tx, fence.TaskID, fence.OwnerID, operationKey, sessionID); err != nil {
			return err
		}
		result.CancelRequested = true
		sequenceNumber, err := incrementTaskEventSequence(ctx, tx, fence.TaskID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]string{"phase": "subagent_cancel_requested", "step_id": result.Step.ID,
			"session_id": sessionID})
		if err != nil {
			return fmt.Errorf("encode child cancellation event: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: fence.TaskID, Sequence: sequenceNumber,
			Type: "task.step", Payload: payload}); err != nil {
			return err
		}
		return requestActiveAgentDescendantCancellations(ctx, tx, fence.TaskID, fence.OwnerID, sessionID)
	})
	if err == nil && inputPending {
		return app.AgentChildSession{}, false, app.NewTaskInputPendingError(supersedingMessages)
	}
	return result, replayed, err
}

func taskAgentChildCancelOperationSession(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey string) (string, error) {
	var sessionID string
	if err := tx.QueryRow(ctx, `SELECT session_id FROM task_agent_child_cancel_operations
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, taskID, ownerID, operationKey).Scan(&sessionID); err != nil {
		return "", err
	}
	return sessionID, nil
}

func persistTaskAgentChildCancelOperation(ctx context.Context, tx pgx.Tx, taskID, ownerID, operationKey, sessionID string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO task_agent_child_cancel_operations(task_id,owner_id,operation_key,session_id)
VALUES ($1,$2,$3,$4) ON CONFLICT (task_id,operation_key) DO NOTHING`, taskID, ownerID, operationKey, sessionID); err != nil {
		return fmt.Errorf("record durable background Agent cancellation call: %w", err)
	}
	var storedSessionID string
	if err := tx.QueryRow(ctx, `SELECT session_id FROM task_agent_child_cancel_operations
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3`, taskID, ownerID, operationKey).Scan(&storedSessionID); err != nil {
		return fmt.Errorf("verify durable background Agent cancellation call: %w", err)
	}
	if storedSessionID != sessionID {
		return domain.NewError(domain.CodeIdempotencyConflict, "background job cancel call was reused for a different job")
	}
	return nil
}

// requestActiveTaskAgentChildCancellations records cancellation intent for all
// active background descendants of the Task's currently fenced root session.
// Synchronous child Agents are stopped with the root process tree and do not
// have a separate background-cancellation flag. The caller holds the Task row
// lock while changing the Task to cancelling, so no new child can be created.
func requestActiveTaskAgentChildCancellations(ctx context.Context, tx pgx.Tx, taskID, ownerID string) error {
	var rootSessionID string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(agent_session_id,'') FROM tasks WHERE id=$1 AND owner_id=$2`, taskID, ownerID).
		Scan(&rootSessionID); err != nil {
		return fmt.Errorf("read root Agent Session for Task cancellation: %w", err)
	}
	if rootSessionID == "" {
		return nil
	}
	return requestActiveAgentDescendantCancellations(ctx, tx, taskID, ownerID, rootSessionID)
}

// The caller holds the Task lock, so a cancelled parent cannot race a new spawn.
func requestActiveAgentDescendantCancellations(ctx context.Context, tx pgx.Tx, taskID, ownerID, parentSessionID string) error {
	rows, err := tx.Query(ctx, `WITH RECURSIVE descendants(session_id) AS (
  SELECT session_id FROM task_agent_sessions
  WHERE task_id=$1 AND owner_id=$2 AND parent_session_id=$3
  UNION
  SELECT child.session_id FROM task_agent_sessions child
  JOIN descendants parent ON child.parent_session_id=parent.session_id
  WHERE child.task_id=$1 AND child.owner_id=$2
)
SELECT s.session_id,s.parent_session_id,s.step_id
FROM descendants d
JOIN task_agent_sessions s ON s.task_id=$1 AND s.owner_id=$2 AND s.session_id=d.session_id
JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.cancel_requested_at IS NULL AND st.status IN ('queued','running','waiting_user')
  AND s.is_background
ORDER BY st.sequence
FOR UPDATE OF s,st`, taskID, ownerID, parentSessionID)
	if err != nil {
		return fmt.Errorf("lock active child Agent Sessions for Task cancellation: %w", err)
	}
	type child struct{ sessionID, parentSessionID, stepID string }
	children := make([]child, 0)
	for rows.Next() {
		var value child
		if err := rows.Scan(&value.sessionID, &value.parentSessionID, &value.stepID); err != nil {
			rows.Close()
			return fmt.Errorf("read active child Agent Session for Task cancellation: %w", err)
		}
		children = append(children, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate active child Agent Sessions for Task cancellation: %w", err)
	}
	rows.Close()
	for _, child := range children {
		updated, err := tx.Exec(ctx, `UPDATE task_agent_sessions SET cancel_requested_at=clock_timestamp()
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 AND cancel_requested_at IS NULL`, taskID, ownerID, child.sessionID)
		if err != nil {
			return fmt.Errorf("persist child Agent cancellation intent: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "child Agent Session changed during Task cancellation")
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, taskID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]string{"phase": "subagent_cancel_requested", "session_id": child.sessionID,
			"parent_session_id": child.parentSessionID, "step_id": child.stepID})
		if err != nil {
			return fmt.Errorf("encode child Agent cancellation event: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: taskID, Sequence: sequence, Type: "task.step", Payload: payload}); err != nil {
			return err
		}
	}
	return nil
}

func validStoredAgentToolNames(names []string) bool {
	if len(names) > 64 {
		return false
	}
	previous := ""
	for _, name := range names {
		if len(name) == 0 || len(name) > 128 || name <= previous {
			return false
		}
		for _, char := range name {
			if char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '_' || char == '-' {
				continue
			}
			return false
		}
		previous = name
	}
	return true
}

func sameAgentToolNames(left, right []string) bool {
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

func (s *Store) SettleAgentChildSession(ctx context.Context, fence app.AgentInstanceFence, actorSessionID, sessionID string,
	status task.StepStatus, checkpointThrough int64, checkpointDigest []byte, summary string, summaryTruncated bool,
	resultBytes int64, resultSHA256 []byte) (app.AgentChildSession, bool, error) {
	if err := fence.Validate(); err != nil || sessionID == "" || sessionID == fence.AgentSessionID ||
		(status != task.StepSucceeded && status != task.StepFailed && status != task.StepUnknown) || !app.ValidAgentChildSummary(summary) {
		return app.AgentChildSession{}, false, domain.InvalidArgument("child_session", "child session settlement is invalid")
	}
	if actorSessionID == "" || actorSessionID == sessionID || checkpointThrough < -1 || checkpointThrough > 1<<53-1 ||
		(checkpointThrough == -1 && len(checkpointDigest) != 0) || (checkpointThrough >= 0 && len(checkpointDigest) != sha256.Size) ||
		(status == task.StepSucceeded && checkpointThrough < 0) || !utf8.ValidString(summary) || resultBytes < 0 ||
		resultBytes > 1<<20 || (resultBytes == 0) != (len(resultSHA256) == 0) ||
		(resultBytes > 0 && len(resultSHA256) != sha256.Size) || (status == task.StepSucceeded && resultBytes == 0) {
		return app.AgentChildSession{}, false, domain.InvalidArgument("child_session", "child session settlement is invalid")
	}
	var result app.AgentChildSession
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, actorSessionID); err != nil {
			return err
		}
		var parentSessionID, stepStatus string
		var allowedTools []byte
		if err := tx.QueryRow(ctx, `SELECT s.task_id,s.session_id,s.parent_session_id,s.spawn_key,s.display_name,s.checkpoint_through_seq,s.root_checkpoint_through_seq,s.checkpoint_digest,s.allowed_tools,
s.is_background,s.cancel_requested_at IS NOT NULL,
st.id,st.sequence,st.kind,st.status,st.title,st.summary,st.created_at,st.summary_truncated,s.task_revision,COALESCE(s.result_bytes,0),COALESCE(s.result_sha256,''::bytea)
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3 AND s.parent_session_id=$4
FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, sessionID, actorSessionID).Scan(
			&result.TaskID, &result.SessionID, &parentSessionID, &result.SpawnKey, &result.DisplayName, &result.CheckpointThrough, &result.RootCheckpointThroughSequence, &result.CheckpointDigest, &allowedTools,
			&result.Background, &result.CancelRequested,
			&result.Step.ID, &result.Step.Sequence, &result.Step.Kind, &stepStatus, &result.Step.Title, &result.Step.Summary,
			&result.Step.CreatedAt, &result.Step.SummaryTruncated, &result.TaskRevision, &result.ResultBytes, &result.ResultSHA256); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent Session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock child Agent Session for settlement: %w", err)
		}
		underRoot, err := agentSessionDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, sessionID, fence.AgentSessionID)
		if err != nil {
			return fmt.Errorf("verify child Agent Session settlement ancestry: %w", err)
		}
		if !underRoot {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent Session is outside the active agent tree")
		}
		result.ParentSessionID, result.Step.TaskID = parentSessionID, result.TaskID
		result.Step.Status = task.StepStatus(stepStatus)
		if err := json.Unmarshal(allowedTools, &result.AllowedTools); err != nil || !validStoredAgentToolNames(result.AllowedTools) {
			return errors.New("stored child tool allowlist is invalid")
		}
		if result.CheckpointThrough != checkpointThrough || !bytes.Equal(result.CheckpointDigest, checkpointDigest) {
			return domain.NewError(domain.CodeInvalidState, "child Agent Session checkpoint head changed before settlement")
		}
		if result.Step.Status == status {
			if result.Step.Summary != summary || result.Step.SummaryTruncated != summaryTruncated ||
				result.ResultBytes != resultBytes || !bytes.Equal(result.ResultSHA256, resultSHA256) {
				return domain.NewError(domain.CodeIdempotencyConflict, "child Agent Session settlement changed")
			}
			if status == task.StepUnknown {
				if err := markTaskPlanAttemptSourceUnknownInTx(ctx, tx, fence.TaskID, planStepExecutionChild, sessionID); err != nil {
					return err
				}
			}
			replayed = true
			return nil
		}
		if result.Step.Status != task.StepRunning {
			return domain.NewError(domain.CodeInvalidState, "child Agent Session is not running")
		}
		if status == task.StepSucceeded {
			cancelling, err := agentSessionCancellationPending(ctx, tx, fence.TaskID, fence.OwnerID, sessionID)
			if err != nil {
				return err
			}
			if cancelling {
				return domain.NewError(domain.CodeInvalidState, "cancelled Agent Session or descendant cannot settle as succeeded")
			}
		}
		updated, err := tx.Exec(ctx, `UPDATE task_steps SET status=$3,summary=$4,summary_truncated=$5 WHERE task_id=$1 AND id=$2 AND status='running'`,
			fence.TaskID, result.Step.ID, string(status), summary, summaryTruncated)
		if err != nil {
			return fmt.Errorf("settle child Agent TaskStep: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return domain.NewError(domain.CodeInvalidState, "child Agent TaskStep changed before settlement")
		}
		if _, err := tx.Exec(ctx, `UPDATE task_agent_sessions SET result_bytes=$4,result_sha256=$5
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3`, fence.TaskID, fence.OwnerID, sessionID, nullableAgentResultBytes(resultBytes), nullableAgentResultDigest(resultSHA256)); err != nil {
			return fmt.Errorf("persist child Agent result reference: %w", err)
		}
		if status == task.StepUnknown {
			if err := markTaskPlanAttemptSourceUnknownInTx(ctx, tx, fence.TaskID, planStepExecutionChild, sessionID); err != nil {
				return err
			}
		}
		result.Step.Status, result.Step.Summary, result.Step.SummaryTruncated = status, summary, summaryTruncated
		result.ResultBytes, result.ResultSHA256 = resultBytes, append([]byte(nil), resultSHA256...)
		sequenceNumber, err := incrementTaskEventSequence(ctx, tx, fence.TaskID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]string{"phase": "subagent_settled", "step_id": result.Step.ID,
			"session_id": sessionID, "status": string(status)})
		if err != nil {
			return fmt.Errorf("encode child session settlement event: %w", err)
		}
		if err := insertTaskEvent(ctx, tx, task.Event{TaskID: fence.TaskID, Sequence: sequenceNumber,
			Type: "task.step", Payload: payload}); err != nil {
			return err
		}
		return nil
	})
	return result, replayed, err
}

func nullableAgentResultBytes(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

func nullableAgentResultDigest(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func agentSessionStrictlyDescendsFrom(ctx context.Context, tx pgx.Tx, taskID, ownerID, sessionID, ancestorSessionID string) (bool, error) {
	var belongs bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE lineage(session_id,parent_session_id,path) AS (
 SELECT session_id,parent_session_id,ARRAY[session_id] FROM task_agent_sessions
 WHERE task_id=$1 AND owner_id=$2 AND session_id=$3
 UNION ALL
 SELECT p.session_id,p.parent_session_id,l.path || p.session_id
 FROM task_agent_sessions p JOIN lineage l ON p.session_id=l.parent_session_id
 WHERE p.task_id=$1 AND p.owner_id=$2 AND NOT p.session_id=ANY(l.path)
)
SELECT EXISTS(SELECT 1 FROM lineage WHERE session_id=$4 AND session_id<>$3)`, taskID, ownerID, sessionID, ancestorSessionID).Scan(&belongs)
	if err != nil {
		return false, fmt.Errorf("read Agent Session subtree ancestry: %w", err)
	}
	return belongs, nil
}

func lockAgentChildSessionActor(ctx context.Context, tx pgx.Tx, fence app.AgentInstanceFence, actorSessionID string) error {
	if actorSessionID == "" {
		return domain.NewError(domain.CodeUnauthenticated, "child Agent Session actor is unavailable")
	}
	if actorSessionID == fence.AgentSessionID {
		return nil
	}
	var parentSessionID, stepID, status string
	if err := tx.QueryRow(ctx, `SELECT s.parent_session_id,st.id,st.status
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3
FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, actorSessionID).Scan(&parentSessionID, &stepID, &status); errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeUnauthenticated, "child Agent Session actor is unavailable")
	} else if err != nil {
		return fmt.Errorf("lock child Agent Session actor: %w", err)
	}
	if parentSessionID == "" || status != string(task.StepRunning) {
		return domain.NewError(domain.CodeUnauthenticated, "child Agent Session actor is outside the active execution tree")
	}
	underRoot, err := agentSessionDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, actorSessionID, fence.AgentSessionID)
	if err != nil {
		return fmt.Errorf("verify child Agent Session actor ancestry: %w", err)
	}
	if !underRoot {
		return domain.NewError(domain.CodeUnauthenticated, "child Agent Session actor is outside the active execution tree")
	}
	return nil
}

func lockCurrentAgentChildSessionTask(ctx context.Context, tx pgx.Tx, fence app.AgentInstanceFence) error {
	current, err := lockAuthorizedAgentTask(ctx, tx, fence)
	if err != nil {
		return err
	}
	if current.InstanceID != fence.AgentInstanceID || current.Generation != fence.AgentGeneration || current.SessionID != fence.AgentSessionID ||
		current.EngineVersion != fence.EngineVersion || current.ProfileVersion != fence.ProfileVersion {
		return domain.NewError(domain.CodeUnauthenticated, "child session authorization is unavailable")
	}
	instance, err := lockAgentInstance(ctx, tx, fence.TaskID, fence.OwnerID, fence.AgentGeneration)
	if err != nil {
		return err
	}
	if instance.Fence != fence || instance.State != "active" {
		return domain.NewError(domain.CodeUnauthenticated, "child session authorization is unavailable")
	}
	return lockActiveAgentLease(ctx, tx, fence)
}

func scanAgentChildSessionMessage(row pgx.Row) (app.StoredAgentChildSessionMessage, error) {
	var value app.StoredAgentChildSessionMessage
	var checkpointDigest []byte
	var state string
	err := row.Scan(&value.TaskID, &value.OwnerID, &value.TaskRevision, &value.ConversationID, &value.AgentInstanceID,
		&value.AgentGeneration, &value.AuthorizationVersion, &value.ParentSessionID, &value.ChildSessionID,
		&value.OperationKey, &value.MessageID, &value.Ciphertext, &value.ContentSHA256, &state,
		&value.ClaimAgentGeneration, &value.ClaimLeaseVersion, &value.CheckpointSequence,
		&value.CheckpointThrough, &checkpointDigest)
	if err != nil {
		return app.StoredAgentChildSessionMessage{}, err
	}
	value.CheckpointDigest = append([]byte(nil), checkpointDigest...)
	value.Status = app.AgentChildSessionMessageStatus(state)
	value.Ciphertext = append([]byte(nil), value.Ciphertext...)
	value.ContentSHA256 = append([]byte(nil), value.ContentSHA256...)
	return value, nil
}

func agentTaskRevisionState(value task.Task) (int64, bool) {
	current, desired := int64(0), int64(0)
	if value.CurrentRevision != nil {
		current = *value.CurrentRevision
	}
	if value.DesiredRevision != nil {
		desired = *value.DesiredRevision
	}
	return current, current == desired
}

const agentChildSessionMessageSelect = `SELECT task_id,owner_id,task_revision,conversation_id,agent_instance_id,agent_generation,
authorization_version,parent_session_id,child_session_id,operation_key,message_id,ciphertext,content_sha256,state,
COALESCE(claim_agent_generation,0),COALESCE(claim_lease_version,0),checkpoint_sequence,checkpoint_through_seq,checkpoint_digest
FROM task_agent_child_messages`

func (s *Store) CreateAgentChildSessionMessage(ctx context.Context, fence app.AgentInstanceFence,
	value app.StoredAgentChildSessionMessage) (app.StoredAgentChildSessionMessage, bool, error) {
	if ctx == nil || fence.Validate() != nil || value.TaskID != fence.TaskID || value.OwnerID != fence.OwnerID ||
		value.TaskRevision < 0 || !domain.ValidConversationID(value.ConversationID) || value.AgentInstanceID != fence.AgentInstanceID ||
		value.AgentGeneration != fence.AgentGeneration || value.AuthorizationVersion != fence.AuthorizationVersion ||
		value.ParentSessionID == "" || value.ChildSessionID == "" || value.ParentSessionID == value.ChildSessionID ||
		value.OperationKey == "" || len(value.OperationKey) > 512 || !domain.ValidMessageID(value.MessageID) ||
		len(value.Ciphertext) == 0 || len(value.Ciphertext) > app.AgentChildSessionMessageMaxBytes+64 ||
		len(value.ContentSHA256) != 32 || value.Status != app.AgentChildSessionMessagePending {
		return app.StoredAgentChildSessionMessage{}, false, domain.InvalidArgument("child_message", "child message fields are invalid")
	}
	var result app.StoredAgentChildSessionMessage
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, value.ParentSessionID); err != nil {
			return err
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if err != nil {
			return storeError("load child message Task revision", "task", err)
		}
		currentTask := taskDomain(taskRow)
		currentRevision, revisionReady := agentTaskRevisionState(currentTask)
		if !revisionReady || value.TaskRevision != currentRevision || value.ConversationID != currentTask.ConversationID {
			return domain.NewError(domain.CodeConflict, "child message Task revision changed before enqueue")
		}
		var childParent string
		var childRevision int64
		var childStatus string
		var childBackground, childCancel bool
		if err := tx.QueryRow(ctx, `SELECT s.parent_session_id,s.task_revision,st.status,s.is_background,s.cancel_requested_at IS NOT NULL
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3 FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, value.ChildSessionID).
			Scan(&childParent, &childRevision, &childStatus, &childBackground, &childCancel); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "target child Agent Session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock target child Agent Session for message: %w", err)
		}
		if childParent != value.ParentSessionID || childRevision != currentRevision || childStatus != string(task.StepRunning) || !childBackground || childCancel {
			return domain.NewError(domain.CodeInvalidState, "target child Agent Session is not available for a message")
		}
		stored, err := scanAgentChildSessionMessage(tx.QueryRow(ctx, agentChildSessionMessageSelect+` WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3 FOR UPDATE`,
			fence.TaskID, value.ParentSessionID, value.OperationKey))
		if err == nil {
			if stored.OwnerID != value.OwnerID || stored.TaskRevision != value.TaskRevision || stored.ConversationID != value.ConversationID ||
				stored.AgentInstanceID != value.AgentInstanceID || stored.AuthorizationVersion != value.AuthorizationVersion ||
				stored.ParentSessionID != value.ParentSessionID || stored.ChildSessionID != value.ChildSessionID ||
				!bytes.Equal(stored.ContentSHA256, value.ContentSHA256) {
				return domain.NewError(domain.CodeIdempotencyConflict, "child message operation key was reused with different content or target")
			}
			result, replayed = stored, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read existing child Agent message: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_agent_child_messages
(task_id,owner_id,task_revision,conversation_id,agent_instance_id,agent_generation,authorization_version,
 parent_session_id,child_session_id,operation_key,message_id,ciphertext,content_sha256,state)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'pending')`, value.TaskID, value.OwnerID, value.TaskRevision,
			value.ConversationID, value.AgentInstanceID, value.AgentGeneration, value.AuthorizationVersion,
			value.ParentSessionID, value.ChildSessionID, value.OperationKey, value.MessageID, value.Ciphertext, value.ContentSHA256); err != nil {
			return fmt.Errorf("persist directed child Agent message: %w", err)
		}
		result, err = scanAgentChildSessionMessage(tx.QueryRow(ctx, agentChildSessionMessageSelect+
			` WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3`, fence.TaskID, value.ParentSessionID, value.OperationKey))
		if err != nil {
			return fmt.Errorf("read persisted directed child Agent message: %w", err)
		}
		return nil
	})
	return result, replayed, err
}

func (s *Store) ListAgentChildSessionMessages(ctx context.Context, fence app.AgentInstanceFence,
	actorSessionID string) ([]app.StoredAgentChildSessionMessage, error) {
	if ctx == nil || fence.Validate() != nil || actorSessionID == "" {
		return nil, domain.InvalidArgument("child_message", "child message list identity is invalid")
	}
	result := make([]app.StoredAgentChildSessionMessage, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, actorSessionID); err != nil {
			return err
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if err != nil {
			return storeError("load child message Task revision", "task", err)
		}
		currentTask := taskDomain(taskRow)
		currentRevision, revisionReady := agentTaskRevisionState(currentTask)
		rows, err := tx.Query(ctx, agentChildSessionMessageSelect+` WHERE task_id=$1 AND parent_session_id=$2
AND state IN ('pending','delivering') ORDER BY created_at,operation_key LIMIT 128 FOR UPDATE`, fence.TaskID, actorSessionID)
		if err != nil {
			return fmt.Errorf("list durable child Agent messages: %w", err)
		}
		values := make([]app.StoredAgentChildSessionMessage, 0, 16)
		for rows.Next() {
			value, scanErr := scanAgentChildSessionMessage(rows)
			if scanErr != nil {
				rows.Close()
				return fmt.Errorf("scan durable child Agent message: %w", scanErr)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate durable child Agent messages: %w", err)
		}
		rows.Close()
		for _, value := range values {
			stale := !revisionReady || value.TaskRevision != currentRevision || value.ConversationID != currentTask.ConversationID ||
				value.AgentInstanceID != fence.AgentInstanceID || value.AuthorizationVersion != fence.AuthorizationVersion ||
				value.AgentGeneration > fence.AgentGeneration
			if !stale && value.Status == app.AgentChildSessionMessagePending {
				var parent string
				var revision int64
				var status string
				var background, cancelled bool
				if err := tx.QueryRow(ctx, `SELECT s.parent_session_id,s.task_revision,st.status,s.is_background,s.cancel_requested_at IS NOT NULL
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3 FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, value.ChildSessionID).
					Scan(&parent, &revision, &status, &background, &cancelled); errors.Is(err, pgx.ErrNoRows) {
					stale = true
				} else if err != nil {
					return fmt.Errorf("check pending child message target: %w", err)
				} else {
					stale = parent != actorSessionID || revision != value.TaskRevision || status != string(task.StepRunning) || !background || cancelled
				}
			}
			if stale && (value.Status == app.AgentChildSessionMessagePending || value.Status == app.AgentChildSessionMessageDelivering) {
				if _, err := tx.Exec(ctx, `UPDATE task_agent_child_messages SET state='unknown',updated_at=clock_timestamp()
WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3 AND state IN ('pending','delivering')`,
					value.TaskID, value.ParentSessionID, value.OperationKey); err != nil {
					return fmt.Errorf("fence stale child message: %w", err)
				}
				value.Status = app.AgentChildSessionMessageUnknown
			}
			result = append(result, value)
		}
		return nil
	})
	return result, err
}

func (s *Store) ClaimAgentChildSessionMessage(ctx context.Context, fence app.AgentInstanceFence, actorSessionID,
	childSessionID, operationKey string) (app.StoredAgentChildSessionMessage, bool, error) {
	if ctx == nil || fence.Validate() != nil || actorSessionID == "" || childSessionID == "" ||
		operationKey == "" || len(operationKey) > 512 {
		return app.StoredAgentChildSessionMessage{}, false, domain.InvalidArgument("child_message", "child message claim identity is invalid")
	}
	var result app.StoredAgentChildSessionMessage
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, actorSessionID); err != nil {
			return err
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if err != nil {
			return storeError("load child message Task revision", "task", err)
		}
		currentTask := taskDomain(taskRow)
		currentRevision, revisionReady := agentTaskRevisionState(currentTask)
		value, err := scanAgentChildSessionMessage(tx.QueryRow(ctx, agentChildSessionMessageSelect+
			` WHERE task_id=$1 AND parent_session_id=$2 AND child_session_id=$3 AND operation_key=$4 FOR UPDATE`,
			fence.TaskID, actorSessionID, childSessionID, operationKey))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent message is unavailable")
		}
		if err != nil {
			return fmt.Errorf("lock durable child Agent message: %w", err)
		}
		if !revisionReady || value.TaskRevision != currentRevision || value.ConversationID != currentTask.ConversationID ||
			value.AgentInstanceID != fence.AgentInstanceID || value.AuthorizationVersion != fence.AuthorizationVersion ||
			value.AgentGeneration > fence.AgentGeneration {
			if value.Status == app.AgentChildSessionMessagePending || value.Status == app.AgentChildSessionMessageDelivering {
				if _, err := tx.Exec(ctx, `UPDATE task_agent_child_messages SET state='unknown',updated_at=clock_timestamp()
WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3`, value.TaskID, value.ParentSessionID, value.OperationKey); err != nil {
					return fmt.Errorf("fence stale child Agent message claim: %w", err)
				}
				value.Status = app.AgentChildSessionMessageUnknown
			}
			result, replayed = value, true
			return nil
		}
		var parent string
		var revision int64
		var status string
		var background, cancelled bool
		if err := tx.QueryRow(ctx, `SELECT s.parent_session_id,s.task_revision,st.status,s.is_background,s.cancel_requested_at IS NOT NULL
FROM task_agent_sessions s JOIN task_steps st ON st.task_id=s.task_id AND st.id=s.step_id
WHERE s.task_id=$1 AND s.owner_id=$2 AND s.session_id=$3 FOR UPDATE OF s,st`, fence.TaskID, fence.OwnerID, childSessionID).
			Scan(&parent, &revision, &status, &background, &cancelled); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "target child Agent Session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock child Agent message target: %w", err)
		}
		if parent != actorSessionID || revision != value.TaskRevision {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent message target changed")
		}
		if value.Status == app.AgentChildSessionMessagePending {
			if status != string(task.StepRunning) || !background || cancelled {
				if _, err := tx.Exec(ctx, `UPDATE task_agent_child_messages SET state='unknown',updated_at=clock_timestamp()
WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3 AND state='pending'`, value.TaskID, value.ParentSessionID, value.OperationKey); err != nil {
					return fmt.Errorf("fence ended child Agent message: %w", err)
				}
				value.Status = app.AgentChildSessionMessageUnknown
			} else {
				if _, err := tx.Exec(ctx, `UPDATE task_agent_child_messages SET state='delivering',claim_agent_generation=$4,
claim_lease_version=$5,updated_at=clock_timestamp() WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3 AND state='pending'`,
					value.TaskID, value.ParentSessionID, value.OperationKey, fence.AgentGeneration, fence.LeaseVersion); err != nil {
					return fmt.Errorf("claim child Agent message: %w", err)
				}
				value.Status = app.AgentChildSessionMessageDelivering
				value.ClaimAgentGeneration, value.ClaimLeaseVersion = fence.AgentGeneration, fence.LeaseVersion
			}
			replayed = false
		} else {
			replayed = true
		}
		result = value
		return nil
	})
	return result, replayed, err
}

func (s *Store) SettleAgentChildSessionMessage(ctx context.Context, fence app.AgentInstanceFence, actorSessionID,
	childSessionID, operationKey, messageID string, contentSHA256 []byte, status app.AgentChildSessionMessageStatus,
	checkpointSequence, checkpointThrough int64, checkpointDigest []byte) (app.StoredAgentChildSessionMessage, bool, error) {
	unknown := status == app.AgentChildSessionMessageUnknown
	if ctx == nil || fence.Validate() != nil || actorSessionID == "" || childSessionID == "" || operationKey == "" ||
		len(operationKey) > 512 || !domain.ValidMessageID(messageID) || len(contentSHA256) != 32 ||
		(!unknown && status != app.AgentChildSessionMessageApplied) ||
		(unknown && (checkpointSequence != -1 || checkpointThrough != -1 || len(checkpointDigest) != 0)) ||
		(!unknown && (checkpointSequence < 0 || checkpointThrough < checkpointSequence || len(checkpointDigest) != 32)) {
		return app.StoredAgentChildSessionMessage{}, false, domain.InvalidArgument("child_message", "child message settlement is invalid")
	}
	var result app.StoredAgentChildSessionMessage
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentAgentChildSessionTask(ctx, tx, fence); err != nil {
			return err
		}
		if err := lockAgentChildSessionActor(ctx, tx, fence, actorSessionID); err != nil {
			return err
		}
		taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if err != nil {
			return storeError("load child message Task revision", "task", err)
		}
		currentTask := taskDomain(taskRow)
		currentRevision, revisionReady := agentTaskRevisionState(currentTask)
		value, err := scanAgentChildSessionMessage(tx.QueryRow(ctx, agentChildSessionMessageSelect+
			` WHERE task_id=$1 AND parent_session_id=$2 AND child_session_id=$3 AND operation_key=$4 FOR UPDATE`,
			fence.TaskID, actorSessionID, childSessionID, operationKey))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent message is unavailable")
		}
		if err != nil {
			return fmt.Errorf("lock child Agent message receipt: %w", err)
		}
		if value.MessageID != messageID || !bytes.Equal(value.ContentSHA256, contentSHA256) {
			return domain.NewError(domain.CodeIdempotencyConflict, "child Agent message receipt changed identity")
		}
		if value.Status == status {
			if status == app.AgentChildSessionMessageApplied && (value.CheckpointSequence != checkpointSequence ||
				value.CheckpointThrough != checkpointThrough || !bytes.Equal(value.CheckpointDigest, checkpointDigest)) {
				return domain.NewError(domain.CodeIdempotencyConflict, "child Agent message checkpoint receipt changed")
			}
			result, replayed = value, true
			return nil
		}
		if value.Status == app.AgentChildSessionMessageApplied || value.Status == app.AgentChildSessionMessageUnknown {
			result, replayed = value, true
			return nil
		}
		if status == app.AgentChildSessionMessageUnknown {
			if _, err := tx.Exec(ctx, `UPDATE task_agent_child_messages SET state='unknown',updated_at=clock_timestamp()
WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3 AND state IN ('pending','delivering')`,
				value.TaskID, value.ParentSessionID, value.OperationKey); err != nil {
				return fmt.Errorf("persist unknown child message state: %w", err)
			}
			value.Status, value.CheckpointSequence, value.CheckpointThrough = app.AgentChildSessionMessageUnknown, -1, -1
			value.CheckpointDigest = nil
			result = value
			return nil
		}
		if value.Status != app.AgentChildSessionMessageDelivering {
			return domain.NewError(domain.CodeInvalidState, "child Agent message has not been claimed")
		}
		if !revisionReady || value.TaskRevision != currentRevision || value.ConversationID != currentTask.ConversationID ||
			value.AgentInstanceID != fence.AgentInstanceID || value.AuthorizationVersion != fence.AuthorizationVersion ||
			value.AgentGeneration > fence.AgentGeneration {
			if _, err := tx.Exec(ctx, `UPDATE task_agent_child_messages SET state='unknown',updated_at=clock_timestamp()
WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3 AND state='delivering'`, value.TaskID, value.ParentSessionID, value.OperationKey); err != nil {
				return fmt.Errorf("fence stale child message receipt: %w", err)
			}
			value.Status, value.CheckpointSequence, value.CheckpointThrough = app.AgentChildSessionMessageUnknown, -1, -1
			value.CheckpointDigest = nil
			result = value
			return nil
		}
		var childParent string
		var childRevision int64
		if err := tx.QueryRow(ctx, `SELECT parent_session_id,task_revision FROM task_agent_sessions
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`, fence.TaskID, fence.OwnerID, childSessionID).Scan(&childParent, &childRevision); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent message target is unavailable")
		} else if err != nil {
			return fmt.Errorf("verify child Agent message target: %w", err)
		}
		if childParent != actorSessionID || childRevision != value.TaskRevision {
			return domain.NewError(domain.CodeUnauthenticated, "child Agent message target changed")
		}
		var checkpointExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM task_agent_checkpoints
 WHERE task_id=$1 AND owner_id=$2 AND agent_instance_id=$3 AND agent_session_id=$4 AND agent_root_session_id=$5
  AND engine_version=$6 AND profile_version=$7 AND auth_version=$8 AND from_seq <= $9 AND through_seq=$10 AND digest=$11
)`, fence.TaskID, fence.OwnerID, fence.AgentInstanceID, childSessionID, fence.AgentSessionID,
			fence.EngineVersion, fence.ProfileVersion, fence.AuthorizationVersion, checkpointSequence, checkpointThrough, checkpointDigest).Scan(&checkpointExists); err != nil {
			return fmt.Errorf("verify child message checkpoint receipt: %w", err)
		}
		if !checkpointExists {
			return domain.NewError(domain.CodeInvalidState, "child message checkpoint is not durably committed")
		}
		if _, err := tx.Exec(ctx, `UPDATE task_agent_child_messages SET state='applied',checkpoint_sequence=$4,
checkpoint_through_seq=$5,checkpoint_digest=$6,updated_at=clock_timestamp()
WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3 AND state='delivering'`, value.TaskID,
			value.ParentSessionID, value.OperationKey, checkpointSequence, checkpointThrough, checkpointDigest); err != nil {
			return fmt.Errorf("persist child Agent message checkpoint receipt: %w", err)
		}
		value.Status, value.CheckpointSequence, value.CheckpointThrough = app.AgentChildSessionMessageApplied, checkpointSequence, checkpointThrough
		value.CheckpointDigest = append([]byte(nil), checkpointDigest...)
		result = value
		return nil
	})
	return result, replayed, err
}
