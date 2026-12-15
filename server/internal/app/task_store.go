package app

import (
	"context"
	"math"
	"time"

	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

// MaxAssistantMessageBytes bounds each assistant text delta. A larger total
// reply is persisted as a sequence of these bounded deltas.
const MaxAssistantMessageBytes = 32 << 10

// MaxAssistantReplyBytes bounds the complete assistant reply persisted in a
// Task snapshot and conversation message. This remains a finite storage and
// transfer limit independent of the provider token capability.
const MaxAssistantReplyBytes = 2 << 20
const maxEventPage = 100

const (
	MaxTaskStepDetailPayloadBytes    = 256 << 10
	MaxTaskStepDetailCiphertextBytes = MaxTaskStepDetailPayloadBytes + 28
)

type PageRequest struct {
	Limit  int32
	Cursor string
	Search string
}

type ConversationPage struct {
	Items      []conversation.Conversation
	NextCursor string
}

type MessagePage struct {
	Items      []conversation.Message
	NextCursor string
}

type TaskPage struct {
	Items                 []task.Task
	NextCursor            string
	PendingCount          int64
	PendingCountsByHostID map[string]int64
	K2Projections         map[string]TaskK2Projection
}

type TaskApproval struct {
	TaskID         string
	ConversationID string
	ProjectID      string
	HostID         string
	TaskStatus     task.Status
	TaskEventSeq   int64
	TaskUpdatedAt  time.Time
	Request        task.PendingRequest
}

type TaskApprovalPage struct {
	Items                 []TaskApproval
	NextCursor            string
	PendingCount          int64
	PendingCountsByHostID map[string]int64
}

type ConversationTaskView string

const (
	ConversationTaskViewActive ConversationTaskView = "active"
	ConversationTaskViewRecent ConversationTaskView = "recent"
	ConversationTaskViewPanel  ConversationTaskView = "panel"
)

type TaskListRequest struct {
	HostIDs []string
	Status  task.Status
	Page    PageRequest
}

type Dependency struct {
	TaskID           string
	RequiredRevision int64
	TaskStatus       task.Status
	Satisfied        bool
}

type ChildJob struct {
	JobID        string
	TaskStepID   string
	Title        string
	TaskRevision int64
	Status       task.StepStatus
}

type ResultReview struct {
	State               string
	SourceTaskID        string
	SourceTaskRevision  int64
	SourceEventSequence int64
	TriggerMessageID    *string
	ReplyMessageID      *string
}

type TaskOutcomeKind string

const (
	TaskOutcomeKindStage TaskOutcomeKind = "stage"
	TaskOutcomeKindFinal TaskOutcomeKind = "final"
)

// TaskOutcome identifies the one currently published assistant message for a
// Task revision. The conversation remains the source for the message body.
type TaskOutcome struct {
	TaskRevision int64
	Kind         TaskOutcomeKind
	MessageID    string
	ConfirmedAt  *time.Time
}

type TaskK2Projection struct {
	Dependencies []Dependency
	ChildJobs    []ChildJob
	ResultReview *ResultReview
	Validation   TaskValidationSummary
}

type TaskDetails struct {
	Task                   task.Task
	ReadRestricted         bool // Status remains readable, but operational details and chat navigation are withheld.
	Attention              *TaskAttention
	Dependencies           []Dependency
	ChildJobs              []ChildJob
	ResultReview           *ResultReview
	Outcome                *TaskOutcome
	Validation             TaskValidationSummary
	ValidationEvidence     *TaskValidationEvidenceRecord
	AssistantMessage       *AssistantMessageSnapshot
	CurrentRevisionStarted *bool
	ResultMessagePending   bool
	ResultMessagePublished bool
	ScheduleObservation    *schedule.ObservationSpec
	Steps                  []task.Step
	Agents                 []TaskAgentExecution
	BatchItems             []task.BatchItem
	Artifacts              []task.Artifact
	PendingRequest         *task.PendingRequest
	HarnessWait            *TaskHarnessWaitOutcome
	ClarificationRequests  []task.ClarificationRequest
	StopRequest            *task.StopRequest
	StopOperationIDs       []string
	Plan                   *task.Plan
	// PreviousRevisionPlan is internal execution context for requirement
	// rebasing. It is never returned in the public Task response; old evidence
	// is historical and cannot satisfy the current revision.
	PreviousRevisionPlan            *task.Plan `json:"-"`
	PlanEventSequence               *int64
	RequirementManifestConfirmation *TaskRequirementManifestConfirmation
	RequirementRebaseReview         *TaskRequirementRebaseReview
	LegacyVerificationPlanPreserved bool `json:"-"`
	ExternalWait                    *TaskExternalWaitOutcome
	ValidationReplayEvidence        *TaskValidationReplayEvidence `json:"-"`
	Billing                         *TaskBilling

	ConversationDeliveryBlockedReason string
}

type TaskBilling struct {
	ModelCalls int64
	Costs      []TaskCostSummary
}

// TaskBillingTotalActualMicros sums the settled actual cost of a task in
// micro-units. It returns nil when the total is not trustworthy: no billing,
// no cost entries, any entry without a settled actual amount, a negative
// amount, or an overflowing sum. Callers render nil as unknown, never as 0.
func TaskBillingTotalActualMicros(billing *TaskBilling) *int64 {
	if billing == nil || len(billing.Costs) == 0 {
		return nil
	}
	var total int64
	for _, cost := range billing.Costs {
		if cost.ActualMicros == nil || *cost.ActualMicros < 0 {
			return nil
		}
		if total > math.MaxInt64-*cost.ActualMicros {
			return nil
		}
		total += *cost.ActualMicros
	}
	return &total
}

type TaskCostSummary struct {
	State          string
	Currency       string
	Calls          int64
	RateVersions   []int64
	ReservedMicros int64
	ActualMicros   *int64
}

type TaskAgentExecution struct {
	ID                   string
	ParentID             string
	StepID               string
	SpawnKey             string
	DisplayName          string
	TaskRevision         int64
	Role                 string
	Status               string
	ObservedAt           *time.Time
	ActivityProgressedAt *time.Time
	ActivityPhase        string
	ActivityState        string
}

const (
	TaskAgentActivityKindStatus    = "status"
	TaskAgentActivityKindActivity  = "activity"
	TaskAgentActivityKindHeartbeat = "heartbeat"
)

type TaskAgentActivityObservation struct {
	Fence               AgentInstanceFence
	AgentSessionID      string
	TaskRevision        int64
	Kind                string
	Status              string
	Phase               string
	State               string
	ActivityID          string
	ObservationSequence int64
}

type TaskAgentActivityRecorder interface {
	RecordTaskAgentActivity(context.Context, TaskAgentActivityObservation) (bool, error)
}

// TaskAgentRequestReconciliation records an IPC response deadline without
// claiming that the underlying operation has stopped. The request remains
// pending until the same operation is durably reconciled.
type TaskAgentRequestReconciliation struct {
	Fence               AgentInstanceFence
	AgentSessionID      string
	TaskRevision        int64
	Phase               string
	RequestKind         string
	ActivityID          string
	RequestDigest       string
	ObservationSequence int64
}

const (
	TaskAgentRequestPhaseTool       = "tool"
	TaskAgentRequestPhaseSubagent   = "subagent"
	TaskAgentRequestPhaseCheckpoint = "checkpoint"

	TaskAgentRequestKindToolCall        = "tool_call"
	TaskAgentRequestKindChildCreate     = "child_create"
	TaskAgentRequestKindChildSettle     = "child_settle"
	TaskAgentRequestKindCheckpointWrite = "checkpoint_write"
	TaskAgentRequestKindCheckpointRead  = "checkpoint_read"
)

type TaskAgentRequestReconciliationRecorder interface {
	RecordTaskAgentRequestReconciliation(context.Context, TaskAgentRequestReconciliation) (bool, error)
	ResolveTaskAgentRequestReconciliation(context.Context, TaskAgentRequestReconciliation) (bool, error)
}

type TaskStepDetailRecord struct {
	TaskID                string
	OwnerID               string
	StepID                string
	TaskRevision          int64
	EventSequence         int64
	Ciphertext            []byte
	SHA256                []byte
	ContentEvidenceSHA256 []byte
	SizeBytes             int32
	Truncated             bool
	ToolReceipt           *TaskStepToolReceipt
	ToolStatus            task.StepStatus
	ToolName              string
	ToolCallKey           string
	TaskWorkspaceID       string
}

type TaskStepShellExecutionEvidence struct {
	ExitCode        int  `json:"exit_code"`
	TimedOut        bool `json:"timed_out"`
	StdoutBytes     int  `json:"stdout_bytes"`
	StderrBytes     int  `json:"stderr_bytes"`
	StdoutTruncated bool `json:"stdout_truncated"`
	StderrTruncated bool `json:"stderr_truncated"`
}

type TaskStepContentEvidence struct {
	SHA256    string `json:"sha256"`
	Preview   string `json:"preview"`
	Truncated bool   `json:"truncated"`
}

// TaskStepSourceLocation is a server-derived source locator exposed with an
// authorized Task step. Workspace entries may identify an immutable revision
// or a live-directory read; the latter has no immutable manifest identity.
// A requested_uri_only web entry records the submitted URL, not the redirect
// target or an independently verified page version.
type TaskStepSourceLocation struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	URI              string `json:"uri,omitempty"`
	WorkspaceID      string `json:"workspace_id,omitempty"`
	Revision         *int64 `json:"revision,omitempty"`
	Path             string `json:"path,omitempty"`
	Line             *int   `json:"line,omitempty"`
	StartByte        *int64 `json:"start_byte,omitempty"`
	EndByteExclusive *int64 `json:"end_byte_exclusive,omitempty"`
	ManifestSHA256   string `json:"manifest_sha256,omitempty"`
	FileSHA256       string `json:"file_sha256,omitempty"`
	State            string `json:"state"`
	ContentSHA256    string `json:"content_sha256"`
}

