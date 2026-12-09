package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"regexp"
	"sort"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

var taskPlanStepWaitIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$`)

// A newer source-change receipt superseded the wake in a proposed child
// checkpoint. The Worker may recover the previous checkpoint and re-read it.
var ErrTaskPlanStepWaitWakeSuperseded = errors.New("step wait wake superseded")

// The model can name a wake source, but cannot select its authorization version.
// The Store validates the actual resource and binds its current version.
type TaskPlanStepWaitSourceRequest struct {
	Kind      task.TaskWaitEventSourceKind `json:"kind"`
	ID        string                       `json:"id"`
	EventType string                       `json:"event_type"`
}

// TaskPlanStepWaitRegistration binds a durable external wait to the actual
// delegated Attempt and child checkpoint, not to a model-supplied Task owner.
// The Task's whole-Task wait contract remains unchanged.
type TaskPlanStepWaitRegistration struct {
	Wait             task.TaskWaitRegistration
	Fence            AgentInstanceFence
	PlanRevision     int64
	PlanStepID       string
	AttemptID        string
	ChildSessionID   string
	AdmissionDigest  []byte
	BusinessDeadline *time.Time
	WakeSources      []TaskPlanStepWaitSourceRequest `json:"WakeSources,omitempty"`
}

func (value TaskPlanStepWaitRegistration) Normalize() (TaskPlanStepWaitRegistration, error) {
	wait, err := value.Wait.Normalize()
	if err != nil || value.Fence.Validate() != nil || wait.TaskID != value.Fence.TaskID ||
		wait.OwnerID != value.Fence.OwnerID || wait.LeaseOwner != value.Fence.LeaseOwner ||
		wait.LeaseVersion != value.Fence.LeaseVersion || wait.AuthorizationVersion != value.Fence.AuthorizationVersion ||
		wait.AgentInstanceID != value.Fence.AgentInstanceID || wait.AgentGeneration != value.Fence.AgentGeneration ||
		wait.AgentSessionID != value.ChildSessionID || !ValidDSHModelToolCallID(value.ChildSessionID) ||
		value.ChildSessionID == value.Fence.AgentSessionID || value.PlanRevision < 1 ||
		!taskPlanStepWaitIDPattern.MatchString(value.PlanStepID) || len(value.AttemptID) != 35 ||
		value.AttemptID[:3] != "pa_" || !isLowerHex(value.AttemptID[3:]) || len(wait.CheckpointDigest) != sha256.Size ||
		len(value.AdmissionDigest) != sha256.Size {
		return TaskPlanStepWaitRegistration{}, domain.InvalidArgument("task_step_wait", "step wait identity is invalid")
	}
	if value.BusinessDeadline != nil {
		deadline := value.BusinessDeadline.UTC()
		if deadline.IsZero() || wait.ExpiresAt.After(deadline) {
			return TaskPlanStepWaitRegistration{}, domain.InvalidArgument("task_step_wait", "step wait exceeds its business deadline")
		}
		value.BusinessDeadline = &deadline
	}
	if len(value.WakeSources) > 8 {
		return TaskPlanStepWaitRegistration{}, domain.InvalidArgument("task_step_wait.wake_sources", "too many wake sources")
	}
	if len(value.WakeSources) > 0 {
		value.WakeSources = append([]TaskPlanStepWaitSourceRequest(nil), value.WakeSources...)
		sort.Slice(value.WakeSources, func(i, j int) bool {
			left, right := value.WakeSources[i], value.WakeSources[j]
			if left.Kind != right.Kind {
				return left.Kind < right.Kind
			}
			if left.ID != right.ID {
				return left.ID < right.ID
			}
			return left.EventType < right.EventType
		})
		for i, source := range value.WakeSources {
			probe := task.TaskWaitEvent{TaskID: wait.TaskID, OwnerID: wait.OwnerID, TaskRevision: wait.TaskRevision,
				TaskAuthorizationVersion: 1, WaitSequence: 1, EventID: "o0000000", EventType: source.EventType,
				SourceKind: source.Kind, SourceID: source.ID, SourceAuthorizationVersion: 1}
			eventIndex := sort.SearchStrings(wait.WakeEventTypes, source.EventType)
			if probe.Validate() != nil || source.Kind == task.TaskWaitEventSourceTimer ||
				eventIndex == len(wait.WakeEventTypes) || wait.WakeEventTypes[eventIndex] != source.EventType ||
				(i > 0 && value.WakeSources[i-1] == source) {
				return TaskPlanStepWaitRegistration{}, domain.InvalidArgument("task_step_wait.wake_sources", "wake source is invalid or duplicated")
			}
		}
	} else {
		value.WakeSources = nil
	}
	value.Wait = wait
	value.AdmissionDigest = append([]byte(nil), value.AdmissionDigest...)
	return value, nil
}

type TaskPlanStepWait struct {
	TaskID                    string
	OwnerID                   string
	TaskRevision              int64
	PlanRevision              int64
	PlanStepID                string
	AttemptID                 string
	ChildSessionID            string
	WaitSequence              int64
	CallID                    string
	OperationKey              string
	AuthorizationVersion      int64
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
	State                     task.WaitState
	RecheckAt                 *time.Time
	ExpiresAt                 time.Time
	BusinessDeadline          *time.Time
	ReadyAt                   *time.Time
}

// Activation is called by the trusted Worker after authenticating and saving
// the child checkpoint that represents its suspended wait call. A database
// checkpoint reference alone is not proof that the model observed a result.
type TaskPlanStepWaitActivation struct {
	Fence        AgentInstanceFence
	TaskRevision int64
	AttemptID    string
	WaitSequence int64
}

type TaskPlanStepWaitRenewal struct {
	TaskID       string
	OwnerID      string
	TaskRevision int64
	WaitSequence int64
	ExpiresAt    time.Time
}

type TaskPlanStepWaitSourceBinding struct {
	TaskID                     string
	OwnerID                    string
	TaskRevision               int64
	WaitSequence               int64
	SourceKind                 task.TaskWaitEventSourceKind
	SourceID                   string
	SourceAuthorizationVersion int64
	EventType                  string
}

// Lookup identifies a previously registered wait by the trusted child's
// current fence and tool call, never by an arbitrary model-supplied Task.
type TaskPlanStepWaitLookup struct {
	Fence          AgentInstanceFence
	ChildSessionID string
	CallID         string
}

type TaskPlanStepWaitLookupResult struct {
	Wait            TaskPlanStepWait
	RequestDigest   []byte
	AdmissionDigest []byte
	Sources         []TaskPlanStepWaitSourceBinding
	ReadyEvent      *task.TaskWaitEvent
}

type TaskPlanStepWaitRelease struct {
	Fence                 AgentInstanceFence
	TaskRevision          int64
	RootCheckpointThrough int64
	RootCheckpointDigest  []byte
}

// A trusted Worker creates this receipt only after decrypting the original
// child checkpoint and verifying that the exact wait result was applied. The
// Store verifies the checkpoint and settled call before consuming the wake.
type TaskPlanStepWaitConsumption struct {
	Fence             AgentInstanceFence
	TaskRevision      int64
	AttemptID         string
	WaitSequence      int64
	ChildSessionID    string
	EventID           string
	CheckpointThrough int64
	CheckpointDigest  []byte
	ResultDigest      []byte
}

// TaskPlanStepWaitStore is a focused durable port for step-scoped waits.
// Rebinding and consuming the same child Attempt are separate Worker duties.
type TaskPlanStepWaitStore interface {
	LookupTaskPlanStepWait(context.Context, TaskPlanStepWaitLookup) (TaskPlanStepWaitLookupResult, bool, error)
	RegisterTaskPlanStepWait(context.Context, TaskPlanStepWaitRegistration) (TaskPlanStepWait, error)
	ActivateTaskPlanStepWait(context.Context, TaskPlanStepWaitActivation) (TaskPlanStepWait, error)
	RenewTaskPlanStepWait(context.Context, TaskPlanStepWaitRenewal) (TaskPlanStepWait, error)
	BindTaskPlanStepWaitSource(context.Context, TaskPlanStepWaitSourceBinding) error
	RecordTaskPlanStepWaitEvent(context.Context, task.TaskWaitEvent) (bool, error)
	CanReleaseTaskPlanStepWaits(context.Context, TaskPlanStepWaitRelease) (bool, error)
	ReleaseTaskPlanStepWaits(context.Context, TaskPlanStepWaitRelease) error
	ConsumeTaskPlanStepWait(context.Context, TaskPlanStepWaitConsumption) (bool, error)
}
