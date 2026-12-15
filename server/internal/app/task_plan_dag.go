package app

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

// TaskPlanAttemptState represents the durable lifecycle state of a plan node
// Attempt. TaskPlanAttemptRejected is returned only by settlement requests
// whose evidence check failed and was recorded in the rejection ledger.
type TaskPlanAttemptState string

const (
	TaskPlanAttemptPrepared  TaskPlanAttemptState = "prepared"
	TaskPlanAttemptRunning   TaskPlanAttemptState = "running"
	TaskPlanAttemptUnknown   TaskPlanAttemptState = "unknown"
	TaskPlanAttemptSucceeded TaskPlanAttemptState = "succeeded"
	TaskPlanAttemptFailed    TaskPlanAttemptState = "failed"
	TaskPlanAttemptCancelled TaskPlanAttemptState = "cancelled"
	TaskPlanAttemptRejected  TaskPlanAttemptState = "rejected"
)

// ValidTaskPlanAttemptID validates the canonical Attempt identifier format.
func ValidTaskPlanAttemptID(value string) bool {
	if len(value) != len("pa_")+32 || !strings.HasPrefix(value, "pa_") || value != strings.ToLower(value) {
		return false
	}
	decoded, err := hex.DecodeString(strings.TrimPrefix(value, "pa_"))
	return err == nil && len(decoded) == 16
}

func validDAGPlanStepID(value string) bool {
	if value == "" || len(value) > 40 {
		return false
	}
	for index, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') ||
			(index > 0 && (char == '-' || char == '_')) {
			continue
		}
		return false
	}
	return true
}

func validDAGIdentifier(value string, maxLen int) bool {
	return value != "" && len(value) <= maxLen && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.ContainsRune(value, '\x00')
}

// DAGFence binds a DAG mutation or execution-scoped read to the exact Task,
// revision, plan, Agent instance/session, lease and authorization version.
type DAGFence struct {
	TaskID               string `json:"task_id"`
	OwnerID              string `json:"owner_id"`
	InitiatorID          string `json:"initiator_id"`
	TaskRevision         int64  `json:"task_revision"`
	PlanRevision         int64  `json:"plan_revision,omitempty"`
	AgentSessionID       string `json:"agent_session_id"`
	AgentInstanceID      string `json:"agent_instance_id"`
	AgentGeneration      int64  `json:"agent_generation"`
	LeaseOwner           string `json:"lease_owner"`
	LeaseVersion         int64  `json:"lease_version"`
	AuthorizationVersion int64  `json:"authorization_version"`
	// CallID carries an optional idempotency key for PublishPlan.
	CallID string `json:"call_id,omitempty"`
}

func (f DAGFence) Validate(requirePlanRevision bool) error {
	if !domain.ValidTaskID(f.TaskID) || !domain.ValidUserID(f.OwnerID) || !domain.ValidUserID(f.InitiatorID) ||
		f.TaskRevision < 0 || (requirePlanRevision && f.PlanRevision < 1) || (!requirePlanRevision && f.PlanRevision < 0) ||
		!validDAGIdentifier(f.AgentSessionID, 128) || !validDAGIdentifier(f.AgentInstanceID, 128) ||
		f.AgentGeneration < 1 || !validDAGIdentifier(f.LeaseOwner, 256) || f.LeaseVersion < 1 || f.AuthorizationVersion < 1 ||
		(f.CallID != "" && !validDAGIdentifier(f.CallID, 256)) {
		return domain.InvalidArgument("task_plan_dag.fence", "task plan DAG fence is invalid")
	}
	return nil
}

// DAGPlanRef identifies a persisted plan revision committed as a task.plan event.
type DAGPlanRef struct {
	TaskID       string `json:"task_id"`
	TaskRevision int64  `json:"task_revision"`
	PlanRevision int64  `json:"plan_revision"`
	EventSeq     int64  `json:"event_seq"`
	StepID       string `json:"step_id"`
	Replayed     bool   `json:"replayed"`
}

// DAGStepView projects one step's current execution readiness and latest Attempt.
type DAGStepView struct {
	StepID             string               `json:"step_id"`
	Title              string               `json:"title"`
	Description        string               `json:"description,omitempty"`
	DependsOn          []string             `json:"depends_on"`
	Outputs            []string             `json:"outputs"`
	CompletionCriteria []string             `json:"completion_criteria"`
	Ready              bool                 `json:"ready"`
	BlockedReason      string               `json:"blocked_reason,omitempty"`
	ActiveAttemptID    string               `json:"active_attempt_id,omitempty"`
	LatestAttemptNo    int                  `json:"latest_attempt_no"`
	LatestAttemptState TaskPlanAttemptState `json:"latest_attempt_state,omitempty"`
}