// TaskStepExecution contains only bounded, redacted details visible to the
// authorized Task reader. Nil fields were not recorded or do not apply.
type TaskStepExecution struct {
	Location               *string `json:"location,omitempty"`
	Parameters             *string `json:"parameters,omitempty"`
	Command                *string `json:"command,omitempty"`
	WorkingDirectory       *string `json:"working_directory,omitempty"`
	DurationMS             *int64  `json:"duration_ms,omitempty"`
	ExitCode               *int    `json:"exit_code,omitempty"`
	TimedOut               *bool   `json:"timed_out,omitempty"`
	Stdout                 *string `json:"stdout,omitempty"`
	Stderr                 *string `json:"stderr,omitempty"`
	StdoutTotalBytes       *int    `json:"stdout_total_bytes,omitempty"`
	StderrTotalBytes       *int    `json:"stderr_total_bytes,omitempty"`
	StdoutOmittedBytes     *int    `json:"stdout_omitted_bytes,omitempty"`
	StderrOmittedBytes     *int    `json:"stderr_omitted_bytes,omitempty"`
	StdoutTruncated        *bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated        *bool   `json:"stderr_truncated,omitempty"`
	StdoutRuntimeTruncated *bool   `json:"stdout_runtime_truncated,omitempty"`
	StderrRuntimeTruncated *bool   `json:"stderr_runtime_truncated,omitempty"`
	StdoutDetailTruncated  *bool   `json:"stdout_detail_truncated,omitempty"`
	StderrDetailTruncated  *bool   `json:"stderr_detail_truncated,omitempty"`
}

