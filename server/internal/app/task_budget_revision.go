package app

import (
	"bytes"
	"context"
	"math"
	"regexp"
	"sort"

	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

type TaskBudgetRevisionDecision string

const (
	TaskBudgetRevisionContinue     TaskBudgetRevisionDecision = "continue"
	TaskBudgetRevisionChangeMethod TaskBudgetRevisionDecision = "change_method"
)

type TaskBudgetRevisionReason string

const (
	TaskBudgetRevisionReasonProgress           TaskBudgetRevisionReason = "progress"
	TaskBudgetRevisionReasonNewEvidence        TaskBudgetRevisionReason = "new_evidence"
	TaskBudgetRevisionReasonBoundedExploration TaskBudgetRevisionReason = "bounded_exploration"
	TaskBudgetRevisionReasonChangedMethod      TaskBudgetRevisionReason = "changed_method"
)

func (r TaskBudgetRevisionReason) Valid() bool {
	switch r {
	case TaskBudgetRevisionReasonProgress, TaskBudgetRevisionReasonNewEvidence,
		TaskBudgetRevisionReasonBoundedExploration, TaskBudgetRevisionReasonChangedMethod:
		return true
	default:
		return false
	}
}

type TaskBudgetEvidenceKind string

const (
	TaskBudgetEvidenceTaskStep      TaskBudgetEvidenceKind = "task_step"
	TaskBudgetEvidenceOperation     TaskBudgetEvidenceKind = "operation"
	TaskBudgetEvidenceModelCall     TaskBudgetEvidenceKind = "model_call"
	TaskBudgetEvidenceArtifact      TaskBudgetEvidenceKind = "artifact"
	TaskBudgetEvidenceCheckpoint    TaskBudgetEvidenceKind = "checkpoint"
	TaskBudgetEvidenceAgentActivity TaskBudgetEvidenceKind = "agent_activity"
)

func (k TaskBudgetEvidenceKind) Valid() bool {
	switch k {
	case TaskBudgetEvidenceTaskStep, TaskBudgetEvidenceOperation, TaskBudgetEvidenceModelCall,
		TaskBudgetEvidenceArtifact, TaskBudgetEvidenceCheckpoint, TaskBudgetEvidenceAgentActivity:
		return true
	default:
		return false
	}
}

type TaskBudgetEvidenceReference struct {
	Kind   TaskBudgetEvidenceKind
	ID     string
	SHA256 []byte
}

type TaskBudgetRevisionWorkItemVersion struct {
	ProjectID       string
	WorkItemID      string
	ExpectedVersion int64
}

type TaskBudgetRevisionCommand struct {
	Fence                     AgentCheckpointFence
	TaskRevision              int64
	ExpectedBudgetVersion     int64
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
	TriggerID                 string
	IdempotencyKey            string
	Decision                  TaskBudgetRevisionDecision
	Reason                    TaskBudgetRevisionReason
	NextStepMinimum           *task.Budget
	Evidence                  []TaskBudgetEvidenceReference
	WorkItemBudgetVersions    []TaskBudgetRevisionWorkItemVersion
}

type TaskBudgetRevisionWorkItemResult struct {
	ProjectID             string
	WorkItemID            string
	BudgetVersionBefore   int64
	BudgetVersionAfter    int64
	AllocatedTokensBefore int64
	IncreaseTokens        int64
	AllocatedTokensAfter  int64
}

type TaskBudgetRevisionResult struct {
	Applied       bool
	NeedsReplan   bool
	ReasonCode    string
	BudgetVersion int64
	Allocation    task.Budget
	Increase      task.Budget
	WorkItems     []TaskBudgetRevisionWorkItemResult
}

type TaskBudgetRevisionStore interface {
	ApplyTaskBudgetRevision(context.Context, TaskBudgetRevisionCommand, TaskBudgetRevisionPolicy) (TaskBudgetRevisionResult, error)
}

type TaskBudgetRevisionService struct {
	store  TaskBudgetRevisionStore
	policy TaskBudgetRevisionPolicy
}

func NewTaskBudgetRevisionService(store TaskBudgetRevisionStore, policy TaskBudgetRevisionPolicy) (*TaskBudgetRevisionService, error) {
	if store == nil {
		return nil, domain.InvalidArgument("dependencies", "Task budget revision store is required")
	}
	return &TaskBudgetRevisionService{store: store, policy: policy}, nil
}

func (s *TaskBudgetRevisionService) Apply(ctx context.Context, command TaskBudgetRevisionCommand) (TaskBudgetRevisionResult, error) {
	if s == nil || s.store == nil || ctx == nil {
		return TaskBudgetRevisionResult{}, domain.InvalidArgument("task_budget_revision", "Task budget revision service is unavailable")
	}
	if !s.policy.Enabled || s.policy.Version != taskBudgetAutoRenewPolicyVersion {
		return TaskBudgetRevisionResult{}, domain.NewError(domain.CodeInvalidState, "automatic Task budget revisions are not enabled")
	}
	command, err := normalizeTaskBudgetRevisionCommand(command)
	if err != nil {
		return TaskBudgetRevisionResult{}, err
	}
	result, err := s.store.ApplyTaskBudgetRevision(ctx, command, s.policy)
	if err != nil {
		return TaskBudgetRevisionResult{}, err
	}
	if result.BudgetVersion < 1 || result.Allocation.Validate() != nil || result.WorkItems == nil ||
		!validTaskBudgetRevisionWorkItemResults(result.WorkItems) ||
		result.Applied && (result.NeedsReplan || !validTaskBudgetRevisionIncrease(result.Increase) ||
			(!hasTaskBudgetRevisionIncrease(result.Increase) && len(result.WorkItems) == 0) ||
			command.ExpectedBudgetVersion == math.MaxInt64 || result.BudgetVersion != command.ExpectedBudgetVersion+1) ||
		result.NeedsReplan && (result.Applied || result.ReasonCode == "" || result.BudgetVersion != command.ExpectedBudgetVersion ||
			result.Increase != (task.Budget{}) || len(result.WorkItems) != 0) ||
		!result.Applied && !result.NeedsReplan && (result.BudgetVersion != command.ExpectedBudgetVersion ||
			result.Increase != (task.Budget{}) || len(result.WorkItems) != 0) {
		return TaskBudgetRevisionResult{}, domain.NewError(domain.CodeInternal, "Task budget revision store returned an invalid result")
	}
	return result, nil
}

func validTaskBudgetRevisionIncrease(value task.Budget) bool {
	return value.ActiveSeconds >= 0 && value.ActiveSeconds <= task.MaxCumulativeActiveSeconds &&
		value.ToolCalls >= 0 && value.ToolCalls <= task.MaxCumulativeToolCalls &&
		value.ModelTokens >= 0 && value.ModelTokens <= task.MaxModelTokens
}

func hasTaskBudgetRevisionIncrease(value task.Budget) bool {
	return value.ActiveSeconds > 0 || value.ToolCalls > 0 || value.ModelTokens > 0
}

func validTaskBudgetRevisionWorkItemResults(values []TaskBudgetRevisionWorkItemResult) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if !project.ValidID(value.ProjectID) || !project.ValidID(value.WorkItemID) ||
			value.BudgetVersionBefore < 1 || value.BudgetVersionBefore == math.MaxInt64 ||
			value.BudgetVersionAfter != value.BudgetVersionBefore+1 || value.AllocatedTokensBefore < 1 ||
			value.IncreaseTokens < 1 || value.AllocatedTokensBefore > math.MaxInt64-value.IncreaseTokens ||
			value.AllocatedTokensAfter != value.AllocatedTokensBefore+value.IncreaseTokens {
			return false
		}
		identity := value.ProjectID + ":" + value.WorkItemID
		if _, ok := seen[identity]; ok {
			return false
		}
		seen[identity] = struct{}{}
	}
	return true
}

