package app

import (
	"context"
	"encoding/json"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const cloudDSHTaskPlanStepCompleteToolName = "morde_task_plan_step_complete"
const cloudDSHTaskPlanStepNotReady = "The step is not ready to complete. Check the recorded work, required verification and outputs; reconcile any unknown result."

type cloudDSHTaskPlanStepCompleteInput struct {
	PlanRevision     int64                     `json:"plan_revision"`
	StepID           string                    `json:"step_id"`
	ArtifactIDs      []string                  `json:"artifact_ids,omitempty"`
	OutputReferences []TaskPlanOutputReference `json:"output_references,omitempty"`
}

func cloudDSHTaskPlanStepCompleteDefinition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{
		Name: cloudDSHTaskPlanStepCompleteToolName,
		Description: "Request completion of one step in the current Task plan after its work is finished. " +
			"Supply the current plan revision and step ID. For each declared output, in order, provide output_references with kind artifact and its Task artifact ID, or kind child_result and the job_id of an actual completed child whose full result has been read. The legacy artifact_ids field supports file-only outputs. " +
			"The server checks bound execution results, required verification, authorization and current artifacts; this call alone does not prove completion. " +
			"If evidence is missing, failed or unknown, resolve that gap before requesting completion again.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"plan_revision":{"type":"integer","minimum":1},"step_id":{"type":"string","minLength":1,"maxLength":40,"pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$"},"artifact_ids":{"type":"array","maxItems":8,"items":{"type":"string","pattern":"^a[a-z0-9]{7}$"}},"output_references":{"type":"array","maxItems":8,"items":{"type":"object","properties":{"kind":{"type":"string","enum":["artifact","child_result"]},"id":{"type":"string","minLength":1,"maxLength":128}},"required":["kind","id"],"additionalProperties":false}}},"required":["plan_revision","step_id"],"additionalProperties":false}`),
	}, RequiredScope: identity.ScopeTaskSubmit}
}

func (b *CloudDSHToolBroker) executeTaskPlanStepComplete(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	if ctx == nil || call.CallID == "" || len(call.CallID) > 256 || len(call.Arguments) == 0 ||
		len(call.Arguments) > maxAgentToolArgsBytes || !validAgentJSONObject([]byte(call.Arguments), maxAgentToolArgsBytes) {
		return AgentToolResult{}, domain.InvalidArgument("task_plan_attempt", "task plan completion request is invalid")
	}
	var input cloudDSHTaskPlanStepCompleteInput
	if decodeStrictRuntimeResult([]byte(call.Arguments), &input) != nil || input.PlanRevision < 1 ||
		input.StepID == "" || len(input.StepID) > 40 || len(input.ArtifactIDs) > task.MaxPlanListItems ||
		len(input.OutputReferences) > task.MaxPlanListItems || len(input.ArtifactIDs) > 0 && len(input.OutputReferences) > 0 {
		return AgentToolResult{}, domain.InvalidArgument("task_plan_attempt", "task plan completion request is invalid")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	if !validCloudDSHToolActivityFence(ctx, current, call) || current.AgentSessionID == "" ||
		current.DesiredRevision == nil || current.CurrentRevision == nil || *current.DesiredRevision != *current.CurrentRevision ||
		!sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) {
		return AgentToolResult{}, domain.NewError(domain.CodeConflict, "task or Agent changed before step completion")
	}
	if call.TaskFence.AgentSessionID != current.AgentSessionID {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "only the main Task Agent session may settle task plan steps")
	}
	if err := b.authorizeSkillTask(ctx, current); err != nil {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "task authorization does not allow step completion")
	}
	store, ok := b.store.(TaskPlanNodeSettlementStore)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "task plan completion storage is unavailable")
	}
	digest, err := AgentToolCallRequestDigest(call)
	if err != nil {
		return AgentToolResult{}, domain.InvalidArgument("task_plan_attempt", "task plan completion receipt is invalid")
	}
	failed := AgentToolResult{Status: AgentToolFailed, Output: cloudDSHTaskPlanStepNotReady}
	if checkpointOutput != nil {
		if !recovering {
			return AgentToolResult{}, domain.NewError(domain.CodeConflict, "unexpected checkpointed task plan completion")
		}
		if *checkpointOutput == dshToolResultText(failed) {
			// A previously rejected request remains rejected when the checkpoint
			// is replayed, even if later work has made the node ready. A new
			// completion call is required to settle it.
			return failed, nil
		}
	}
	settled, err := store.SettleTaskPlanNode(ctx, TaskPlanNodeSettlement{Task: current, PlanRevision: input.PlanRevision,
		PlanStepID: input.StepID, ReceiptID: call.CallID, ReceiptDigest: digest[:], ArtifactIDs: input.ArtifactIDs,
		OutputReferences: input.OutputReferences})
	if err != nil {
		return AgentToolResult{}, err
	}
	if settled.State == "rejected" {
		if checkpointOutput != nil {
			return AgentToolResult{}, domain.NewError(domain.CodeConflict, "checkpointed task plan completion changed")
		}
		return failed, nil
	}
	if settled.State != "succeeded" || settled.AttemptID == "" {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "task plan completion receipt is invalid")
	}
	output, err := json.Marshal(struct {
		StepID     string   `json:"step_id"`
		AttemptID  string   `json:"attempt_id"`
		State      string   `json:"state"`
		ReadySteps []string `json:"ready_steps"`
	}{StepID: input.StepID, AttemptID: settled.AttemptID, State: settled.State, ReadySteps: settled.ReadySteps})
	if err != nil {
		return AgentToolResult{}, err
	}
	result := AgentToolResult{Status: AgentToolSucceeded, Output: string(output)}
	if checkpointOutput != nil && (!recovering || *checkpointOutput != dshToolResultText(result)) {
		return AgentToolResult{}, domain.NewError(domain.CodeConflict, "checkpointed task plan completion changed")
	}
	return result, nil
}
