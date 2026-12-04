package app

import (
	"context"
	"encoding/json"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"

	"morde/server/internal/domain/task"
)

// CloudDSHPlanVerificationReader reads durable check observations before the
// live Agent settles a candidate. It cannot mark a Task, candidate or check
// verified or authorize a corrective action.
type CloudDSHPlanVerificationReader interface {
	ReadCloudDSHPlanVerification(context.Context, task.Task) (*CloudDSHPlanVerification, error)
}

type CloudDSHPlanVerification struct {
	TaskRevision                int64                          `json:"task_revision"`
	PlanRevision                int64                          `json:"plan_revision"`
	PlanEventSequence           int64                          `json:"plan_event_sequence"`
	WorkspaceCheckpointRevision *int64                         `json:"workspace_checkpoint_revision,omitempty"`
	RequirementSetConfirmed     bool                           `json:"requirement_set_confirmed"`
	Checks                      []CloudDSHPlanCheckObservation `json:"checks"`
}

type CloudDSHPlanCheckObservation struct {
	CheckID           string                               `json:"check_id"`
	RequirementIDs    []task.PlanVerificationRequirementID `json:"requirement_ids"`
	Observation       TaskValidationReplayState            `json:"observation"`
	RunnerScopeProven bool                                 `json:"runner_scope_proven"`
}

const CloudDSHPlanVerificationToolName = "morde_task_plan_verification"

func cloudDSHPlanVerificationToolDefinition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{Name: CloudDSHPlanVerificationToolName,
		Description: "For the root Agent before delivering planned repair work, inspect the current plan revision's durable check observations. " +
			"Pending or incomplete scope is a gap, not a failed execution or permission to repeat an action. " +
			"If work remains, only choose an independently authorized action that is safe to perform; reconcile unknown effects rather than repeating them. " +
			"An observed PASS does not prove the final candidate or every requirement.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"plan_revision":{"type":"integer","minimum":1}},"required":["plan_revision"],"additionalProperties":false}`),
	}, RequiredScope: identity.ScopeTaskRead}
}

func (b *CloudDSHToolBroker) executePlanVerificationRead(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	var query struct {
		PlanRevision int64 `json:"plan_revision"`
	}
	if !validAgentJSONObject([]byte(call.Arguments), maxAgentToolArgsBytes) ||
		decodeStrictRuntimeResult([]byte(call.Arguments), &query) != nil || query.PlanRevision < 1 {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "plan verification query must identify the current plan revision")
	}
	reader, ok := b.store.(CloudDSHPlanVerificationReader)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "plan verification reader is unavailable")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	if claimed.ToolsDisabled || current.ToolsDisabled || current.CurrentRevision == nil || current.AgentSessionID == "" || call.TaskFence == nil ||
		call.TaskFence.AgentSessionID != current.AgentSessionID || call.TaskFence.TaskRevision != *current.CurrentRevision ||
		!validCloudDSHToolActivityFence(ctx, current, call) || !sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) {
		return AgentToolResult{}, domain.NewError(domain.CodeConflict, "plan verification Task or Agent changed")
	}
	if err := b.authorizeSkillTask(ctx, current); err != nil {
		return AgentToolResult{}, err
	}
	result := AgentToolResult{Status: AgentToolFailed, Output: "There is no current typed repair plan for this revision. Do not claim that verification ran."}
	if details.Plan != nil && details.Plan.Revision == query.PlanRevision &&
		details.Plan.TaskRevision == *current.CurrentRevision && details.Plan.FixPlan != nil {
		observation, err := reader.ReadCloudDSHPlanVerification(ctx, current)
		if err != nil {
			return AgentToolResult{}, err
		}
		if observation == nil || observation.TaskRevision != *current.CurrentRevision || observation.PlanRevision != query.PlanRevision ||
			details.PlanEventSequence == nil || observation.PlanEventSequence != *details.PlanEventSequence {
			return AgentToolResult{}, domain.NewError(domain.CodeConflict, "plan verification changed during the read")
		}
		output, err := json.Marshal(observation)
		if err != nil || len(output) > maxAgentToolOutputBytes {
			return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "plan verification packet exceeds its output limit")
		}
		result = AgentToolResult{Status: AgentToolSucceeded, Output: string(output)}
	}
	if checkpointOutput != nil {
		if !recovering || *checkpointOutput != dshToolResultText(result) {
			return AgentToolResult{}, domain.NewError(domain.CodeConflict, "checkpointed plan verification changed")
		}
		return result, nil
	}
	usage := cloneTaskUsage(current.Usage)
	if usage.ToolCalls >= current.Budget.ToolCalls {
		return AgentToolResult{}, domain.NewError(domain.CodeQuotaExceeded, "plan verification tool budget is exhausted")
	}
	usage.ToolCalls++
	status := task.StepSucceeded
	if result.Status == AgentToolFailed {
		status = task.StepFailed
	}
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", status,
		"Read plan verification", "Checked durable observations for the current repair plan.")
	if err != nil {
		return AgentToolResult{}, err
	}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{"tool": call.Name,
		"plan_revision": query.PlanRevision}); err != nil {
		return AgentToolResult{}, err
	}
	return result, nil
}
