package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// TaskHarnessWaitOnExpiry is the pre-stored policy a resumed worker applies
// when it finds the wait's deadline already passed (design section 7.4).
type TaskHarnessWaitOnExpiry string

const (
	// TaskHarnessWaitOnExpiryDeliverPartial delivers what is verified so
	// far and names the wait as the blocker.
	TaskHarnessWaitOnExpiryDeliverPartial TaskHarnessWaitOnExpiry = "deliver_partial"
	// TaskHarnessWaitOnExpiryKeepWaiting keeps waiting past the deadline;
	// the next re-check is set by the resumed worker.
	TaskHarnessWaitOnExpiryKeepWaiting TaskHarnessWaitOnExpiry = "keep_waiting"
	// TaskHarnessWaitOnExpiryFail fails the Task with the wait as the cause.
	TaskHarnessWaitOnExpiryFail TaskHarnessWaitOnExpiry = "fail"
)

// TaskHarnessWaitDefaultRecheckInterval bounds the re-check of a wait that
// has no callback: a worker reclaims it at most this long after the last
// registered check time, instead of waiting forever for an event that may
// never arrive.
const TaskHarnessWaitDefaultRecheckInterval = 15 * time.Minute

// TaskHarnessWaitState is the durable state of one wait generation.
type TaskHarnessWaitState string

const (
	TaskHarnessWaitStateWaiting    TaskHarnessWaitState = "waiting"
	TaskHarnessWaitStateConsumed   TaskHarnessWaitState = "consumed"
	TaskHarnessWaitStateExpired    TaskHarnessWaitState = "expired"
	TaskHarnessWaitStateSuperseded TaskHarnessWaitState = "superseded"
)

// TaskHarnessWaitSpec registers one persistent wait generation. The caller
// must have durably saved the checkpoint named by CheckpointRef before
// registering; the store verifies the Task is running under the given lease
// and that the revision is current. BindingDigest is a read-only reference
// to the S01 binding of this revision, never a new binding write.
type TaskHarnessWaitSpec struct {
	TaskID        string
	OwnerID       string
	InitiatorID   string
	TaskRevision  int64
	Reason        string
	ExternalRef   string
	WakeEventKind string
	NextCheckAt   time.Time
	DeadlineAt    *time.Time
	OnExpiry      TaskHarnessWaitOnExpiry
	CheckpointRef string
	BindingDigest []byte
	LeaseOwner    string
	LeaseVersion  int64
}

func (s TaskHarnessWaitSpec) Validate() error {
	if !domain.ValidTaskID(s.TaskID) || !domain.ValidUserID(s.OwnerID) || !domain.ValidUserID(s.InitiatorID) ||
		s.TaskRevision < 0 {
		return errors.New("harness wait task identity is invalid")
	}
	if strings.TrimSpace(s.Reason) == "" || len(s.Reason) > 256 || len(s.ExternalRef) > 512 ||
		len(s.WakeEventKind) > 128 {
		return errors.New("harness wait reason is invalid")
	}
	if s.NextCheckAt.IsZero() {
		return errors.New("harness wait next check time is required")
	}
	if s.DeadlineAt != nil && !s.DeadlineAt.After(s.NextCheckAt) {
		return errors.New("harness wait deadline must be after its next check time")
	}
	switch s.OnExpiry {
	case TaskHarnessWaitOnExpiryDeliverPartial, TaskHarnessWaitOnExpiryKeepWaiting, TaskHarnessWaitOnExpiryFail:
	default:
		return errors.New("harness wait expiry policy is invalid")
	}
	if strings.TrimSpace(s.CheckpointRef) == "" || len(s.CheckpointRef) > 256 ||
		strings.ContainsRune(s.CheckpointRef, '\x00') {
		return errors.New("harness wait checkpoint reference is invalid")
	}
	if len(s.BindingDigest) != 0 && len(s.BindingDigest) != 32 {
		return errors.New("harness wait binding digest is invalid")
	}
	if s.LeaseOwner == "" || len(s.LeaseOwner) > 128 || s.LeaseVersion < 1 {
		return errors.New("harness wait lease is invalid")
	}
	return nil
}