// DAGClaimRequest claims one ready plan step and creates or replays its durable
// Attempt. SafeRetry permits attempt_no > 1 only when the prior Attempt settled
// as confirmed failed with no pending or unknown side effects.
type DAGClaimRequest struct {
	Fence             DAGFence `json:"fence"`
	PlanStepID        string   `json:"plan_step_id"`
	CallID            string   `json:"call_id"`
	RequestDigest     []byte   `json:"request_digest"`
	Dispatched        bool     `json:"dispatched,omitempty"`
	SafeRetry         bool     `json:"safe_retry,omitempty"`
	SafeRetryEvidence string   `json:"safe_retry_evidence,omitempty"`
	PriorAttemptID    string   `json:"prior_attempt_id,omitempty"`
}

func (r DAGClaimRequest) Validate() error {
	if err := r.Fence.Validate(true); err != nil {
		return err
	}
	if !validDAGPlanStepID(r.PlanStepID) || !validDAGIdentifier(r.CallID, 256) || len(r.RequestDigest) != 32 {
		return domain.InvalidArgument("task_plan_dag.claim", "task plan step claim request is invalid")
	}
	if r.SafeRetry {
		if strings.TrimSpace(r.SafeRetryEvidence) == "" || len(r.SafeRetryEvidence) > 1024 ||
			!utf8.ValidString(r.SafeRetryEvidence) || strings.ContainsRune(r.SafeRetryEvidence, '\x00') {
			return domain.InvalidArgument("task_plan_dag.safe_retry", "safe retry requires explicit retry evidence")
		}
		if r.PriorAttemptID != "" && !ValidTaskPlanAttemptID(r.PriorAttemptID) {
			return domain.InvalidArgument("task_plan_dag.safe_retry", "prior attempt ID is invalid")
		}
	} else if r.PriorAttemptID != "" || r.SafeRetryEvidence != "" {
		return domain.InvalidArgument("task_plan_dag.safe_retry", "safe retry evidence requires safe_retry=true")
	}
	return nil
}

// DAGSettlementRequest settles an active Attempt into succeeded, failed or
// cancelled. OutcomeState defaults to succeeded when omitted for callers that
// only report completion.
type DAGSettlementRequest struct {
	Fence            DAGFence                  `json:"fence"`
	PlanStepID       string                    `json:"plan_step_id"`
	AttemptID        string                    `json:"attempt_id,omitempty"`
	OutcomeState     TaskPlanAttemptState      `json:"outcome_state"`
	ReceiptID        string                    `json:"receipt_id"`
	ReceiptDigest    []byte                    `json:"receipt_digest"`
	ArtifactIDs      []string                  `json:"artifact_ids,omitempty"`
	OutputReferences []TaskPlanOutputReference `json:"output_references,omitempty"`
	FailureReason    string                    `json:"failure_reason,omitempty"`
}

func (r DAGSettlementRequest) Validate() error {
	if err := r.Fence.Validate(true); err != nil {
		return err
	}
	if !validDAGPlanStepID(r.PlanStepID) || !validDAGIdentifier(r.ReceiptID, 256) || len(r.ReceiptDigest) != 32 {
		return domain.InvalidArgument("task_plan_dag.settlement", "task plan settlement request is invalid")
	}
	if r.AttemptID != "" && !ValidTaskPlanAttemptID(r.AttemptID) {
		return domain.InvalidArgument("task_plan_dag.settlement", "task plan attempt ID is invalid")
	}
	switch r.OutcomeState {
	case TaskPlanAttemptSucceeded:
		if len(r.ArtifactIDs) > task.MaxPlanListItems || len(r.OutputReferences) > task.MaxPlanListItems ||
			(len(r.ArtifactIDs) > 0 && len(r.OutputReferences) > 0) {
			return domain.InvalidArgument("task_plan_dag.settlement", "task plan output references are invalid")
		}
	case TaskPlanAttemptFailed, TaskPlanAttemptCancelled:
		if len(r.ArtifactIDs) > 0 || len(r.OutputReferences) > 0 {
			return domain.InvalidArgument("task_plan_dag.settlement", "non-success settlement cannot attach output references")
		}
		if len(r.FailureReason) > 1024 || !utf8.ValidString(r.FailureReason) || strings.ContainsRune(r.FailureReason, '\x00') {
			return domain.InvalidArgument("task_plan_dag.settlement", "failure reason is invalid")
		}
	default:
		return domain.InvalidArgument("task_plan_dag.settlement", "settlement outcome state must be succeeded, failed or cancelled")
	}
	return nil
}