type TaskStepDetailDocument struct {
	Object               string                          `json:"object"`
	Input                string                          `json:"input"`
	Result               string                          `json:"result"`
	ShellExecution       *TaskStepShellExecutionEvidence `json:"shell_execution,omitempty"`
	ContentEvidence      *TaskStepContentEvidence        `json:"content_evidence,omitempty"`
	SourceLocations      []TaskStepSourceLocation        `json:"source_locations,omitempty"`
	Execution            *TaskStepExecution              `json:"execution,omitempty"`
	ExecutionWorkspaceID string                          `json:"execution_workspace_id,omitempty"`
	ModelReference       *TaskToolModelReference         `json:"model_reference,omitempty"`
	OriginalDetailSHA256 string                          `json:"original_detail_sha256,omitempty"`
}

type TaskStepDetail struct {
	TaskID          string                          `json:"task_id"`
	StepID          string                          `json:"step_id"`
	EventSequence   int64                           `json:"event_sequence"`
	ToolName        string                          `json:"tool_name"`
	DetailState     string                          `json:"detail_state"`
	Object          *string                         `json:"object"`
	Input           *string                         `json:"input"`
	Result          *string                         `json:"result"`
	Truncated       bool                            `json:"truncated"`
	Execution       *TaskStepExecution              `json:"execution,omitempty"`
	ShellExecution  *TaskStepShellExecutionEvidence `json:"-"`
	ContentEvidence *TaskStepContentEvidence        `json:"content_evidence,omitempty"`
	SourceLocations []TaskStepSourceLocation        `json:"source_locations,omitempty"`
	ToolEvidence    *TaskStepToolEvidence           `json:"tool_evidence,omitempty"`
	readSHA256      []byte
	readWorkspaceID string
}

