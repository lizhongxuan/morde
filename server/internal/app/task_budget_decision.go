package app

import (
	"bytes"
	"context"
	"crypto/sha256"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

const (
	// TaskBudgetDecisionTaskContractVersion identifies the v1 auto-renew Task
	// contract. Legacy fixed-budget Tasks cannot initialize a decision reserve.
	TaskBudgetDecisionTaskContractVersion int16 = 1
	TaskBudgetDecisionPolicyVersion             = TaskBudgetRevisionPolicyVersionV1
	maxTaskBudgetDecisionPendingTriggers        = 32
)

// TaskBudgetDecisionResources is an earmark inside an existing Task
// allocation. It is not an account or project funds reservation. Each
// dimension may be zero, but an allocation must protect at least one resource.
// The zero value is useful for a remaining-resources snapshot.
type TaskBudgetDecisionResources struct {
	ActiveSeconds int64
	ToolCalls     int64
	ModelTokens   int64
}

func (r TaskBudgetDecisionResources) validAllocation() bool {
	return r.ActiveSeconds >= 0 && r.ActiveSeconds <= task.MaxCumulativeActiveSeconds &&
		r.ToolCalls >= 0 && r.ToolCalls <= task.MaxCumulativeToolCalls &&
		r.ModelTokens >= 0 && r.ModelTokens <= task.MaxModelTokens &&
		(r.ActiveSeconds > 0 || r.ToolCalls > 0 || r.ModelTokens > 0)
}

func (r TaskBudgetDecisionResources) validRemaining(reserved TaskBudgetDecisionResources) bool {
	return r.ActiveSeconds >= 0 && r.ActiveSeconds <= reserved.ActiveSeconds &&
		r.ToolCalls >= 0 && r.ToolCalls <= reserved.ToolCalls &&
		r.ModelTokens >= 0 && r.ModelTokens <= reserved.ModelTokens
}

func (r TaskBudgetDecisionResources) fits(allocation task.Budget) bool {
	return r.ActiveSeconds <= allocation.ActiveSeconds && r.ToolCalls <= allocation.ToolCalls &&
		r.ModelTokens <= allocation.ModelTokens
}

// TaskBudgetDecisionBinding is the authorized, versioned Task identity shared
// by the reservation and its triggers. Store implementations must verify that
// the persisted Task scope is contract v1 and that the supplied root fence is
// still authorized before reading or writing these facts.
type TaskBudgetDecisionBinding struct {
	Fence           AgentCheckpointFence
	TaskRevision    int64
	ContractVersion int16
	PolicyVersion   string
	BudgetVersion   int64
}

// TaskBudgetDecisionReservationCommand initializes the protected decision
// allocation. The App service computes RequestDigest; callers must not supply
// model-reported usage as budget evidence.
type TaskBudgetDecisionReservationCommand struct {
	Fence                 AgentCheckpointFence
	TaskRevision          int64
	ExpectedBudgetVersion int64
	Resources             TaskBudgetDecisionResources
	IdempotencyKey        string
	RequestDigest         []byte
}

type TaskBudgetDecisionReservationReadRequest struct {
	Fence                 AgentCheckpointFence
	TaskRevision          int64
	ExpectedBudgetVersion int64
}

// TaskBudgetDecisionReservationSnapshot contains the original earmark and the
// remaining amount as derived by the Store from durable usage ledgers.
type TaskBudgetDecisionReservationSnapshot struct {
	Binding        TaskBudgetDecisionBinding
	TaskAllocation task.Budget
	Resources      TaskBudgetDecisionResources
	Remaining      TaskBudgetDecisionResources
}

type TaskBudgetDecisionReservationResult struct {
	Snapshot       TaskBudgetDecisionReservationSnapshot
	IdempotencyKey string
	RequestDigest  []byte
}

type TaskBudgetDecisionCause string

const (
	TaskBudgetDecisionCauseModelTokens          TaskBudgetDecisionCause = "model_tokens"
	TaskBudgetDecisionCauseToolCalls            TaskBudgetDecisionCause = "tool_calls"
	TaskBudgetDecisionCauseActiveSeconds        TaskBudgetDecisionCause = "active_seconds"
	TaskBudgetDecisionCauseNextRequestAdmission TaskBudgetDecisionCause = "next_request_admission"
)

func (c TaskBudgetDecisionCause) valid() bool {
	switch c {
	case TaskBudgetDecisionCauseModelTokens, TaskBudgetDecisionCauseToolCalls,
		TaskBudgetDecisionCauseActiveSeconds, TaskBudgetDecisionCauseNextRequestAdmission:
		return true
	default:
		return false
	}
}

type TaskBudgetDecisionAdmissionDimension string

const (
	TaskBudgetDecisionAdmissionModelTokens   TaskBudgetDecisionAdmissionDimension = "model_tokens"
	TaskBudgetDecisionAdmissionToolCalls     TaskBudgetDecisionAdmissionDimension = "tool_calls"
	TaskBudgetDecisionAdmissionActiveSeconds TaskBudgetDecisionAdmissionDimension = "active_seconds"
)

func (d TaskBudgetDecisionAdmissionDimension) valid() bool {
	switch d {
	case TaskBudgetDecisionAdmissionModelTokens, TaskBudgetDecisionAdmissionToolCalls,
		TaskBudgetDecisionAdmissionActiveSeconds:
		return true
	default:
		return false
	}
}

type TaskBudgetDecisionTriggerState string

const (
	TaskBudgetDecisionTriggerPending    TaskBudgetDecisionTriggerState = "pending"
	TaskBudgetDecisionTriggerConsumed   TaskBudgetDecisionTriggerState = "consumed"
	TaskBudgetDecisionTriggerSuperseded TaskBudgetDecisionTriggerState = "superseded"
)

func (s TaskBudgetDecisionTriggerState) valid() bool {
	switch s {
	case TaskBudgetDecisionTriggerPending, TaskBudgetDecisionTriggerConsumed, TaskBudgetDecisionTriggerSuperseded:
		return true
	default:
		return false
	}
}

// TaskBudgetDecisionTriggerCommand is root-only and binds a renewal decision
// to the exact durable checkpoint that was saved before the trigger. It
// intentionally contains no actual usage counters; those are Store ledger
// facts and cannot be supplied by a model.
type TaskBudgetDecisionTriggerCommand struct {
	Fence                     AgentCheckpointFence
	TaskRevision              int64
	ExpectedBudgetVersion     int64
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
	Cause                     TaskBudgetDecisionCause
	AdmissionDimension        TaskBudgetDecisionAdmissionDimension
	TriggerID                 string
	IdempotencyKey            string
	RequestDigest             []byte
}

type TaskBudgetDecisionPendingRequest struct {
	Fence                 AgentCheckpointFence
	TaskRevision          int64
	ExpectedBudgetVersion int64
}

// TaskBudgetDecisionTriggerResult returns the durable identity and the
// current decision-reserve balance. Sequence is assigned by the Store and is
// monotonically increasing for the Task.
type TaskBudgetDecisionTriggerResult struct {
	Binding                   TaskBudgetDecisionBinding
	TaskAllocation            task.Budget
	TriggerID                 string
	Sequence                  int64
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
	Cause                     TaskBudgetDecisionCause
	AdmissionDimension        TaskBudgetDecisionAdmissionDimension
	State                     TaskBudgetDecisionTriggerState
	Resources                 TaskBudgetDecisionResources
	Remaining                 TaskBudgetDecisionResources
	IdempotencyKey            string
	RequestDigest             []byte
}

// TaskBudgetDecisionStore must make initialization and trigger creation
// idempotent by key and request digest. A reused key with different content
// must return CodeIdempotencyConflict. Pending reads must return only triggers
// for the currently authorized root fence and requested Task/budget revision.
type TaskBudgetDecisionStore interface {
	InitializeTaskBudgetDecisionReservation(context.Context, TaskBudgetDecisionReservationCommand) (TaskBudgetDecisionReservationResult, error)
	ReadTaskBudgetDecisionReservation(context.Context, TaskBudgetDecisionReservationReadRequest) (TaskBudgetDecisionReservationSnapshot, error)
	CreateTaskBudgetDecisionTrigger(context.Context, TaskBudgetDecisionTriggerCommand) (TaskBudgetDecisionTriggerResult, error)
	PendingTaskBudgetDecisionTriggers(context.Context, TaskBudgetDecisionPendingRequest) ([]TaskBudgetDecisionTriggerResult, error)
}

type TaskBudgetDecisionService struct {
	store TaskBudgetDecisionStore
}

func NewTaskBudgetDecisionService(store TaskBudgetDecisionStore) (*TaskBudgetDecisionService, error) {
	if store == nil {
		return nil, domain.InvalidArgument("dependencies", "Task budget decision store is required")
	}
	return &TaskBudgetDecisionService{store: store}, nil
}

func (s *TaskBudgetDecisionService) InitializeReservation(ctx context.Context,
	command TaskBudgetDecisionReservationCommand) (TaskBudgetDecisionReservationResult, error) {
	if s == nil || s.store == nil || ctx == nil {
		return TaskBudgetDecisionReservationResult{}, domain.InvalidArgument("task_budget_decision", "Task budget decision service is unavailable")
	}
	command, err := normalizeTaskBudgetDecisionReservationCommand(command)
	if err != nil {
		return TaskBudgetDecisionReservationResult{}, err
	}
	result, err := s.store.InitializeTaskBudgetDecisionReservation(ctx, command)
	if err != nil {
		return TaskBudgetDecisionReservationResult{}, err
	}
	if len(result.RequestDigest) != sha256.Size {
		return TaskBudgetDecisionReservationResult{}, domain.NewError(domain.CodeInternal, "Task budget decision store returned an invalid idempotency digest")
	}
	if !sameTaskBudgetDecisionDigest(result.RequestDigest, command.RequestDigest) {
		return TaskBudgetDecisionReservationResult{}, taskBudgetDecisionIdempotencyConflict()
	}
	if result.IdempotencyKey != command.IdempotencyKey ||
		!validTaskBudgetDecisionReservationSnapshot(result.Snapshot, command.Fence, command.TaskRevision,
			command.ExpectedBudgetVersion, &command.Resources) {
		return TaskBudgetDecisionReservationResult{}, domain.NewError(domain.CodeInternal, "Task budget decision store returned an invalid reservation")
	}
	result.RequestDigest = append([]byte(nil), result.RequestDigest...)
	return result, nil
}

func (s *TaskBudgetDecisionService) ReadReservation(ctx context.Context,
	request TaskBudgetDecisionReservationReadRequest) (TaskBudgetDecisionReservationSnapshot, error) {
	if s == nil || s.store == nil || ctx == nil {
		return TaskBudgetDecisionReservationSnapshot{}, domain.InvalidArgument("task_budget_decision", "Task budget decision service is unavailable")
	}
	if err := validateTaskBudgetDecisionVersionedRoot(request.Fence, request.TaskRevision, request.ExpectedBudgetVersion); err != nil {
		return TaskBudgetDecisionReservationSnapshot{}, err
	}
	result, err := s.store.ReadTaskBudgetDecisionReservation(ctx, request)
	if err != nil {
		return TaskBudgetDecisionReservationSnapshot{}, err
	}
	if !validTaskBudgetDecisionReservationSnapshot(result, request.Fence, request.TaskRevision,
		request.ExpectedBudgetVersion, nil) {
		return TaskBudgetDecisionReservationSnapshot{}, domain.NewError(domain.CodeInternal, "Task budget decision store returned an invalid reservation snapshot")
	}
	return result, nil
}

func (s *TaskBudgetDecisionService) CreateTrigger(ctx context.Context,
	command TaskBudgetDecisionTriggerCommand) (TaskBudgetDecisionTriggerResult, error) {
	if s == nil || s.store == nil || ctx == nil {
		return TaskBudgetDecisionTriggerResult{}, domain.InvalidArgument("task_budget_decision", "Task budget decision service is unavailable")
	}
	command, err := normalizeTaskBudgetDecisionTriggerCommand(command)
	if err != nil {
		return TaskBudgetDecisionTriggerResult{}, err
	}
	result, err := s.store.CreateTaskBudgetDecisionTrigger(ctx, command)
	if err != nil {
		return TaskBudgetDecisionTriggerResult{}, err
	}
	if len(result.RequestDigest) != sha256.Size {
		return TaskBudgetDecisionTriggerResult{}, domain.NewError(domain.CodeInternal, "Task budget decision store returned an invalid idempotency digest")
	}
	if !sameTaskBudgetDecisionDigest(result.RequestDigest, command.RequestDigest) {
		return TaskBudgetDecisionTriggerResult{}, taskBudgetDecisionIdempotencyConflict()
	}
	if result.TriggerID != command.TriggerID || result.IdempotencyKey != command.IdempotencyKey {
		return TaskBudgetDecisionTriggerResult{}, taskBudgetDecisionIdempotencyConflict()
	}
	if !validTaskBudgetDecisionTriggerResult(result, command.Fence, command.TaskRevision,
		command.ExpectedBudgetVersion, &command) {
		return TaskBudgetDecisionTriggerResult{}, domain.NewError(domain.CodeInternal, "Task budget decision store returned an invalid trigger")
	}
	result.CheckpointDigest = append([]byte(nil), result.CheckpointDigest...)
	result.RequestDigest = append([]byte(nil), result.RequestDigest...)
	return result, nil
}

func (s *TaskBudgetDecisionService) PendingTriggers(ctx context.Context,
	request TaskBudgetDecisionPendingRequest) ([]TaskBudgetDecisionTriggerResult, error) {
	if s == nil || s.store == nil || ctx == nil {
		return nil, domain.InvalidArgument("task_budget_decision", "Task budget decision service is unavailable")
	}
	if err := validateTaskBudgetDecisionVersionedRoot(request.Fence, request.TaskRevision, request.ExpectedBudgetVersion); err != nil {
		return nil, err
	}
	results, err := s.store.PendingTaskBudgetDecisionTriggers(ctx, request)
	if err != nil {
		return nil, err
	}
	if len(results) > maxTaskBudgetDecisionPendingTriggers {
		return nil, domain.NewError(domain.CodeInternal, "Task budget decision store returned too many pending triggers")
	}
	seenIDs := make(map[string]struct{}, len(results))
	seenIdempotencyKeys := make(map[string]struct{}, len(results))
	seenSequences := make(map[int64]struct{}, len(results))
	for i, result := range results {
		if !validTaskBudgetDecisionTriggerResult(result, request.Fence, request.TaskRevision,
			request.ExpectedBudgetVersion, nil) || result.State != TaskBudgetDecisionTriggerPending {
			return nil, domain.NewError(domain.CodeInternal, "Task budget decision store returned an invalid pending trigger")
		}
		if _, exists := seenIDs[result.TriggerID]; exists {
			return nil, domain.NewError(domain.CodeInternal, "Task budget decision store returned duplicate trigger identities")
		}
		if _, exists := seenSequences[result.Sequence]; exists {
			return nil, domain.NewError(domain.CodeInternal, "Task budget decision store returned duplicate trigger sequences")
		}
		if _, exists := seenIdempotencyKeys[result.IdempotencyKey]; exists {
			return nil, domain.NewError(domain.CodeInternal, "Task budget decision store returned duplicate idempotency keys")
		}
		if i > 0 && results[i-1].Sequence >= result.Sequence {
			return nil, domain.NewError(domain.CodeInternal, "Task budget decision store returned triggers out of order")
		}
		seenIDs[result.TriggerID] = struct{}{}
		seenIdempotencyKeys[result.IdempotencyKey] = struct{}{}
		seenSequences[result.Sequence] = struct{}{}
		results[i].CheckpointDigest = append([]byte(nil), result.CheckpointDigest...)
		results[i].RequestDigest = append([]byte(nil), result.RequestDigest...)
	}
	if results == nil {
		results = []TaskBudgetDecisionTriggerResult{}
	}
	return results, nil
}

func normalizeTaskBudgetDecisionReservationCommand(command TaskBudgetDecisionReservationCommand) (TaskBudgetDecisionReservationCommand, error) {
	if err := validateTaskBudgetDecisionVersionedRoot(command.Fence, command.TaskRevision, command.ExpectedBudgetVersion); err != nil {
		return TaskBudgetDecisionReservationCommand{}, err
	}
	if !command.Resources.validAllocation() {
		return TaskBudgetDecisionReservationCommand{}, domain.InvalidArgument("resources", "decision reservation must contain at least one valid positive resource amount")
	}
	if err := validateIdempotencyKey(command.IdempotencyKey); err != nil {
		return TaskBudgetDecisionReservationCommand{}, err
	}
	digest, err := hashIdempotencyRequest(struct {
		Fence                 AgentCheckpointFence
		TaskRevision          int64
		ExpectedBudgetVersion int64
		Resources             TaskBudgetDecisionResources
		IdempotencyKey        string
	}{command.Fence, command.TaskRevision, command.ExpectedBudgetVersion, command.Resources, command.IdempotencyKey})
	if err != nil {
		return TaskBudgetDecisionReservationCommand{}, domain.NewError(domain.CodeInternal, "Task budget decision reservation digest could not be computed")
	}
	command.RequestDigest = digest
	return command, nil
}

func normalizeTaskBudgetDecisionTriggerCommand(command TaskBudgetDecisionTriggerCommand) (TaskBudgetDecisionTriggerCommand, error) {
	if err := validateTaskBudgetDecisionVersionedRoot(command.Fence, command.TaskRevision, command.ExpectedBudgetVersion); err != nil {
		return TaskBudgetDecisionTriggerCommand{}, err
	}
	if command.CheckpointThroughSequence < 0 || len(command.CheckpointDigest) != sha256.Size ||
		!agentCheckpointIDPattern.MatchString(command.TriggerID) || !command.Cause.valid() {
		return TaskBudgetDecisionTriggerCommand{}, domain.InvalidArgument("trigger", "Task budget decision trigger identity or checkpoint is invalid")
	}
	if command.Cause == TaskBudgetDecisionCauseNextRequestAdmission {
		if !command.AdmissionDimension.valid() {
			return TaskBudgetDecisionTriggerCommand{}, domain.InvalidArgument("admission_dimension", "next-request trigger requires a valid resource dimension")
		}
	} else if command.AdmissionDimension != "" {
		return TaskBudgetDecisionTriggerCommand{}, domain.InvalidArgument("admission_dimension", "admission dimension is only valid for a next-request trigger")
	}
	if err := validateIdempotencyKey(command.IdempotencyKey); err != nil {
		return TaskBudgetDecisionTriggerCommand{}, err
	}
	command.CheckpointDigest = append([]byte(nil), command.CheckpointDigest...)
	digest, err := hashIdempotencyRequest(struct {
		Fence                     AgentCheckpointFence
		TaskRevision              int64
		ExpectedBudgetVersion     int64
		CheckpointThroughSequence int64
		CheckpointDigest          []byte
		Cause                     TaskBudgetDecisionCause
		AdmissionDimension        TaskBudgetDecisionAdmissionDimension
		TriggerID                 string
		IdempotencyKey            string
	}{command.Fence, command.TaskRevision, command.ExpectedBudgetVersion, command.CheckpointThroughSequence,
		command.CheckpointDigest, command.Cause, command.AdmissionDimension, command.TriggerID, command.IdempotencyKey})
	if err != nil {
		return TaskBudgetDecisionTriggerCommand{}, domain.NewError(domain.CodeInternal, "Task budget decision trigger digest could not be computed")
	}
	command.RequestDigest = digest
	return command, nil
}

func validateTaskBudgetDecisionVersionedRoot(fence AgentCheckpointFence, taskRevision, budgetVersion int64) error {
	if !validAgentCheckpointFence(fence) || fence.AgentSessionID != fence.AgentRootSessionID ||
		taskRevision < 0 || budgetVersion < 1 {
		return domain.InvalidArgument("task_budget_decision", "a current root Agent fence, Task revision and budget version are required")
	}
	return nil
}

func validTaskBudgetDecisionReservationSnapshot(snapshot TaskBudgetDecisionReservationSnapshot,
	fence AgentCheckpointFence, taskRevision, budgetVersion int64, expectedResources *TaskBudgetDecisionResources) bool {
	if snapshot.Binding.Fence != fence || snapshot.Binding.TaskRevision != taskRevision ||
		snapshot.Binding.ContractVersion != TaskBudgetDecisionTaskContractVersion ||
		snapshot.Binding.PolicyVersion != TaskBudgetDecisionPolicyVersion ||
		snapshot.Binding.BudgetVersion != budgetVersion || snapshot.TaskAllocation.Validate() != nil ||
		!snapshot.Resources.validAllocation() || !snapshot.Resources.fits(snapshot.TaskAllocation) ||
		!snapshot.Remaining.validRemaining(snapshot.Resources) {
		return false
	}
	return expectedResources == nil || snapshot.Resources == *expectedResources
}

func validTaskBudgetDecisionTriggerResult(result TaskBudgetDecisionTriggerResult,
	fence AgentCheckpointFence, taskRevision, budgetVersion int64, expected *TaskBudgetDecisionTriggerCommand) bool {
	if result.Binding.Fence != fence || result.Binding.TaskRevision != taskRevision ||
		result.Binding.ContractVersion != TaskBudgetDecisionTaskContractVersion ||
		result.Binding.PolicyVersion != TaskBudgetDecisionPolicyVersion || result.Binding.BudgetVersion != budgetVersion ||
		result.TaskAllocation.Validate() != nil || !result.Resources.fits(result.TaskAllocation) ||
		!agentCheckpointIDPattern.MatchString(result.TriggerID) || result.Sequence < 1 ||
		result.CheckpointThroughSequence < 0 || len(result.CheckpointDigest) != sha256.Size ||
		!result.Cause.valid() || !result.State.valid() || !result.Resources.validAllocation() ||
		!result.Remaining.validRemaining(result.Resources) || !idempotencyKeyPattern.MatchString(result.IdempotencyKey) ||
		len(result.RequestDigest) != sha256.Size {
		return false
	}
	if result.Cause == TaskBudgetDecisionCauseNextRequestAdmission {
		if !result.AdmissionDimension.valid() {
			return false
		}
	} else if result.AdmissionDimension != "" {
		return false
	}
	if expected != nil && (result.TriggerID != expected.TriggerID || result.IdempotencyKey != expected.IdempotencyKey ||
		result.CheckpointThroughSequence != expected.CheckpointThroughSequence ||
		!bytes.Equal(result.CheckpointDigest, expected.CheckpointDigest) || result.Cause != expected.Cause ||
		result.AdmissionDimension != expected.AdmissionDimension) {
		return false
	}
	return true
}

func sameTaskBudgetDecisionDigest(left, right []byte) bool {
	return len(left) == sha256.Size && len(right) == sha256.Size && bytes.Equal(left, right)
}

func taskBudgetDecisionIdempotencyConflict() error {
	return domain.NewError(domain.CodeIdempotencyConflict, "Task budget decision identity was reused with different content")
}
