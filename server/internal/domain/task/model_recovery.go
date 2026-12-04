package task

import "time"

type ModelRecoveryState string

const (
	ModelRecoveryRetryAvailable ModelRecoveryState = "retry_available"
	ModelRecoveryScheduled      ModelRecoveryState = "scheduled"
	ModelRecoveryAttempting     ModelRecoveryState = "attempting"
	ModelRecoverySpent          ModelRecoveryState = "spent"
	ModelRecoveryCompleted      ModelRecoveryState = "completed"
	ModelRecoverySuperseded     ModelRecoveryState = "superseded"
)

// HarnessWaitResume is the transient, claim-time record of the persistent
// wait a Task resumes from (design section 7.4). It is never serialized to
// clients; the client-facing projection is app.TaskHarnessWaitOutcome.
type HarnessWaitResume struct {
	TaskRevision    int64
	WaitSeq         int64
	Reason          string
	ExternalRef     string
	NextCheckAt     time.Time
	DeadlineAt      *time.Time
	OnExpiry        string
	PastDeadline    bool
	ConsumedVia     string
	ConsumedEventID string
}

// ModelRecoveryIntent is the durable, revision-fenced recovery record attached
// internally to Task snapshots. It is never serialized to clients.
type ModelRecoveryIntent struct {
	TaskID                    string
	OwnerID                   string
	InitiatorID               string
	TaskRevision              int64
	Attempt                   int
	AuthorizationVersion      int64
	AgentInstanceID           string
	AgentGeneration           int64
	AgentSessionID            string
	FailedLeaseOwner          string
	FailedLeaseVersion        int64
	EngineVersion             string
	ProfileVersion            string
	FailedCallID              string // Original DSH model frame, anchoring both attempts.
	FailedLedgerCallID        string // Exact ledger row that led to this attempt.
	FailedModelID             string
	FailedRequestDigest       []byte
	FailedThroughSequence     int64
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
	ResumeThroughSequence     int64
	ResumeDigest              []byte
	ToolsetDigest             []byte
	RecoveryDSHCallID         string
	RecoveryCallID            string
	State                     ModelRecoveryState
	Automatic                 bool
	EventSequence             int64
	NotBefore                 *time.Time
	AttemptStartedAt          *time.Time
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}