type TaskStepDetailReader interface {
	GetTaskStepDetail(context.Context, string, string, string) (TaskStepDetailRecord, error)
}

// TaskStepOutputCaptureWriter persists one fully redacted, fully encrypted
// supplemental Shell capture as a single durable receipt. Implementations must
// reject a capture unless its operation and terminal Task step match identity.
type TaskStepOutputCaptureWriter interface {
	SaveTaskStepOutputCapture(context.Context, TaskStepOutputCaptureRecord) error
}

// TaskStepOutputCaptureStatusWriter stores a bounded status only when a
// complete encrypted receipt cannot be produced. The status is fenced to the
// same Task, Workspace, step, operation, and model call identity.
type TaskStepOutputCaptureStatusWriter interface {
	SaveTaskStepOutputCaptureStatus(context.Context, TaskStepOutputCaptureStatusRecord) error
}

// TaskStepOutputCaptureReader returns one encrypted page for an actor. The
// caller must reauthorize the Task and Workspace before every page read.
type TaskStepOutputCaptureReader interface {
	GetTaskStepOutputCapturePage(context.Context, string, string, string, string, int) (TaskStepOutputCapturePageRecord, error)
}

// TaskStepOutputCaptureStatusReader rechecks current Task and Workspace
// authorization on every status read. A missing/expired receipt is returned as
// not_recorded only after that authorization check succeeds.
type TaskStepOutputCaptureStatusReader interface {
	GetTaskStepOutputCaptureStatus(context.Context, string, string, string) (TaskStepOutputCaptureStatusRecord, error)
}

type TaskStepOutputCaptureWorkspaceAuthorizationReader interface {
	GetTaskStepOutputCaptureWorkspaceAuthorizationVersion(context.Context, string, string, string) (int64, error)
}

type TaskStepRetryRequest struct {
	TaskID               string
	StepID               string
	ExpectedTaskRevision int64
	ExpectedAttempt      int64
	AttemptStepID        string
	RetryCallID          string
}

type TaskStepRetryRecord struct {
	Intent   task.StepRetryIntent
	Replayed bool
}

type TaskStepRetryResult struct {
	TaskID        string `json:"task_id"`
	SourceStepID  string `json:"source_step_id"`
	AttemptStepID string `json:"attempt_step_id"`
	Attempt       int64  `json:"attempt"`
	Status        string `json:"status"`
	Replayed      bool   `json:"replayed"`
}

// TaskStepRetryStore atomically validates and reserves one retry intent. The
// consumer is called at the DSH tool-call admission boundary before the
// existing broker can execute the attempt.
type TaskStepRetryStore interface {
	RequestTaskStepRetry(context.Context, IdempotencyRecord, TaskStepRetryRequest) (TaskStepRetryRecord, error)
}

type TaskStepRetryIntentConsumer interface {
	ConsumeTaskStepRetryIntent(context.Context, task.StepRetryIntent, AgentInstanceFence) error
}

// TaskPendingGateParkingStore optionally parks a still-running Task when the
// runtime has no independent work left beside one exact pending step gate.
// Implementations must recheck the complete Task and lease fence atomically.
type TaskPendingGateParkingStore interface {
	ParkTaskForPendingGate(context.Context, task.Task, string, int64) error
}

type TaskToolCallProgress struct {
	AgentSessionID        string
	AgentInstanceID       string
	AgentGeneration       int64
	AuthorizationVersion  int64
	TaskRevision          int64
	CallKey               string
	ToolName              string
	RequestDigest         []byte
	Phase                 string
	DetailState           string
	FailureReason         string
	Retryable             bool
	DetailCiphertext      []byte
	DetailSHA256          []byte
	ContentEvidenceSHA256 []byte
	DetailSizeBytes       int32
	Truncated             bool
	Reconciled            bool
}

// TaskAgentCompletionFence binds a terminal DSH result to the exact root
// checkpoint that produced it. The store rechecks it while holding the Task
// row lock before publishing the result.
type TaskAgentCompletionFence struct {
	AgentSessionID            string
	AgentInstanceID           string
	AgentGeneration           int64
	AuthorizationVersion      int64
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
}

type AssistantMessageStatus string

const (
	AssistantMessageStreaming   AssistantMessageStatus = "streaming"
	AssistantMessageCompleted   AssistantMessageStatus = "completed"
	AssistantMessageInterrupted AssistantMessageStatus = "interrupted"
)