const taskBudgetAutoRenewPolicyVersion = TaskBudgetRevisionPolicyVersionV1

var taskBudgetEvidenceReferenceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:~-]{0,255}$`)

func normalizeTaskBudgetRevisionCommand(command TaskBudgetRevisionCommand) (TaskBudgetRevisionCommand, error) {
	if !validAgentCheckpointFence(command.Fence) || command.Fence.AgentSessionID != command.Fence.AgentRootSessionID ||
		command.TaskRevision < 0 || command.ExpectedBudgetVersion < 1 || command.CheckpointThroughSequence < 0 ||
		len(command.CheckpointDigest) != 32 || !agentCheckpointIDPattern.MatchString(command.TriggerID) {
		return TaskBudgetRevisionCommand{}, domain.InvalidArgument("task_budget_revision", "Task budget revision identity or checkpoint fence is invalid")
	}
	if err := validateIdempotencyKey(command.IdempotencyKey); err != nil {
		return TaskBudgetRevisionCommand{}, err
	}
	if command.Decision != TaskBudgetRevisionContinue && command.Decision != TaskBudgetRevisionChangeMethod {
		return TaskBudgetRevisionCommand{}, domain.InvalidArgument("decision", "Task budget revision decision must continue or change method")
	}
	if !command.Reason.Valid() || (command.Decision == TaskBudgetRevisionChangeMethod) != (command.Reason == TaskBudgetRevisionReasonChangedMethod) {
		return TaskBudgetRevisionCommand{}, domain.InvalidArgument("reason", "Task budget revision reason is invalid for the decision")
	}
	if command.NextStepMinimum != nil {
		minimum := *command.NextStepMinimum
		if minimum.ActiveSeconds < 0 || minimum.ToolCalls < 0 || minimum.ModelTokens < 0 ||
			minimum.ActiveSeconds == 0 && minimum.ToolCalls == 0 && minimum.ModelTokens == 0 ||
			minimum.ActiveSeconds > task.MaxCumulativeActiveSeconds || minimum.ToolCalls > task.MaxCumulativeToolCalls || minimum.ModelTokens > task.MaxModelTokens {
			return TaskBudgetRevisionCommand{}, domain.InvalidArgument("next_step_minimum", "next-step resource minimum is invalid")
		}
	}
	if len(command.Evidence) == 0 || len(command.Evidence) > 32 {
		return TaskBudgetRevisionCommand{}, domain.InvalidArgument("evidence", "Task budget revision requires one to 32 evidence references")
	}
	command.Evidence = append([]TaskBudgetEvidenceReference(nil), command.Evidence...)
	for index := range command.Evidence {
		reference := &command.Evidence[index]
		if !reference.Kind.Valid() || !taskBudgetEvidenceReferenceIDPattern.MatchString(reference.ID) || len(reference.SHA256) != 32 {
			return TaskBudgetRevisionCommand{}, domain.InvalidArgument("evidence", "Task budget revision evidence reference is invalid")
		}
		reference.SHA256 = append([]byte(nil), reference.SHA256...)
	}
	sort.Slice(command.Evidence, func(i, j int) bool {
		if command.Evidence[i].Kind != command.Evidence[j].Kind {
			return command.Evidence[i].Kind < command.Evidence[j].Kind
		}
		return command.Evidence[i].ID < command.Evidence[j].ID
	})
	for index := 1; index < len(command.Evidence); index++ {
		previous, current := command.Evidence[index-1], command.Evidence[index]
		if previous.Kind == current.Kind && previous.ID == current.ID {
			return TaskBudgetRevisionCommand{}, domain.InvalidArgument("evidence", "Task budget revision evidence references must be unique")
		}
	}
	command.CheckpointDigest = append([]byte(nil), command.CheckpointDigest...)
	command.WorkItemBudgetVersions = append([]TaskBudgetRevisionWorkItemVersion(nil), command.WorkItemBudgetVersions...)
	for _, value := range command.WorkItemBudgetVersions {
		if !project.ValidID(value.ProjectID) || !project.ValidID(value.WorkItemID) || value.ExpectedVersion < 1 {
			return TaskBudgetRevisionCommand{}, domain.InvalidArgument("work_item_budget_versions", "work item budget version identity is invalid")
		}
	}
	sort.Slice(command.WorkItemBudgetVersions, func(i, j int) bool {
		if command.WorkItemBudgetVersions[i].ProjectID != command.WorkItemBudgetVersions[j].ProjectID {
			return command.WorkItemBudgetVersions[i].ProjectID < command.WorkItemBudgetVersions[j].ProjectID
		}
		return command.WorkItemBudgetVersions[i].WorkItemID < command.WorkItemBudgetVersions[j].WorkItemID
	})
	for index := 1; index < len(command.WorkItemBudgetVersions); index++ {
		previous, current := command.WorkItemBudgetVersions[index-1], command.WorkItemBudgetVersions[index]
		if previous.ProjectID == current.ProjectID && previous.WorkItemID == current.WorkItemID {
			return TaskBudgetRevisionCommand{}, domain.InvalidArgument("work_item_budget_versions", "work item budget versions must be unique")
		}
	}
	return command, nil
}

func sameTaskBudgetRevisionDigest(left, right []byte) bool {
	return bytes.Equal(left, right)
}