// DAGAttempt represents one persisted plan node Attempt record.
type DAGAttempt struct {
	AttemptID                     string               `json:"attempt_id"`
	OwnerID                       string               `json:"owner_id"`
	TaskID                        string               `json:"task_id"`
	TaskRevision                  int64                `json:"task_revision"`
	PlanRevision                  int64                `json:"plan_revision"`
	PlanStepID                    string               `json:"plan_step_id"`
	AttemptNo                     int                  `json:"attempt_no"`
	State                         TaskPlanAttemptState `json:"state"`
	AgentSessionID                string               `json:"agent_session_id"`
	AgentInstanceID               string               `json:"agent_instance_id"`
	AgentGeneration               int64                `json:"agent_generation"`
	LeaseOwner                    string               `json:"lease_owner"`
	LeaseVersion                  int64                `json:"lease_version"`
	AuthorizationVersion          int64                `json:"authorization_version"`
	ClaimCallID                   string               `json:"claim_call_id"`
	ReceiptID                     string               `json:"receipt_id,omitempty"`
	VerificationState             string               `json:"verification_state"`
	VerificationWorkspaceRevision *int64               `json:"verification_workspace_revision,omitempty"`
	ReadySteps                    []string             `json:"ready_steps"`
	CreatedAt                     time.Time            `json:"created_at"`
	UpdatedAt                     time.Time            `json:"updated_at"`
	SettledAt                     *time.Time           `json:"settled_at,omitempty"`
	Replayed                      bool                 `json:"replayed"`
}

// DAGGraphStepView bundles a plan step with its computed readiness and all
// active/historical Attempts ordered by attempt_no ascending.
type DAGGraphStepView struct {
	Step          task.PlanStep `json:"step"`
	Ready         bool          `json:"ready"`
	BlockedReason string        `json:"blocked_reason,omitempty"`
	Attempts      []DAGAttempt  `json:"attempts"`
}

// DAGTaskDependencyView projects one cross-task dependency from task_dependencies.
type DAGTaskDependencyView struct {
	DependencyTaskID string      `json:"dependency_task_id"`
	RequiredRevision int64       `json:"required_revision"`
	Status           task.Status `json:"status"`
	CurrentRevision  int64       `json:"current_revision"`
}

// DAGGraphView is an authorized read-only snapshot of a Task's plan DAG,
// cross-task dependencies, step readiness, and active/historical Attempts.
type DAGGraphView struct {
	TaskID             string                  `json:"task_id"`
	OwnerID            string                  `json:"owner_id"`
	TaskRevision       int64                   `json:"task_revision"`
	CurrentRevision    int64                   `json:"current_revision"`
	TaskStatus         task.Status             `json:"task_status"`
	DAGContractVersion int16                   `json:"dag_contract_version"`
	Plan               *task.Plan              `json:"plan,omitempty"`
	Steps              []DAGGraphStepView      `json:"steps"`
	ReadySteps         []string                `json:"ready_steps"`
	Dependencies       []DAGTaskDependencyView `json:"dependencies"`
}

// TaskPlanLateAttemptReceipt backfills immutable reconciliation facts onto an
// original historical Attempt without requiring the Task's current revision or
// plan revision to still match. It never advances the current revision or
// enqueues downstream wakeups for stale revisions.
type TaskPlanLateAttemptReceipt struct {
	OwnerID                       string               `json:"owner_id"`
	TaskID                        string               `json:"task_id"`
	AttemptID                     string               `json:"attempt_id"`
	TaskRevision                  int64                `json:"task_revision"`
	PlanRevision                  int64                `json:"plan_revision"`
	PlanStepID                    string               `json:"plan_step_id,omitempty"`
	AgentSessionID                string               `json:"agent_session_id"`
	ClaimCallID                   string               `json:"claim_call_id"`
	ReceiptID                     string               `json:"receipt_id"`
	ReceiptDigest                 []byte               `json:"receipt_digest"`
	OutcomeState                  TaskPlanAttemptState `json:"outcome_state"`
	VerificationState             string               `json:"verification_state,omitempty"`
	VerificationWorkspaceRevision *int64               `json:"verification_workspace_revision,omitempty"`
}