// AssistantMessageSnapshot is the latest assistant model turn for a Task.
// Streaming text survives event-cursor expiry; the final conversation message
// replaces the streamed text under the same message ID.
type AssistantMessageSnapshot struct {
	Message             conversation.Message   `json:"message"`
	Status              AssistantMessageStatus `json:"status"`
	TaskRevision        *int64                 `json:"task_revision,omitempty"`
	ResultEventSequence *int64                 `json:"result_event_sequence,omitempty"`
}

type TaskActionResult struct {
	Task                  task.Task
	Action                task.Action
	UnsettledOperationIDs []string
}

// TaskActionRevisionFence binds a user action to the exact revision pair the
// caller observed. The store compares both values while holding the task row
// lock and in the same transaction as the resulting state transition.
type TaskActionRevisionFence struct {
	CurrentRevision int64 `json:"expected_current_revision"`
	DesiredRevision int64 `json:"expected_desired_revision"`
}

type TaskStopClaim struct {
	Task       task.Task
	Request    task.StopRequest
	Operations []task.Operation
}

type IdempotencyRecord struct {
	OwnerID     string
	Operation   string
	Key         string
	RequestHash []byte
	ResourceID  string
	RelatedID   string
}

// TaskSubmissionSource binds an internally authorized Task submission to a
// durable source occurrence. It records the source policy and request
// fingerprints for idempotency and reconciliation; it does not grant execution
// authority by itself.
type TaskSubmissionSource struct {
	OwnerID              string
	Kind                 string
	SourceID             string
	ReceiptID            string
	SourceRevision       int64
	SecretVersion        int64
	Protocol             eventtrigger.WebhookProtocol
	EventType            string
	PayloadSHA256        []byte
	RequestSHA256        []byte
	TargetConversationID string
	TargetHostID         string
	TargetModelID        string
	AllowedTools         []string
	ResourceIDs          []string
	PermissionSHA256     []byte
	WorkerID             string
	LeaseVersion         int64
}

// TaskSubmissionSourceReader resolves only a durable source identity and its
// Task result. Callers must still verify that the result matches the receipt
// they are reconciling.
type TaskSubmissionSourceReader interface {
	GetTaskSubmissionSource(context.Context, string, string, string) (TaskSubmissionSource, TaskSubmissionResult, bool, error)
}

// TaskSubmissionSourceTaskReader exposes the immutable tool/resource ceiling
// for one source-created Task. Runtime admission separately rechecks that the
// source trigger is still active.
type TaskSubmissionSourceTaskReader interface {
	GetTaskSubmissionSourceByTask(context.Context, string, string) (TaskSubmissionSource, bool, error)
}

type TaskSubmission struct {
	Conversation                *conversation.Conversation
	Task                        task.Task
	Message                     conversation.Message
	InitialEvent                task.Event
	InitialSteps                []task.Step
	InitialClarificationRequest *task.ClarificationRequest
	BatchItems                  []task.BatchItem
	MCPConnectorIDs             []string
	Idempotency                 IdempotencyRecord
	Source                      *TaskSubmissionSource
}

type TaskSubmissionResult struct {
	Conversation conversation.Conversation
	Message      conversation.Message
	Task         task.Task
	Replayed     bool
}

type TaskProgress struct {
	TaskID                 string
	LeaseOwner             string
	LeaseVersion           int64
	Status                 task.Status
	CurrentStep            string
	Result                 string
	WaitingReason          string
	Usage                  task.Usage
	ObservationFingerprint string
	ObservationISODate     string
	Steps                  []task.Step
	ToolCall               *TaskToolCallProgress
	AgentCompletionFence   *TaskAgentCompletionFence
	FreshStartupFence      *TaskFreshStartupFence
	StoppedRecoveryFence   *TaskStoppedRecoveryFence
	Artifacts              []task.Artifact
	Event                  task.Event
	// PendingRequest and ClarificationRequest default to whole-task waits for
	// legacy callers. A request with WaitScope=step is persisted beside its
	// blocked Task Step while the Task keeps its active lease.
	PendingRequest              *task.PendingRequest
	HarnessWaitRelease          *TaskHarnessWaitRelease
	TaskMediaApproval           *TaskMediaApprovalCommit
	ClarificationRequest        *task.ClarificationRequest
	AssistantMessage            *conversation.Message
	PublishResultMessage        bool
	ValidationClaims            []TaskResultClaim
	CloudDSHSkillRead           *CloudDSHSkillReadCommit
	CloudDSHPersonalMutation    *CloudDSHPersonalMutationCommit
	CloudDSHPersonalHistoryRead *CloudDSHPersonalHistoryReadCommit
	CloudDSHTaskPlan            *CloudDSHTaskPlanCommit

	WorkspaceRangeRepeatPause *TaskWorkspaceRangeRepeatPause
}

