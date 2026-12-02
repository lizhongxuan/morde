package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

func workspaceRangeReadWasSettled(ctx context.Context, tx pgx.Tx, fence app.ModelTaskFence, rootSessionID string, call app.ModelToolCall) (bool, error) {
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		return false, err
	}
	var settled bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_steps step JOIN tasks t ON t.id=step.task_id
WHERE t.id=$1 AND t.owner_id=$2 AND t.current_revision=$3 AND t.desired_revision=$3
AND t.agent_session_id=$4 AND step.agent_session_id=$5 AND step.task_revision<=$3
AND step.tool_name=$6 AND step.tool_call_key=$7 AND step.request_digest=$8
AND step.status IN ('succeeded','failed') AND step.phase IN ('succeeded','failed','workspace_range_repeat')
)`, fence.TaskID, fence.OwnerID, fence.TaskRevision, rootSessionID, fence.AgentSessionID, call.Name, call.CallID, digest[:]).Scan(&settled); err != nil {
		return false, fmt.Errorf("check settled Workspace range read for checkpoint reconciliation: %w", err)
	}
	return settled, nil
}

func validateWorkspaceRangeRepeatPauseProgress(progress app.TaskProgress) error {
	pause := progress.WorkspaceRangeRepeatPause
	if pause == nil {
		if progress.WaitingReason == app.WorkspaceRangeRepeatPauseReason {
			return domain.InvalidArgument("workspace_range_repeat", "Workspace range repeat pause proof is missing")
		}
		return nil
	}
	fence := pause.Fence
	if fence.Validate() != nil || fence.TaskID != progress.TaskID || fence.LeaseOwner != progress.LeaseOwner ||
		fence.LeaseVersion != progress.LeaseVersion || pause.TaskRevision < 0 || pause.ThroughSequence < 0 ||
		len(pause.CheckpointDigest) != sha256.Size || progress.Status != task.StatusWaitingUser ||
		progress.WaitingReason != app.WorkspaceRangeRepeatPauseReason || progress.Event.Type != "task.waiting_user" ||
		len(progress.Steps) != 1 || progress.Steps[0].Status != task.StepWaitingUser ||
		progress.Steps[0].ID != progress.CurrentStep || progress.ToolCall != nil || progress.HarnessWaitRelease != nil ||
		progress.AgentCompletionFence != nil || progress.FreshStartupFence != nil || progress.StoppedRecoveryFence != nil ||
		progress.PendingRequest != nil || progress.ClarificationRequest != nil || progress.AssistantMessage != nil ||
		len(progress.Artifacts) != 0 || progress.PublishResultMessage {
		return domain.InvalidArgument("workspace_range_repeat", "Workspace range repeat pause is invalid")
	}
	return nil
}

func checkWorkspaceRangeRepeatPauseInTx(ctx context.Context, tx pgx.Tx, current sqlcgen.Task, currentRevision int64,
	pause app.TaskWorkspaceRangeRepeatPause) error {
	fence := pause.Fence
	if current.ID != fence.TaskID || current.OwnerID != fence.OwnerID || current.InitiatorID != fence.InitiatorID ||
		current.ExecutionLocation != "server" || current.AuthVersion != fence.AuthorizationVersion ||
		current.AgentInstanceID != fence.AgentInstanceID || current.AgentGeneration != fence.AgentGeneration ||
		current.AgentSessionID != fence.AgentSessionID || currentRevision != pause.TaskRevision ||
		current.CheckpointThroughSeq != pause.ThroughSequence || !bytes.Equal(current.CheckpointDigest, pause.CheckpointDigest) {
		return domain.NewError(domain.CodeConflict, "Workspace range repeat pause checkpoint changed")
	}
	if err := lockActiveAgentLease(ctx, tx, fence); err != nil {
		return err
	}
	messages, err := pendingTaskAgentInputMessages(ctx, tx, current.ID, current.OwnerID, current.InitiatorID,
		current.ProjectID.String, current.ConversationID)
	if err != nil {
		return err
	}
	if len(messages) != 0 {
		return app.NewTaskInputPendingError(messages)
	}
	var workPending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_pending_requests WHERE task_id=$1 AND status='pending' AND (task_revision=$2 OR task_revision IS NULL)
UNION ALL
SELECT 1 FROM task_clarification_requests WHERE task_id=$1 AND status='pending' AND (task_revision=$2 OR task_revision IS NULL)
UNION ALL
SELECT 1 FROM task_agent_sessions agent JOIN task_steps step ON step.task_id=agent.task_id AND step.id=agent.step_id
WHERE agent.task_id=$1 AND agent.parent_session_id IS NOT NULL AND agent.task_revision=$2
AND step.status IN ('queued','running','waiting_user','unknown')
)`, current.ID, currentRevision).Scan(&workPending); err != nil {
		return fmt.Errorf("check independent work before Workspace range repeat pause: %w", err)
	}
	if workPending {
		return app.ErrWorkspaceRangeRepeatWorkPending
	}
	return nil
}