func (r TaskPlanLateAttemptReceipt) Validate() error {
	if !domain.ValidUserID(r.OwnerID) || !domain.ValidTaskID(r.TaskID) || !ValidTaskPlanAttemptID(r.AttemptID) ||
		r.TaskRevision < 0 || r.PlanRevision < 1 || (r.PlanStepID != "" && !validDAGPlanStepID(r.PlanStepID)) ||
		!validDAGIdentifier(r.AgentSessionID, 128) || !validDAGIdentifier(r.ClaimCallID, 256) ||
		!validDAGIdentifier(r.ReceiptID, 256) || len(r.ReceiptDigest) != 32 {
		return domain.InvalidArgument("task_plan_late_receipt", "late attempt receipt identity is invalid")
	}
	switch r.OutcomeState {
	case TaskPlanAttemptSucceeded:
		switch r.VerificationState {
		case "", "not_required":
			if r.VerificationWorkspaceRevision != nil {
				return domain.InvalidArgument("task_plan_late_receipt", "verification workspace revision requires passed verification")
			}
		case "passed":
			if r.VerificationWorkspaceRevision == nil || *r.VerificationWorkspaceRevision < 0 {
				return domain.InvalidArgument("task_plan_late_receipt", "passed verification requires a valid workspace revision")
			}
		default:
			return domain.InvalidArgument("task_plan_late_receipt", "late receipt verification state is invalid")
		}
	case TaskPlanAttemptFailed, TaskPlanAttemptCancelled, TaskPlanAttemptUnknown:
		if r.VerificationState != "" && r.VerificationState != "pending" {
			return domain.InvalidArgument("task_plan_late_receipt", "non-success late receipt cannot set passed verification")
		}
		if r.VerificationWorkspaceRevision != nil {
			return domain.InvalidArgument("task_plan_late_receipt", "non-success late receipt cannot set verification workspace revision")
		}
	default:
		return domain.InvalidArgument("task_plan_late_receipt", "late receipt outcome state is invalid")
	}
	return nil
}

// TaskPlanLateAttemptReceiptResult describes the outcome of backfilling a late
// reconciliation receipt onto a historical Attempt.
type TaskPlanLateAttemptReceiptResult struct {
	AttemptID    string               `json:"attempt_id"`
	State        TaskPlanAttemptState `json:"state"`
	Stale        bool                 `json:"stale"`
	Replayed     bool                 `json:"replayed"`
	WakeupQueued bool                 `json:"wakeup_queued"`
}

// TaskPlanAttemptWakeup represents one durable downstream wake intent persisted
// atomically when a plan node Attempt settles.
type TaskPlanAttemptWakeup struct {
	AttemptID    string               `json:"attempt_id"`
	OwnerID      string               `json:"owner_id"`
	TaskID       string               `json:"task_id"`
	TaskRevision int64                `json:"task_revision"`
	PlanRevision int64                `json:"plan_revision"`
	PlanStepID   string               `json:"plan_step_id"`
	AttemptState TaskPlanAttemptState `json:"attempt_state"`
	ReadySteps   []string             `json:"ready_steps"`
	TaskStatus   task.Status          `json:"task_status"`
	Stale        bool                 `json:"stale"`
	CreatedAt    time.Time            `json:"created_at"`
}

// TaskPlanWakeupStore claims and delivers persisted plan Attempt wakeups across
// normal execution and Worker restarts.
type TaskPlanWakeupStore interface {
	ClaimPendingTaskPlanWakeups(ctx context.Context, limit int) ([]TaskPlanAttemptWakeup, error)
	MarkTaskPlanWakeupDelivered(ctx context.Context, attemptID string) error
}

// DAGService is the unified Go port for Task DAG plan publication, readiness
// calculation, fenced Attempt claiming, terminal settlement, authorized graph
// inspection, and late-receipt backfill.
type DAGService interface {
	PublishPlan(ctx context.Context, fence DAGFence, expectedPlanRevision int64, plan task.Plan) (DAGPlanRef, error)
	GetReadySteps(ctx context.Context, fence DAGFence) ([]DAGStepView, error)
	ClaimStep(ctx context.Context, request DAGClaimRequest) (DAGAttempt, error)
	SettleAttempt(ctx context.Context, request DAGSettlementRequest) (DAGAttempt, error)
	GetGraph(ctx context.Context, principal identity.Principal, taskID string, taskRevision int64) (DAGGraphView, error)
	RecordLateReceipt(ctx context.Context, receipt TaskPlanLateAttemptReceipt) (TaskPlanLateAttemptReceiptResult, error)
}