// TaskFreshStartupFence binds a confirmed pre-dispatch failure to the exact
// fresh Agent identity. The Store independently checks the stopped receipt and
// absence of model, checkpoint, and operation records in the same transaction.
type TaskFreshStartupFence struct {
	AgentInstanceID      string
	AgentGeneration      int64
	AgentSessionID       string
	AuthorizationVersion int64
}

// TaskStoppedRecoveryFence keeps an earlier attempt's outcome unknown while
// allowing a protocol failure to be reported after its Agent stop is proven.
type TaskStoppedRecoveryFence struct {
	AgentInstanceID           string
	AgentGeneration           int64
	AgentSessionID            string
	AuthorizationVersion      int64
	TaskRevision              int64
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
}

// CloudDSHPlanStepReadStore brackets a direct read-only tool call with a
// persisted-plan admission and result settlement. Admission runs before the
// tool reads data; settlement records the digest only after the successful
// TaskStep call identity has been committed.
type CloudDSHPlanStepReadStore interface {
	AdmitCloudDSHTaskPlanStepRead(context.Context, task.Task, int64, string, TaskToolCallProgress) error
	SettleCloudDSHTaskPlanStepRead(context.Context, task.Task, int64, string, TaskToolCallProgress, []byte) error
}

// CloudDSHPersonalHistoryReadCommit binds a personal-history tool result to
// the consent revision and personal-data change watermark that authorized the
// search. PostgreSQL rechecks both in the same transaction that records the
// successful Task step.
type CloudDSHPersonalHistoryReadCommit struct {
	SettingRevision         int64
	PersonalChangeWatermark int64
	CallID                  string
	ToolName                string
	AgentSessionID          string
	AuthorizationVersion    int64
	TaskRevision            int64
}

// CloudDSHTaskPlanCommit binds an advisory plan update to one durable DSH call.
type CloudDSHTaskPlanCommit struct {
	TaskID               string
	OwnerID              string
	AgentSessionID       string
	AuthorizationVersion int64
	CallID               string
	Plan                 task.Plan
	FingerprintSHA256    string
}

// CloudDSHSkillReadCommit binds a fixed skill response to one durable dsh call.
// The Task event stores source metadata and hashes; the skill text stays in the encrypted dsh checkpoint.
type CloudDSHSkillReadCommit struct {
	TaskID                string
	OwnerID               string
	AgentSessionID        string
	AuthorizationVersion  int64
	CallID                string
	SkillID               string
	SkillVersion          string
	PersonalSkillRevision int64
	BundleVersion         string
	SkillSource           string
	SkillOwnerID          string
	SkillImportVersion    int64
	SkillDigest           string
	SkillShareID          string
	ProjectID             string
	InitiatorID           string
	SourceRef             string
	ContentSHA256         string
	OutputSHA256          string
	FingerprintSHA256     string
}

// CloudDSHPersonalMutationCommit binds a personal object update to one dsh
// call. The Task event records only metadata and hashes, never the body.
type CloudDSHPersonalMutationCommit struct {
	TaskID               string
	OwnerID              string
	AgentSessionID       string
	AuthorizationVersion int64
	CallID               string
	Mutation             personal.Mutation
	FingerprintSHA256    string
	// Goal writes bind the original call as well as the resulting object.
	// Empty values retain the original personal-object receipt format.
	GoalToolName        string
	GoalArgumentsSHA256 string
	GoalStatus          string
}

type AssistantTextDelta struct {
	TaskID       string
	LeaseOwner   string
	LeaseVersion int64
	MessageID    string
	TurnID       string
	Delta        string
}

type OperationUpdate struct {
	TaskID              string
	OperationKey        string
	PlanRevision        int64
	PlanStepID          string
	InternalPurpose     InternalOperationDispatchPurpose
	EvidenceSources     []OperationEvidenceSource
	LeaseOwner          string
	LeaseVersion        int64
	RuntimeGeneration   int64
	RuntimeInstanceID   string
	ControlVersion      int64
	RuntimeLeaseVersion int64
	RearmAfterNotFound  bool
	AdoptPrepared       bool
	Status              task.OperationStatus
	ExternalID          string
	Result              string
}

