package app

import (
	"context"
	"time"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type TaskAttentionKind string

const (
	TaskAttentionNeedsUserAction  TaskAttentionKind = "needs_user_action"
	TaskAttentionRecovering       TaskAttentionKind = "recovering"
	TaskAttentionPausedRetryable  TaskAttentionKind = "paused_retryable"
	TaskAttentionInterrupted      TaskAttentionKind = "interrupted"
	TaskAttentionResultUnverified TaskAttentionKind = "result_unverified"
)

type TaskAttentionAction string

const (
	TaskAttentionActionApprove TaskAttentionAction = "approve"
	TaskAttentionActionClarify TaskAttentionAction = "clarify"
	TaskAttentionActionRetry   TaskAttentionAction = "retry"
	TaskAttentionActionDetails TaskAttentionAction = "view_details"
)

// TaskAttention is a safe presentation state derived from the same authorized
// Task snapshot returned to the caller. Action is nil unless the current
// caller can perform a persisted, versioned operation for this Task revision.
type TaskAttention struct {
	Kind          TaskAttentionKind    `json:"kind"`
	Reason        string               `json:"reason"`
	Action        *TaskAttentionAction `json:"action"`
	EventSequence int64                `json:"event_sequence"`
}

type taskModelRecoveryIntentReader interface {
	GetTaskModelRecovery(context.Context, string, string, int64) (task.ModelRecoveryIntent, bool, error)
}

// The Store returns only a current, persisted wait issue belonging to the
// same authorized Task snapshot; it does not authorize an action.
type taskStepWaitIssueReader interface {
	ReadTaskPlanStepWaitIssue(context.Context, string, string, int64, int64, int64) (string, error)
}

func ValidTaskAttention(value *TaskAttention, eventSequence int64) bool {
	if value == nil {
		return eventSequence >= 0
	}
	if eventSequence < 0 || value.EventSequence != eventSequence || value.Reason == "" {
		return false
	}
	switch value.Kind {
	case TaskAttentionNeedsUserAction:
		return (value.Reason == "approval_required" && value.Action != nil && *value.Action == TaskAttentionActionApprove) ||
			(value.Reason == "clarification_required" && value.Action != nil && *value.Action == TaskAttentionActionClarify) ||
			(value.Action == nil && (value.Reason == "step_wait_source_changed" || value.Reason == "step_wait_authorization_changed" ||
				value.Reason == "step_wait_deadline_reached"))
	case TaskAttentionRecovering:
		return (value.Reason == "recovery_scheduled" || value.Reason == TaskModelBudgetCapacityWaitReason) && value.Action == nil
	case TaskAttentionPausedRetryable:
		return value.Reason == "retry_available" && (value.Action == nil || *value.Action == TaskAttentionActionRetry)
	case TaskAttentionInterrupted:
		return (value.Reason == "execution_failed" || value.Reason == "unknown" ||
			value.Reason == TaskModelBudgetCapacityExpiredReason || value.Reason == TaskModelBudgetCapacityExhaustedReason ||
			value.Reason == TaskModelBudgetCapacityInvalidatedReason) && value.Action == nil
	case TaskAttentionResultUnverified:
		return value.Reason == "outcome_unknown" && value.Action == nil
	default:
		return false
	}
}

func (s *TaskService) taskAttention(ctx context.Context, principal identity.Principal, details TaskDetails) *TaskAttention {
	value := details.Task
	if value.Status == task.StatusCancelled {
		return nil
	}
	if attention := s.taskModelRecoveryAttention(ctx, principal, value); attention != nil {
		return attention
	}
	// A step-scoped gate leaves its Task running so independent work can
	// continue. Surface its exact pending request while preserving the running
	// status and lease; the response transaction still validates the gate fence.
	if value.Status == task.StatusRunning && s.taskControlAvailable(ctx, principal, value.HostID) {
		if currentPendingApproval(details) {
			action := TaskAttentionActionApprove
			return &TaskAttention{Kind: TaskAttentionNeedsUserAction, Reason: "approval_required", Action: &action,
				EventSequence: value.EventSequence}
		}
		if currentPendingClarification(details) {
			action := TaskAttentionActionClarify
			return &TaskAttention{Kind: TaskAttentionNeedsUserAction, Reason: "clarification_required", Action: &action,
				EventSequence: value.EventSequence}
		}
	}
	// A persisted human gate takes priority over the informational wait issue.
	if value.Status == task.StatusWaitingUser && value.WaitingReason == "approval_required" &&
		currentPendingApproval(details) && s.taskControlAvailable(ctx, principal, value.HostID) {
		action := TaskAttentionActionApprove
		return &TaskAttention{Kind: TaskAttentionNeedsUserAction, Reason: "approval_required", Action: &action, EventSequence: value.EventSequence}
	}
	if value.Status == task.StatusWaitingUser && value.WaitingReason == "clarification_required" &&
		currentPendingClarification(details) && s.taskControlAvailable(ctx, principal, value.HostID) {
		action := TaskAttentionActionClarify
		return &TaskAttention{Kind: TaskAttentionNeedsUserAction, Reason: "clarification_required", Action: &action, EventSequence: value.EventSequence}
	}
	if attention := s.taskStepWaitAttention(ctx, value); attention != nil {
		return attention
	}
	budgetPaused := value.Status == task.StatusPaused && (value.WaitingReason == TaskModelBudgetCapacityExpiredReason ||
		value.WaitingReason == TaskModelBudgetCapacityExhaustedReason || value.WaitingReason == TaskModelBudgetCapacityInvalidatedReason)
	if value.Status != task.StatusWaitingUser && value.Status != task.StatusFailed && !budgetPaused {
		return nil
	}
	attention := &TaskAttention{EventSequence: value.EventSequence}
	if value.Status == task.StatusWaitingUser && value.WaitingReason == TaskModelBudgetCapacityWaitReason {
		attention.Kind, attention.Reason = TaskAttentionRecovering, TaskModelBudgetCapacityWaitReason
		return attention
	}
	if value.Status == task.StatusWaitingUser && value.WaitingReason == task.WaitingReasonLegacyRequirementsUnresolved {
		attention.Kind, attention.Reason = TaskAttentionInterrupted, "unknown"
		return attention
	}
	if budgetPaused {
		attention.Kind, attention.Reason = TaskAttentionInterrupted, value.WaitingReason
		return attention
	}
	if taskHasUnverifiedOutcome(details) || value.Status == task.StatusWaitingUser &&
		(value.WaitingReason == "dsh_recovery_unresolved" || value.WaitingReason == "unknown_outcome" ||
			value.WaitingReason == "reconciliation_required" || value.WaitingReason == "tool_result_unknown" ||
			value.WaitingReason == "mcp_result_unknown" || value.WaitingReason == "hub_action_unknown" ||
			value.WaitingReason == "target_result_unknown" || value.WaitingReason == "workspace_publish_pending") {
		attention.Kind, attention.Reason = TaskAttentionResultUnverified, "outcome_unknown"
		return attention
	}
	if value.Status == task.StatusFailed {
		attention.Kind, attention.Reason = TaskAttentionInterrupted, "execution_failed"
		return attention
	}
	if value.Status == task.StatusCancelled {
		return nil
	}
	attention.Kind, attention.Reason = TaskAttentionInterrupted, "unknown"
	return attention
}

func (s *TaskService) taskStepWaitAttention(ctx context.Context, value task.Task) *TaskAttention {
	if value.CurrentRevision == nil || value.DesiredRevision == nil || *value.CurrentRevision != *value.DesiredRevision ||
		(value.Status != task.StatusQueued && value.Status != task.StatusRunning && value.Status != task.StatusWaitingUser && value.Status != task.StatusPaused) {
		return nil
	}
	store, ok := s.store.(taskStepWaitIssueReader)
	if !ok {
		return nil
	}
	reason, err := store.ReadTaskPlanStepWaitIssue(ctx, value.ID, value.OwnerID, *value.CurrentRevision,
		value.Authorization.Version, value.EventSequence)
	if err != nil || (reason != "step_wait_source_changed" && reason != "step_wait_authorization_changed" && reason != "step_wait_deadline_reached") {
		return nil
	}
	return &TaskAttention{Kind: TaskAttentionNeedsUserAction, Reason: reason, EventSequence: value.EventSequence}
}

func (s *TaskService) taskModelRecoveryAttention(ctx context.Context, principal identity.Principal, value task.Task) *TaskAttention {
	if value.CurrentRevision == nil || value.DesiredRevision == nil || *value.CurrentRevision != *value.DesiredRevision {
		return nil
	}
	store, ok := s.store.(taskModelRecoveryIntentReader)
	if !ok {
		return nil
	}
	intent, found, err := store.GetTaskModelRecovery(ctx, value.ID, value.OwnerID, *value.CurrentRevision)
	if err != nil || !found || !ValidTaskModelRecoveryIntent(intent) || intent.TaskID != value.ID ||
		intent.OwnerID != value.OwnerID || intent.InitiatorID != value.InitiatorID || intent.TaskRevision != *value.CurrentRevision ||
		intent.AuthorizationVersion != value.Authorization.Version {
		return nil
	}
	attention := &TaskAttention{EventSequence: value.EventSequence}
	switch intent.State {
	case task.ModelRecoveryScheduled, task.ModelRecoveryAttempting:
		if value.Status != task.StatusQueued && value.Status != task.StatusRunning {
			return nil
		}
		attention.Kind, attention.Reason = TaskAttentionRecovering, "recovery_scheduled"
		return attention
	case task.ModelRecoveryRetryAvailable:
		if value.Status != task.StatusWaitingUser || value.EventSequence != intent.EventSequence {
			return nil
		}
		attention.Kind, attention.Reason = TaskAttentionPausedRetryable, "retry_available"
		if principal.UserID == intent.InitiatorID && s.taskControlAvailable(ctx, principal, value.HostID) {
			action := TaskAttentionActionRetry
			attention.Action = &action
		}
		return attention
	default:
		return nil
	}
}

func (s *TaskService) taskControlAvailable(ctx context.Context, principal identity.Principal, hostID string) bool {
	_, err := s.authorizeTask(ctx, principal, hostID, taskControlScope)
	return err == nil
}

func currentPendingApproval(details TaskDetails) bool {
	value := details.Task
	request := details.PendingRequest
	if request == nil || request.TaskID != value.ID || request.Status != task.PendingRequestPending ||
		(request.ExpiresAt != nil && !request.ExpiresAt.After(time.Now())) {
		return false
	}
	if request.WaitScope == task.WaitScopeStep {
		currentGate := stepUserGateIsCurrent(details, request.BlockedStepID, request.TaskRevision, "tool")
		activeGate := value.Status == task.StatusRunning || parkedStepGateIsCurrent(details, request.BlockedStepID,
			request.TaskRevision, "approval_required", "tool")
		return activeGate && currentGate &&
			request.Kind == "approval" && request.CallID != "" && request.ToolName != "" && request.OperationKey != "" &&
			len(request.RequestHash) == 32
	}
	if value.Status != task.StatusWaitingUser || value.WaitingReason != "approval_required" {
		return false
	}
	if value.CurrentRevision != nil {
		return request.TaskRevision != nil && *request.TaskRevision == *value.CurrentRevision
	}
	return request.TaskRevision == nil
}

func currentPendingClarification(details TaskDetails) bool {
	value := details.Task
	for _, request := range details.ClarificationRequests {
		if currentStepClarification(details, request) {
			return true
		}
	}
	if value.Status != task.StatusWaitingUser || value.WaitingReason != "clarification_required" || value.CurrentStep == "" {
		return false
	}
	var activeStep *task.Step
	for i := range details.Steps {
		step := &details.Steps[i]
		if step.ID == value.CurrentStep && step.TaskID == value.ID && step.Kind == "clarification" && step.Status == task.StepWaitingUser {
			activeStep = step
			break
		}
	}
	if activeStep == nil {
		return false
	}
	for _, request := range details.ClarificationRequests {
		if request.Status != task.ClarificationPending || request.TaskID != value.ID || request.Question == "" || request.RespondedAt != nil ||
			request.WaitScope == task.WaitScopeStep {
			continue
		}
		var sourceStep *task.Step
		for i := range details.Steps {
			step := &details.Steps[i]
			if step.ID == request.ModelStepID && step.TaskID == value.ID {
				sourceStep = step
				break
			}
		}
		if sourceStep == nil || sourceStep.Sequence >= activeStep.Sequence {
			continue
		}
		if value.CurrentRevision != nil {
			if activeStep.TaskRevision == nil || sourceStep.TaskRevision == nil ||
				*activeStep.TaskRevision != *value.CurrentRevision || *sourceStep.TaskRevision != *value.CurrentRevision {
				continue
			}
		}
		return true
	}
	return false
}

func currentStepClarification(details TaskDetails, request task.ClarificationRequest) bool {
	value := details.Task
	activeGate := value.Status == task.StatusRunning || parkedStepGateIsCurrent(details, request.BlockedStepID,
		request.TaskRevision, "clarification_required", "clarification")
	if !activeGate || request.Status != task.ClarificationPending || request.TaskID != value.ID ||
		request.Question == "" || request.WaitScope != task.WaitScopeStep || request.Answer != "" || request.RespondedAt != nil ||
		request.CallID == "" || request.ToolName == "" || request.OperationKey == "" ||
		len(request.RequestHash) != 32 || !stepUserGateIsCurrent(details, request.BlockedStepID, request.TaskRevision, "clarification") {
		return false
	}
	gateSequence := gateStepSequence(details.Steps, request.BlockedStepID)
	for _, step := range details.Steps {
		if step.ID == request.ModelStepID && step.TaskID == value.ID && step.Kind == "model" &&
			step.Status == task.StepSucceeded && step.Sequence < gateSequence && step.TaskRevision != nil &&
			value.CurrentRevision != nil && *step.TaskRevision == *value.CurrentRevision {
			return true
		}
	}
	return false
}

func parkedStepGateIsCurrent(details TaskDetails, stepID string, revision *int64, waitingReason, kind string) bool {
	value := details.Task
	return value.Status == task.StatusWaitingUser && value.WaitingReason == waitingReason && value.CurrentStep == stepID &&
		value.Lease.Owner == "" && value.Lease.ExpiresAt == nil && stepUserGateIsCurrent(details, stepID, revision, kind)
}

func stepUserGateIsCurrent(details TaskDetails, stepID string, revision *int64, kind string) bool {
	value := details.Task
	if stepID == "" || revision == nil || value.CurrentRevision == nil || value.DesiredRevision == nil ||
		*revision != *value.CurrentRevision || *value.CurrentRevision != *value.DesiredRevision {
		return false
	}
	for _, step := range details.Steps {
		if step.ID == stepID && step.TaskID == value.ID && step.Kind == kind && step.Status == task.StepWaitingUser &&
			step.TaskRevision != nil && *step.TaskRevision == *revision {
			return true
		}
	}
	return false
}

func gateStepSequence(steps []task.Step, stepID string) int64 {
	for _, step := range steps {
		if step.ID == stepID {
			return step.Sequence
		}
	}
	return -1
}

func taskHasUnverifiedOutcome(details TaskDetails) bool {
	value := details.Task
	for _, step := range details.Steps {
		if value.CurrentRevision != nil && step.TaskRevision != nil && *step.TaskRevision != *value.CurrentRevision {
			continue
		}
		if step.Status == task.StepUnknown || step.FailureReason == "side_effect_unknown" {
			return true
		}
	}
	return false
}