// DAGStore is the persistence port backing TaskPlanDAGService.
type DAGStore interface {
	DAGService
}

// TaskPlanDAGService validates callers, fences and domain invariants before
// delegating DAG operations to the configured DAGStore.
type TaskPlanDAGService struct {
	store DAGStore
}

func NewTaskPlanDAGService(store DAGStore) (*TaskPlanDAGService, error) {
	if store == nil {
		return nil, errors.New("task plan DAG store is required")
	}
	return &TaskPlanDAGService{store: store}, nil
}

func (s *TaskPlanDAGService) PublishPlan(ctx context.Context, fence DAGFence, expectedPlanRevision int64, plan task.Plan) (DAGPlanRef, error) {
	if ctx == nil {
		return DAGPlanRef{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := fence.Validate(false); err != nil {
		return DAGPlanRef{}, err
	}
	if expectedPlanRevision < 0 {
		return DAGPlanRef{}, domain.InvalidArgument("task_plan_dag.expected_plan_revision", "expected plan revision cannot be negative")
	}
	if plan.Revision == 0 {
		plan.Revision = expectedPlanRevision + 1
	}
	if plan.TaskRevision != fence.TaskRevision {
		return DAGPlanRef{}, domain.NewError(domain.CodeConflict, "plan task revision does not match fence")
	}
	if plan.Revision != expectedPlanRevision+1 {
		return DAGPlanRef{}, domain.NewError(domain.CodeConflict, "plan revision must increment expected plan revision")
	}
	if plan.CostEstimateState == "" {
		plan.CostEstimateState = "unknown"
	}
	normalized := normalizePlanCollections(plan)
	if err := normalized.Validate(); err != nil {
		return DAGPlanRef{}, domain.InvalidArgument("task_plan_dag.plan", err.Error())
	}
	return s.store.PublishPlan(ctx, fence, expectedPlanRevision, normalized)
}

func (s *TaskPlanDAGService) GetReadySteps(ctx context.Context, fence DAGFence) ([]DAGStepView, error) {
	if ctx == nil {
		return nil, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := fence.Validate(false); err != nil {
		return nil, err
	}
	steps, err := s.store.GetReadySteps(ctx, fence)
	if err != nil {
		return nil, err
	}
	return normalizeDAGStepViews(steps), nil
}

func (s *TaskPlanDAGService) ClaimStep(ctx context.Context, request DAGClaimRequest) (DAGAttempt, error) {
	if ctx == nil {
		return DAGAttempt{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := request.Validate(); err != nil {
		return DAGAttempt{}, err
	}
	attempt, err := s.store.ClaimStep(ctx, request)
	if err != nil {
		return DAGAttempt{}, err
	}
	return normalizeDAGAttempt(attempt), nil
}

func (s *TaskPlanDAGService) SettleAttempt(ctx context.Context, request DAGSettlementRequest) (DAGAttempt, error) {
	if ctx == nil {
		return DAGAttempt{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if request.OutcomeState == "" {
		request.OutcomeState = TaskPlanAttemptSucceeded
	}
	if err := request.Validate(); err != nil {
		return DAGAttempt{}, err
	}
	attempt, err := s.store.SettleAttempt(ctx, request)
	if err != nil {
		return DAGAttempt{}, err
	}
	return normalizeDAGAttempt(attempt), nil
}

func (s *TaskPlanDAGService) GetGraph(ctx context.Context, principal identity.Principal, taskID string, taskRevision int64) (DAGGraphView, error) {
	if ctx == nil {
		return DAGGraphView{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := validateTaskReadPrincipal(principal); err != nil {
		return DAGGraphView{}, err
	}
	if !domain.ValidTaskID(taskID) || taskRevision < 0 {
		return DAGGraphView{}, domain.InvalidArgument("task_plan_dag", "task graph identity is invalid")
	}
	view, err := s.store.GetGraph(ctx, principal, taskID, taskRevision)
	if err != nil {
		return DAGGraphView{}, err
	}
	return normalizeDAGGraphView(view), nil
}

func (s *TaskPlanDAGService) RecordLateReceipt(ctx context.Context, receipt TaskPlanLateAttemptReceipt) (TaskPlanLateAttemptReceiptResult, error) {
	if ctx == nil {
		return TaskPlanLateAttemptReceiptResult{}, domain.InvalidArgument("task_plan_dag", "context is required")
	}
	if err := receipt.Validate(); err != nil {
		return TaskPlanLateAttemptReceiptResult{}, err
	}
	return s.store.RecordLateReceipt(ctx, receipt)
}

func normalizePlanCollections(plan task.Plan) task.Plan {
	steps := make([]task.PlanStep, len(plan.Steps))
	for i, step := range plan.Steps {
		if step.Status == "" {
			step.Status = task.PlanStepPending
		}
		if step.DependsOn == nil {
			step.DependsOn = []string{}
		}
		if step.Outputs == nil {
			step.Outputs = []string{}
		}
		if step.CompletionCriteria == nil {
			step.CompletionCriteria = []string{}
		}
		steps[i] = step
	}
	plan.Steps = steps
	return plan
}

func normalizeDAGStepViews(steps []DAGStepView) []DAGStepView {
	if steps == nil {
		return []DAGStepView{}
	}
	out := make([]DAGStepView, len(steps))
	for i, step := range steps {
		if step.DependsOn == nil {
			step.DependsOn = []string{}
		}
		if step.Outputs == nil {
			step.Outputs = []string{}
		}
		if step.CompletionCriteria == nil {
			step.CompletionCriteria = []string{}
		}
		out[i] = step
	}
	return out
}

func normalizeDAGAttempt(attempt DAGAttempt) DAGAttempt {
	if attempt.ReadySteps == nil {
		attempt.ReadySteps = []string{}
	}
	return attempt
}

func normalizeDAGGraphView(view DAGGraphView) DAGGraphView {
	if view.Steps == nil {
		view.Steps = []DAGGraphStepView{}
	} else {
		steps := make([]DAGGraphStepView, len(view.Steps))
		for i, step := range view.Steps {
			if step.Step.DependsOn == nil {
				step.Step.DependsOn = []string{}
			}
			if step.Step.Outputs == nil {
				step.Step.Outputs = []string{}
			}
			if step.Step.CompletionCriteria == nil {
				step.Step.CompletionCriteria = []string{}
			}
			if step.Attempts == nil {
				step.Attempts = []DAGAttempt{}
			} else {
				attempts := make([]DAGAttempt, len(step.Attempts))
				for j, attempt := range step.Attempts {
					attempts[j] = normalizeDAGAttempt(attempt)
				}
				step.Attempts = attempts
			}
			steps[i] = step
		}
		view.Steps = steps
	}
	if view.ReadySteps == nil {
		view.ReadySteps = []string{}
	}
	if view.Dependencies == nil {
		view.Dependencies = []DAGTaskDependencyView{}
	}
	return view
}

var _ DAGService = (*TaskPlanDAGService)(nil)

// TaskPlanNodeSettlement is an internal request produced from a fenced DSH
// call. ReceiptDigest is computed by the Broker from that call's validated
// arguments. ArtifactIDs are in the same order as the step's declared outputs.
type TaskPlanNodeSettlement struct {
	Task             task.Task
	PlanRevision     int64
	PlanStepID       string
	ReceiptID        string
	ReceiptDigest    []byte
	ArtifactIDs      []string
	OutputReferences []TaskPlanOutputReference
}

type TaskPlanOutputReference struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type TaskPlanNodeSettlementResult struct {
	AttemptID  string   `json:"attempt_id"`
	State      string   `json:"state"`
	ReadySteps []string `json:"ready_steps"`
	Replayed   bool     `json:"replayed"`
}

// TaskPlanNodeSettlementStore checks current Task/Agent fences, bound source
// receipts, required verification and current artifact evidence in one
// transaction. An evidence rejection is itself persisted and returned as
// State "rejected"; authorization or fence failures remain errors. A
// successful receipt is not a final Task review.
type TaskPlanNodeSettlementStore interface {
	SettleTaskPlanNode(context.Context, TaskPlanNodeSettlement) (TaskPlanNodeSettlementResult, error)
}

// TaskPlanDAGContractReader distinguishes new Tasks that selected the strict
// DAG contract from historical Tasks that continue their original behavior.
type TaskPlanDAGContractReader interface {
	ReadTaskPlanDAGContract(context.Context, task.Task) (int16, error)
}