// TaskHarnessWait is one persisted wait generation of one Task revision.
type TaskHarnessWait struct {
	TaskID          string
	TaskOwnerID     string
	TaskRevision    int64
	WaitSeq         int64
	Reason          string
	ExternalRef     string
	WakeEventKind   string
	NextCheckAt     time.Time
	DeadlineAt      *time.Time
	OnExpiry        TaskHarnessWaitOnExpiry
	CheckpointRef   string
	BindingDigest   []byte
	LeaseOwner      string
	LeaseVersion    int64
	State           TaskHarnessWaitState
	ConsumedVia     string
	ConsumedEventID string
	ConsumedAt      *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// TaskHarnessWaitRelease marks a CommitTaskProgress call as the release of a
// running Task into its wait-constrained queue. The store only releases a
// Task that holds a valid lease and has atomically written this revision's
// wait record with the given sequence.
type TaskHarnessWaitRelease struct {
	WaitSeq int64
}

// TaskHarnessWaitEvent is one wake callback for a wait generation. The
// event ID dedupes replays: the same event ID never claims twice, and a
// different event ID for an already-consumed generation is stale.
type TaskHarnessWaitEvent struct {
	TaskID       string
	TaskRevision int64
	WaitSeq      int64
	EventID      string
}

func (e TaskHarnessWaitEvent) Validate() error {
	if !domain.ValidTaskID(e.TaskID) || e.TaskRevision < 0 || e.WaitSeq < 1 ||
		strings.TrimSpace(e.EventID) == "" || len(e.EventID) > 256 {
		return errors.New("harness wait event is invalid")
	}
	return nil
}

// TaskHarnessWaitClaimRequest claims one due wait, or one wait woken by an
// event. A nil Event scans the due index by earliest wakeable time.
type TaskHarnessWaitClaimRequest struct {
	Worker        string
	LeaseDuration time.Duration
	Event         *TaskHarnessWaitEvent
}

func (r TaskHarnessWaitClaimRequest) Validate() error {
	if r.Worker == "" || len(r.Worker) > 255 || r.LeaseDuration <= 0 {
		return errors.New("harness wait claim worker and lease are invalid")
	}
	if r.Event != nil {
		return r.Event.Validate()
	}
	return nil
}

// TaskHarnessWaitClaim is one claimed wait with the Task it resumes.
// AlreadyConsumed reports an idempotent replay of an event that already
// claimed this generation; no Task is returned for it. PastDeadline reports
// a resume whose deadline passed while waiting; the resumed worker applies
// the wait's pre-stored OnExpiry policy.
type TaskHarnessWaitClaim struct {
	Wait            TaskHarnessWait
	Task            task.Task
	AlreadyConsumed bool
	PastDeadline    bool
}

// TaskHarnessWaitOutcome is the wait a client shows for a waiting Task:
// what is waited on and when it is next re-checked.
type TaskHarnessWaitOutcome struct {
	TaskID       string
	TaskRevision int64
	WaitSeq      int64
	Reason       string
	ExternalRef  string
	NextCheckAt  time.Time
	DeadlineAt   *time.Time
	OnExpiry     TaskHarnessWaitOnExpiry
	State        TaskHarnessWaitState
}

// TaskHarnessWaitStore persists wait generations and claims them exactly
// once, reusing the Task lease fencing and checkpoint references. Business
// scheduling never creates a duplicate Task to resume a wait.
type TaskHarnessWaitStore interface {
	RegisterTaskHarnessWait(context.Context, TaskHarnessWaitSpec) (TaskHarnessWait, error)
	ClaimDueHarnessWait(context.Context, TaskHarnessWaitClaimRequest) (TaskHarnessWaitClaim, bool, error)
}