// InternalOperationDispatchPurpose identifies a small set of trusted
// read-only operations that are not model-selected plan steps.
type InternalOperationDispatchPurpose string

const InternalOperationDispatchPurposeFileEvidenceRead InternalOperationDispatchPurpose = "file_evidence_read"

// OperationEvidenceSource binds an internal Workspace verification read to
// the durable file_write call whose output produced the candidate evidence.
type OperationEvidenceSource struct {
	OperationKey   string `json:"operation_key"`
	CallID         string `json:"call_id"`
	WorkspaceID    string `json:"workspace_id"`
	BindingVersion int64  `json:"binding_version"`
	RequestHash    []byte `json:"request_hash"`
	Result         string `json:"result"`
	Path           string `json:"path"`
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256"`
}

// TaskEventPage carries the task authorization and stream cursor state with a
// small event batch so SSE polling does not load the full task detail graph.
type TaskEventPage struct {
	HostID          string
	Status          task.Status
	CurrentSequence int64
	Items           []task.Event

	ConversationDeliveryBlockedReason string
}

type TaskWorkspaceViewDeletion struct {
	ID, TaskID, HostID string
	Status             string
}

type TaskWorkspaceViewDeletionStore interface {
	RequestTaskWorkspaceViewDeletion(context.Context, IdempotencyRecord, string) (TaskWorkspaceViewDeletion, error)
	GetTaskWorkspaceViewDeletion(context.Context, string, string) (TaskWorkspaceViewDeletion, error)
	ListPendingTaskWorkspaceViewDeletions(context.Context, string, string, int64) ([]TaskWorkspaceViewDeletion, error)
	CompleteTaskWorkspaceViewDeletion(context.Context, string, string, int64, string, string) (TaskWorkspaceViewDeletion, error)
}

type TaskConversationMessageStore interface {
	ListMessages(context.Context, string, string, PageRequest) (MessagePage, error)
	ListProjectConversationMessages(context.Context, string, string, string, PageRequest) (MessagePage, error)
}

// ConversationStore contains only the personal and project conversation
// operations used by ConversationService. Project reads remain actor scoped.
type ConversationStore interface {
	TaskConversationMessageStore
	CreateConversation(context.Context, conversation.Conversation, IdempotencyRecord) (conversation.Conversation, bool, error)
	GetConversation(context.Context, string, string) (conversation.Conversation, error)
	ListConversations(context.Context, string, []string, PageRequest) (ConversationPage, error)
	// Project operations scope both by project ID and the actor's current membership.
	CreateProjectConversation(context.Context, string, conversation.Conversation, IdempotencyRecord) (conversation.Conversation, bool, error)
	GetProjectConversation(context.Context, string, string, string) (conversation.Conversation, error)
	ListProjectConversations(context.Context, string, string, PageRequest) (ConversationPage, error)
}

type TaskReader interface {
	GetTask(context.Context, string, string) (TaskDetails, error)
}

// TaskProgressStore commits a progress transition and its steps and events in
// the same existing transaction.
type TaskProgressStore interface {
	CommitTaskProgress(context.Context, TaskProgress) (task.Event, error)
}

// TaskProgressMessageFactReference is the verified identity of a committed,
// user-readable Task activity fact. The Store revalidates every field against
// its source event and step before it persists a chat message.
type TaskProgressMessageFactReference struct {
	RecordID       string
	TaskID         string
	AgentSessionID string
	EventSequence  int64
	StepID         string
	CallID         string
	TaskRevision   int64
}

// TaskProgressMessageCommit binds one user-facing stage update to the exact
// root DSH tool call and to its cited activity facts.
type TaskProgressMessageCommit struct {
	Fence    ModelTaskFence
	CallID   string
	Summary  string
	FactRefs []TaskProgressMessageFactReference
}

type TaskProgressMessageResult struct {
	MessageID string
	Replayed  bool
}

// TaskProgressMessageStore persists the protected assistant message, source
// and call receipts, and task.message event atomically.
type TaskProgressMessageStore interface {
	CommitTaskProgressMessage(context.Context, TaskProgressMessageCommit) (TaskProgressMessageResult, error)
}

// TaskOperationStore is the durable ledger used to dispatch and reconcile work.
type TaskOperationStore interface {
	CreateOperation(context.Context, task.Operation, string) (task.Operation, bool, error)
	GetOperation(context.Context, string, string, string) (task.Operation, error)
	UpdateOperation(context.Context, OperationUpdate) (task.Operation, error)
}

type TaskServiceStore interface {
	TaskReader
	TaskConversationMessageStore
	GetConversation(context.Context, string, string) (conversation.Conversation, error)
	GetProjectConversation(context.Context, string, string, string) (conversation.Conversation, error)
	SubmitTask(context.Context, TaskSubmission) (TaskSubmissionResult, error)
	ListTasks(context.Context, string, TaskListRequest) (TaskPage, error)
	ListConversationTasks(context.Context, string, string, string, []string, ConversationTaskView, PageRequest) (TaskPage, error)
	GetTaskEventPage(context.Context, string, string, int64, int32) (TaskEventPage, error)
	RetryFailedBatchItem(context.Context, IdempotencyRecord, string, string) error
	RespondToPendingRequest(context.Context, IdempotencyRecord, string, string, int64, task.PendingDecision) error
	AnswerClarificationRequest(context.Context, IdempotencyRecord, string, string, int64, string, task.FileDeliveryIntent, string) error
}

type CloudDSHToolBrokerStore interface {
	TaskReader
	TaskProgressStore
	TaskOperationStore
	TaskConversationMessageStore
	ListConversations(context.Context, string, []string, PageRequest) (ConversationPage, error)
}

type RuntimeToolTaskStore interface {
	TaskReader
	TaskOperationStore
	RenewTaskLease(context.Context, string, string, int64, time.Duration) (task.Task, error)
	// RecordValidatedArtifact persists proof read back from a committed Workspace revision.
	RecordValidatedArtifact(context.Context, string, task.Artifact, string, int64) (task.Artifact, error)
}

// TaskStore owns atomic task submission, per-task event sequencing and worker leases.
type TaskStore interface {
	ConversationStore
	TaskServiceStore
	TaskProgressStore
	RuntimeToolTaskStore
	ListTaskEvents(context.Context, string, string, int64, int32) ([]task.Event, error)
	ClaimNextTask(context.Context, string, time.Duration) (task.Task, bool, error)
	AppendAssistantTextDelta(context.Context, AssistantTextDelta) (task.Event, error)
	// ListUnknownOperations returns operations that must be reconciled before retrying external work.
	ListUnknownOperations(context.Context, string, string) ([]task.Operation, error)
	UpdateBatchItem(context.Context, string, task.BatchItem, string, int64) (task.BatchItem, error)
}

// TaskApprovalQueryStore lists approval snapshots only within the actor's
// current task and project visibility. Host control authorization is enforced
// by the app service before any approval data is returned.
type TaskApprovalQueryStore interface {
	ListTaskApprovals(context.Context, string, []string, string, PageRequest) (TaskApprovalPage, error)
}

// TaskPendingRequestExpirer atomically rejects an expired pending approval and
// resumes only the Task waiting on that exact request version.
type TaskPendingRequestExpirer interface {
	ExpirePendingRequest(context.Context, string, string, string, int64) (bool, error)
}

// StructuredClarificationAnswerStore applies a version-bound structured answer
// to the existing durable clarification request and Task waiting transition.
type StructuredClarificationAnswerStore interface {
	AnswerStructuredClarificationRequest(context.Context, IdempotencyRecord, string, string, int64, []task.ClarificationAnswer) error
}

// TaskActionRequester owns the atomic, idempotent user-facing state transition.
type TaskActionRequester interface {
	RequestTaskAction(context.Context, IdempotencyRecord, string, task.Action, task.Status, *TaskActionRevisionFence, string) (TaskActionResult, error)
}

type TaskPriorityRequester interface {
	SetTaskPriority(context.Context, IdempotencyRecord, string, task.QueuePriority, int64, string) (task.Task, error)
}

// TaskActionStore also owns recovery leases while confirming runtime operation
// cancellation.
type TaskActionStore interface {
	TaskActionRequester
	ClaimNextTaskStop(context.Context, string, time.Duration) (TaskStopClaim, bool, error)
	RenewTaskStopClaim(context.Context, string, string, string, int64, time.Duration) error
	SettleTaskStopOperation(context.Context, string, string, string, int64, string, task.OperationStatus, string, bool) error
	CompleteTaskStop(context.Context, string, string, string, int64) (task.Task, error)
	ReleaseTaskStopClaim(context.Context, string, string, string, int64, time.Duration) error
}
