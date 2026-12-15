package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/hub"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/record"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

// CloudDSHToolBroker routes dsh calls through Morde's durable task gates. It does not run a model loop.
type CloudDSHToolBroker struct {
	store                    CloudDSHToolBrokerStore
	admissionStore           AgentToolCallAdmissionStore
	runtime                  *RuntimeToolExecutor
	messageSourceReader      AgentMessageSourceReader
	historyCursorKey         []byte
	historyCursorInstanceID  string
	recordCapture            *RecordCaptureService
	mcpCredentials           MCPConnectorCredentialProvider
	mcpClient                MCPConnectorToolClient
	builtinSearch            MCPConnectorToolClient
	builtinSearchCache       *cloudDSHBuiltinSearchCache
	hub                      *HubService
	personalData             *PersonalMutationService
	personalSkillImports     *SkillImportService
	personalFiles            *PersonalAttachmentService
	workspaceTools           *cloudDSHWorkspaceTools
	personalSync             cloudDSHPersonalSnapshotReader
	scheduledPersonalContext cloudDSHScheduledPersonalContextReader
	goals                    *GoalService
	schedules                *ScheduleService
	monitors                 *MonitorService
	projectContext           *ProjectService
	stepDetailSealer         *Sealer
	stepOutputCaptureEnabled bool
	taskModelRecoveryAuto    bool
	taskActivityReader       CloudDSHTaskActivityReader
}

const agentAskUserQuestionToolName = "ask_user_question"

const cloudDSHAskUserToolParameters = `{
	"type":"object",
	"properties":{
		"question":{"type":["string","null"],"minLength":1,"maxLength":4096},
		"questions":{
			"type":["array","null"],"minItems":1,"maxItems":8,
			"items":{
				"type":"object",
				"properties":{
					"id":{"type":"string","minLength":1,"maxLength":64,"pattern":"^[a-z][a-z0-9_-]*$"},
					"prompt":{"type":"string","minLength":1,"maxLength":1024},
					"type":{"type":"string","enum":["single_choice","multi_choice","free_text"]},
					"required":{"type":"boolean"},
					"allow_skip":{"type":"boolean"},
					"options":{
						"type":"array","maxItems":12,
						"items":{
							"type":"object",
							"properties":{
								"id":{"type":"string","minLength":1,"maxLength":64,"pattern":"^[a-z][a-z0-9_-]*$"},
								"label":{"type":"string","minLength":1,"maxLength":256}
							},
							"required":["id","label"],
							"additionalProperties":false
						}
					}
				},
				"required":["id","prompt","type","required","allow_skip","options"],
				"additionalProperties":false
			}
		}
	},
	"required":["question","questions"],
	"additionalProperties":false
}`

// CloudDSHAskUserToolDefinition is the locked Morde clarification tool schema.
// Its result is persisted on the Task and later reconciled under the original DSH call ID.
func CloudDSHAskUserToolDefinition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{
		Name:        agentAskUserToolName,
		Description: "Ask the user for missing information that blocks safe progress. Use this tool alone; the Task pauses until the user answers.",
		Parameters:  json.RawMessage(cloudDSHAskUserToolParameters),
		Strict:      true,
	}, RequiredScope: identity.ScopeComputerObserve}
}

// CloudDSHLegacyAskUserToolDefinition returns the exact ask_user schema pinned
// by checkpoints written before structured clarification was introduced.
func CloudDSHLegacyAskUserToolDefinition() AgentToolDefinition {
	legacy := agentAskUserTool
	legacy.Parameters = append(json.RawMessage(nil), legacy.Parameters...)
	return legacy
}

// IsCloudDSHClarificationToolName identifies both Morde's persisted clarification
// tool and the upstream plugin name that must not bypass Morde's Task broker.
func IsCloudDSHClarificationToolName(name string) bool {
	return name == agentAskUserToolName || name == agentAskUserQuestionToolName
}

// AgentMessageSourceReader exposes only fenced metadata and bounded page
// reads for long user messages accepted by the root Agent checkpoint.
type AgentMessageSourceReader interface {
	ReadMessageSourceReference(context.Context, AgentCheckpointFence, string) (AgentMessageSourceReference, error)
	ReadMessageSourcePage(context.Context, AgentCheckpointFence, string, []byte, int64) (AgentMessageSourcePageRead, error)
}

// SetAgentMessageSourceReader configures the per-message receipt reader used by
// long-message tools. The existing current-message Store reader stays active.
func (b *CloudDSHToolBroker) SetAgentMessageSourceReader(reader AgentMessageSourceReader) error {
	if b == nil || reader == nil {
		return domain.NewError(domain.CodeInvalidArgument, "agent message source reader is required")
	}
	if b.messageSourceReader != nil {
		return domain.NewError(domain.CodeInvalidState, "agent message source reader cannot be replaced")
	}
	b.messageSourceReader = reader
	return nil
}

// SetTaskActivityReader configures the authorized Task activity projection used
// by the on-demand, read-only DSH tool.
func (b *CloudDSHToolBroker) SetTaskActivityReader(reader CloudDSHTaskActivityReader) error {
	if b == nil || reader == nil {
		return domain.NewError(domain.CodeInvalidArgument, "task activity reader is required")
	}
	if b.taskActivityReader != nil {
		return domain.NewError(domain.CodeInvalidState, "task activity reader cannot be replaced")
	}
	b.taskActivityReader = reader
	return nil
}

// AgentToolCallAdmissionStatus reports whether a DSH call may begin under the
// current Task inbox fence. Superseded is a successful no-dispatch outcome.
type AgentToolCallAdmissionStatus string

const (
	AgentToolCallAdmitted   AgentToolCallAdmissionStatus = "admitted"
	AgentToolCallSuperseded AgentToolCallAdmissionStatus = "superseded"
	// AgentToolCallQueued means the durable operation is waiting for an
	// overlapping write claim; the caller may retry admission with the same ID.
	AgentToolCallQueued AgentToolCallAdmissionStatus = "queued"
	// AgentToolCallBaselineUnverifiable is terminal for a legacy child Agent
	// whose root checkpoint baseline predates durable fence evidence. The caller
	// must settle that child as failed instead of restarting it against an
	// unverifiable history boundary.
	AgentToolCallBaselineUnverifiable AgentToolCallAdmissionStatus = "baseline_unverifiable"
)

type AgentToolCallAdmission struct {
	Status          AgentToolCallAdmissionStatus
	PendingMessages []AgentConversationMessage
	Reason          string
}

// CloudDSHToolCallAdmitter is called by the Worker before executing each
// DSH tool_call frame, including read-only and internal tools.
type CloudDSHToolCallAdmitter interface {
	AdmitToolCall(context.Context, task.Task, ModelToolCall, bool) (AgentToolCallAdmission, error)
}

// AgentToolCallAdmissionStore serializes call admission with steer acceptance
// through the Task row lock.
type AgentToolCallAdmissionStore interface {
	AdmitAgentToolCall(context.Context, ModelToolCall, bool) (AgentToolCallAdmission, error)
}

// AgentToolCallUsageState is the durable accounting state for one admitted
// DSH tool call. Unknown and dispatched calls continue to reserve Task and
// work-item capacity until a broker receipt reconciles them.
type AgentToolCallUsageState string

const (
	AgentToolCallUsageReserved      AgentToolCallUsageState = "reserved"
	AgentToolCallUsageDispatched    AgentToolCallUsageState = "dispatched"
	AgentToolCallUsageSettled       AgentToolCallUsageState = "settled"
	AgentToolCallUsageNotDispatched AgentToolCallUsageState = "not_dispatched"
	AgentToolCallUsageUnknown       AgentToolCallUsageState = "unknown"
)

// AgentToolCallUsageEvidence is a bounded, non-sensitive explanation for a
// state transition. It deliberately excludes call arguments and tool output.
type AgentToolCallUsageEvidence string

const (
	AgentToolUsageEvidenceAdmitted            AgentToolCallUsageEvidence = "admitted"
	AgentToolUsageEvidenceWorkerDispatch      AgentToolCallUsageEvidence = "worker_dispatch"
	AgentToolUsageEvidenceWorkerResult        AgentToolCallUsageEvidence = "worker_result"
	AgentToolUsageEvidenceWorkerGuard         AgentToolCallUsageEvidence = "worker_guard"
	AgentToolUsageEvidenceWorkerCancelled     AgentToolCallUsageEvidence = "worker_cancelled"
	AgentToolUsageEvidenceBrokerSuperseded    AgentToolCallUsageEvidence = "broker_superseded"
	AgentToolUsageEvidenceBrokerNotDispatched AgentToolCallUsageEvidence = "broker_not_dispatched"
	AgentToolUsageEvidenceBrokerError         AgentToolCallUsageEvidence = "broker_error"
	AgentToolUsageEvidenceOutcomeUnknown      AgentToolCallUsageEvidence = "outcome_unknown"
	AgentToolUsageEvidenceAdmissionRejected   AgentToolCallUsageEvidence = "admission_rejected"
)

// AgentToolCallUsageStore is implemented by the durable Store. The Worker
// crosses the dispatch boundary explicitly and never infers it from recovery.
type AgentToolCallUsageStore interface {
	RecordAgentToolCallUsage(context.Context, ModelToolCall, AgentToolCallUsageState, AgentToolCallUsageEvidence) error
}

// CloudDSHToolCallUsageRecorder exposes the durable accounting boundary to the
// Worker without changing individual Broker contracts.
type CloudDSHToolCallUsageRecorder interface {
	RecordAgentToolCallUsage(context.Context, task.Task, ModelToolCall, AgentToolCallUsageState, AgentToolCallUsageEvidence) error
}

// TaskWorkItemToolCallUsage is the full Task usage attributed to one explicit
// project work-item binding. In-flight and unknown calls are broken out so a
// budget service can reserve capacity without double-counting Task projections.
type TaskWorkItemToolCallUsage struct {
	ProjectID  string
	WorkItemID string
	Total      int64
	Settled    int64
	Reserved   int64
	Dispatched int64
	Unknown    int64
}

// TaskWorkItemToolCallUsageReader is the Store query used by a later budget
// service to aggregate the entire usage of every bound Task per work item.
type TaskWorkItemToolCallUsageReader interface {
	GetTaskWorkItemToolCallUsage(context.Context, string, string, string) (TaskWorkItemToolCallUsage, error)
}

// ErrTaskInputPending identifies a final dispatch gate that committed a
// terminal zero-dispatch marker because a steer was accepted first.
var ErrTaskInputPending = errors.New("task input superseded the tool call")

// ErrTaskCompletionPending keeps a completed DSH session resumable when a
// required revision manifest rebase or user attestation is still missing.
var ErrTaskCompletionPending = errors.New("task completion is waiting for requirement review")

type TaskInputPendingError struct {
	PendingMessages []AgentConversationMessage
}

func (e *TaskInputPendingError) Error() string { return ErrTaskInputPending.Error() }

func (e *TaskInputPendingError) Is(target error) bool { return target == ErrTaskInputPending }

func (e *TaskInputPendingError) Unwrap() error { return ErrTaskInputPending }

func NewTaskInputPendingError(messages []AgentConversationMessage) error {
	return &TaskInputPendingError{PendingMessages: append([]AgentConversationMessage(nil), messages...)}
}

const TaskAgentToolSupersededOperationResult = `{"morde_dispatch":"superseded","version":1}`

var ErrTaskUserGateParked = errors.New("task was parked for an unresolved user gate")

const AgentToolSuperseded AgentToolResultStatus = "superseded"

func (b *CloudDSHToolBroker) AdmitToolCall(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool) (AgentToolCallAdmission, error) {
	if ctx == nil || call.CallID == "" || len(call.CallID) > 256 || len(call.Name) == 0 || len(call.Name) > 128 ||
		call.TaskFence == nil || call.TaskFence.TaskID != claimed.ID || call.TaskFence.OwnerID != claimed.OwnerID ||
		call.TaskFence.InitiatorID != claimed.InitiatorID {
		return AgentToolCallAdmission{}, domain.InvalidArgument("tool_call", "dsh tool call admission identity is invalid")
	}
	if b == nil || b.admissionStore == nil {
		return AgentToolCallAdmission{}, domain.NewError(domain.CodeInvalidState, "task tool-call admission storage is unavailable")
	}
	if call.ResourceClaims == nil || *call.ResourceClaims == nil {
		claims := []AgentToolResourceClaim{{Kind: "task", ResourceID: claimed.ID}}
		call.ResourceClaims = &claims
	}
	claims, err := CanonicalAgentToolResourceClaims(claimed.ID, *call.ResourceClaims)
	if err != nil {
		return AgentToolCallAdmission{}, err
	}
	call.ResourceClaims = &claims
	return b.admissionStore.AdmitAgentToolCall(ctx, call, recovering)
}

// RecordAgentToolCallUsage records the Worker-confirmed dispatch or outcome
// state against the same idempotent call identity used by admission.
func (b *CloudDSHToolBroker) RecordAgentToolCallUsage(ctx context.Context, claimed task.Task, call ModelToolCall,
	state AgentToolCallUsageState, evidence AgentToolCallUsageEvidence) error {
	if ctx == nil || call.TaskFence == nil || call.TaskFence.TaskID != claimed.ID ||
		call.TaskFence.OwnerID != claimed.OwnerID || call.TaskFence.InitiatorID != claimed.InitiatorID {
		return domain.InvalidArgument("tool_call_usage", "dsh tool-call usage identity is invalid")
	}
	if b == nil || b.admissionStore == nil {
		return domain.NewError(domain.CodeInvalidState, "task tool-call usage storage is unavailable")
	}
	store, ok := b.admissionStore.(AgentToolCallUsageStore)
	if !ok {
		return domain.NewError(domain.CodeUnsupported, "task tool-call usage storage is unavailable")
	}
	return store.RecordAgentToolCallUsage(ctx, call, state, evidence)
}

func (b *CloudDSHToolBroker) SetTaskStepDetailSealer(sealer *Sealer) error {
	if b == nil || sealer == nil {
		return domain.NewError(domain.CodeInvalidArgument, "task step detail sealer is required")
	}
	if b.stepDetailSealer != nil && b.stepDetailSealer != sealer {
		return domain.NewError(domain.CodeInvalidState, "task step detail sealer cannot be replaced")
	}
	b.stepDetailSealer = sealer
	return nil
}

// SetPersonalSkillImportService enables read access to exact active Skill
// versions. The service grants no Task or tool permissions.
func (b *CloudDSHToolBroker) SetPersonalSkillImportService(service *SkillImportService) error {
	if b == nil || service == nil {
		return domain.NewError(domain.CodeInvalidArgument, "personal Skill import service is required")
	}
	if b.personalSkillImports != nil && b.personalSkillImports != service {
		return domain.NewError(domain.CodeInvalidState, "personal Skill import service cannot be replaced")
	}
	b.personalSkillImports = service
	return nil
}

// SetTaskStepOutputCaptureEnabled enables the separately bounded, encrypted
// Shell output sideband. It is off unless startup configuration opts in.
func (b *CloudDSHToolBroker) SetTaskStepOutputCaptureEnabled(enabled bool) error {
	if b == nil {
		return domain.NewError(domain.CodeInvalidArgument, "task step output capture broker is required")
	}
	if !enabled {
		if b.stepOutputCaptureEnabled {
			return domain.NewError(domain.CodeInvalidState, "task step output capture cannot be disabled after startup")
		}
		return nil
	}
	if b.stepDetailSealer == nil {
		return domain.NewError(domain.CodeInvalidState, "task step output capture encryption is unavailable")
	}
	if _, ok := b.store.(TaskStepOutputCaptureWriter); !ok {
		return domain.NewError(domain.CodeUnsupported, "task step output capture storage is unavailable")
	}
	if _, ok := b.store.(TaskStepOutputCaptureStatusWriter); !ok {
		return domain.NewError(domain.CodeUnsupported, "task step output capture status storage is unavailable")
	}
	if _, ok := b.store.(TaskStepOutputCaptureWorkspaceAuthorizationReader); !ok {
		return domain.NewError(domain.CodeUnsupported, "task step output capture authorization storage is unavailable")
	}
	b.stepOutputCaptureEnabled = true
	return nil
}

// SetHistorySearchCursorSigning configures stable, service-bound signatures
// for paged current-conversation history search results.
func (b *CloudDSHToolBroker) SetHistorySearchCursorSigning(serviceInstanceID string, dataKey []byte) error {
	if b == nil || !domain.ValidServiceInstanceID(serviceInstanceID) || len(dataKey) != 32 {
		return domain.InvalidArgument("history_cursor_signing", "history cursor signing configuration is invalid")
	}
	if len(b.historyCursorKey) > 0 && (b.historyCursorInstanceID != serviceInstanceID || !bytes.Equal(b.historyCursorKey, dataKey)) {
		return domain.NewError(domain.CodeInvalidState, "history cursor signing configuration cannot be replaced")
	}
	b.historyCursorInstanceID = serviceInstanceID
	b.historyCursorKey = append([]byte(nil), dataKey...)
	return nil
}

type CloudDSHTaskOutcomeKind string

const (
	CloudDSHTaskOutcomeCompleted CloudDSHTaskOutcomeKind = "completed"
	CloudDSHTaskOutcomePartial   CloudDSHTaskOutcomeKind = "partial"
	CloudDSHTaskOutcomeFailed    CloudDSHTaskOutcomeKind = "failed"
)

const (
	CloudDSHTerminalOutcomeSchema       = "morde.task_terminal_outcome.v1"
	cloudDSHTerminalFailureReasonMaxLen = 1024
)

type CloudDSHTerminalOutcomeReport struct {
	Schema           string                  `json:"schema"`
	Outcome          CloudDSHTaskOutcomeKind `json:"outcome"`
	FailureReason    string                  `json:"failure_reason"`
	Summary          string                  `json:"summary"`
	CompletedStepIDs []string                `json:"completed_step_ids,omitempty"`
	BlockedStepIDs   []string                `json:"blocked_step_ids,omitempty"`
	ArtifactIDs      []string                `json:"artifact_ids,omitempty"`
}

func ParseCloudDSHTerminalOutcomeReport(raw string) (CloudDSHTerminalOutcomeReport, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return CloudDSHTerminalOutcomeReport{}, false, nil
	}
	var envelope struct {
		Schema string `json:"schema"`
	}
	if json.Unmarshal([]byte(trimmed), &envelope) != nil || envelope.Schema != CloudDSHTerminalOutcomeSchema {
		return CloudDSHTerminalOutcomeReport{}, false, nil
	}
	var report CloudDSHTerminalOutcomeReport
	if err := decodeStrictRuntimeResult([]byte(trimmed), &report); err != nil {
		return CloudDSHTerminalOutcomeReport{}, true, domain.InvalidArgument("dsh_completion.terminal_outcome", "terminal outcome report JSON is invalid")
	}
	if report.Outcome != CloudDSHTaskOutcomeFailed && report.Outcome != CloudDSHTaskOutcomePartial {
		return CloudDSHTerminalOutcomeReport{}, true, domain.InvalidArgument("dsh_completion.outcome", "terminal outcome report must specify failed or partial")
	}
	report.FailureReason = strings.TrimSpace(report.FailureReason)
	if report.FailureReason == "" || len(report.FailureReason) > cloudDSHTerminalFailureReasonMaxLen || !validUTF8(report.FailureReason) {
		return CloudDSHTerminalOutcomeReport{}, true, domain.InvalidArgument("dsh_completion.failure_reason", "terminal outcome report requires a valid failure_reason")
	}
	report.Summary = strings.TrimSpace(report.Summary)
	if report.Summary == "" || len(report.Summary) > agentUserVisibleResultBytes || !validUTF8(report.Summary) {
		return CloudDSHTerminalOutcomeReport{}, true, domain.InvalidArgument("dsh_completion.summary", "terminal outcome report requires a valid summary")
	}
	completed, err := normalizeCloudDSHTerminalOutcomeIDs(report.CompletedStepIDs, false)
	if err != nil {
		return CloudDSHTerminalOutcomeReport{}, true, err
	}
	blocked, err := normalizeCloudDSHTerminalOutcomeIDs(report.BlockedStepIDs, false)
	if err != nil {
		return CloudDSHTerminalOutcomeReport{}, true, err
	}
	completedSet := make(map[string]struct{}, len(completed))
	for _, id := range completed {
		completedSet[id] = struct{}{}
	}
	for _, id := range blocked {
		if _, overlap := completedSet[id]; overlap {
			return CloudDSHTerminalOutcomeReport{}, true, domain.InvalidArgument("dsh_completion.blocked_step_ids", "step cannot be both completed and blocked")
		}
	}
	artifacts, err := normalizeCloudDSHTerminalOutcomeIDs(report.ArtifactIDs, true)
	if err != nil {
		return CloudDSHTerminalOutcomeReport{}, true, err
	}
	report.CompletedStepIDs = completed
	report.BlockedStepIDs = blocked
	report.ArtifactIDs = artifacts
	return report, true, nil
}

func normalizeCloudDSHTerminalOutcomeIDs(values []string, artifactIDs bool) ([]string, error) {
	if len(values) > 64 {
		return nil, domain.InvalidArgument("dsh_completion", "terminal outcome list exceeds limit")
	}
	normalized := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" || len(value) > 128 || !validUTF8(value) {
			return nil, domain.InvalidArgument("dsh_completion", "terminal outcome identifier is invalid")
		}
		if artifactIDs && !domain.ValidArtifactID(value) {
			return nil, domain.InvalidArgument("dsh_completion.artifact_ids", "terminal outcome artifact_id is invalid")
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	return normalized, nil
}

type CloudDSHTaskCompletion struct {
	AgentInstanceID           string
	AgentGeneration           int64
	AuthorizationVersion      int64
	AgentSessionID            string
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
	Result                    string
	Inputs                    []ModelInput
	ValidationClaims          []TaskResultClaim
	StreamMessageID           string
	StreamTurnID              string
	OutcomeKind               CloudDSHTaskOutcomeKind
	FailureReason             string
	CompletedStepIDs          []string
	BlockedStepIDs            []string
}

func NewCloudDSHToolBroker(store CloudDSHToolBrokerStore, runtime *RuntimeToolExecutor, mcpCredentials MCPConnectorCredentialProvider, mcpClient MCPConnectorToolClient, hubs ...*HubService) (*CloudDSHToolBroker, error) {
	return newCloudDSHToolBroker(store, runtime, nil, mcpCredentials, mcpClient, hubs...)
}

// NewCloudDSHToolBrokerWithRecordCapture enables best-effort full-record capture after successful task completion.
func NewCloudDSHToolBrokerWithRecordCapture(store CloudDSHToolBrokerStore, runtime *RuntimeToolExecutor, mcpCredentials MCPConnectorCredentialProvider,
	mcpClient MCPConnectorToolClient, recordCapture *RecordCaptureService, hubs ...*HubService) (*CloudDSHToolBroker, error) {
	if recordCapture == nil {
		return nil, errors.New("record capture dependency is required")
	}
	return newCloudDSHToolBroker(store, runtime, recordCapture, mcpCredentials, mcpClient, hubs...)
}

// NewCloudDSHToolBrokerWithPersonalData connects personal context to the same
// account-scoped business services used by the Portal APIs.
func NewCloudDSHToolBrokerWithPersonalData(store CloudDSHToolBrokerStore, runtime *RuntimeToolExecutor, mcpCredentials MCPConnectorCredentialProvider,
	mcpClient MCPConnectorToolClient, recordCapture *RecordCaptureService, personalData *PersonalMutationService,
	personalSync cloudDSHPersonalSnapshotReader, goals *GoalService, personalFiles *PersonalAttachmentService,
	projectContext *ProjectService, hubs ...*HubService) (*CloudDSHToolBroker, error) {
	return NewCloudDSHToolBrokerWithPersonalDataAndSchedules(store, runtime, mcpCredentials, mcpClient, recordCapture,
		personalData, personalSync, goals, personalFiles, projectContext, nil, hubs...)
}

// NewCloudDSHToolBrokerWithPersonalDataAndSchedules adds the existing account-scoped
// ScheduleService to the broker. Passing no ScheduleService keeps schedule tools unavailable.
func NewCloudDSHToolBrokerWithPersonalDataAndSchedules(store CloudDSHToolBrokerStore, runtime *RuntimeToolExecutor, mcpCredentials MCPConnectorCredentialProvider,
	mcpClient MCPConnectorToolClient, recordCapture *RecordCaptureService, personalData *PersonalMutationService,
	personalSync cloudDSHPersonalSnapshotReader, goals *GoalService, personalFiles *PersonalAttachmentService,
	projectContext *ProjectService, schedules *ScheduleService, hubs ...*HubService) (*CloudDSHToolBroker, error) {
	if personalData == nil || personalSync == nil || goals == nil || personalFiles == nil {
		return nil, errors.New("personal Task context dependencies are required")
	}
	broker, err := NewCloudDSHToolBrokerWithRecordCapture(store, runtime, mcpCredentials, mcpClient, recordCapture, hubs...)
	if err != nil {
		return nil, err
	}
	broker.personalData, broker.personalSync, broker.goals, broker.personalFiles = personalData, personalSync, goals, personalFiles
	broker.schedules = schedules
	broker.projectContext = projectContext
	return broker, nil
}

func newCloudDSHToolBroker(store CloudDSHToolBrokerStore, runtime *RuntimeToolExecutor, recordCapture *RecordCaptureService,
	mcpCredentials MCPConnectorCredentialProvider, mcpClient MCPConnectorToolClient, hubs ...*HubService) (*CloudDSHToolBroker, error) {
	if store == nil || runtime == nil {
		return nil, errors.New("dsh tool broker dependencies are required")
	}
	admissionStore, ok := store.(AgentToolCallAdmissionStore)
	if !ok || admissionStore == nil || (reflect.ValueOf(admissionStore).Kind() == reflect.Pointer && reflect.ValueOf(admissionStore).IsNil()) {
		return nil, errors.New("task tool-call admission storage is required")
	}
	if (mcpCredentials == nil) != (mcpClient == nil) {
		return nil, errors.New("MCP connector execution dependencies must be configured together")
	}
	if len(hubs) > 1 {
		return nil, errors.New("at most one Hub service may be configured")
	}
	// The workspace file tools have their own service dependency; a custom
	// executor workspace port does not imply those additional capabilities.
	workspaceService, _ := runtime.workspaces.(*WorkspaceSyncService)
	broker := &CloudDSHToolBroker{
		store: store, admissionStore: admissionStore, runtime: runtime, recordCapture: recordCapture,
		mcpCredentials: mcpCredentials, mcpClient: mcpClient,
		workspaceTools: newCloudDSHWorkspaceTools(workspaceService),
	}
	if reader, ok := store.(cloudDSHScheduledPersonalContextReader); ok {
		broker.scheduledPersonalContext = reader
	}
	if len(hubs) == 1 {
		broker.hub = hubs[0]
	}
	return broker, nil
}

func (b *CloudDSHToolBroker) currentTaskDetails(ctx context.Context, claimed task.Task) (TaskDetails, error) {
	details, err := b.store.GetTask(ctx, claimed.ID, claimed.OwnerID)
	if err != nil {
		return TaskDetails{}, err
	}
	current := details.Task
	if current.HostID != claimed.HostID || current.WorkspaceID != claimed.WorkspaceID || current.ApplicationID != claimed.ApplicationID {
		refreshed, _, routed, refreshErr := b.refreshDeferredTask(ctx, claimed)
		if refreshErr != nil {
			return TaskDetails{}, refreshErr
		}
		if routed {
			claimed = refreshed
			details, err = b.store.GetTask(ctx, claimed.ID, claimed.OwnerID)
			if err != nil {
				return TaskDetails{}, err
			}
			current = details.Task
		}
	}
	if current.ID != claimed.ID || current.OwnerID != claimed.OwnerID || current.InitiatorID != claimed.InitiatorID ||
		current.ProjectID != claimed.ProjectID || current.ConversationID != claimed.ConversationID ||
		current.HostID != claimed.HostID || current.ExecutionLocation != claimed.ExecutionLocation ||
		current.ApplicationID != claimed.ApplicationID || current.ModelID != claimed.ModelID || current.WorkspaceID != claimed.WorkspaceID {
		return TaskDetails{}, domain.NewError(domain.CodeInvalidState, "cloud task identity changed")
	}
	if current.Status == task.StatusRunning && (current.Lease.Owner != claimed.Lease.Owner ||
		current.Lease.Version != claimed.Lease.Version || current.Lease.ExpiresAt == nil || !current.Lease.ExpiresAt.After(time.Now())) {
		return TaskDetails{}, domain.NewError(domain.CodeInvalidState, "cloud task lease changed")
	}
	if current.ConversationContext == nil && claimed.ConversationContext != nil {
		contextValue := claimed.ConversationContext
		scope := "personal"
		if current.ProjectID != "" {
			scope = "project"
		}
		if contextValue.OwnerID != current.OwnerID || contextValue.InitiatorID != current.InitiatorID ||
			contextValue.ProjectID != current.ProjectID || contextValue.ConversationID != current.ConversationID ||
			contextValue.Scope != scope || !sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) {
			return TaskDetails{}, domain.NewError(domain.CodeForbidden, "cloud task conversation context authorization changed")
		}
		// The worker's claimed task owns the immutable conversation snapshot; GetTask omits it.
		details.Task.ConversationContext = contextValue
	}
	if details.Task.ConversationContext != nil && details.Task.ConversationContext.Summary != nil {
		validator, ok := b.store.(TaskConversationSummaryValidator)
		if !ok {
			return TaskDetails{}, domain.NewError(domain.CodeInvalidState, "Task summary authorization cannot be revalidated")
		}
		if err := validator.ValidateTaskConversationSummary(ctx, details.Task); err != nil {
			return TaskDetails{}, err
		}
	}
	return details, nil
}

func (b *CloudDSHToolBroker) Definitions(ctx context.Context, claimed task.Task) ([]AgentToolDefinition, error) {
	definitions := make([]AgentToolDefinition, 0)
	if claimed.ToolsDisabled {
		return definitions, nil
	}
	claimed, target, routed, err := b.refreshDeferredTask(ctx, claimed)
	if err != nil {
		return nil, err
	}
	goalFollowupReadOnly := cloudDSHGoalFollowupReadOnlyTask(claimed)
	if routed {
		definitions = append(definitions, deferredRuntimeToolDefinitions(target, claimed.Authorization)...)
	} else if claimed.HostID != "" {
		hostDefinitions, err := b.runtime.Definitions(ctx, claimed)
		if err != nil {
			return nil, err
		}
		definitions = append(definitions, hostDefinitions...)
	}
	var selectedMCP []AgentToolDefinition
	var optionalRange *AgentToolDefinition
	var addWaitWhenAvailable bool
	var strictDAG bool
	if !goalFollowupReadOnly {
		selectedMCP = b.selectedMCPDefinitions(claimed)
	}
	if claimed.ExecutionLocation == "server" {
		details, err := b.currentServerTask(ctx, claimed)
		if err != nil {
			return nil, err
		}
		if cloudDSHCurrentConversationHistoryEligible(details.Task) {
			definitions = append(definitions, cloudDSHCurrentConversationHistoryDefinition())
			_, legacyReader := b.store.(currentConversationMessageChunkStore)
			legacySource := legacyReader && ValidConversationMessageSourceManifest(details.Task.ConversationContext.CurrentMessageSource)
			if b.messageSourceReader != nil || legacySource {
				definitions = append(definitions, cloudDSHCurrentConversationMessageReadDefinition(), cloudDSHCurrentConversationMessageSearchDefinition())
			}
		}
		if !goalFollowupReadOnly {
			definitions = append(definitions, cloudDSHTaskPlanDefinition())
			// A plan can be created during the current Task turn, so the
			// completion tool must be present before a plan exists.
			if reader, ok := b.store.(TaskPlanDAGContractReader); ok {
				version, err := reader.ReadTaskPlanDAGContract(ctx, claimed)
				if err != nil {
					return nil, err
				}
				switch version {
				case 0:
				case 1:
					if _, ok := b.store.(TaskPlanNodeSettlementStore); !ok {
						return nil, domain.NewError(domain.CodeInvalidState, "strict Task plan settlement is unavailable")
					}
					strictDAG = true
					definitions = append(definitions, cloudDSHTaskPlanStepCompleteDefinition())
				default:
					return nil, domain.NewError(domain.CodeUnsupported, "Task plan contract version is unsupported")
				}
			}
			if _, ok := b.store.(CloudDSHTaskWaitStore); ok {
				// Preserve the old catalog layout when wait was already present in a pinned session.
				if details.RequirementManifestConfirmation != nil && details.Plan != nil &&
					details.Plan.RequirementManifest != nil && len(details.Plan.RequirementManifest.Obligations) > 0 {
					definitions = append(definitions, CloudDSHTaskWaitDefinition())
				} else {
					addWaitWhenAvailable = true
				}
			}
		}
		if details.Plan != nil && !strictDAG {
			definitions, err = addPlanStepArgumentToHostTools(definitions, details.Plan.Revision)
			if err != nil {
				return nil, err
			}
			selectedMCP, err = addPlanStepArgumentToMCPTools(selectedMCP, details.Plan.Revision)
			if err != nil {
				return nil, err
			}
		}
		if b.workspaceTools != nil && routed && details.Task.HostID == "" && target.HostID == "" && target.WorkspaceID != "" {
			liveDirectory := false
			if details.Task.ProjectID == "" {
				liveDirectory, err = b.workspaceTools.workspaces.UsesLiveDirectorySource(ctx, taskWorkspaceOwner(details.Task), target.WorkspaceID)
				if err != nil {
					return nil, err
				}
			}
			definitions = append(definitions, deferredWorkspaceToolDefinitions(details.Task.Authorization, liveDirectory)...)
			if !liveDirectory {
				if definition, ok := deferredCloudDSHImpactMapDefinition(details.Task.Authorization); ok {
					definitions = append(definitions, definition)
				}
			}
		} else if b.workspaceTools != nil && cloudDSHWorkspaceToolsEligible(details.Task) {
			liveDirectory, err := b.workspaceTools.workspaces.UsesLiveDirectorySource(ctx, taskWorkspaceOwner(details.Task), details.Task.WorkspaceID)
			if err != nil {
				return nil, err
			}
			definitions = append(definitions, cloudDSHWorkspaceToolDefinitions(*details.Task.WorkspaceCheckpointRevision, liveDirectory)...)
			if !liveDirectory {
				definitions = append(definitions, cloudDSHImpactMapDefinition())
			}
		}
		if !goalFollowupReadOnly && b.builtinSearch != nil && b.authorizeBuiltinSearch(ctx, details.Task) == nil {
			definitions = append(definitions, cloudDSHBuiltinSearchDefinitions()...)
			if details.Plan != nil && !strictDAG {
				definitions, err = addPlanStepArgumentToMCPTools(definitions, details.Plan.Revision)
				if err != nil {
					return nil, err
				}
			}
		}
		if b.authorizeSkillTask(ctx, details.Task) == nil {
			hostAvailable := domain.ValidHostID(claimed.HostID) || routed && !target.Unavailable && domain.ValidHostID(target.HostID)
			var importedSkills []SkillImportView
			var sharedSkills []SharedSkillAccessView
			if b.personalSkillImports != nil && cloudDSHPersonalContextEligible(details.Task) {
				principal, ok := cloudDSHPersonalPrincipal(details.Task)
				if ok {
					importedSkills, err = b.personalSkillImports.ListActive(ctx, principal)
					if err != nil {
						return nil, err
					}
					if len(importedSkills) > maxCloudDSHPersonalSkillsInDefinition {
						return nil, domain.NewError(domain.CodeResultTooLarge, "too many active personal Skills for the dsh tool definition")
					}
				}
			}
			if b.personalSkillImports != nil && details.Task.ProjectID != "" && details.Task.ConversationContext != nil &&
				details.Task.ConversationContext.Scope == "project" {
				sharedSkills, err = b.personalSkillImports.ListSharedForTask(ctx, details.Task)
				if err != nil {
					return nil, err
				}
			}
			if len(importedSkills)+len(sharedSkills) > maxCloudDSHPersonalSkillsInDefinition {
				return nil, domain.NewError(domain.CodeResultTooLarge, "too many active Skills for the dsh tool definition")
			}
			definitions = append(definitions, cloudDSHSkillReadDefinitionWithAccess(hostAvailable, importedSkills, sharedSkills))
		}
		if b.personalData != nil && cloudDSHPersonalContextEligible(details.Task) {
			definitions = append(definitions, cloudDSHPersonalUpdateDefinition())
			principal, ok := cloudDSHPersonalPrincipal(details.Task)
			if ok {
				memoryEnabled, _, err := b.personalMemorySetting(ctx, principal)
				if err != nil {
					return nil, err
				}
				if memoryEnabled {
					definitions = append(definitions, cloudDSHConversationHistorySearchDefinition())
					definitions = append(definitions, cloudDSHRecentHistorySummaryDefinition())
				}
			}
		}
		if b.goals != nil && cloudDSHPersonalContextEligible(details.Task) {
			definitions = append(definitions, cloudDSHGoalToolDefinitions()...)
		}
		if b.schedules != nil && cloudDSHScheduleContextEligible(details.Task) {
			definitions = append(definitions, cloudDSHScheduleToolDefinitions()...)
		}
		if b.monitors != nil && cloudDSHPersonalContextEligible(details.Task) {
			definitions = append(definitions, cloudDSHMonitorToolDefinitions()...)
		}
		attachments, err := b.currentTaskAttachments(ctx, details.Task)
		if err != nil {
			return nil, err
		}
		if len(attachments) > 0 {
			definitions = append(definitions, cloudDSHTaskAttachmentReadDefinition(attachments))
		}
		if !goalFollowupReadOnly {
			definitions, optionalRange = takeCloudDSHOptionalWorkspaceRange(definitions)
			hubDefinitions, err := b.hubTaskDefinitions(ctx, details.Task)
			if err != nil {
				return nil, err
			}
			if details.Plan != nil && !strictDAG {
				hubDefinitions, err = addPlanStepArgumentToHubOperationTools(hubDefinitions, details.Plan.Revision)
				if err != nil {
					return nil, err
				}
			}
			available := maxCloudDSHToolDefinitions - len(definitions) - 1
			if available >= len(selectedMCP) {
				available -= len(selectedMCP)
			}
			if available > 0 {
				definitions = append(definitions, hubDefinitions[:min(len(hubDefinitions), available)]...)
			}
		}
		if details.Plan != nil && !strictDAG {
			definitions, err = addPlanStepArgumentToDirectReadTools(definitions, details.Plan.Revision)
			if err != nil {
				return nil, err
			}
		}
	}
	if goalFollowupReadOnly {
		definitions = filterGoalFollowupReadOnlyTools(definitions)
	}
	if claimed.ExecutionLocation == "server" {
		available := maxCloudDSHToolDefinitions - len(definitions) - len(selectedMCP) - 2
		if available > 0 {
			if definition, ok := b.taskActivityToolDefinition(ctx, claimed); ok {
				definitions = append(definitions, definition)
				available--
			}
		}
		if available > 0 {
			if definition, ok := b.taskProgressMessageToolDefinition(ctx, claimed); ok {
				definitions = append(definitions, definition)
			}
		}
	}
	definitions, err = b.appendSelectedMCPDefinitionsWithinLimit(ctx, claimed, definitions, selectedMCP)
	if err != nil {
		return nil, err
	}
	if projected, ok := b.harnessAuthorizedDefinitions(ctx, claimed, definitions); ok {
		definitions = projected
	}
	definitions = appendCloudDSHOptionalWorkspaceRange(definitions, optionalRange)
	if strictDAG {
		// The catalog is pinned before the Agent can create a plan. Keep these
		// selectors optional and stable across plan creation/revisions; the
		// Broker and Store enforce their presence and current authorization
		// once a plan is active.
		for _, add := range []func([]AgentToolDefinition, int64, ...bool) ([]AgentToolDefinition, error){
			addPlanStepArgumentToHostTools, addPlanStepArgumentToMCPTools,
			addPlanStepArgumentToDirectReadTools, addPlanStepArgumentToHubOperationTools,
		} {
			definitions, err = add(definitions, 0, true)
			if err != nil {
				return nil, err
			}
		}
	}
	if _, ok := b.store.(CloudDSHPlanVerificationReader); ok && !goalFollowupReadOnly &&
		claimed.ExecutionLocation == "server" && (claimed.HostID != "" || target.HostID != "") &&
		len(definitions)+2 < maxCloudDSHToolDefinitions && b.authorizeSkillTask(ctx, claimed) == nil {
		definitions = append(definitions, cloudDSHPlanVerificationToolDefinition())
	}
	if addWaitWhenAvailable && len(definitions)+2 < maxCloudDSHToolDefinitions {
		definitions = append(definitions, CloudDSHTaskWaitDefinition())
	}
	if !goalFollowupReadOnly && len(definitions)+1 > maxCloudDSHToolDefinitions {
		return nil, domain.NewError(domain.CodeResultTooLarge, "the task has more tools than the model can accept")
	}
	seen := make(map[string]struct{}, len(definitions)+1)
	for _, definition := range definitions {
		if IsCloudDSHClarificationToolName(definition.Name) {
			return nil, errors.New("host tool conflicts with the Agent clarification tool")
		}
		if _, exists := seen[definition.Name]; exists {
			return nil, errors.New("cloud dsh tools contain a duplicate name")
		}
		seen[definition.Name] = struct{}{}
	}
	if !goalFollowupReadOnly {
		definitions = append(definitions, CloudDSHAskUserToolDefinition())
	}
	definitions, err = b.applyTaskSubmissionSourceToolCeiling(ctx, claimed, definitions)
	if err != nil {
		return nil, err
	}
	return definitions, nil
}

func (b *CloudDSHToolBroker) applyTaskSubmissionSourceToolCeiling(ctx context.Context, claimed task.Task,
	definitions []AgentToolDefinition) ([]AgentToolDefinition, error) {
	if b == nil || b.store == nil {
		return nil, domain.NewError(domain.CodeInvalidState, "Task source authorization storage is unavailable")
	}
	reader, ok := b.store.(TaskSubmissionSourceTaskReader)
	if !ok {
		return definitions, nil
	}
	source, found, err := reader.GetTaskSubmissionSourceByTask(ctx, claimed.OwnerID, claimed.ID)
	if err != nil {
		return nil, err
	}
	if !found {
		return definitions, nil
	}
	if err := source.ValidateStored(claimed); err != nil {
		return nil, domain.NewError(domain.CodeInvalidState, "Task source authorization record is invalid")
	}
	filtered := make([]AgentToolDefinition, 0, len(definitions))
	for _, definition := range definitions {
		if source.AllowsToolDefinition(claimed, definition.Name) {
			filtered = append(filtered, definition)
		}
	}
	return filtered, nil
}

// harnessBindingResolver is the optional store capability S01 added: the
// per-revision binding. The broker only projects capabilities when the
// store actually resolves a binding; a store without it keeps the
// previous Definitions behaviour.
type harnessBindingResolver interface {
	ResolveHarnessBinding(context.Context, string, int64) (HarnessBindingResolution, error)
}

func (b *CloudDSHToolBroker) harnessBindingResolution(ctx context.Context, claimed task.Task) (HarnessBindingResolution, bool) {
	if b == nil || b.store == nil {
		return HarnessBindingResolution{}, false
	}
	resolver, ok := b.store.(harnessBindingResolver)
	if !ok {
		return HarnessBindingResolution{}, false
	}
	revision := int64(0)
	if claimed.CurrentRevision != nil {
		revision = *claimed.CurrentRevision
	}
	resolution, err := resolver.ResolveHarnessBinding(ctx, claimed.ID, revision)
	if err != nil || resolution.Validate() != nil {
		return HarnessBindingResolution{}, false
	}
	return resolution, true
}

// harnessAuthorizedDefinitions projects definitions down to the
// capabilities the current revision's binding authorizes. It is best
// effort: a missing or unsettled binding leaves the definitions
// unchanged, and admission at dispatch time remains authoritative.
func (b *CloudDSHToolBroker) harnessAuthorizedDefinitions(ctx context.Context, claimed task.Task, definitions []AgentToolDefinition) ([]AgentToolDefinition, bool) {
	resolution, ok := b.harnessBindingResolution(ctx, claimed)
	if !ok {
		return nil, false
	}
	if resolution.Binding.State != HarnessBindingStateBound && resolution.Binding.State != HarnessBindingStateBlocked {
		return nil, false
	}
	catalog, err := BuildAuthorizedCatalog(definitions, resolution)
	if err != nil {
		return nil, false
	}
	return catalog.Definitions, true
}

// HarnessBindingResolution exposes the S01 per-revision binding to the
// Worker so the DSH start/resume frame can carry the binding digest,
// capability version and pending verification items. The second result is
// false when the store has no binding resolver; an error means the
// resolution itself failed and the caller must not project from it.
func (b *CloudDSHToolBroker) HarnessBindingResolution(ctx context.Context, taskID string, taskRevision int64) (HarnessBindingResolution, bool, error) {
	if b == nil || b.store == nil {
		return HarnessBindingResolution{}, false, nil
	}
	resolver, ok := b.store.(harnessBindingResolver)
	if !ok {
		return HarnessBindingResolution{}, false, nil
	}
	resolution, err := resolver.ResolveHarnessBinding(ctx, taskID, taskRevision)
	if err != nil {
		return HarnessBindingResolution{}, false, err
	}
	if err := resolution.Validate(); err != nil {
		return HarnessBindingResolution{}, false, err
	}
	return resolution, true, nil
}

func cloudDSHGoalFollowupReadOnlyTask(value task.Task) bool {
	return value.ExecutionLocation == "server" && value.HostID == "" && value.ProjectID == "" &&
		identity.Kind(value.Authorization.Kind) == identity.KindScheduleTask &&
		identity.IsGoalFollowupScheduleTaskExecutionScopeSet(agentScopeSnapshot(value.Authorization.Scopes))
}

func goalFollowupReadOnlyToolAllowed(name string) bool {
	switch name {
	case cloudDSHSkillReadToolName, cloudDSHTaskAttachmentReadToolName,
		cloudDSHWorkspaceListToolName, cloudDSHWorkspaceReadToolName, cloudDSHWorkspaceSearchToolName, cloudDSHImpactMapToolName:
		return true
	default:
		return false
	}
}

func filterGoalFollowupReadOnlyTools(definitions []AgentToolDefinition) []AgentToolDefinition {
	filtered := make([]AgentToolDefinition, 0, len(definitions))
	for _, definition := range definitions {
		if goalFollowupReadOnlyToolAllowed(definition.Name) {
			filtered = append(filtered, definition)
		}
	}
	return filtered
}

// Range reading is an additive convenience. Keep existing Broker and Hub
// tools in their original order and admit the range helper only after them.
func takeCloudDSHOptionalWorkspaceRange(definitions []AgentToolDefinition) ([]AgentToolDefinition, *AgentToolDefinition) {
	for i, definition := range definitions {
		if definition.Name == cloudDSHWorkspaceRangeToolName {
			return append(definitions[:i], definitions[i+1:]...), &definition
		}
	}
	return definitions, nil
}

func appendCloudDSHOptionalWorkspaceRange(definitions []AgentToolDefinition, optional *AgentToolDefinition) []AgentToolDefinition {
	// One slot is still needed for clarification and one for Worker evidence.
	if optional != nil && len(definitions)+2 < maxCloudDSHToolDefinitions {
		return append(definitions, *optional)
	}
	return definitions
}

func (b *CloudDSHToolBroker) appendSelectedMCPDefinitionsWithinLimit(ctx context.Context, claimed task.Task, definitions, selectedMCP []AgentToolDefinition) ([]AgentToolDefinition, error) {
	if len(definitions)+len(selectedMCP)+1 <= maxCloudDSHToolDefinitions {
		return append(definitions, selectedMCP...), nil
	}
	if len(selectedMCP) == 0 || claimed.CheckpointThroughSequence >= 0 && len(claimed.CheckpointDigest) == sha256.Size {
		// A checkpoint keeps the same bounded catalog it could have saved.
		return definitions, nil
	}
	selections := b.store.(TaskMCPSelectionStore) // selectedMCPDefinitions checked the dependency.
	ids, err := selections.ListSelectedTaskMCPConnectors(ctx, claimed)
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		return nil, ErrCloudDSHSelectedMCPToolCapacity
	}
	return definitions, nil
}

// Older checkpoints pin the full description. Preserve it exactly whenever
// the existing appended text fits the Worker's tool-definition bound.
func appendCloudDSHPlanStepDescription(description, suffix string) string {
	if len(description)+len(suffix) > 2048 {
		return description
	}
	return description + suffix
}

func cloudDSHPlanRevisionSchema(planRevision int64, stable bool) ([]byte, error) {
	fields := map[string]any{"type": "integer", "description": "Current persisted plan revision; copy the provided value exactly."}
	if stable {
		fields["minimum"] = 1
	} else {
		fields["enum"] = []int64{planRevision}
	}
	return json.Marshal(fields)
}

func addPlanStepArgumentToHostTools(definitions []AgentToolDefinition, planRevision int64, stable ...bool) ([]AgentToolDefinition, error) {
	fixed := len(stable) == 1 && stable[0]
	if planRevision < 1 && !fixed {
		return nil, domain.NewError(domain.CodeInvalidState, "Host tool plan revision is invalid")
	}
	for index := range definitions {
		mapping, exists := runtimeToolMappingByName(definitions[index].Name)
		if !exists || mapping.internal {
			continue
		}
		var schema map[string]json.RawMessage
		if json.Unmarshal(definitions[index].Parameters, &schema) != nil || schema == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "Host tool schema is invalid")
		}
		var properties map[string]json.RawMessage
		if json.Unmarshal(schema["properties"], &properties) != nil || properties == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "Host tool schema properties are invalid")
		}
		properties[cloudDSHPlanStepIDArgumentName] = json.RawMessage(`{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$","description":"ID of the current persisted plan step this operation performs."}`)
		encodedRevision, err := cloudDSHPlanRevisionSchema(planRevision, fixed)
		if err != nil {
			return nil, fmt.Errorf("encode Host tool plan revision schema: %w", err)
		}
		properties[cloudDSHPlanRevisionArgumentName] = encodedRevision
		encodedProperties, err := json.Marshal(properties)
		if err != nil {
			return nil, fmt.Errorf("encode Host tool plan metadata schema: %w", err)
		}
		schema["properties"] = encodedProperties
		var required []string
		if rawRequired, exists := schema["required"]; exists {
			if json.Unmarshal(rawRequired, &required) != nil {
				return nil, domain.NewError(domain.CodeInvalidState, "Host tool schema required fields are invalid")
			}
		}
		foundStepID, foundRevision := false, false
		for _, value := range required {
			foundStepID = foundStepID || value == cloudDSHPlanStepIDArgumentName
			foundRevision = foundRevision || value == cloudDSHPlanRevisionArgumentName
		}
		if !fixed && !foundStepID {
			required = append(required, cloudDSHPlanStepIDArgumentName)
		}
		if !fixed && !foundRevision {
			required = append(required, cloudDSHPlanRevisionArgumentName)
		}
		encodedRequired, err := json.Marshal(required)
		if err != nil {
			return nil, fmt.Errorf("encode Host tool plan metadata required fields: %w", err)
		}
		schema["required"] = encodedRequired
		encodedSchema, err := json.Marshal(schema)
		if err != nil {
			return nil, fmt.Errorf("encode Host tool plan metadata schema: %w", err)
		}
		definitions[index].Parameters = encodedSchema
		definitions[index].Description = appendCloudDSHPlanStepDescription(definitions[index].Description,
			" Include morde_plan_step_id for the current plan step that owns this operation and copy morde_plan_revision exactly from the current plan.")
	}
	return definitions, nil
}

func addPlanStepArgumentToMCPTools(definitions []AgentToolDefinition, planRevision int64, stable ...bool) ([]AgentToolDefinition, error) {
	fixed := len(stable) == 1 && stable[0]
	if planRevision < 1 && !fixed {
		return nil, domain.NewError(domain.CodeInvalidState, "MCP tool plan revision is invalid")
	}
	for index := range definitions {
		switch definitions[index].Name {
		case cloudDSHMCPCallToolName, cloudDSHWebSearchToolName, cloudDSHWebReadToolName:
		default:
			continue
		}
		var schema map[string]json.RawMessage
		if json.Unmarshal(definitions[index].Parameters, &schema) != nil || schema == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "MCP tool schema is invalid")
		}
		var properties map[string]json.RawMessage
		if json.Unmarshal(schema["properties"], &properties) != nil || properties == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "MCP tool schema properties are invalid")
		}
		properties[cloudDSHPlanStepIDArgumentName] = json.RawMessage(`{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$","description":"ID of the current persisted plan step this operation performs."}`)
		encodedRevision, err := cloudDSHPlanRevisionSchema(planRevision, fixed)
		if err != nil {
			return nil, fmt.Errorf("encode MCP tool plan revision schema: %w", err)
		}
		properties[cloudDSHPlanRevisionArgumentName] = encodedRevision
		encodedProperties, err := json.Marshal(properties)
		if err != nil {
			return nil, fmt.Errorf("encode MCP tool plan metadata schema: %w", err)
		}
		schema["properties"] = encodedProperties
		var required []string
		if rawRequired, exists := schema["required"]; exists && json.Unmarshal(rawRequired, &required) != nil {
			return nil, domain.NewError(domain.CodeInvalidState, "MCP tool schema required fields are invalid")
		}
		hasRequired := make(map[string]bool, len(required))
		for _, name := range required {
			hasRequired[name] = true
		}
		for _, reserved := range []string{cloudDSHPlanStepIDArgumentName, cloudDSHPlanRevisionArgumentName} {
			if !fixed && !hasRequired[reserved] {
				required = append(required, reserved)
				hasRequired[reserved] = true
			}
		}
		encodedRequired, err := json.Marshal(required)
		if err != nil {
			return nil, fmt.Errorf("encode MCP tool plan metadata required fields: %w", err)
		}
		schema["required"] = encodedRequired
		encodedSchema, err := json.Marshal(schema)
		if err != nil {
			return nil, fmt.Errorf("encode MCP tool plan metadata schema: %w", err)
		}
		definitions[index].Parameters = encodedSchema
		definitions[index].Description = appendCloudDSHPlanStepDescription(definitions[index].Description,
			" Include morde_plan_step_id for the current plan step that owns this operation and copy morde_plan_revision exactly from the current plan.")
	}
	return definitions, nil
}

func addPlanStepArgumentToDirectReadTools(definitions []AgentToolDefinition, planRevision int64, stable ...bool) ([]AgentToolDefinition, error) {
	fixed := len(stable) == 1 && stable[0]
	if planRevision < 1 && !fixed {
		return nil, domain.NewError(domain.CodeInvalidState, "direct read tool plan revision is invalid")
	}
	for index := range definitions {
		if !cloudDSHPlanStepReadTool(definitions[index].Name) {
			continue
		}
		var schema map[string]json.RawMessage
		if json.Unmarshal(definitions[index].Parameters, &schema) != nil || schema == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "direct read tool schema is invalid")
		}
		var properties map[string]json.RawMessage
		if json.Unmarshal(schema["properties"], &properties) != nil || properties == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "direct read tool schema properties are invalid")
		}
		properties[cloudDSHPlanStepIDArgumentName] = json.RawMessage(`{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$","description":"ID of the current persisted plan step this read supports."}`)
		revision, err := cloudDSHPlanRevisionSchema(planRevision, fixed)
		if err != nil {
			return nil, fmt.Errorf("encode direct read plan revision schema: %w", err)
		}
		properties[cloudDSHPlanRevisionArgumentName] = revision
		encodedProperties, err := json.Marshal(properties)
		if err != nil {
			return nil, fmt.Errorf("encode direct read plan metadata schema: %w", err)
		}
		schema["properties"] = encodedProperties
		var required []string
		if rawRequired, exists := schema["required"]; exists && json.Unmarshal(rawRequired, &required) != nil {
			return nil, domain.NewError(domain.CodeInvalidState, "direct read tool schema required fields are invalid")
		}
		for _, name := range []string{cloudDSHPlanStepIDArgumentName, cloudDSHPlanRevisionArgumentName} {
			found := false
			for _, existing := range required {
				found = found || existing == name
			}
			if !fixed && !found {
				required = append(required, name)
			}
		}
		encodedRequired, err := json.Marshal(required)
		if err != nil {
			return nil, fmt.Errorf("encode direct read plan metadata required fields: %w", err)
		}
		schema["required"] = encodedRequired
		encodedSchema, err := json.Marshal(schema)
		if err != nil {
			return nil, fmt.Errorf("encode direct read tool schema: %w", err)
		}
		definitions[index].Parameters = encodedSchema
		definitions[index].Description = appendCloudDSHPlanStepDescription(definitions[index].Description,
			" Include morde_plan_step_id for the current persisted plan step that owns this read and copy morde_plan_revision exactly from the current plan.")
	}
	return definitions, nil
}

func cloudDSHPlanStepReadTool(name string) bool {
	switch name {
	case cloudDSHSkillReadToolName, cloudDSHTaskAttachmentReadToolName,
		cloudDSHConversationHistorySearchToolName, cloudDSHRecentHistorySummaryToolName,
		cloudDSHCurrentHistorySearchToolName, cloudDSHCurrentMessageReadToolName, cloudDSHCurrentMessageSearchToolName,
		cloudDSHWorkspaceListToolName, cloudDSHWorkspaceReadToolName, cloudDSHWorkspaceReadRangeToolName, cloudDSHWorkspaceSearchToolName,
		cloudDSHImpactMapToolName, cloudDSHGoalListToolName, cloudDSHScheduleListToolName, cloudDSHScheduleRunsToolName:
		return true
	}
	if !strings.HasPrefix(name, "morde_hub_") {
		return false
	}
	tool, _, _, ok := parseHubTaskToolName(name)
	if !ok {
		return false
	}
	switch tool.action {
	case hub.ActionScreenshot, hub.ActionFiles, hub.ActionFileGet, hub.ActionFileFetch:
		return true
	default:
		return false
	}
}

func cloudDSHPlanStepOperationTool(name string) bool {
	tool, _, _, ok := parseHubTaskToolName(name)
	return ok && tool.action == hub.ActionCommand
}

func addPlanStepArgumentToHubOperationTools(definitions []AgentToolDefinition, planRevision int64, stable ...bool) ([]AgentToolDefinition, error) {
	fixed := len(stable) == 1 && stable[0]
	if planRevision < 1 && !fixed {
		return nil, domain.NewError(domain.CodeInvalidState, "Hub operation tool plan revision is invalid")
	}
	for index := range definitions {
		if !cloudDSHPlanStepOperationTool(definitions[index].Name) {
			continue
		}
		var schema map[string]json.RawMessage
		if json.Unmarshal(definitions[index].Parameters, &schema) != nil || schema == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "Hub operation tool schema is invalid")
		}
		var properties map[string]json.RawMessage
		if json.Unmarshal(schema["properties"], &properties) != nil || properties == nil {
			return nil, domain.NewError(domain.CodeInvalidState, "Hub operation tool schema properties are invalid")
		}
		properties[cloudDSHPlanStepIDArgumentName] = json.RawMessage(`{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$","description":"ID of the current persisted plan step this operation performs."}`)
		revision, err := cloudDSHPlanRevisionSchema(planRevision, fixed)
		if err != nil {
			return nil, fmt.Errorf("encode Hub operation plan revision schema: %w", err)
		}
		properties[cloudDSHPlanRevisionArgumentName] = revision
		encodedProperties, err := json.Marshal(properties)
		if err != nil {
			return nil, fmt.Errorf("encode Hub operation plan metadata schema: %w", err)
		}
		schema["properties"] = encodedProperties
		var required []string
		if rawRequired, exists := schema["required"]; exists && json.Unmarshal(rawRequired, &required) != nil {
			return nil, domain.NewError(domain.CodeInvalidState, "Hub operation tool required fields are invalid")
		}
		for _, name := range []string{cloudDSHPlanStepIDArgumentName, cloudDSHPlanRevisionArgumentName} {
			found := false
			for _, existing := range required {
				found = found || existing == name
			}
			if !fixed && !found {
				required = append(required, name)
			}
		}
		encodedRequired, err := json.Marshal(required)
		if err != nil {
			return nil, fmt.Errorf("encode Hub operation plan metadata required fields: %w", err)
		}
		schema["required"] = encodedRequired
		encodedSchema, err := json.Marshal(schema)
		if err != nil {
			return nil, fmt.Errorf("encode Hub operation tool schema: %w", err)
		}
		definitions[index].Parameters = encodedSchema
		definitions[index].Description = appendCloudDSHPlanStepDescription(definitions[index].Description,
			" Include morde_plan_step_id for the current persisted plan step that owns this command and copy morde_plan_revision exactly from the current plan.")
	}
	return definitions, nil
}

func cloudDSHPlanMCPTool(name string) bool {
	switch name {
	case cloudDSHMCPCallToolName, cloudDSHWebSearchToolName, cloudDSHWebReadToolName:
		return true
	default:
		return false
	}
}

func stripSelectedMCPBusinessPlanMetadata(raw string) (string, error) {
	arguments, err := validateAgentToolArguments(raw)
	if err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(arguments, &fields) != nil || fields == nil {
		return "", errors.New("selected MCP arguments must be an object")
	}
	nestedRaw, exists := fields["arguments"]
	if !exists {
		return string(arguments), nil
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(nestedRaw, &nested) != nil || nested == nil {
		return "", errors.New("selected MCP business arguments must be an object")
	}
	_, hasStepID := nested[cloudDSHPlanStepIDArgumentName]
	_, hasRevision := nested[cloudDSHPlanRevisionArgumentName]
	if !hasStepID && !hasRevision {
		return string(arguments), nil
	}
	delete(nested, cloudDSHPlanStepIDArgumentName)
	delete(nested, cloudDSHPlanRevisionArgumentName)
	nestedRaw, err = json.Marshal(nested)
	if err != nil {
		return "", err
	}
	fields["arguments"] = nestedRaw
	encoded, err := json.Marshal(fields)
	if err != nil || !validAgentJSONObject(encoded, maxAgentToolArgsBytes) {
		return "", errors.New("selected MCP arguments are invalid")
	}
	return string(encoded), nil
}

func validateCloudDSHPlanStepSelection(details TaskDetails, metadata cloudDSHPlanStepArguments, operationKind string) (int64, error) {
	if details.Plan == nil {
		if metadata.HasStepID {
			return 0, domain.NewError(domain.CodeConflict, "task plan changed before "+operationKind+" admission")
		}
		return 0, nil
	}
	if details.Task.CurrentRevision == nil || details.Plan.TaskRevision != *details.Task.CurrentRevision || details.Plan.Revision < 1 {
		return 0, domain.NewError(domain.CodeConflict, "current task plan is stale")
	}
	if !metadata.HasStepID || metadata.PlanRevision != details.Plan.Revision {
		return 0, domain.NewError(domain.CodeConflict, "current plan step metadata is missing or stale")
	}
	for _, step := range details.Plan.Steps {
		if step.ID == metadata.StepID {
			return metadata.PlanRevision, nil
		}
	}
	return 0, domain.NewError(domain.CodeConflict, operationKind+" references an unknown plan step")
}

func cloudDSHVerificationCheckForCall(details TaskDetails, metadata cloudDSHPlanStepArguments, call ModelToolCall) (*task.PlanVerificationCheck, error) {
	if details.Plan == nil || !metadata.HasStepID {
		return nil, nil
	}
	var selected *task.PlanStep
	for index := range details.Plan.Steps {
		if details.Plan.Steps[index].ID == metadata.StepID {
			selected = &details.Plan.Steps[index]
			break
		}
	}
	if selected == nil || selected.VerificationCheck == nil {
		return nil, nil
	}
	check := selected.VerificationCheck
	if call.Name != runtimeToolShellExec || !validTaskPlanVerificationCommand(*check) ||
		!task.ValidPlanVerificationWorkingDirectory(check.WorkingDirectory) ||
		!domain.ValidWorkspaceID(details.Task.WorkspaceID) || details.Task.WorkspaceCheckpointRevision == nil {
		return nil, domain.NewError(domain.CodeConflict, "verification check selection is incomplete")
	}
	var arguments map[string]json.RawMessage
	if decodeStrictRuntimeResult([]byte(call.Arguments), &arguments) != nil {
		return nil, domain.InvalidArgument("tool_call.arguments", "verification check arguments are invalid")
	}
	_, _, projectGate := projectGatePlanScope(check)
	for name := range arguments {
		if name != "workspace_id" && name != "command" && name != "cwd" && (name != "timeout" || !projectGate) {
			return nil, domain.InvalidArgument("tool_call.arguments", "verification check arguments are invalid")
		}
	}
	var shellArguments struct {
		WorkspaceID string `json:"workspace_id"`
		Command     string `json:"command"`
		CWD         string `json:"cwd"`
		Timeout     *int64 `json:"timeout,omitempty"`
	}
	if decodeStrictRuntimeResult([]byte(call.Arguments), &shellArguments) != nil ||
		shellArguments.WorkspaceID != details.Task.WorkspaceID || shellArguments.Command != check.Command ||
		(shellArguments.Timeout != nil && (*shellArguments.Timeout < 1 || *shellArguments.Timeout > 300)) {
		return nil, domain.NewError(domain.CodeConflict, "verification check command does not match the current plan")
	}
	_, hasCWD := arguments["cwd"]
	if check.WorkingDirectory == "" || check.WorkingDirectory == "." {
		if hasCWD {
			return nil, domain.NewError(domain.CodeConflict, "verification check must use the Task Workspace root")
		}
	} else {
		// Existing trusted Go test and baseline-pair runners are rooted at the
		// Workspace root. A subdirectory must not silently reuse those receipts.
		fields := strings.Fields(check.Command)
		if len(fields) >= 2 && fields[0] == "go" && fields[1] == "test" {
			return nil, domain.NewError(domain.CodeConflict, "Go test verification must use the Task Workspace root")
		}
		if !hasCWD || !validCloudDSHVerificationCWD(shellArguments.CWD, details.Task.WorkspaceID, check.WorkingDirectory) {
			return nil, domain.NewError(domain.CodeConflict, "verification check working directory does not match the current plan")
		}
	}
	copy := *check
	copy.CoveragePaths = append([]string(nil), check.CoveragePaths...)
	if check.RequirementSource != nil {
		source := *check.RequirementSource
		if source.WorkspaceRevision != nil {
			revision := *source.WorkspaceRevision
			source.WorkspaceRevision = &revision
		}
		copy.RequirementSource = &source
	}
	return &copy, nil
}

// The Runtime must also verify the prefix against its configured Workspace
// root; the broker can only check the canonical Workspace ID and plan suffix.
func validCloudDSHVerificationCWD(cwd, workspaceID, directory string) bool {
	if !path.IsAbs(cwd) || path.Clean(cwd) != cwd || strings.ContainsRune(cwd, '\\') ||
		!strings.HasSuffix(cwd, "/"+workspaceID+"/"+directory) {
		return false
	}
	for _, r := range cwd {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// Complete only commits a dsh result after the worker has confirmed its
// process tree stopped. Host tasks must also prove file writes through the
// operation ledger, Host runtime, and committed Morde Workspace.
type taskUserGateState struct {
	RequestID              string
	RequestVersion         int64
	WaitScope              string
	Status                 string
	Pending                bool
	ResolutionAcknowledged bool
}

func taskUserGateStates(details TaskDetails) []taskUserGateState {
	var gates []taskUserGateState
	if pending := details.PendingRequest; pending != nil {
		gates = append(gates, taskUserGateState{RequestID: pending.ID, RequestVersion: pending.Version,
			WaitScope: pending.WaitScope, Status: string(pending.Status), Pending: pending.Status == task.PendingRequestPending,
			ResolutionAcknowledged: pending.ResolutionAckAt != nil})
	}
	for _, clarification := range details.ClarificationRequests {
		gates = append(gates, taskUserGateState{RequestID: clarification.ID, RequestVersion: clarification.Version,
			WaitScope: clarification.WaitScope, Status: string(clarification.Status), Pending: clarification.Status == task.ClarificationPending,
			ResolutionAcknowledged: clarification.ResolutionAckAt != nil})
	}
	return gates
}

func (b *CloudDSHToolBroker) Complete(ctx context.Context, claimed task.Task, completion CloudDSHTaskCompletion) error {
	if ctx == nil || len(completion.CheckpointDigest) != 32 || completion.CheckpointThroughSequence < 0 ||
		len(completion.Inputs) > int(task.MaxToolCalls)*2 || len(completion.Result) > agentUserVisibleResultBytes ||
		(completion.StreamMessageID == "") != (completion.StreamTurnID == "") ||
		completion.StreamMessageID != "" && (!domain.ValidMessageID(completion.StreamMessageID) || !domain.ValidStepID(completion.StreamTurnID)) {
		return domain.InvalidArgument("dsh_completion", "cloud dsh completion evidence is invalid")
	}
	switch completion.OutcomeKind {
	case "", CloudDSHTaskOutcomeCompleted:
		if strings.TrimSpace(completion.FailureReason) != "" || len(completion.BlockedStepIDs) > 0 {
			return domain.InvalidArgument("dsh_completion", "failed or partial task outcome cannot be committed as completed")
		}
		report, isReport, reportErr := ParseCloudDSHTerminalOutcomeReport(completion.Result)
		if reportErr != nil {
			return reportErr
		}
		if isReport {
			if completion.OutcomeKind == CloudDSHTaskOutcomeCompleted {
				return domain.InvalidArgument("dsh_completion", "failed or partial terminal outcome report cannot be committed as completed")
			}
			completion.OutcomeKind = report.Outcome
			completion.FailureReason = report.FailureReason
			completion.Result = report.Summary
			completion.CompletedStepIDs = report.CompletedStepIDs
			completion.BlockedStepIDs = report.BlockedStepIDs
			completion.StreamMessageID, completion.StreamTurnID = "", ""
		}
	case CloudDSHTaskOutcomePartial, CloudDSHTaskOutcomeFailed:
		completion.FailureReason = strings.TrimSpace(completion.FailureReason)
		if completion.FailureReason == "" || len(completion.FailureReason) > cloudDSHTerminalFailureReasonMaxLen || !validUTF8(completion.FailureReason) {
			return domain.InvalidArgument("dsh_completion.failure_reason", "failed or partial task outcome requires a valid failure_reason")
		}
		if strings.TrimSpace(completion.Result) == "" || !validUTF8(completion.Result) {
			return domain.InvalidArgument("dsh_completion.result", "failed or partial task outcome requires a user-visible summary")
		}
		completedIDs, err := normalizeCloudDSHTerminalOutcomeIDs(completion.CompletedStepIDs, false)
		if err != nil {
			return err
		}
		blockedIDs, err := normalizeCloudDSHTerminalOutcomeIDs(completion.BlockedStepIDs, false)
		if err != nil {
			return err
		}
		completedSet := make(map[string]struct{}, len(completedIDs))
		for _, id := range completedIDs {
			completedSet[id] = struct{}{}
		}
		for _, id := range blockedIDs {
			if _, overlap := completedSet[id]; overlap {
				return domain.InvalidArgument("dsh_completion.blocked_step_ids", "step cannot be both completed and blocked")
			}
		}
		completion.CompletedStepIDs = completedIDs
		completion.BlockedStepIDs = blockedIDs
		completion.ValidationClaims = nil
	default:
		return domain.InvalidArgument("dsh_completion.outcome_kind", "cloud dsh completion outcome_kind is invalid")
	}
	if len(completion.ValidationClaims) > 0 && ValidateTaskResultClaims(completion.Result, completion.ValidationClaims) != nil {
		completion.ValidationClaims = nil
	}
	inputBytes := len(completion.Result)
	for _, input := range completion.Inputs {
		inputBytes += len(input.Arguments) + len(input.Output) + len(input.CallID) + len(input.Name) + len(input.Type)
		if inputBytes > 12<<20 {
			return domain.InvalidArgument("dsh_completion", "cloud dsh completion evidence exceeds its limit")
		}
	}
	claimed, _, _, err := b.refreshDeferredTask(ctx, claimed)
	if err != nil {
		return err
	}
	details, err := b.currentTaskDetails(ctx, claimed)
	if err != nil {
		return err
	}
	current := details.Task
	completionFence := &TaskAgentCompletionFence{
		AgentSessionID: completion.AgentSessionID, AgentInstanceID: completion.AgentInstanceID,
		AgentGeneration: completion.AgentGeneration, AuthorizationVersion: completion.AuthorizationVersion,
		CheckpointThroughSequence: completion.CheckpointThroughSequence,
		CheckpointDigest:          append([]byte(nil), completion.CheckpointDigest...),
	}
	if current.Status != task.StatusRunning || current.ExecutionLocation != "server" ||
		current.AgentInstanceID != completion.AgentInstanceID || current.AgentGeneration != completion.AgentGeneration ||
		current.Authorization.Version != completion.AuthorizationVersion || current.AgentSessionID != completion.AgentSessionID ||
		current.AgentSessionID == "" {
		return domain.NewError(domain.CodeInvalidState, "cloud dsh completion checkpoint changed")
	}
	for _, gate := range taskUserGateStates(details) {
		if gate.WaitScope != "step" || gate.Status == "cancelled" {
			continue
		}
		if gate.Pending {
			parker, ok := b.store.(interface {
				ParkTaskForPendingGate(context.Context, task.Task, string, int64) error
			})
			if !ok {
				return ErrTaskCompletionPending
			}
			if err := parker.ParkTaskForPendingGate(ctx, current, gate.RequestID, gate.RequestVersion); err != nil {
				return err
			}
			return ErrTaskUserGateParked
		}
		if !gate.ResolutionAcknowledged {
			// The decision is durable but its same-session followup is not yet
			// checkpointed. Let lease recovery deliver it before finalization.
			return ErrTaskCompletionPending
		}
	}
	if cloudDSHTaskPlanRequirementRebasePending(details) {
		if previous := details.PreviousRevisionPlan; previous != nil && previous.RequirementManifest == nil &&
			current.CheckpointThroughSequence == completion.CheckpointThroughSequence && bytes.Equal(current.CheckpointDigest, completion.CheckpointDigest) {
			reason := task.WaitingReasonLegacyRequirementsUnresolved
			step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepUnknown,
				"核对原有要求", TaskTerminalDeliveryWaitingExplanation(reason))
			if err != nil {
				return err
			}
			return b.pauseCompletion(ctx, current, step, reason, step.Summary)
		}
		// A current requirement change can still have a real user decision pending.
		return ErrTaskCompletionPending
	}
	// The persisted intent comes from the task's routing or submission
	// contract. A missing or invalid value cannot be reconstructed safely
	// from the user's prose at completion time.
	if !current.FileDeliveryIntent.Valid() {
		return domain.NewError(domain.CodeInvalidState, "task file delivery intent is unavailable")
	}
	if current.CheckpointThroughSequence != completion.CheckpointThroughSequence || !bytes.Equal(current.CheckpointDigest, completion.CheckpointDigest) {
		// Minimal-diff recheck (E06): a stale completion still may not
		// deliver files changed outside the fix plan allow set.
		if evidence, evidenceErr := agentFileWriteEvidence(completion.Inputs); evidenceErr == nil {
			if violations := minimalDiffOutOfScopeFiles(details.Plan, agentFileEvidencePaths(evidence)); len(violations) > 0 {
				step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepUnknown,
					"核对改动范围", "")
				if err != nil {
					return err
				}
				return b.pauseCompletion(ctx, current, step, "minimal_diff_violation", cloudDSHUnverifiedMinimalDiffSummary)
			}
		}
		step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "result", task.StepSucceeded,
			"Complete cloud task", "The cloud dsh completion checkpoint changed before result commit.")
		if err != nil {
			return err
		}
		useCloudDSHStreamResultStep(&step, details, completion)
		return b.pauseCompletion(ctx, current, step, "output_verification_pending",
			"The completion belongs to an older DSH checkpoint. Resume from the current checkpoint before delivering a result.")
	}
	if completion.OutcomeKind == CloudDSHTaskOutcomePartial || completion.OutcomeKind == CloudDSHTaskOutcomeFailed {
		return b.completeFailureOrPartialOutcome(ctx, details, completion, completionFence)
	}
	fileIntent := current.FileDeliveryIntent
	if current.HostID == "" {
		if cloudDSHHasHostToolHistory(completion.Inputs) {
			return domain.NewError(domain.CodeInvalidState, "hostless dsh task contains computer tool history")
		}
		verifiedArtifacts, candidateReceipt, changedPaths, err := b.verifyHostlessWorkspaceToolHistory(ctx, current, completion.Inputs)
		if err != nil {
			return err
		}
		workspaceWrite := candidateReceipt != nil || len(verifiedArtifacts) > 0
		// The successful Workspace history includes deletions, which have no artifact.
		if violations := minimalDiffOutOfScopeFiles(details.Plan, changedPaths); len(violations) > 0 {
			step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepUnknown,
				"核对改动范围", "")
			if err != nil {
				return err
			}
			return b.pauseCompletion(ctx, current, step, "minimal_diff_violation", cloudDSHMinimalDiffSummary(violations))
		}
		if fileIntent != task.FileDeliveryNone && !workspaceWrite {
			return b.pauseForFileDelivery(ctx, current, details, fileIntent, current.WorkspaceID != "")
		}
		if !workspaceWrite && HasUnverifiedFileDeliveryClaim(completion.Result) {
			return b.pauseForUnverifiedFileClaim(ctx, current, details)
		}
		step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "result", task.StepSucceeded,
			"Complete cloud task", "The cloud dsh session completed and its process tree stopped.")
		if err != nil {
			return err
		}
		useCloudDSHStreamResultStep(&step, details, completion)
		artifacts, err := prepareCloudDSHVerifiedArtifacts(details, step, verifiedArtifacts)
		if err != nil {
			return err
		}
		return b.completeWithRecordCapture(ctx, current, step, current.Usage, completion.Result, completion.ValidationClaims,
			cloudDSHWorkspaceCompletionDetail(current, candidateReceipt, workspaceWrite, ""), "", "", artifacts, completionFence)
	}

	evidence, evidenceErr := agentFileWriteEvidence(completion.Inputs)
	if evidenceErr == nil && !cloudDSHHasUnverifiedFileWrite(completion.Inputs, evidence) && len(evidence) == 0 {
		if fileIntent != task.FileDeliveryNone && fileIntent != task.FileDeliveryRequired {
			return b.pauseForFileDelivery(ctx, current, details, fileIntent, current.WorkspaceID != "")
		}
		if fileIntent != task.FileDeliveryRequired && HasUnverifiedFileDeliveryClaim(completion.Result) {
			return b.pauseForUnverifiedFileClaim(ctx, current, details)
		}
		if fileIntent != task.FileDeliveryRequired {
			if details.ScheduleObservation != nil && identity.Kind(current.Authorization.Kind) == identity.KindScheduleTask {
				return b.completeScheduledFieldObservation(ctx, details, completion, completionFence)
			}
			step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "result", task.StepSucceeded,
				"Complete cloud task", "The cloud dsh session completed without producing a Workspace file.")
			if err != nil {
				return err
			}
			useCloudDSHStreamResultStep(&step, details, completion)
			// A result without file writes still reaches the independent review;
			// missing typed checks remain pending instead of adding a blanket gate.
			if paused, err := b.pauseForTestGate(ctx, current, step, details); err != nil {
				return err
			} else if paused {
				return nil
			}
			return b.completeWithRecordCapture(ctx, current, step, current.Usage, completion.Result, completion.ValidationClaims,
				map[string]any{"source": "cloud_dsh"}, "", "", nil, completionFence)
		}
	}
	step, err := cloudDSHCompletionVerificationStep(current, details.Steps)
	if err != nil {
		return err
	}
	if err := b.commitProgress(ctx, current, step, current.Usage, task.StatusRunning, "", "task.step", map[string]any{
		"phase": "verify", "source": "cloud_dsh",
	}); err != nil {
		return err
	}
	// Minimal-diff recheck (E06): the evidence summarizes every file this
	// task wrote, including files written before the fix plan was submitted,
	// so a plan that does not list them cannot smuggle them into delivery.
	if evidenceErr == nil {
		if violations := minimalDiffOutOfScopeFiles(details.Plan, agentFileEvidencePaths(evidence)); len(violations) > 0 {
			return b.pauseCompletion(ctx, current, step, "minimal_diff_violation", cloudDSHUnverifiedMinimalDiffSummary)
		}
	}
	// Keep the compatibility hook here, but do not block result delivery on
	// historical E07 stamps. H07 independently evaluates durable typed checks
	// and leaves missing verification evidence pending.
	if paused, err := b.pauseForTestGate(ctx, current, step, details); err != nil {
		return err
	} else if paused {
		return nil
	}
	if evidenceErr != nil || cloudDSHHasUnverifiedFileWrite(completion.Inputs, evidence) ||
		(len(evidence) == 0 && fileIntent != task.FileDeliveryRequired) {
		return b.pauseCompletion(ctx, current, step, "output_verification_pending", "The task output has no verifiable successful Workspace file write.")
	}
	fence, err := b.runtime.readFence(ctx, current, nil)
	if err != nil {
		return b.pauseCompletion(ctx, current, step, "output_verification_pending", "Host authorization or control changed before output verification.")
	}
	var verification AgentVerificationResult
	var verifyErr error
	if len(evidence) == 0 {
		verification, verifyErr = b.runtime.VerifyTaskWorkspaceOutput(ctx, current, step.ID, completion.Inputs, fence)
	} else {
		verification, verifyErr = b.runtime.Verify(ctx, AgentVerificationRequest{
			Task: current, StepID: step.ID, Claim: completion.Result, Evidence: evidence, Fence: fence,
		})
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var pendingInput *TaskInputPendingError
	if errors.As(verifyErr, &pendingInput) {
		return verifyErr
	}
	if verifyErr == nil && verification.Status == AgentVerifyUnknown && verification.WaitingReason == "workspace_input_changed" &&
		len(verification.Artifacts) == 0 {
		_, err := b.pauseForWorkspaceInputChange(ctx, current, step, current.Usage, "file.verify")
		return err
	}
	if verifyErr == nil && verification.Status == AgentVerifyUnknown && verification.WaitingReason == "minimal_diff_violation" {
		return b.pauseCompletion(ctx, current, step, "minimal_diff_violation", safeStepSummary(verification.Summary, "实际改动超出了计划范围，已暂停交付。"))
	}
	if verifyErr == nil && len(evidence) == 0 && verification.Status == AgentNotVerified {
		return b.pauseCompletion(ctx, current, step, "file_delivery_required",
			safeStepSummary(verification.Summary, "No new or modified Host Workspace file was produced for delivery."))
	}
	if verifyErr != nil || verification.Status != AgentVerified || validateAgentVerificationArtifacts(verification) != nil ||
		(len(verification.Artifacts) == 0 && verification.WorkspaceReceipt == nil) {
		return b.pauseCompletion(ctx, current, step, "output_verification_pending",
			safeStepSummary(verification.Summary, "Host or committed Workspace could not verify the task output."))
	}
	artifacts, err := prepareCloudDSHVerifiedArtifacts(details, step, verification.Artifacts)
	if err != nil {
		return err
	}
	step.Status = task.StepSucceeded
	step.Summary = safeStepSummary(verification.Summary, "Host and committed Workspace verified the task output.")
	return b.completeWithRecordCapture(ctx, current, step, current.Usage, completion.Result, completion.ValidationClaims,
		cloudDSHWorkspaceCompletionDetail(current, verification.WorkspaceReceipt, true, verification.Summary), "", "", artifacts, completionFence)
}

// TaskUnfixedWorkspaceCandidateSummary is the safe notice for an unproven final candidate.
const TaskUnfixedWorkspaceCandidateSummary = "文件已保存，但尚不能确认它们属于本次任务的最终交付版本。"

const (
	cloudDSHMinimalDiffBase              = "实际改动超出了计划范围，已暂停交付。"
	cloudDSHMinimalDiffPathsPrefix       = cloudDSHMinimalDiffBase + "涉及文件："
	cloudDSHUnverifiedMinimalDiffSummary = "文件操作记录超出了计划范围，已暂停交付。"
	cloudDSHMinimalDiffMaxRunes          = 120
)

func cloudDSHMinimalDiffSummary(paths []string) string {
	if len(paths) == 0 {
		return cloudDSHMinimalDiffBase
	}
	for _, path := range paths {
		if workspace.ValidateRelativePath(path) != nil || strings.TrimSpace(path) != path || strings.ContainsRune(path, '、') ||
			strings.ContainsFunc(path, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
			return cloudDSHMinimalDiffBase
		}
	}
	summary := cloudDSHMinimalDiffPathsPrefix + strings.Join(paths, "、")
	if utf8.RuneCountInString(summary) > cloudDSHMinimalDiffMaxRunes {
		return cloudDSHMinimalDiffBase
	}
	return summary
}

func cloudDSHWorkspaceCompletionDetail(current task.Task, receipt *TaskWorkspacePublishReceipt, hasWorkspaceOutput bool, summary string) map[string]any {
	detail := map[string]any{"source": "cloud_dsh"}
	if summary != "" {
		detail["verification"] = summary
	}
	if !hasWorkspaceOutput {
		return detail
	}
	detail["workspace_candidate_state"] = "unfixed"
	if receipt == nil || receipt.State != TaskWorkspacePublishSucceeded || receipt.WorkspaceID != current.WorkspaceID ||
		current.CurrentRevision == nil || current.InputRevision == nil || len(current.ContextDigest) != sha256.Size ||
		receipt.BaseRevision < *current.InputRevision ||
		receipt.PublishedRevision <= receipt.BaseRevision || !validSyncDigest(receipt.ManifestSHA256) {
		return detail
	}
	detail["workspace_candidate_state"] = "fixed"
	detail["workspace_candidate"] = map[string]any{
		"task_revision": *current.CurrentRevision, "agent_generation": current.AgentGeneration,
		"workspace_id": receipt.WorkspaceID, "input_revision": *current.InputRevision,
		"input_manifest_sha256": hex.EncodeToString(current.ContextDigest), "base_revision": receipt.BaseRevision,
		"workspace_revision": receipt.PublishedRevision, "manifest_sha256": receipt.ManifestSHA256,
	}
	return detail
}

// Reuse the verifier's operation journal on retry. The observation is bound to
// the persisted run, not to model-supplied evidence or a new tool invocation.
func (b *CloudDSHToolBroker) completeScheduledFieldObservation(ctx context.Context, details TaskDetails, completion CloudDSHTaskCompletion,
	completionFence *TaskAgentCompletionFence) error {
	const title = "Verify scheduled field observation"
	current := details.Task
	var step task.Step
	for _, candidate := range details.Steps {
		if candidate.Kind == "verification" && candidate.Status == task.StepRunning &&
			candidate.Title == title && candidate.Sequence > step.Sequence {
			step = candidate
		}
	}
	if step.ID == "" {
		var err error
		step, err = newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepRunning,
			title, "Checking the scheduled field using the authorized Host.")
		if err != nil {
			return err
		}
		if err := b.commitProgress(ctx, current, step, current.Usage, task.StatusRunning, "", "task.step", map[string]any{
			"phase": "verify", "source": "cloud_dsh",
		}); err != nil {
			return err
		}
	}
	if paused, err := b.pauseForTestGate(ctx, current, step, details); err != nil || paused {
		return err
	}
	fingerprint, isoDate := "", ""
	step.Status = task.StepUnknown
	step.Summary = "The scheduled field could not be independently verified."
	fence, err := b.runtime.readFence(ctx, current, nil)
	if err == nil {
		verification, verifyErr := b.runtime.Verify(ctx, AgentVerificationRequest{
			Task: current, StepID: step.ID, ScheduleObservation: details.ScheduleObservation, Fence: fence,
		})
		if verifyErr == nil {
			step.Summary = safeStepSummary(verification.Summary, step.Summary)
		}
		if verifyErr == nil && verification.Status == AgentVerified && validAgentObservationFingerprint(verification.ObservationFingerprint) {
			fingerprint, isoDate = verification.ObservationFingerprint, verification.ObservationISODate
			step.Status = task.StepSucceeded
			step.Summary = "The scheduled field was independently verified."
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.completeWithRecordCapture(ctx, current, step, current.Usage, completion.Result, completion.ValidationClaims,
		map[string]any{"source": "cloud_dsh"}, fingerprint, isoDate, nil, completionFence)
}

func (b *CloudDSHToolBroker) pauseForUnverifiedFileClaim(ctx context.Context, current task.Task, details TaskDetails) error {
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepUnknown,
		"核验文件交付", "没有可验证的文件产物，无法确认文件已保存。")
	if err != nil {
		return err
	}
	return b.pauseCompletion(ctx, current, step, "output_verification_pending", step.Summary)
}

// The final Task result may reuse a stream only when the current snapshot
// belongs to this exact message and revision and is a prefix of the verified
// checkpointed result. The store repeats the turn/identity check at commit.
func useCloudDSHStreamResultStep(step *task.Step, details TaskDetails, completion CloudDSHTaskCompletion) {
	snapshot := details.AssistantMessage
	if completion.StreamMessageID == "" || completion.StreamTurnID == "" || snapshot == nil ||
		snapshot.Message.ID != completion.StreamMessageID || snapshot.Message.Content == "" ||
		(snapshot.Status != AssistantMessageStreaming && snapshot.Status != AssistantMessageInterrupted) ||
		details.Task.CurrentRevision == nil || snapshot.TaskRevision == nil ||
		*details.Task.CurrentRevision != *snapshot.TaskRevision || !strings.HasPrefix(completion.Result, snapshot.Message.Content) {
		return
	}
	step.ID = completion.StreamTurnID
}

func prepareCloudDSHVerifiedArtifacts(details TaskDetails, step task.Step, verifiedArtifacts []AgentVerifiedArtifact) ([]task.Artifact, error) {
	if len(verifiedArtifacts) == 0 {
		return nil, nil
	}
	current := details.Task
	if len(verifiedArtifacts) > maxAgentVerifiedArtifacts || step.TaskID != current.ID || !domain.ValidStepID(step.ID) {
		return nil, domain.NewError(domain.CodeInvalidArgument, "verified artifact metadata is invalid")
	}
	prepared := make([]task.Artifact, 0, len(verifiedArtifacts))
	for _, verified := range verifiedArtifacts {
		if err := validateAgentVerificationArtifacts(AgentVerificationResult{Status: AgentVerified, Artifacts: []AgentVerifiedArtifact{verified}}); err != nil {
			return nil, domain.NewError(domain.CodeInvalidArgument, "verified artifact metadata is invalid")
		}
		if verified.WorkspaceID != current.WorkspaceID {
			return nil, domain.NewError(domain.CodeInvalidState, "verified artifact is outside the task workspace")
		}
		var existing *task.Artifact
		for index := range details.Artifacts {
			candidate := &details.Artifacts[index]
			if candidate.TaskID == current.ID && (current.CurrentRevision == nil || candidate.TaskRevision == *current.CurrentRevision) &&
				candidate.BatchItemID == "" && candidate.BatchAttempt == 0 && candidate.Path == verified.Path {
				existing = candidate
				break
			}
		}
		if existing != nil {
			if existing.Label != verified.Label || existing.MediaType != verified.MediaType || existing.WorkspaceID != verified.WorkspaceID ||
				existing.Revision != verified.Revision || existing.SizeBytes != verified.SizeBytes || existing.SHA256 != verified.SHA256 {
				return nil, domain.NewError(domain.CodeInvalidState, "verified artifact metadata changed during recovery")
			}
			prepared = append(prepared, *existing)
			continue
		}
		artifactID, err := domain.NewArtifactID()
		if err != nil {
			return nil, err
		}
		prepared = append(prepared, task.Artifact{
			ID: artifactID, TaskID: current.ID, StepID: step.ID, SourceCallID: verified.SourceCallID, Label: verified.Label, Path: verified.Path,
			WorkspaceID: verified.WorkspaceID, Revision: verified.Revision, SizeBytes: verified.SizeBytes, SHA256: verified.SHA256,
			MediaType: verified.MediaType,
		})
	}
	return prepared, nil
}

func (b *CloudDSHToolBroker) completeWithRecordCapture(ctx context.Context, current task.Task, step task.Step,
	usage task.Usage, result string, validationClaims []TaskResultClaim, detail any, observationFingerprint, observationISODate string,
	artifacts []task.Artifact, completionFence *TaskAgentCompletionFence) error {
	if len(result) > agentUserVisibleResultBytes || !validUTF8(result) {
		step.Status = task.StepFailed
		step.Summary = "The cloud task returned invalid text output."
		usage = taskUsageForCommit(usage)
		payload, err := agentStepEvent(step, usage, map[string]any{"error": "invalid_model_output"})
		if err != nil {
			return err
		}
		_, err = b.store.CommitTaskProgress(ctx, TaskProgress{
			TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			Status: task.StatusFailed, CurrentStep: step.ID, Result: "Task stopped: invalid_model_output", Usage: usage,
			Steps: []task.Step{step}, AgentCompletionFence: completionFence,
			Event: task.Event{TaskID: current.ID, Type: "task.result", Payload: payload},
		})
		return err
	}
	if fields, ok := detail.(map[string]any); ok {
		if state, _ := fields["workspace_candidate_state"].(string); state == "unfixed" {
			step.Summary = TaskUnfixedWorkspaceCandidateSummary
		}
	}
	usage = taskUsageForCommit(usage)
	payload, err := agentStepEvent(step, usage, detail)
	if err != nil {
		return err
	}
	progress := TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: step.ID, Result: result, Usage: usage,
		PublishResultMessage:   strings.TrimSpace(result) != "",
		ObservationFingerprint: observationFingerprint, ObservationISODate: observationISODate, Steps: []task.Step{step}, Artifacts: artifacts,
		ValidationClaims:     validationClaims,
		AgentCompletionFence: completionFence,
		Event:                task.Event{TaskID: current.ID, Type: "task.result", Payload: payload},
	}
	_, err = b.store.CommitTaskProgress(ctx, progress)
	if isOptionalTaskValidationEvidenceError(err) {
		progress.ValidationClaims = nil
		_, err = b.store.CommitTaskProgress(ctx, progress)
	}
	if err != nil {
		if domain.CodeOf(err) == domain.CodeWorkspaceConflict {
			_, pauseErr := b.pauseForWorkspaceInputChange(ctx, current, step, usage, "task.complete")
			return pauseErr
		}
		return err
	}
	b.captureCompletedTurn(ctx, current, result)
	return nil
}

func (b *CloudDSHToolBroker) completeFailureOrPartialOutcome(ctx context.Context, details TaskDetails,
	completion CloudDSHTaskCompletion, completionFence *TaskAgentCompletionFence) error {
	current := details.Task
	if completion.OutcomeKind != CloudDSHTaskOutcomePartial && completion.OutcomeKind != CloudDSHTaskOutcomeFailed {
		return domain.InvalidArgument("dsh_completion.outcome_kind", "terminal failure outcome kind is invalid")
	}
	failureReason := strings.TrimSpace(completion.FailureReason)
	if failureReason == "" || !validUTF8(failureReason) {
		return domain.InvalidArgument("dsh_completion.failure_reason", "terminal failure outcome requires a failure reason")
	}
	if len(completion.Result) > agentUserVisibleResultBytes || strings.TrimSpace(completion.Result) == "" || !validUTF8(completion.Result) {
		return domain.InvalidArgument("dsh_completion.result", "terminal failure outcome summary is invalid")
	}
	var artifacts []task.Artifact
	preservedArtifactIDs := make([]string, 0)
	seenArtifactIDs := make(map[string]struct{})
	addArtifactID := func(id string) {
		if id == "" {
			return
		}
		if _, exists := seenArtifactIDs[id]; exists {
			return
		}
		seenArtifactIDs[id] = struct{}{}
		preservedArtifactIDs = append(preservedArtifactIDs, id)
	}
	for _, existing := range details.Artifacts {
		addArtifactID(existing.ID)
	}
	stepTitle := "Publish failed task outcome"
	if completion.OutcomeKind == CloudDSHTaskOutcomePartial {
		stepTitle = "Publish partial task outcome"
	}
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "result", task.StepFailed,
		stepTitle, safeStepSummary(failureReason, "Task stopped before completing all steps."))
	if err != nil {
		return err
	}
	artifactsVerificationSkipped := false
	if current.HostID == "" {
		if cloudDSHHasHostToolHistory(completion.Inputs) {
			return domain.NewError(domain.CodeInvalidState, "hostless dsh task contains computer tool history")
		}
		verifiedArtifacts, _, changedPaths, verifyErr := b.verifyHostlessWorkspaceToolHistory(ctx, current, completion.Inputs)
		if verifyErr != nil {
			artifactsVerificationSkipped = true
		} else if len(minimalDiffOutOfScopeFiles(details.Plan, changedPaths)) == 0 && len(verifiedArtifacts) > 0 {
			prepared, prepErr := prepareCloudDSHVerifiedArtifacts(details, step, verifiedArtifacts)
			if prepErr != nil {
				return prepErr
			}
			artifacts = prepared
			for _, artifact := range artifacts {
				addArtifactID(artifact.ID)
			}
		} else if len(minimalDiffOutOfScopeFiles(details.Plan, changedPaths)) > 0 {
			artifactsVerificationSkipped = true
		}
	}
	preservedStepIDs := make([]string, 0)
	seenStepIDs := make(map[string]struct{})
	for _, existing := range details.Steps {
		if existing.Status == task.StepSucceeded && existing.ID != "" {
			if _, exists := seenStepIDs[existing.ID]; !exists {
				seenStepIDs[existing.ID] = struct{}{}
				preservedStepIDs = append(preservedStepIDs, existing.ID)
			}
		}
	}
	completedStepIDs := completion.CompletedStepIDs
	if completedStepIDs == nil {
		completedStepIDs = make([]string, 0)
	}
	blockedStepIDs := completion.BlockedStepIDs
	if blockedStepIDs == nil {
		blockedStepIDs = make([]string, 0)
	}
	detail := map[string]any{
		"source":                 "cloud_dsh",
		"outcome_kind":           string(completion.OutcomeKind),
		"failure_reason":         failureReason,
		"completed_step_ids":     completedStepIDs,
		"blocked_step_ids":       blockedStepIDs,
		"preserved_step_ids":     preservedStepIDs,
		"preserved_artifact_ids": preservedArtifactIDs,
	}
	if artifactsVerificationSkipped {
		detail["artifacts_verification_skipped"] = true
	}
	usage := taskUsageForCommit(current.Usage)
	payload, err := agentStepEvent(step, usage, detail)
	if err != nil {
		return err
	}
	_, err = b.store.CommitTaskProgress(ctx, TaskProgress{
		TaskID:               current.ID,
		LeaseOwner:           current.Lease.Owner,
		LeaseVersion:         current.Lease.Version,
		Status:               task.StatusFailed,
		CurrentStep:          step.ID,
		Result:               completion.Result,
		Usage:                usage,
		PublishResultMessage: true,
		Steps:                []task.Step{step},
		Artifacts:            artifacts,
		AgentCompletionFence: completionFence,
		Event:                task.Event{TaskID: current.ID, Type: "task.result", Payload: payload},
	})
	return err
}

func (b *CloudDSHToolBroker) captureCompletedTurn(ctx context.Context, current task.Task, result string) {
	if b.recordCapture == nil {
		return
	}
	kind := identity.Kind(current.Authorization.Kind)
	if kind != identity.KindSession && kind != identity.KindClient {
		return
	}
	principal := identity.Principal{
		UserID: current.OwnerID, Kind: kind, TokenID: current.Authorization.TokenID,
		ClientInstallationID: current.Authorization.ClientInstallationID,
	}
	payload, err := json.Marshal(struct {
		Objective string `json:"objective"`
		Result    string `json:"result"`
	}{Objective: current.Objective, Result: result})
	if err != nil {
		return
	}
	captureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	_, _ = b.recordCapture.Capture(captureCtx, principal, record.CaptureInput{
		Purpose: record.PurposeFullRecord, Kind: record.ItemTurn, TaskID: current.ID, Payload: payload,
	})
}

func cloudDSHCompletionVerificationStep(current task.Task, steps []task.Step) (task.Step, error) {
	var resumed task.Step
	for _, step := range steps {
		if step.Kind == "verification" && step.Status == task.StepRunning && step.Title == "Verify cloud task output" &&
			current.CurrentRevision != nil &&
			(step.TaskRevision != nil && *step.TaskRevision == *current.CurrentRevision ||
				step.TaskRevision == nil && *current.CurrentRevision == 0) &&
			step.Sequence > resumed.Sequence {
			resumed = step
		}
	}
	if resumed.ID != "" {
		if resumed.TaskRevision == nil {
			// An unbound legacy step can be attributed to the initial Task
			// revision only; later revisions cannot prove that attribution.
			revision := *current.CurrentRevision
			resumed.TaskRevision = &revision
		}
		return resumed, nil
	}
	step, err := newAgentStep(current.ID, maxStepSequence(steps)+1, "verification", task.StepRunning,
		"Verify cloud task output", "Checking successful file writes against the Host and committed Workspace.")
	if err == nil && current.CurrentRevision != nil {
		revision := *current.CurrentRevision
		step.TaskRevision = &revision
	}
	return step, err
}

func (b *CloudDSHToolBroker) pauseForFileDelivery(ctx context.Context, current task.Task, details TaskDetails, intent task.FileDeliveryIntent, hasWorkspace bool) error {
	if intent == task.FileDeliveryUnclear {
		version := nextClarificationVersion(details.ClarificationRequests)
		if version < 1 {
			return domain.NewError(domain.CodeInvalidState, "clarification version is exhausted")
		}
		initialSteps, request, err := newFileDeliveryIntentClarification(current.ID, hasWorkspace, maxStepSequence(details.Steps), version)
		if err != nil {
			return err
		}
		for index := range initialSteps {
			initialSteps[index].TaskRevision = current.CurrentRevision
		}
		clarificationStep := initialSteps[1]
		usage := cloneTaskUsage(current.Usage)
		payload, err := agentStepEvent(clarificationStep, usage, map[string]any{
			"clarification_id": request.ID, "clarification_version": request.Version,
			"call_id": request.CallID, "source": "cloud_dsh",
		})
		if err != nil {
			return err
		}
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
		defer cancel()
		_, err = b.store.CommitTaskProgress(persistCtx, TaskProgress{
			TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			Status: task.StatusWaitingUser, CurrentStep: clarificationStep.ID, Result: current.Result,
			WaitingReason: "clarification_required", Usage: usage, Steps: initialSteps,
			Event:                task.Event{TaskID: current.ID, Type: "task.waiting_user", Payload: payload},
			ClarificationRequest: request,
		})
		return err
	}
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepRunning,
		"Check requested file delivery", "")
	if err != nil {
		return err
	}
	summary := "The task requests a file deliverable, but no verified Workspace file was produced."
	if !hasWorkspace {
		summary = "The task requests a file deliverable, but no Host Workspace is available to store it."
	}
	return b.pauseCompletion(ctx, current, step, "file_delivery_required", summary)
}

func cloudDSHHasUnverifiedFileWrite(inputs []ModelInput, evidence []AgentFileEvidence) bool {
	attempts := make(map[string]int)
	for _, input := range inputs {
		if input.Type == "function_call" && input.Name == runtimeToolFileWrite {
			attempts[input.CallID]++
		}
	}
	if len(attempts) == 0 {
		return len(evidence) != 0
	}
	callByOperation := make(map[string]string, len(attempts))
	for callID, count := range attempts {
		if callID == "" || count != 1 {
			return true
		}
		callByOperation[agentOperationKey(callID)] = callID
	}
	verified := make(map[string]struct{}, len(evidence))
	for _, item := range evidence {
		callID, exists := callByOperation[item.OperationKey]
		if !exists {
			return true
		}
		if _, duplicate := verified[callID]; duplicate {
			return true
		}
		verified[callID] = struct{}{}
	}
	return len(verified) != len(attempts)
}

func cloudDSHHasHostToolHistory(inputs []ModelInput) bool {
	for _, input := range inputs {
		if input.Type != "function_call" {
			continue
		}
		if input.Name == agentAskUserToolName || input.Name == cloudDSHSkillReadToolName || cloudDSHWorkspaceToolName(input.Name) ||
			strings.HasPrefix(input.Name, cloudDSHMCPToolPrefix) {
			continue
		}
		return true
	}
	return false
}

func cloudDSHToolStepForCall(steps []task.Step, current task.Task, call ModelToolCall) (task.Step, bool) {
	if current.CurrentRevision == nil || call.TaskFence == nil || call.TaskFence.AgentSessionID == "" {
		return task.Step{}, false
	}
	for index := len(steps) - 1; index >= 0; index-- {
		step := steps[index]
		if step.TaskID == current.ID && step.AgentSessionID == call.TaskFence.AgentSessionID &&
			step.TaskRevision != nil && *step.TaskRevision == *current.CurrentRevision &&
			step.ToolCallKey == call.CallID && step.ToolName == call.Name {
			return step, true
		}
	}
	return task.Step{}, false
}

func (b *CloudDSHToolBroker) pauseCompletion(ctx context.Context, current task.Task, step task.Step, reason, summary string) error {
	if reason == "minimal_diff_violation" {
		if current.CurrentRevision == nil || *current.CurrentRevision < 0 ||
			step.TaskRevision != nil && *step.TaskRevision != *current.CurrentRevision {
			return domain.NewError(domain.CodeInvalidState, "scope wait has no matching task revision")
		}
		revision := *current.CurrentRevision
		step.TaskRevision = &revision
	}
	step.Status, step.Summary = task.StepUnknown, summary
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	return b.commitProgress(persistCtx, current, step, current.Usage, task.StatusWaitingUser, reason, "task.waiting_user", map[string]any{
		"phase": "verify", "source": "cloud_dsh",
	})
}

// pauseForTestGate preserves the old completion hook while H07 is derived by
// the independent review from typed plan checks and durable execution receipts.
// Missing or failed checks are recorded as pending/FAIL validation facts; a
// blanket full-suite gate would hide those outcomes by preventing review.
func (b *CloudDSHToolBroker) pauseForTestGate(ctx context.Context, current task.Task, step task.Step, details TaskDetails) (bool, error) {
	return false, nil
}

func (b *CloudDSHToolBroker) Execute(ctx context.Context, claimed task.Task, call ModelToolCall) (AgentToolResult, error) {
	ctx = b.toolActivityContext(ctx, claimed, call)
	result, err := b.execute(ctx, claimed, call, false, nil)
	return mapTaskInputPendingResult(result, err)
}

// Reconcile handles a tool call reconstructed from a pinned dsh session. An
// existing operation is read from the same durable ledger without consuming
// another tool-call budget unit. A missing result may be run only when no
// operation exists; a checkpointed result must match a terminal ledger result.
func (b *CloudDSHToolBroker) Reconcile(ctx context.Context, claimed task.Task, call ModelToolCall, checkpointOutput *string) (AgentToolResult, error) {
	if result, handled, err := b.reconcileWorkspaceRangeFromPriorRevision(ctx, claimed, call, checkpointOutput); handled {
		return mapTaskInputPendingResult(result, err)
	}
	ctx = b.toolActivityContext(ctx, claimed, call)
	result, err := b.execute(ctx, claimed, call, true, checkpointOutput)
	return mapTaskInputPendingResult(result, err)
}

func mapTaskInputPendingResult(result AgentToolResult, err error) (AgentToolResult, error) {
	var pending *TaskInputPendingError
	if !errors.As(err, &pending) {
		return result, err
	}
	return AgentToolResult{Status: AgentToolSuperseded,
		SupersedingMessages: append([]AgentConversationMessage(nil), pending.PendingMessages...)}, nil
}

// designReviewOnlyToolAllowed is a fail-closed allowlist for the persisted
// design-review-only plan mode. Unknown and potentially mutating tools are
// refused; a shell call is allowed only when it exactly matches a current,
// typed test check in the plan.
func (b *CloudDSHToolBroker) designReviewOnlyToolAllowed(ctx context.Context, details TaskDetails, call ModelToolCall,
	metadata cloudDSHPlanStepArguments) bool {
	switch call.Name {
	case agentAskUserToolName, cloudDSHMCPDiscoverToolName, cloudDSHWebSearchToolName, cloudDSHWebReadToolName,
		cloudDSHTaskActivityToolName:
		return true
	case cloudDSHMCPCallToolName:
		return b.designReviewOnlyMCPCallAllowed(ctx, details.Task, call.Arguments)
	case runtimeToolShellExec:
		check, err := cloudDSHVerificationCheckForCall(details, metadata, call)
		return err == nil && check != nil && check.Kind == task.PlanVerificationCheckTest && validTaskPlanVerificationCommand(*check)
	}
	if cloudDSHPlanStepReadTool(call.Name) {
		return true
	}
	if tool, _, _, ok := parseHubTaskToolName(call.Name); ok {
		switch tool.action {
		case hub.ActionScreenshot, hub.ActionFiles, hub.ActionFileGet, hub.ActionFileFetch:
			return true
		default:
			return false
		}
	}
	if mapping, ok := runtimeToolMappingByName(call.Name); ok {
		return runtimeToolRisk(mapping.name, json.RawMessage(call.Arguments)) == runtimeToolRiskSafe
	}
	return false
}

// designReviewOnlyMCPCallAllowed permits only known GitHub read tools and the
// server's read-only Issue-baseline resolver. Arbitrary connector tools have
// no server-authored read/write classification, so they fail closed.
func (b *CloudDSHToolBroker) designReviewOnlyMCPCallAllowed(ctx context.Context, current task.Task, raw string) bool {
	if len(raw) == 0 || len(raw) > maxAgentToolArgsBytes || !validAgentJSONObject([]byte(raw), maxAgentToolArgsBytes) {
		return false
	}
	var request selectedMCPRequest
	if decodeStrictRuntimeResult([]byte(raw), &request) != nil || !domain.ValidMCPConnectorID(request.ConnectorID) ||
		request.ToolName == "" || len(request.ToolName) > 128 {
		return false
	}
	selections, selectionsOK := b.store.(TaskMCPSelectionStore)
	connectors, connectorsOK := b.store.(MCPConnectorStore)
	if !selectionsOK || !connectorsOK {
		return false
	}
	grant, err := selections.GrantSelectedTaskMCPConnector(ctx, current, request.ConnectorID)
	if err != nil || grant.TaskID != current.ID || grant.OwnerID != current.OwnerID || grant.ConnectorID != request.ConnectorID ||
		grant.RevokedAt != nil || grant.GrantVersion < 1 {
		return false
	}
	connector, err := connectors.GetMCPConnector(ctx, grant.ConnectorOwnerID, grant.ConnectorID)
	if err != nil || connector.ID != grant.ConnectorID || connector.OwnerID != grant.ConnectorOwnerID || !connector.Enabled ||
		connector.Revision != grant.ConnectorRevision || connector.CredentialVersion != grant.CredentialVersion {
		return false
	}
	if request.ToolName == cloudDSHMCPResolveIssueBaselineToolName {
		return connector.EndpointURL == githubMCPScopedEndpoint && connector.GitHubRepository != ""
	}
	if !isGitHubMCPRemoteEndpoint(connector.EndpointURL) || !isGitHubMCPReadOnlyTool(request.ToolName) ||
		validateTaskMCPConnectorToolSchema(grant.ToolSchema, grant.ToolSchemaSHA256) != nil {
		return false
	}
	_, err = definitionForPinnedMCPTool(grant.ToolSchema, grant.ConnectorID,
		cloudDSHMCPToolName(grant.ConnectorID, request.ToolName), request.ToolName)
	return err == nil
}

func (b *CloudDSHToolBroker) enforceDesignReviewOnlyPlan(ctx context.Context, claimed task.Task, call ModelToolCall,
	metadata cloudDSHPlanStepArguments) error {
	details, err := b.currentTaskDetails(ctx, claimed)
	if err != nil {
		return err
	}
	if details.Plan == nil || details.Plan.ProductChange == nil {
		return nil
	}
	productChange := details.Plan.ProductChange
	if err := productChange.Validate(); err != nil {
		return domain.NewError(domain.CodeInvalidState, "current product-change plan is invalid")
	}
	if productChange.DesignReviewOnly == nil || !*productChange.DesignReviewOnly {
		return nil
	}
	if !b.designReviewOnlyToolAllowed(ctx, details, call, metadata) {
		return domain.NewError(domain.CodeForbidden, "the current design-review-only plan permits reads, design analysis, and typed test checks only")
	}
	return nil
}

func (b *CloudDSHToolBroker) toolActivityContext(ctx context.Context, claimed task.Task, call ModelToolCall) context.Context {
	if ctx == nil || call.TaskFence == nil {
		return ctx
	}
	current := claimed
	if current.CurrentRevision == nil {
		details, err := b.store.GetTask(ctx, claimed.ID, claimed.OwnerID)
		if err != nil {
			return ctx
		}
		current = details.Task
	}
	return withCloudDSHToolActivity(ctx, current, call, b.stepDetailSealer)
}

func withBoundTaskToolActivity(ctx context.Context, bound task.Task) context.Context {
	activity, ok := cloudDSHToolActivityFromContext(ctx)
	if !ok {
		return ctx
	}
	before := activity.current
	if bound.ID != before.ID || bound.OwnerID != before.OwnerID || bound.InitiatorID != before.InitiatorID ||
		bound.ProjectID != before.ProjectID || bound.ConversationID != before.ConversationID || bound.ModelID != before.ModelID ||
		bound.ExecutionLocation != before.ExecutionLocation || bound.AgentInstanceID != before.AgentInstanceID ||
		bound.AgentGeneration != before.AgentGeneration || bound.AgentSessionID != before.AgentSessionID ||
		bound.Lease.Owner != before.Lease.Owner || bound.Lease.Version != before.Lease.Version ||
		!sameTaskInputRevision(bound.CurrentRevision, before.CurrentRevision) ||
		!sameCloudDSHAuthorization(bound.Authorization, before.Authorization) ||
		(before.HostID != "" && bound.HostID != before.HostID) ||
		(before.WorkspaceID != "" && bound.WorkspaceID != before.WorkspaceID) {
		return ctx
	}
	activity.current = bound
	return context.WithValue(ctx, cloudDSHToolActivityKey{}, activity)
}

func (b *CloudDSHToolBroker) execute(ctx context.Context, claimed task.Task, call ModelToolCall, recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	if ctx == nil || call.CallID == "" || len(call.CallID) > 256 || len(call.Name) == 0 || len(call.Name) > 128 {
		return AgentToolResult{}, domain.InvalidArgument("tool_call", "dsh tool call identity is invalid")
	}
	if call.Name == agentAskUserQuestionToolName {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "upstream clarification tools are not available through Morde tasks")
	}
	if call.Name == cloudDSHReportProgressToolName {
		return b.executeReportProgress(ctx, claimed, call, recovering, checkpointOutput)
	}
	if call.Name == CloudDSHTaskWaitToolName {
		if err := b.enforceDesignReviewOnlyPlan(ctx, claimed, call, cloudDSHPlanStepArguments{}); err != nil {
			return AgentToolResult{}, err
		}
		return b.executeTaskWait(ctx, claimed, call, recovering, checkpointOutput)
	}
	if call.Name == cloudDSHTaskActivityToolName {
		if err := b.enforceDesignReviewOnlyPlan(ctx, claimed, call, cloudDSHPlanStepArguments{}); err != nil {
			return AgentToolResult{}, err
		}
		return b.executeTaskActivityTool(ctx, claimed, call, recovering, checkpointOutput)
	}
	originalCall := call
	var planStepMetadata cloudDSHPlanStepArguments
	mapping, hostRuntimeTool := runtimeToolMappingByName(call.Name)
	if hostRuntimeTool && !mapping.internal {
		var err error
		planStepMetadata, err = extractCloudDSHPlanStepArguments(call.Arguments)
		if err != nil {
			if _, argumentsErr := validateAgentToolArguments(originalCall.Arguments); argumentsErr != nil {
				if result, handled, handleErr := b.returnInvalidRuntimeToolArguments(ctx, claimed, originalCall, recovering, checkpointOutput); handled {
					return result, handleErr
				}
				return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
			}
			return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh plan step metadata is invalid")
		}
		call.Arguments = string(planStepMetadata.BusinessArgs)
	} else if cloudDSHPlanMCPTool(call.Name) {
		var err error
		planStepMetadata, err = extractCloudDSHPlanStepArguments(call.Arguments)
		if err != nil {
			return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh plan step metadata is invalid")
		}
		call.Arguments = string(planStepMetadata.BusinessArgs)
		if call.Name == cloudDSHMCPCallToolName {
			call.Arguments, err = stripSelectedMCPBusinessPlanMetadata(call.Arguments)
			if err != nil {
				return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "selected MCP arguments are invalid")
			}
		}
		if planStepMetadata.HasStepID {
			ctx = withCloudDSHMCPPlanStepMetadata(ctx, planStepMetadata)
		}
	} else if cloudDSHPlanStepReadTool(call.Name) || cloudDSHPlanStepOperationTool(call.Name) {
		var err error
		planStepMetadata, err = extractCloudDSHPlanStepArguments(call.Arguments)
		if err != nil {
			return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh direct read plan metadata is invalid")
		}
		call.Arguments = string(planStepMetadata.BusinessArgs)
	} else if hasCloudDSHPlanStepMetadata(call.Arguments) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "plan step metadata is only valid for Host, MCP, direct read, or Hub command tools")
	}
	if cloudDSHGoalFollowupReadOnlyTask(claimed) && !goalFollowupReadOnlyToolAllowed(call.Name) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "tool is not available to read-only Goal follow-up Tasks")
	}
	if call.Name == cloudDSHTaskPlanToolName {
		return b.executeTaskPlan(ctx, claimed, call, recovering, checkpointOutput)
	}
	if call.Name == cloudDSHTaskPlanStepCompleteToolName {
		return b.executeTaskPlanStepComplete(ctx, claimed, call, recovering, checkpointOutput)
	}
	if call.Name == CloudDSHPlanVerificationToolName {
		return b.executePlanVerificationRead(ctx, claimed, call, recovering, checkpointOutput)
	}
	if err := b.enforceDesignReviewOnlyPlan(ctx, claimed, call, planStepMetadata); err != nil {
		return AgentToolResult{}, err
	}
	if call.Name != agentAskUserToolName && !cloudDSHRequirementRebaseReadOnlyTool(call.Name) {
		details, err := b.currentTaskDetails(ctx, claimed)
		if err != nil {
			return AgentToolResult{}, err
		}
		if cloudDSHTaskPlanRequirementRebasePending(details) {
			if previous := details.PreviousRevisionPlan; previous != nil && previous.RequirementManifest == nil {
				return AgentToolResult{Status: AgentToolFailed, Output: legacyVerificationRecoveryInstructions(previous)}, nil
			}
			return AgentToolResult{Status: AgentToolFailed,
				Output: "Reconcile every prior verification requirement in requirement_rebase before executing this operation."}, nil
		}
	}
	claimed, target, routed, err := b.refreshDeferredTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	if routed && target.HostID != "" && cloudDSHWorkspaceToolName(call.Name) {
		return AgentToolResult{Status: AgentToolFailed,
			Output: "This task targets a cloud computer. Use that Host's authorized Workspace tools instead."}, nil
	}
	if mapping, hostTool := runtimeToolMappingByName(call.Name); routed && hostTool && !mapping.internal {
		if recovering && checkpointOutput != nil && claimed.HostID == "" {
			return b.pauseDeferredTarget(ctx, claimed, "target_result_unknown")
		}
		arguments, parseErr := validateAgentToolArguments(call.Arguments)
		if parseErr != nil {
			if result, handled, handleErr := b.returnInvalidRuntimeToolArguments(ctx, claimed, originalCall, recovering, checkpointOutput); handled {
				return result, handleErr
			}
			return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
		}
		call.Arguments = string(arguments)
		bound, resolvedCall, reason, bindErr := b.bindDeferredRuntimeTarget(ctx, claimed, target, mapping, call)
		if bindErr != nil {
			return AgentToolResult{}, bindErr
		}
		if reason != "" {
			return b.pauseDeferredTarget(ctx, claimed, reason)
		}
		ctx = withBoundTaskToolActivity(ctx, bound)
		claimed, call = bound, resolvedCall
	}
	if call.Name == agentAskUserToolName {
		return b.clarify(ctx, claimed, call, recovering)
	}
	if cloudDSHWorkspaceToolName(call.Name) {
		run := func() (AgentToolResult, error) {
			if routed {
				bound, resolvedCall, reason, bindErr := b.prepareDeferredWorkspaceCall(ctx, claimed, target, call, recovering, checkpointOutput)
				if bindErr != nil {
					return AgentToolResult{}, bindErr
				}
				if reason != "" {
					return b.pauseDeferredTarget(ctx, claimed, reason)
				}
				ctx = withBoundTaskToolActivity(ctx, bound)
				claimed, call = bound, resolvedCall
			}
			return b.executeWorkspaceTool(ctx, claimed, call, recovering, checkpointOutput)
		}
		if cloudDSHPlanStepReadTool(call.Name) {
			return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, run)
		}
		return run()
	}
	if call.Name == cloudDSHImpactMapToolName {
		run := func() (AgentToolResult, error) {
			if routed {
				bound, resolvedCall, reason, bindErr := b.prepareDeferredWorkspaceCall(ctx, claimed, target, call, recovering, checkpointOutput)
				if bindErr != nil {
					return AgentToolResult{}, bindErr
				}
				if reason != "" {
					return b.pauseDeferredTarget(ctx, claimed, reason)
				}
				ctx = withBoundTaskToolActivity(ctx, bound)
				claimed, call = bound, resolvedCall
			}
			return b.executeImpactMap(ctx, claimed, call, recovering, checkpointOutput)
		}
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, run)
	}
	if call.Name == cloudDSHSkillReadToolName {
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
			return b.executeSkillRead(ctx, claimed, call, recovering, checkpointOutput)
		})
	}
	if call.Name == cloudDSHPersonalUpdateToolName {
		return b.executePersonalUpdate(ctx, claimed, call, recovering, checkpointOutput)
	}
	if call.Name == cloudDSHConversationHistorySearchToolName {
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
			return b.executeConversationHistorySearch(ctx, claimed, call, recovering, checkpointOutput)
		})
	}
	if call.Name == cloudDSHCurrentHistorySearchToolName {
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
			return b.executeCurrentConversationHistorySearch(ctx, claimed, call, recovering, checkpointOutput)
		})
	}
	if call.Name == cloudDSHCurrentMessageReadToolName {
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
			return b.executeCurrentConversationMessageRead(ctx, claimed, call, recovering, checkpointOutput)
		})
	}
	if call.Name == cloudDSHCurrentMessageSearchToolName {
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
			return b.executeCurrentConversationMessageSearch(ctx, claimed, call, recovering, checkpointOutput)
		})
	}
	if call.Name == cloudDSHRecentHistorySummaryToolName {
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
			return b.executeRecentHistorySummary(ctx, claimed, call, recovering, checkpointOutput)
		})
	}
	if cloudDSHGoalScheduleToolName(call.Name) {
		if cloudDSHPlanStepReadTool(call.Name) {
			return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
				return b.executeGoalScheduleTool(ctx, claimed, call, recovering, checkpointOutput)
			})
		}
		return b.executeGoalScheduleTool(ctx, claimed, call, recovering, checkpointOutput)
	}
	if cloudDSHMonitorToolName(call.Name) {
		return b.executeMonitorTool(ctx, claimed, call, recovering, checkpointOutput)
	}
	if call.Name == cloudDSHTaskAttachmentReadToolName {
		return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
			return b.executeTaskAttachmentRead(ctx, claimed, call, recovering, checkpointOutput)
		})
	}
	if call.Name == cloudDSHWebSearchToolName || call.Name == cloudDSHWebReadToolName {
		return b.executeBuiltinSearch(ctx, claimed, call, recovering, checkpointOutput)
	}
	if strings.HasPrefix(call.Name, "morde_hub_") {
		if cloudDSHPlanStepReadTool(call.Name) {
			return b.executePlanStepRead(ctx, claimed, call, planStepMetadata, func() (AgentToolResult, error) {
				return b.executeHubTaskAction(ctx, claimed, call, recovering, checkpointOutput)
			})
		}
		if cloudDSHPlanStepOperationTool(call.Name) {
			return b.executeHubTaskActionWithPlanStep(ctx, claimed, call, planStepMetadata, recovering, checkpointOutput)
		}
		return b.executeHubTaskAction(ctx, claimed, call, recovering, checkpointOutput)
	}
	if call.Name == cloudDSHMCPDiscoverToolName || call.Name == cloudDSHMCPCallToolName {
		return b.executeSelectedMCP(ctx, claimed, call, recovering, checkpointOutput)
	}
	current, err := b.runtime.currentTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	arguments, err := validateAgentToolArguments(call.Arguments)
	if err != nil {
		if result, handled, handleErr := b.returnInvalidRuntimeToolArguments(ctx, current, originalCall, recovering, checkpointOutput); handled {
			return result, handleErr
		}
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
	}
	if mapping, runtimeTool := runtimeToolMappingByName(call.Name); runtimeTool && !mapping.internal &&
		!validRuntimeToolArguments(mapping, arguments) {
		if result, handled, handleErr := b.returnInvalidRuntimeToolArguments(ctx, current, originalCall, recovering, checkpointOutput); handled {
			return result, handleErr
		}
		// A schema-invalid Runtime tool call must never reach Prepare or the
		// checkpoint reconciler unless the exact Task/Agent fence and current
		// authorization were verified by returnInvalidRuntimeToolArguments.
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
	}
	originalArguments, err := validateAgentToolArguments(originalCall.Arguments)
	if err != nil {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
	}
	hash, err := agentOperationHash(call.Name, originalArguments)
	if err != nil {
		return AgentToolResult{}, err
	}
	details, err := b.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil {
		return AgentToolResult{}, err
	}
	planRevision, err := validateCloudDSHPlanStepSelection(details, planStepMetadata, "Host operation")
	if err != nil {
		return AgentToolResult{}, err
	}
	verificationCheck, err := cloudDSHVerificationCheckForCall(details, planStepMetadata, call)
	if err != nil {
		return AgentToolResult{}, err
	}
	if verificationCheck != nil {
		ctx = withTaskValidationPlanCheck(ctx, planRevision, planStepMetadata.StepID, verificationCheck)
	}
	if call.Name == runtimeToolFileWrite {
		if result, handled, gateErr := b.advisoryGateResult(ctx, current, details, call, recovering, checkpointOutput, ""); handled {
			return result, gateErr
		}
	}
	// Write gates (E01, E06): a host file write is refused while the task has a
	// submitted plan with an incomplete brief or while the written file is
	// outside the fix plan's changed_files allow set. Verification is evaluated
	// independently by H07; a red test is not a universal pre-write condition.
	if call.Name == runtimeToolFileWrite {
		if err := requireCompleteTaskPlanBrief(details); err != nil {
			if result, handled, gateErr := b.advisoryGateResult(ctx, current, details, call, recovering, checkpointOutput,
				"Task plan brief is incomplete; no action was executed."); handled {
				return result, gateErr
			}
			return AgentToolResult{}, err
		}
		var writeArguments struct {
			WorkspaceID string `json:"workspace_id"`
			Path        string `json:"path"`
			Content     string `json:"content"`
		}
		if decodeStrictRuntimeResult([]byte(call.Arguments), &writeArguments) != nil || writeArguments.Path == "" {
			return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
		}
		if err := requireMinimalDiffWrite(details, writeArguments.Path); err != nil {
			if result, handled, gateErr := b.advisoryGateResult(ctx, current, details, call, recovering, checkpointOutput,
				"File is outside the fix plan; no action was executed."); handled {
				return result, gateErr
			}
			return AgentToolResult{}, err
		}
	}
	pendingApproval := details.PendingRequest
	if pendingApproval != nil && pendingApproval.MediaPreviewOperationID != "" {
		if pendingApproval.CallID != call.CallID || pendingApproval.TaskID != current.ID || pendingApproval.Kind != "approval" ||
			pendingApproval.ToolName != call.Name || !bytes.Equal(pendingApproval.RequestHash, hash[:]) {
			return b.commitApprovalMismatch(ctx, current, call.Name, details.Steps)
		}
		return b.executeApprovedTaskMediaSave(ctx, current, call, details, *pendingApproval, checkpointOutput)
	}
	if recovering {
		result, handled, err := b.reconcileCheckpointedCall(ctx, claimed, originalCall, checkpointOutput)
		if err != nil || handled {
			return result, err
		}
	}
	definitions, err := b.Definitions(ctx, current)
	if err != nil {
		return AgentToolResult{}, err
	}
	var definition AgentToolDefinition
	for _, candidate := range definitions {
		if candidate.Name == call.Name {
			definition = candidate
			break
		}
	}
	if definition.Name == "" {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "dsh tool is not available for this Host")
	}
	fence, err := b.runtime.readFence(ctx, current, nil)
	if err != nil {
		return AgentToolResult{}, err
	}
	workspaceID := ""
	if mapping, ok := runtimeToolMappingByName(call.Name); ok {
		workspaceID = runtimeToolWorkspaceID(mapping, arguments)
	}
	request := AgentToolRequest{
		Task: current, Call: originalCall, Arguments: arguments, OperationRequestHash: append([]byte(nil), hash[:]...),
		OperationKey:  agentOperationKey(call.CallID),
		RequiredScope: definition.RequiredScope, Fence: fence, WorkspaceID: workspaceID,
	}
	approvalCall := pendingApproval != nil && pendingApproval.CallID == call.CallID
	if approvalCall && (pendingApproval.TaskID != current.ID || pendingApproval.Kind != "approval" || pendingApproval.ToolName != call.Name ||
		(pendingApproval.Status != task.PendingRequestPending && pendingApproval.Status != task.PendingRequestApproved &&
			pendingApproval.Status != task.PendingRequestRejected && pendingApproval.Status != task.PendingRequestExpired) ||
		!bytes.Equal(pendingApproval.RequestHash, hash[:]) ||
		pendingApproval.TaskRevision == nil || current.CurrentRevision == nil || *pendingApproval.TaskRevision != *current.CurrentRevision ||
		(pendingApproval.Status == task.PendingRequestApproved && pendingApproval.Decision != task.PendingDecisionApprove) ||
		((pendingApproval.Status == task.PendingRequestRejected || pendingApproval.Status == task.PendingRequestExpired) && pendingApproval.Decision != task.PendingDecisionReject) ||
		(pendingApproval.Status == task.PendingRequestExpired && (pendingApproval.ExpiresAt == nil || pendingApproval.RespondedAt == nil || pendingApproval.RespondedAt.Before(*pendingApproval.ExpiresAt)))) {
		return b.commitApprovalMismatch(ctx, current, call.Name, details.Steps)
	}
	usage := cloneTaskUsage(current.Usage)
	step, reusedStep := cloudDSHToolStepForCall(details.Steps, current, call)
	if !reusedStep {
		step, err = newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", task.StepRunning,
			"Run cloud dsh tool: "+call.Name, "Checking current authorization, budget, and Host control.")
		if err != nil {
			return AgentToolResult{}, err
		}
	}
	request.StepID = step.ID
	if approvalCall && pendingApproval.Status == task.PendingRequestApproved {
		request.Approval = &AgentToolApprovalDecision{PendingID: pendingApproval.ID, Version: pendingApproval.Version,
			Decision: task.PendingDecisionApprove, RequestHash: append([]byte(nil), hash[:]...)}
	}
	recoveryOperation := false
	if recovering {
		operation, lookupErr := b.store.GetOperation(ctx, current.OwnerID, current.ID, request.OperationKey)
		switch {
		case domain.CodeOf(lookupErr) == domain.CodeNotFound:
			if checkpointOutput != nil {
				return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "A checkpointed tool result has no matching operation ledger entry.")
			}
		case lookupErr != nil:
			return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The prior tool operation could not be read safely.")
		default:
			if operation.ID == "" || operation.TaskID != current.ID || operation.Key != request.OperationKey || operation.HostID != current.HostID ||
				!bytes.Equal(operation.RequestHash, hash[:]) {
				return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The stored tool operation does not match this exact checkpointed request.")
			}
			recoveryOperation = true
		}
	}
	if approvalCall && (pendingApproval.Status == task.PendingRequestRejected || pendingApproval.Status == task.PendingRequestExpired) {
		if recoveryOperation {
			reason := "A rejected approval has a conflicting operation ledger entry."
			if pendingApproval.Status == task.PendingRequestExpired {
				reason = "An expired approval has a conflicting operation ledger entry."
			}
			return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, reason)
		}
		if pendingApproval.Status == task.PendingRequestExpired {
			return b.expireApprovedToolCall(ctx, current, step, usage, request)
		}
		return b.rejectApprovedToolCall(ctx, current, step, usage, request)
	}
	if approvalCall && pendingApproval.Status == task.PendingRequestPending {
		step.Status, step.Title, step.Summary = task.StepWaitingUser, "Approval required: "+call.Name, pendingApproval.Content
		if pendingApproval.WaitScope == "step" {
			return AgentToolResult{Status: AgentToolNeedsUser, Output: "This exact operation is waiting for approval and has not been dispatched. Continue only with independent authorized work.",
				DeferredGate: &AgentToolDeferredGate{RequestID: pendingApproval.ID, RequestVersion: pendingApproval.Version,
					RequestKind: "approval", TaskRevision: *pendingApproval.TaskRevision, StepID: request.StepID,
					CallID: call.CallID, ToolName: call.Name, RequestHash: append([]byte(nil), pendingApproval.RequestHash...),
					OperationKey: pendingApproval.OperationKey, OperationID: pendingApproval.OperationID}}, nil
		}
		if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, "approval_required", "task.waiting_user", AgentApprovalRequest{
			Object: pendingApproval.Object, Content: pendingApproval.Content, Impact: pendingApproval.Impact,
			RejectionConsequence: pendingApproval.RejectionConsequence,
		}); err != nil {
			return AgentToolResult{}, err
		}
		return AgentToolResult{Status: AgentToolNeedsUser}, nil
	}
	if !recoveryOperation && !approvalCall && usage.ToolCalls >= current.Budget.ToolCalls {
		step.Status, step.Summary = task.StepWaitingUser, "The task tool call budget is exhausted."
		if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, "tool_call_budget", "task.waiting_user", nil); err != nil {
			return AgentToolResult{}, err
		}
		return AgentToolResult{Status: AgentToolNeedsUser}, nil
	}
	if !recoveryOperation && !approvalCall {
		usage.ToolCalls++
		if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
			"tool": call.Name, "operation_key": request.OperationKey, "phase": "prepare",
		}); err != nil {
			return AgentToolResult{}, err
		}
	}
	current.Usage = usage
	request.Task = current
	preparation, err := b.runtime.Prepare(ctx, request)
	if err != nil {
		if recoveryOperation {
			return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The prior tool operation is no longer authorized for safe recovery.")
		}
		if domain.CodeOf(err) == domain.CodeWorkspaceConflict {
			return b.pauseForWorkspaceInputChange(ctx, current, step, usage, call.Name)
		}
		return b.failBeforeDispatch(ctx, current, step, usage, call.Name, err)
	}
	if preparation.Status == AgentToolApprovalRequired {
		return b.pauseForApproval(ctx, current, step, usage, request, hash[:], preparation, details.PendingRequest, TaskBillingTotalActualMicros(details.Billing))
	}
	if preparation.Status != AgentToolReady || !sameAgentControlFence(preparation.Fence, fence) {
		return b.failBeforeDispatch(ctx, current, step, usage, call.Name, domain.NewError(domain.CodeInvalidState, "Host control fence changed"))
	}
	if runtimeToolRisk(call.Name, arguments) == runtimeToolRiskSensitive && request.Approval == nil {
		return b.failBeforeDispatch(ctx, current, step, usage, call.Name,
			domain.NewError(domain.CodeForbidden, "sensitive Host action has no exact approval binding"))
	}
	if current.CurrentRevision == nil || *current.CurrentRevision < 0 {
		return b.failBeforeDispatch(ctx, current, step, usage, call.Name,
			domain.NewError(domain.CodeInvalidState, "Task revision is unavailable for Host operation binding"))
	}
	request.Fence, request.WorkspaceID = preparation.Fence, preparation.WorkspaceID
	operationID, err := domain.NewOperationID()
	if err != nil {
		return AgentToolResult{}, fmt.Errorf("generate dsh operation ID: %w", err)
	}
	var inputRevision *int64
	if preparation.WorkspaceID != "" {
		inputRevision = current.InputRevision
	}
	operationValue := task.Operation{
		ID: operationID, TaskID: current.ID, Key: request.OperationKey, RequestHash: hash[:], HostID: current.HostID,
		TaskRevision: current.CurrentRevision, CallID: call.CallID, ToolName: call.Name,
		WorkspaceID: preparation.WorkspaceID, BindingVersion: preparation.BindingVersion,
		InputRevision: inputRevision, WorkspaceCheckpointRevision: current.WorkspaceCheckpointRevision,
		RuntimeGeneration: request.Fence.RuntimeGeneration, RuntimeInstanceID: request.Fence.RuntimeInstanceID,
		ControlVersion: request.Fence.ControlVersion, LeaseVersion: current.Lease.Version,
		RuntimeLeaseVersion: current.Lease.Version, Status: task.OperationPrepared,
	}
	if request.Approval != nil {
		approvalVersion := request.Approval.Version
		operationValue.ApprovalID = request.Approval.PendingID
		operationValue.ApprovalVersion = &approvalVersion
		operationValue.ApprovalRequestHash = append([]byte(nil), request.Approval.RequestHash...)
	}
	operation, replayed, err := b.store.CreateOperation(ctx, operationValue, current.Lease.Owner)
	if err != nil {
		if recoveryOperation {
			return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The stored tool operation could not be matched safely.")
		}
		if domain.CodeOf(err) == domain.CodeWorkspaceConflict {
			return b.pauseForWorkspaceInputChange(ctx, current, step, usage, call.Name)
		}
		return b.failBeforeDispatch(ctx, current, step, usage, call.Name, err)
	}
	if recovering && recoveryOperation && !replayed {
		return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The exact prior operation disappeared during recovery.")
	}
	if operation.ID == "" || operation.HostID != current.HostID || operation.WorkspaceID != preparation.WorkspaceID ||
		operation.BindingVersion != preparation.BindingVersion || !sameTaskInputRevision(operation.InputRevision, inputRevision) ||
		!operationWorkspaceCheckpointMatches(operation, current) ||
		!bytes.Equal(operation.RequestHash, hash[:]) || operation.TaskRevision == nil ||
		*operation.TaskRevision != *current.CurrentRevision || operation.CallID != call.CallID || operation.ToolName != call.Name ||
		operation.ApprovalID != operationValue.ApprovalID || !sameTaskInputRevision(operation.ApprovalVersion, operationValue.ApprovalVersion) ||
		!bytes.Equal(operation.ApprovalRequestHash, operationValue.ApprovalRequestHash) {
		return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The stored tool operation does not match this exact request.")
	}
	request.OperationID = operation.ID
	var outputCaptureExecution *taskStepOutputCaptureExecution
	if b.stepOutputCaptureEnabled && call.Name == runtimeToolShellExec && request.WorkspaceID != "" &&
		domain.ValidStepID(request.StepID) && domain.ValidOperationID(request.OperationID) {
		outputCaptureExecution = newTaskStepOutputCaptureExecution(TaskStepOutputCaptureIdentity{})
		ctx = withTaskStepOutputCaptureExecution(ctx, outputCaptureExecution)
		defer outputCaptureExecution.clearBytes()
	}
	if replayed {
		var result AgentToolResult
		var terminal bool
		operation, result, terminal, err = b.reconcile(ctx, request, operation, step, usage)
		if err != nil || terminal {
			if terminal && err == nil && result.Status != AgentToolUnknown && result.Status != AgentToolNeedsUser {
				if recovering && checkpointOutput != nil && *checkpointOutput != dshToolResultText(result) {
					return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The checkpointed tool result differs from the exact ledger result.")
				}
				return b.commitResult(ctx, current, step, usage, call.Name, result)
			}
			return result, err
		}
	}
	if recovering && checkpointOutput != nil {
		return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The checkpointed tool result is not backed by a terminal ledger entry.")
	}
	if operation.Status != task.OperationPrepared {
		return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The prior tool operation cannot be proven safe to dispatch again.")
	}
	if operation.LeaseVersion != current.Lease.Version {
		operation, err = b.store.UpdateOperation(ctx, OperationUpdate{
			TaskID: current.ID, OperationKey: request.OperationKey, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			RuntimeGeneration: request.Fence.RuntimeGeneration, RuntimeInstanceID: request.Fence.RuntimeInstanceID,
			ControlVersion: request.Fence.ControlVersion, RuntimeLeaseVersion: current.Lease.Version,
			AdoptPrepared: true, Status: task.OperationPrepared,
		})
		if err != nil {
			return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The prepared tool operation could not be safely adopted.")
		}
	}
	if _, err := b.store.UpdateOperation(ctx, OperationUpdate{
		TaskID: current.ID, OperationKey: request.OperationKey, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		RuntimeGeneration: request.Fence.RuntimeGeneration, RuntimeInstanceID: request.Fence.RuntimeInstanceID,
		ControlVersion: request.Fence.ControlVersion, RuntimeLeaseVersion: current.Lease.Version,
		PlanRevision: planRevision, PlanStepID: planStepMetadata.StepID, Status: task.OperationDispatched,
	}); err != nil {
		return AgentToolResult{}, err
	}
	var result AgentToolResult
	var executeErr error
	if current.ProjectID != "" && request.WorkspaceID != "" {
		guard, ok := b.store.(projectTaskWorkspaceGuard)
		mapping, mapped := runtimeToolMappingByName(call.Name)
		if !ok || !mapped {
			executeErr = domain.NewError(domain.CodeForbidden, "project Workspace authorization is unavailable")
		} else {
			write := mapping.capability != "file.read" && mapping.capability != "file.list" && mapping.capability != "file.find"
			executeErr = guard.WithProjectTaskWorkspaceAccess(ctx, current, write, func(operationCtx context.Context) error {
				var err error
				ctx = withTaskToolExecutionStart(ctx)
				result, err = b.runtime.Execute(operationCtx, request, preparation)
				ctx = withTaskToolExecutionEnd(ctx)
				return err
			})
		}
	} else {
		ctx = withTaskToolExecutionStart(ctx)
		result, executeErr = b.runtime.Execute(ctx, request, preparation)
		ctx = withTaskToolExecutionEnd(ctx)
	}
	if executeErr != nil || result.Status == AgentToolUnknown || len(result.Output) > maxAgentToolOutputBytes ||
		!validCloudDSHToolImages(call.Name, result) {
		if err := b.markUnknown(ctx, current, request.OperationKey); err != nil {
			return AgentToolResult{}, errors.Join(executeErr, err)
		}
		return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The tool result is unknown; the action will not be replayed.")
	}
	if verificationCheck != nil && (result.Status == AgentToolSucceeded || result.Status == AgentToolFailed) {
		result.Output, _ = attestTaskValidationShellResult(current, planRevision, planStepMetadata.StepID, *verificationCheck,
			preparation.BindingVersion, hash[:], result.Output)
	}
	if result.Status == AgentToolNeedsUser {
		if _, err := b.store.UpdateOperation(ctx, OperationUpdate{
			TaskID: current.ID, OperationKey: request.OperationKey, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			Status: task.OperationFailed, ExternalID: boundedExternalID(result.ExternalID), Result: boundedToolOutput(result.Output),
		}); err != nil {
			return AgentToolResult{}, err
		}
		reason := result.WaitingReason
		var message string
		switch reason {
		case "workspace_input_changed":
			message = "Workspace changed after this task was submitted. Submit a new task to use the updated files."
		case "desktop_focus_changed":
			message = "The target application lost focus. No input was sent; focus the target application before continuing."
		default:
			reason, message = "tool_needs_user", "The Host requires user attention before the task can continue."
		}
		step.Status, step.Summary = task.StepWaitingUser, message
		if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, reason, "task.waiting_user", map[string]any{
			"tool": call.Name, "operation_key": request.OperationKey, "message": message,
		}); err != nil {
			return AgentToolResult{}, err
		}
		return result, nil
	}
	if result.Status != AgentToolSucceeded && result.Status != AgentToolFailed {
		if err := b.markUnknown(ctx, current, request.OperationKey); err != nil {
			return AgentToolResult{}, err
		}
		return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The tool returned an unsupported result; the action will not be replayed.")
	}
	ctx = withTaskToolShellExecutionEvidence(ctx, call.Name, result)
	if result.Status == AgentToolFailed {
		result = safeCloudDSHToolFailureResult(call.Name, result)
	}
	operationStatus, stepStatus := task.OperationSucceeded, task.StepSucceeded
	summary := "The cloud dsh tool completed and its result was saved."
	eventDetail := map[string]any{
		"tool": call.Name, "operation_key": request.OperationKey, "operation_status": operationStatus,
	}
	if result.Status == AgentToolFailed {
		operationStatus, stepStatus = task.OperationFailed, task.StepFailed
		summary = "The Host runtime reported a definitive tool failure."
		ctx = withTaskToolResultEvidence(ctx, "execute", taskToolExecutionFailureReason)
		eventDetail["operation_status"] = operationStatus
		eventDetail["failure_reason"] = taskToolExecutionFailureReason
	}
	output := boundedToolOutput(result.Output)
	if _, err := b.store.UpdateOperation(ctx, OperationUpdate{
		TaskID: current.ID, OperationKey: request.OperationKey, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: operationStatus, ExternalID: boundedExternalID(result.ExternalID), Result: output,
	}); err != nil {
		if persistErr := b.markUnknown(ctx, current, request.OperationKey); persistErr != nil {
			return AgentToolResult{}, errors.Join(err, persistErr)
		}
		return b.pauseUnknown(ctx, current, step, usage, request.OperationKey, "The Host action completed but its result could not be committed safely.")
	}
	step.Status, step.Summary = stepStatus, summary
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", eventDetail); err != nil {
		return AgentToolResult{}, err
	}
	if outputCaptureExecution != nil {
		b.persistTaskStepOutputCapture(ctx, outputCaptureExecution)
	}
	return AgentToolResult{Status: result.Status, ExternalID: result.ExternalID, Output: output, Images: result.Images}, nil
}

func (b *CloudDSHToolBroker) executePlanStepRead(ctx context.Context, claimed task.Task, call ModelToolCall,
	metadata cloudDSHPlanStepArguments, read func() (AgentToolResult, error)) (AgentToolResult, error) {
	if read == nil || !cloudDSHPlanStepReadTool(call.Name) {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidArgument, "direct read plan execution is invalid")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	planRevision, err := validateCloudDSHPlanStepSelection(details, metadata, "direct read")
	if err != nil {
		return AgentToolResult{}, err
	}
	if planRevision == 0 {
		return read()
	}
	store, ok := b.store.(CloudDSHPlanStepReadStore)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "Task plan direct-read admission is unavailable")
	}
	toolCall, err := cloudDSHToolCallProgress(ctx, details.Task, call)
	if err != nil {
		return AgentToolResult{}, err
	}
	if err := store.AdmitCloudDSHTaskPlanStepRead(ctx, details.Task, planRevision, metadata.StepID, toolCall); err != nil {
		return AgentToolResult{}, err
	}
	result, err := read()
	if err != nil || result.Status != AgentToolSucceeded {
		return result, err
	}
	resultDigest, err := cloudDSHPlanStepReadResultDigest(result)
	if err != nil {
		return AgentToolResult{Status: AgentToolUnknown}, err
	}
	if err := store.SettleCloudDSHTaskPlanStepRead(ctx, details.Task, planRevision, metadata.StepID, toolCall, resultDigest); err != nil {
		return AgentToolResult{Status: AgentToolUnknown}, err
	}
	return result, nil
}

func cloudDSHToolCallProgress(ctx context.Context, current task.Task, call ModelToolCall) (TaskToolCallProgress, error) {
	activity, ok := cloudDSHToolActivityFromContext(ctx)
	if !ok || activity.call.TaskFence == nil || activity.call.CallID != call.CallID || activity.call.Name != call.Name ||
		!validCloudDSHToolActivityFence(ctx, activity.current, activity.call) || len(activity.digest) != sha256.Size ||
		activity.current.ID != current.ID || activity.current.OwnerID != current.OwnerID ||
		activity.current.AgentSessionID != current.AgentSessionID || activity.current.AgentInstanceID != current.AgentInstanceID ||
		activity.current.AgentGeneration != current.AgentGeneration || !sameTaskInputRevision(activity.current.CurrentRevision, current.CurrentRevision) ||
		!sameCloudDSHAuthorization(activity.current.Authorization, current.Authorization) ||
		activity.current.Lease.Owner != current.Lease.Owner || activity.current.Lease.Version != current.Lease.Version {
		return TaskToolCallProgress{}, domain.NewError(domain.CodeInvalidState, "DSH tool call identity is unavailable")
	}
	fence := activity.call.TaskFence
	rootSession := fence.AgentRootSessionID
	// Older root calls did not populate the redundant root-session field.
	// A child call must always carry the server-selected root explicitly.
	if rootSession == "" && fence.AgentSessionID == current.AgentSessionID {
		rootSession = current.AgentSessionID
	}
	if activity.current.CurrentRevision == nil || fence.TaskID != current.ID || fence.OwnerID != current.OwnerID ||
		fence.AgentSessionID == "" || rootSession != current.AgentSessionID || fence.AuthorizationVersion != current.Authorization.Version {
		return TaskToolCallProgress{}, domain.NewError(domain.CodeInvalidState, "DSH tool call fence changed")
	}
	return TaskToolCallProgress{
		AgentSessionID: fence.AgentSessionID, AgentInstanceID: fence.AgentInstanceID,
		AgentGeneration: fence.AgentGeneration, AuthorizationVersion: fence.AuthorizationVersion,
		TaskRevision: *activity.current.CurrentRevision, CallKey: activity.call.CallID, ToolName: activity.call.Name,
		RequestDigest: append([]byte(nil), activity.digest...),
	}, nil
}

func cloudDSHPlanStepReadResultDigest(result AgentToolResult) ([]byte, error) {
	if result.Status != AgentToolSucceeded || !utf8.ValidString(result.Output) {
		return nil, domain.NewError(domain.CodeInvalidState, "direct read result cannot be settled")
	}
	type resultImage struct {
		MediaType string `json:"media_type"`
		Data      []byte `json:"data"`
	}
	images := make([]resultImage, 0, len(result.Images))
	for _, image := range result.Images {
		if image.MediaType == "" || len(image.Data) == 0 {
			return nil, domain.NewError(domain.CodeInvalidState, "direct read image result is invalid")
		}
		images = append(images, resultImage(image))
	}
	canonical, err := json.Marshal(struct {
		Status AgentToolResultStatus `json:"status"`
		Output string                `json:"output"`
		Images []resultImage         `json:"images"`
	}{Status: result.Status, Output: result.Output, Images: images})
	if err != nil {
		return nil, fmt.Errorf("encode direct read result digest: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return append([]byte(nil), digest[:]...), nil
}

func (b *CloudDSHToolBroker) executeApprovedTaskMediaSave(ctx context.Context, current task.Task, call ModelToolCall, details TaskDetails,
	pending task.PendingRequest, checkpointOutput *string) (AgentToolResult, error) {
	stepID := taskMediaSaveStepID(pending.MediaPreviewOperationID)
	if stepID == "" {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "approved Task media step identity is invalid")
	}
	step, exists := taskStepByID(details.Steps, stepID)
	if exists && (step.TaskID != current.ID || step.Kind != "artifact" || step.Title != "Save generated media") {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "Task media step identity conflicts with an existing step")
	}
	if !exists {
		if maxStepSequence(details.Steps) == int64(^uint64(0)>>1) {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "task step sequence is exhausted")
		}
		step = task.Step{ID: stepID, TaskID: current.ID, Sequence: maxStepSequence(details.Steps) + 1,
			Kind: "artifact", Status: task.StepRunning, Title: "Save generated media",
			Summary: "Saving the result approved by the user to the Task Workspace."}
	}
	usage := cloneTaskUsage(current.Usage)
	switch pending.Status {
	case task.PendingRequestPending:
		step.Status, step.Summary = task.StepWaitingUser, "The generated media is waiting for the user's save decision."
		if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, "approval_required", "task.waiting_user", map[string]any{
			"pending_request_id": pending.ID, "pending_request_version": pending.Version,
		}); err != nil {
			return AgentToolResult{}, err
		}
		return AgentToolResult{Status: AgentToolNeedsUser}, nil
	case task.PendingRequestRejected, task.PendingRequestExpired:
		if pending.Decision != task.PendingDecisionReject {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "Task media rejection decision is invalid")
		}
		output := "The user declined to save the generated media. No Workspace file was written."
		reason := "reject"
		summary := "The user declined to save the generated media."
		if pending.Status == task.PendingRequestExpired {
			if pending.ExpiresAt == nil || pending.RespondedAt == nil || pending.RespondedAt.Before(*pending.ExpiresAt) {
				return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "Task media approval expiry is invalid")
			}
			output = "The approval to save generated media expired. No Workspace file was written."
			reason = "expired"
			summary = "The approval to save generated media expired; no Workspace file was written."
		}
		if checkpointOutput != nil && *checkpointOutput != output {
			return b.pauseUnknown(ctx, current, step, usage, "task-media-save:"+pending.MediaPreviewOperationID,
				"The checkpointed media result differs from the approved Task decision.")
		}
		if step.Status != task.StepFailed {
			step.Status, step.Summary = task.StepFailed, summary
			if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
				"tool": call.Name, "approval_decision": reason, "workspace_published": false,
			}); err != nil {
				return AgentToolResult{}, err
			}
		}
		return AgentToolResult{Status: AgentToolFailed, Output: output}, nil
	case task.PendingRequestApproved:
		if pending.Decision != task.PendingDecisionApprove {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "Task media approval decision is invalid")
		}
	default:
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "Task media approval state is invalid")
	}
	if step.Status == task.StepFailed {
		output := "The approved media could not be saved to the Task Workspace. Submit a new task after resolving the Workspace issue."
		if checkpointOutput != nil && *checkpointOutput != output {
			return b.pauseUnknown(ctx, current, step, usage, "task-media-save:"+pending.MediaPreviewOperationID,
				"The checkpointed media result differs from the saved Task step.")
		}
		return AgentToolResult{Status: AgentToolFailed, Output: output}, nil
	}
	if step.Status != task.StepRunning && step.Status != task.StepSucceeded {
		step.Status, step.Summary = task.StepRunning, "Saving the result approved by the user to the Task Workspace."
		if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
			"tool": call.Name, "phase": "workspace_publish",
		}); err != nil {
			return AgentToolResult{}, err
		}
	} else if !exists {
		if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
			"tool": call.Name, "phase": "workspace_publish",
		}); err != nil {
			return AgentToolResult{}, err
		}
	}
	saved, err := b.runtime.SaveApprovedTaskMedia(ctx, current, pending, stepID)
	if err != nil {
		if domain.CodeOf(err) != domain.CodeWorkspaceConflict && domain.CodeOf(err) != domain.CodeQuotaExceeded {
			return AgentToolResult{}, err
		}
		output := "The approved media could not be saved because the Task Workspace changed or its storage quota was reached. Submit a new task after resolving the Workspace issue."
		if checkpointOutput != nil && *checkpointOutput != output {
			return b.pauseUnknown(ctx, current, step, usage, "task-media-save:"+pending.MediaPreviewOperationID,
				"The checkpointed media result differs from the failed Workspace save.")
		}
		step.Status, step.Summary = task.StepFailed, "The approved media could not be committed to the Task Workspace."
		if commitErr := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
			"tool": call.Name, "workspace_published": false,
		}); commitErr != nil {
			return AgentToolResult{}, errors.Join(err, commitErr)
		}
		return AgentToolResult{Status: AgentToolFailed, Output: output}, nil
	}
	if workspace.ValidateRelativePath(saved.Path) != nil || saved.Revision < 0 || !taskMediaPreviewTypeAllowed(saved.MediaType) ||
		saved.SizeBytes < 1 || !validSyncDigest(saved.SHA256) {
		return b.pauseUnknown(ctx, current, step, usage, "task-media-save:"+pending.MediaPreviewOperationID,
			"The committed media Artifact proof is invalid.")
	}
	output := fmt.Sprintf("Saved approved generated media to Workspace path %q at revision %d.", saved.Path, saved.Revision)
	if checkpointOutput != nil && *checkpointOutput != output {
		return b.pauseUnknown(ctx, current, step, usage, "task-media-save:"+pending.MediaPreviewOperationID,
			"The checkpointed media result differs from the committed Workspace Artifact.")
	}
	if step.Status != task.StepSucceeded {
		step.Status, step.Summary = task.StepSucceeded, "The approved generated media is committed and verified in the Task Workspace."
		if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
			"tool": call.Name, "workspace_path": saved.Path, "workspace_revision": saved.Revision, "media_type": saved.MediaType,
		}); err != nil {
			return AgentToolResult{}, err
		}
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: output}, nil
}

func (b *CloudDSHToolBroker) pauseForWorkspaceInputChange(ctx context.Context, current task.Task, step task.Step, usage task.Usage, tool string) (AgentToolResult, error) {
	message := "Workspace changed after this task was submitted. Submit a new task to use the updated files."
	step.Status, step.Summary = task.StepWaitingUser, message
	if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, "workspace_input_changed", "task.waiting_user", map[string]any{
		"tool": tool, "message": message,
	}); err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolNeedsUser, WaitingReason: "workspace_input_changed", Output: message}, nil
}

func validCloudDSHToolImages(name string, result AgentToolResult) bool {
	if result.Status != AgentToolSucceeded {
		return len(result.Images) == 0
	}
	if strings.HasPrefix(name, cloudDSHMCPToolPrefix) {
		return len(result.Images) <= 1 && (len(result.Images) == 0 ||
			validCloudDSHMCPImage(result.Images[0].MediaType, result.Images[0].Data))
	}
	if name == cloudDSHTaskAttachmentReadToolName || strings.HasPrefix(name, "morde_hub_file_fetch_") {
		if len(result.Images) > maxCloudDSHTaskAttachmentImages {
			return false
		}
		totalBytes := 0
		for _, image := range result.Images {
			if len(image.Data) < 4 || len(image.Data) > maxCloudDSHTaskAttachmentImageBytes ||
				!validCloudDSHTaskAttachmentImage(image.MediaType, image.Data) {
				return false
			}
			totalBytes += len(image.Data)
		}
		return totalBytes <= maxCloudDSHTaskAttachmentImagesBytes
	}
	if name != runtimeToolDesktopScreenshot && name != runtimeToolBrowserScreenshot {
		return len(result.Images) == 0
	}
	return len(result.Images) == 1 && result.Images[0].MediaType == "image/jpeg" &&
		len(result.Images[0].Data) >= 4 && len(result.Images[0].Data) <= 512<<10
}

type agentClarificationInput struct {
	Question  string
	Questions []task.ClarificationQuestion
}

func parseAgentClarificationInput(raw string) (agentClarificationInput, error) {
	arguments, err := validateAgentToolArguments(raw)
	if err != nil {
		return agentClarificationInput{}, err
	}
	var request struct {
		Question  json.RawMessage `json:"question"`
		Questions json.RawMessage `json:"questions"`
	}
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return agentClarificationInput{}, errors.New("clarification request is invalid")
	}
	var question *string
	if len(request.Question) > 0 && !bytes.Equal(bytes.TrimSpace(request.Question), []byte("null")) {
		var value string
		if err := json.Unmarshal(request.Question, &value); err != nil || !validAgentClarificationQuestion(value) {
			return agentClarificationInput{}, errors.New("clarification question is invalid")
		}
		value = strings.TrimSpace(value)
		question = &value
	}
	var questions []task.ClarificationQuestion
	if len(request.Questions) > 0 && !bytes.Equal(bytes.TrimSpace(request.Questions), []byte("null")) {
		questionDecoder := json.NewDecoder(bytes.NewReader(request.Questions))
		questionDecoder.DisallowUnknownFields()
		if err := questionDecoder.Decode(&questions); err != nil || task.ValidateClarificationQuestions(questions) != nil {
			return agentClarificationInput{}, errors.New("clarification question group is invalid")
		}
		for index := range questions {
			if questions[index].Options == nil {
				questions[index].Options = []task.ClarificationQuestionOption{}
			}
		}
	}
	if question != nil && len(questions) > 0 || question == nil && len(questions) == 0 {
		return agentClarificationInput{}, errors.New("clarification must contain either one legacy question or one structured question group")
	}
	if question != nil {
		return agentClarificationInput{Question: *question}, nil
	}
	return agentClarificationInput{Question: questions[0].Prompt, Questions: questions}, nil
}

func sameAgentClarificationInput(request task.ClarificationRequest, input agentClarificationInput) bool {
	if len(input.Questions) == 0 {
		return len(request.Questions) == 0 && request.Question == input.Question
	}
	return len(request.Questions) > 0 && reflect.DeepEqual(request.Questions, input.Questions)
}

func agentClarificationAnswerResult(request task.ClarificationRequest) (string, bool) {
	if len(request.Questions) == 0 {
		return request.Answer, (request.AnswerFormat == "" || request.AnswerFormat == task.ClarificationAnswerFreeText) &&
			request.Answer != "" && utf8.ValidString(request.Answer) && utf8.RuneCountInString(request.Answer) <= 16384
	}
	if request.AnswerFormat != task.ClarificationAnswerStructured || !validAgentJSONObject([]byte(request.Answer), maxAgentToolOutputBytes) {
		return "", false
	}
	var answer struct {
		QuestionGroupID string                     `json:"question_group_id"`
		Version         int64                      `json:"version"`
		Answers         []task.ClarificationAnswer `json:"answers"`
	}
	decoder := json.NewDecoder(strings.NewReader(request.Answer))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&answer) != nil || answer.QuestionGroupID != request.ID || answer.Version != request.Version ||
		task.ValidateClarificationAnswers(request.Questions, answer.Answers) != nil {
		return "", false
	}
	return request.Answer, true
}

func (b *CloudDSHToolBroker) clarify(ctx context.Context, claimed task.Task, call ModelToolCall, recovering bool) (AgentToolResult, error) {
	input, err := parseAgentClarificationInput(call.Arguments)
	if err != nil || !utf8.ValidString(call.CallID) {
		return AgentToolResult{}, domain.InvalidArgument("clarification_request", "dsh clarification call is invalid")
	}
	requestHash, err := agentOperationHash(call.Name, json.RawMessage(call.Arguments))
	if err != nil {
		return AgentToolResult{}, domain.InvalidArgument("clarification_request", "dsh clarification call is invalid")
	}
	details, err := b.store.GetTask(ctx, claimed.ID, claimed.OwnerID)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	if current.ID != claimed.ID || current.OwnerID != claimed.OwnerID || current.HostID != claimed.HostID {
		return AgentToolResult{Status: AgentToolUnknown}, nil
	}
	if call.TaskFence != nil && call.TaskFence.AgentSessionID != "" && call.TaskFence.AgentRootSessionID != "" &&
		call.TaskFence.AgentSessionID != call.TaskFence.AgentRootSessionID {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "child agents cannot ask users for clarification")
	}
	var matched *task.ClarificationRequest
	var hasPending bool
	for i := range details.ClarificationRequests {
		request := &details.ClarificationRequests[i]
		hasPending = hasPending || request.Status == task.ClarificationPending
		if request.TaskID != current.ID || request.CallID != call.CallID {
			continue
		}
		if matched != nil || !sameAgentClarificationInput(*request, input) {
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
		matched = request
	}
	if matched != nil {
		if matched.WaitScope == task.WaitScopeStep {
			if matched.TaskRevision == nil || current.CurrentRevision == nil || *matched.TaskRevision != *current.CurrentRevision ||
				call.TaskFence == nil || call.TaskFence.TaskRevision != *current.CurrentRevision ||
				matched.BlockedStepID == "" || matched.ToolName != call.Name || !bytes.Equal(matched.RequestHash, requestHash[:]) {
				return AgentToolResult{Status: AgentToolUnknown}, nil
			}
			if _, err := cloudDSHToolCallProgress(ctx, current, call); err != nil {
				return AgentToolResult{Status: AgentToolUnknown}, nil
			}
		}
		switch matched.Status {
		case task.ClarificationPending:
			if matched.Answer != "" || matched.RespondedAt != nil {
				return AgentToolResult{Status: AgentToolUnknown}, nil
			}
			if matched.WaitScope == "step" {
				return AgentToolResult{Status: AgentToolNeedsUser,
					Output: "This clarification is waiting for your response. Continue only with independent authorized work.",
					DeferredGate: &AgentToolDeferredGate{RequestID: matched.ID, RequestVersion: matched.Version,
						RequestKind: "clarification", TaskRevision: *matched.TaskRevision, StepID: matched.BlockedStepID,
						CallID: call.CallID, ToolName: call.Name, RequestHash: append([]byte(nil), matched.RequestHash...),
						OperationKey: matched.OperationKey, OperationID: matched.OperationID}}, nil
			}
			return AgentToolResult{Status: AgentToolNeedsUser}, nil
		case task.ClarificationAnswered:
			answer, valid := agentClarificationAnswerResult(*matched)
			if !valid || matched.RespondedAt == nil ||
				current.Status != task.StatusRunning || current.Lease.Owner != claimed.Lease.Owner ||
				current.Lease.Version != claimed.Lease.Version || current.Lease.ExpiresAt == nil || !current.Lease.ExpiresAt.After(time.Now()) {
				return AgentToolResult{Status: AgentToolUnknown}, nil
			}
			return AgentToolResult{Status: AgentToolSucceeded, Output: answer}, nil
		default:
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
	}
	if recovering || hasPending {
		return AgentToolResult{Status: AgentToolUnknown}, nil
	}
	if current.Status != task.StatusRunning || current.Lease.Owner == "" || current.Lease.Owner != claimed.Lease.Owner ||
		current.Lease.Version != claimed.Lease.Version || current.Lease.ExpiresAt == nil || !current.Lease.ExpiresAt.After(time.Now()) {
		return AgentToolResult{Status: AgentToolUnknown}, nil
	}
	sequence := maxStepSequence(details.Steps)
	if current.Usage.ToolCalls >= current.Budget.ToolCalls {
		if sequence == int64(^uint64(0)>>1) {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "task step sequence is exhausted")
		}
		step, err := newAgentStep(current.ID, sequence+1, "budget", task.StepWaitingUser,
			"Tool call budget reached", "The task is paused before another tool call.")
		if err != nil {
			return AgentToolResult{}, err
		}
		if err := b.commitProgress(ctx, current, step, current.Usage, task.StatusWaitingUser, "tool_call_budget", "task.waiting_user", nil); err != nil {
			return AgentToolResult{}, err
		}
		return AgentToolResult{Status: AgentToolNeedsUser}, nil
	}
	if sequence > int64(^uint64(0)>>1)-2 {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "task step sequence is exhausted")
	}
	version := nextClarificationVersion(details.ClarificationRequests)
	if version < 1 {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "clarification version is exhausted")
	}
	id, err := domain.NewPendingRequestID()
	if err != nil {
		return AgentToolResult{}, fmt.Errorf("generate dsh clarification ID: %w", err)
	}
	modelStep, err := newAgentStep(current.ID, sequence+1, "model", task.StepSucceeded,
		"DSH model asked for clarification", "The DSH model paused before continuing the task.")
	if err != nil {
		return AgentToolResult{}, err
	}
	step, err := newAgentStep(current.ID, sequence+2, "clarification", task.StepWaitingUser,
		"The Agent needs clarification", input.Question)
	if err != nil {
		return AgentToolResult{}, err
	}
	modelStep.TaskRevision = current.CurrentRevision
	step.TaskRevision = current.CurrentRevision
	request := &task.ClarificationRequest{
		ID: id, TaskID: current.ID, Version: version, ModelStepID: modelStep.ID,
		CallID: call.CallID, Question: input.Question, Questions: input.Questions,
		AnswerFormat: task.ClarificationAnswerStructured, Status: task.ClarificationPending,
		RequestHash: append([]byte(nil), requestHash[:]...), OperationKey: agentOperationKey(call.CallID),
	}
	if len(input.Questions) == 0 {
		request.AnswerFormat = task.ClarificationAnswerFreeText
	}
	if current.CurrentRevision != nil {
		revision := *current.CurrentRevision
		if call.TaskFence == nil || call.TaskFence.TaskRevision != revision {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "DSH clarification revision fence changed")
		}
		request.WaitScope, request.BlockedStepID, request.TaskRevision = "step", step.ID, &revision
		request.ToolName = call.Name
	}
	usage := cloneTaskUsage(current.Usage)
	usage.ToolCalls++
	var toolCallProgress *TaskToolCallProgress
	if request.WaitScope == task.WaitScopeStep {
		progress, progressErr := cloudDSHToolCallProgress(ctx, current, call)
		if progressErr != nil {
			return AgentToolResult{}, progressErr
		}
		progress.Phase, progress.DetailState = string(step.Status), "not_recorded"
		toolCallProgress = &progress
	}
	payload, err := agentStepEvent(step, usage, map[string]any{
		"clarification_id": request.ID, "clarification_version": request.Version,
		"call_id": call.CallID, "source": "cloud_dsh",
	})
	if err != nil {
		return AgentToolResult{}, err
	}
	status, waitingReason, eventType := task.StatusWaitingUser, "clarification_required", "task.waiting_user"
	if request.WaitScope == "step" {
		status, waitingReason, eventType = task.StatusRunning, "", "task.step_waiting_user"
	}
	_, err = b.store.CommitTaskProgress(ctx, TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: status, CurrentStep: step.ID, Result: current.Result,
		WaitingReason: waitingReason, Usage: usage, ToolCall: toolCallProgress,
		Steps: []task.Step{modelStep, step}, Event: task.Event{TaskID: current.ID, Type: eventType, Payload: payload},
		ClarificationRequest: request,
	})
	if err != nil {
		return AgentToolResult{}, err
	}
	result := AgentToolResult{Status: AgentToolNeedsUser}
	if request.WaitScope == "step" && request.TaskRevision != nil {
		result.Output = "This clarification is waiting for your response. Continue only with independent authorized work."
		result.DeferredGate = &AgentToolDeferredGate{RequestID: request.ID, RequestVersion: request.Version,
			RequestKind: "clarification", TaskRevision: *request.TaskRevision, StepID: request.BlockedStepID,
			CallID: call.CallID, ToolName: call.Name, RequestHash: append([]byte(nil), request.RequestHash...),
			OperationKey: request.OperationKey, OperationID: request.OperationID}
	}
	return result, nil
}

// reconcileCheckpointedCall resolves an operation already present in the
// durable Morde ledger without running ordinary Prepare or charging another
// tool call. It returns handled=false only when a fresh call or a previously
// prepared operation can continue through the normal budgeted path.
func (b *CloudDSHToolBroker) reconcileCheckpointedCall(ctx context.Context, claimed task.Task, call ModelToolCall, checkpointOutput *string) (AgentToolResult, bool, error) {
	originalCall := call
	current, err := b.runtime.currentTaskForOperationReconciliation(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	originalArguments, err := validateAgentToolArguments(call.Arguments)
	if err != nil {
		return AgentToolResult{}, true, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
	}
	planStepMetadata, err := extractCloudDSHPlanStepArguments(call.Arguments)
	if err != nil {
		return AgentToolResult{}, true, domain.InvalidArgument("tool_call.arguments", "dsh plan step metadata is invalid")
	}
	arguments := planStepMetadata.BusinessArgs
	call.Arguments = string(arguments)
	mapping, ok := runtimeToolMappingByName(call.Name)
	if !ok || !validRuntimeToolArguments(mapping, arguments) {
		return AgentToolResult{}, true, domain.NewError(domain.CodeForbidden, "dsh tool is not available for this Host")
	}
	operationKey := agentOperationKey(call.CallID)
	hash, err := agentOperationHash(call.Name, originalArguments)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	details, err := b.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	step, reusedStep := cloudDSHToolStepForCall(details.Steps, current, call)
	if !reusedStep {
		step, err = newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", task.StepRunning,
			"Recover cloud dsh tool: "+call.Name, "Checking the exact prior Host operation and current authorization.")
		if err != nil {
			return AgentToolResult{}, true, err
		}
	}
	usage := cloneTaskUsage(current.Usage)
	pause := func(summary string) (AgentToolResult, bool, error) {
		result, err := b.pauseUnknown(ctx, current, step, usage, operationKey, summary)
		return result, true, err
	}
	pendingApproval := details.PendingRequest
	if pendingApproval != nil && pendingApproval.CallID == call.CallID {
		if pendingApproval.TaskID != current.ID || pendingApproval.Kind != "approval" || pendingApproval.ToolName != call.Name ||
			!bytes.Equal(pendingApproval.RequestHash, hash[:]) {
			_, lookupErr := b.store.GetOperation(ctx, current.OwnerID, current.ID, operationKey)
			if domain.CodeOf(lookupErr) == domain.CodeNotFound && checkpointOutput == nil {
				result, err := b.commitApprovalMismatch(ctx, current, call.Name, details.Steps)
				return result, true, err
			}
			return pause("The saved approval does not match this exact checkpointed tool call.")
		}
		if pendingApproval.Status == task.PendingRequestRejected || pendingApproval.Status == task.PendingRequestExpired {
			if pendingApproval.Decision != task.PendingDecisionReject {
				return pause("The saved rejection decision is invalid.")
			}
			result := AgentToolResult{Status: AgentToolFailed, Output: "The user rejected this exact action. It was not executed."}
			decision := "reject"
			failureSummary := "The user rejected this exact action; it was not dispatched."
			if pendingApproval.Status == task.PendingRequestExpired {
				if pendingApproval.ExpiresAt == nil || pendingApproval.RespondedAt == nil || pendingApproval.RespondedAt.Before(*pendingApproval.ExpiresAt) {
					return pause("The saved approval expiry is invalid.")
				}
				result.Output = "The approval expired. This exact action was not executed."
				decision = "expired"
				failureSummary = "The approval expired; this exact action was not dispatched."
			}
			if checkpointOutput != nil && *checkpointOutput != dshToolResultText(result) {
				return pause("The checkpointed rejection result differs from the saved user decision.")
			}
			_, lookupErr := b.store.GetOperation(ctx, current.OwnerID, current.ID, operationKey)
			if domain.CodeOf(lookupErr) != domain.CodeNotFound {
				return pause("A rejected approval has a conflicting operation ledger entry.")
			}
			if checkpointOutput == nil {
				step.Status, step.Summary = task.StepFailed, failureSummary
				if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
					"tool": call.Name, "operation_key": operationKey, "operation_status": result.Status, "approval_decision": decision,
				}); err != nil {
					return AgentToolResult{}, true, err
				}
			}
			return result, true, nil
		}
	}
	operation, err := b.store.GetOperation(ctx, current.OwnerID, current.ID, operationKey)
	if domain.CodeOf(err) == domain.CodeNotFound {
		if checkpointOutput != nil {
			return pause("A checkpointed tool result has no matching operation ledger entry.")
		}
		return AgentToolResult{}, false, nil
	}
	if err != nil {
		return pause("The prior tool operation could not be read safely.")
	}
	workspaceID, workspaceErr := runtimeToolOperationWorkspaceID(mapping, arguments, current)
	if operation.ID == "" || !domain.ValidOperationID(operation.ID) || operation.TaskID != current.ID || operation.Key != operationKey ||
		workspaceErr != nil || operation.HostID != current.HostID || operation.WorkspaceID != workspaceID ||
		!sameTaskInputRevision(operation.InputRevision, current.InputRevision) ||
		!operationWorkspaceCheckpointMatches(operation, current) ||
		(operation.WorkspaceID != "" && operation.BindingVersion < 1) ||
		(operation.WorkspaceID == "" && operation.BindingVersion != 0) || !bytes.Equal(operation.RequestHash, hash[:]) {
		return pause("The stored tool operation does not match this exact checkpointed request.")
	}
	if operation.Status == task.OperationPrepared {
		if checkpointOutput != nil {
			return pause("A checkpointed tool result is not backed by a dispatched ledger operation.")
		}
		return AgentToolResult{}, false, nil
	}
	request := AgentToolRequest{
		Task: current, Call: originalCall, StepID: step.ID, Arguments: arguments, OperationRequestHash: append([]byte(nil), hash[:]...),
		OperationKey: operationKey, OperationID: operation.ID,
		RequiredScope: mapping.scope, WorkspaceID: workspaceID,
	}
	if b.stepOutputCaptureEnabled && call.Name == runtimeToolShellExec && request.WorkspaceID != "" &&
		domain.ValidStepID(request.StepID) && domain.ValidOperationID(request.OperationID) {
		capture := newTaskStepOutputCaptureExecution(TaskStepOutputCaptureIdentity{})
		ctx = withTaskStepOutputCaptureExecution(ctx, capture)
		defer capture.clearBytes()
	}
	if operation.Status == task.OperationDispatched {
		operation, err = b.store.UpdateOperation(ctx, OperationUpdate{
			TaskID: current.ID, OperationKey: operationKey, LeaseOwner: current.Lease.Owner,
			LeaseVersion: current.Lease.Version, Status: task.OperationUnknown,
		})
		if err != nil {
			return pause("The dispatched operation could not be durably marked for reconciliation.")
		}
	}
	if operation.Status != task.OperationUnknown && operation.Status != task.OperationSucceeded && operation.Status != task.OperationFailed {
		return pause("The prior tool operation is not in a recoverable ledger state.")
	}
	operation, result, terminal, err := b.reconcile(ctx, request, operation, step, usage)
	if err != nil || !terminal {
		return result, true, err
	}
	if result.Status == AgentToolUnknown || result.Status == AgentToolNeedsUser {
		return result, true, nil
	}
	if checkpointOutput != nil && *checkpointOutput != dshToolResultText(result) {
		return pause("The checkpointed tool result differs from the exact ledger result.")
	}
	result, err = b.commitResult(ctx, current, step, usage, call.Name, result)
	return result, true, err
}

func dshToolResultText(result AgentToolResult) string {
	if result.Status == AgentToolFailed {
		return "Tool failed: " + result.Output
	}
	return result.Output
}

// PauseRecovery moves an unresolved restored session out of the worker claim
// queue. It records no checkpoint contents or tool arguments in the task event.
func (b *CloudDSHToolBroker) PauseRecovery(ctx context.Context, claimed task.Task) error {
	return b.PauseRecoveryDiagnostic(ctx, claimed, AgentRecoveryDiagnostic{})
}

// PauseRecoveryDiagnostic persists only allowlisted details about the failing
// recovery stage. The worker must not pass the underlying runtime error.
func (b *CloudDSHToolBroker) PauseRecoveryDiagnostic(ctx context.Context, claimed task.Task, diagnostic AgentRecoveryDiagnostic) error {
	diagnostic = safeAgentRecoveryDiagnostic(diagnostic)
	if diagnostic.ReasonCode == AgentRecoveryReasonRuntimeProtocolMismatch {
		// This diagnosis needs the stopped-Agent Store fence below.
		diagnostic.ReasonCode = AgentRecoveryReasonUnclassifiedRuntime
	}
	return b.pauseRecovery(ctx, claimed, AgentModelFailureDiagnostic{}, diagnostic)
}

// PauseStoppedRecoveryDiagnostic only reports a proven protocol mismatch for
// an earlier Agent. The Store checks the exact stopped Agent and its receipt
// while holding the Task lease; no claim is made about earlier side effects.
func (b *CloudDSHToolBroker) PauseStoppedRecoveryDiagnostic(ctx context.Context, claimed task.Task, diagnostic AgentRecoveryDiagnostic) error {
	if ctx == nil || diagnostic.Stage != AgentRecoveryStageCloudDSHRun || diagnostic.ReasonCode != AgentRecoveryReasonRuntimeProtocolMismatch ||
		claimed.AgentGeneration < 1 || claimed.AgentInstanceID == "" || claimed.AgentSessionID == "" || claimed.Authorization.Version < 1 ||
		claimed.CurrentRevision == nil || claimed.DesiredRevision == nil || *claimed.CurrentRevision != *claimed.DesiredRevision {
		return domain.InvalidArgument("recovery", "stopped recovery diagnostic is invalid")
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	details, err := b.store.GetTask(persistCtx, claimed.ID, claimed.OwnerID)
	if err != nil {
		return err
	}
	current := details.Task
	if current.Status != task.StatusRunning || current.Lease.Owner != claimed.Lease.Owner || current.Lease.Version != claimed.Lease.Version ||
		current.Lease.ExpiresAt == nil || !current.Lease.ExpiresAt.After(time.Now()) ||
		current.AgentGeneration != claimed.AgentGeneration || current.AgentInstanceID != claimed.AgentInstanceID ||
		current.AgentSessionID != claimed.AgentSessionID || current.Authorization.Version != claimed.Authorization.Version ||
		current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != *claimed.CurrentRevision ||
		*current.DesiredRevision != *current.CurrentRevision || current.CheckpointThroughSequence != claimed.CheckpointThroughSequence ||
		!bytes.Equal(current.CheckpointDigest, claimed.CheckpointDigest) {
		return domain.NewError(domain.CodeConflict, "stopped Task recovery fence changed")
	}
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepUnknown,
		"任务恢复失败", terminalDeliveryRuntimeProtocolMismatchDiagnosis)
	if err != nil {
		return err
	}
	payload, err := agentStepEvent(step, current.Usage, map[string]any{"phase": "recovery", "source": "cloud_dsh",
		"recovery_stage": AgentRecoveryStageCloudDSHRun, "recovery_reason": AgentRecoveryReasonRuntimeProtocolMismatch})
	if err != nil {
		return err
	}
	var event map[string]any
	if err := json.Unmarshal(payload, &event); err != nil {
		return err
	}
	event["reason"] = "dsh_recovery_unresolved"
	payload, err = json.Marshal(event)
	if err != nil {
		return err
	}
	_, err = b.store.CommitTaskProgress(persistCtx, TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusWaitingUser, CurrentStep: step.ID, Result: current.Result, WaitingReason: "dsh_recovery_unresolved",
		Usage: current.Usage, Steps: []task.Step{step}, Event: task.Event{TaskID: current.ID, Type: "task.waiting_user", Payload: payload},
		StoppedRecoveryFence: &TaskStoppedRecoveryFence{AgentInstanceID: current.AgentInstanceID,
			AgentGeneration: current.AgentGeneration, AgentSessionID: current.AgentSessionID,
			AuthorizationVersion: current.Authorization.Version, TaskRevision: *current.CurrentRevision,
			CheckpointThroughSequence: current.CheckpointThroughSequence, CheckpointDigest: append([]byte(nil), current.CheckpointDigest...)},
	})
	return err
}

// PauseModelRecovery records an allowlisted model failure category without
// persisting provider response content, request data, or credentials.
func (b *CloudDSHToolBroker) PauseModelRecovery(ctx context.Context, claimed task.Task, category string) error {
	return b.PauseModelRecoveryDiagnostic(ctx, claimed, AgentModelFailureDiagnostic{Category: category})
}

// PauseModelRecoveryDiagnostic persists only allowlisted response-validation
// details. It excludes model text, tool arguments, and provider credentials.
func (b *CloudDSHToolBroker) PauseModelRecoveryDiagnostic(ctx context.Context, claimed task.Task, diagnostic AgentModelFailureDiagnostic) error {
	diagnostic = safeAgentModelFailureDiagnostic(diagnostic)
	return b.pauseRecovery(ctx, claimed, diagnostic, AgentRecoveryDiagnostic{})
}

// PauseModelRecoveryAfterLadderExhaustion records the terminal state once a
// retry ladder spent its budget (attempts retries on reason). The persisted
// step carries the ladder-exhausted marker and the §4.3 user-visible text
// for that reason; no provider text, stack trace, or raw error is stored.
// The route worker owns its durable retry ladder independently.
func (b *CloudDSHToolBroker) PauseModelRecoveryAfterLadderExhaustion(ctx context.Context, claimed task.Task, reason FailoverReason, attempts int) error {
	if _, ok := failoverReasonStrategies[reason]; !ok {
		return domain.InvalidArgument("failover_reason", "unknown failover reason cannot end a retry ladder")
	}
	return b.PauseModelRecoveryDiagnostic(ctx, claimed, AgentModelFailureDiagnostic{
		Category: "model_retry_ladder_exhausted", LadderExhausted: true, Attempts: attempts, Reason: reason,
	})
}

func safeAgentRecoveryDiagnostic(value AgentRecoveryDiagnostic) AgentRecoveryDiagnostic {
	switch value.Stage {
	case AgentRecoveryStageCloudDSHRun:
		if value.ReasonCode != AgentRecoveryReasonUnclassifiedRuntime && value.ReasonCode != AgentRecoveryReasonRuntimeStartFailedBeforeDispatch &&
			value.ReasonCode != AgentRecoveryReasonRuntimeStartInvalid && value.ReasonCode != AgentRecoveryReasonRuntimeProtocolMismatch {
			value.ReasonCode = ""
		}
		value.FailureStage = ""
	case AgentRecoveryStageCloudDSHStartup:
		if !IsCloudDSHFreshStartupFailure(value.ReasonCode) {
			return AgentRecoveryDiagnostic{}
		}
		switch value.FailureStage {
		case "pre_model_tool_setup", "pre_model_session_setup", "pre_model_runtime_transport", "pre_model_runtime_frame",
			"pre_model_handshake", "pre_model_pending_messages", "pre_model_initial_input", "pre_model_start_frame",
			"pre_model_runtime_reported_failure", "pre_model_checkpoint_read", "pre_model_checkpoint_write",
			"pre_model_checkpoint_persist", "pre_model_model_admission", "task_protocol_start_invalid",
			"task_child_start_failed", "task_guardian_arm", "task_guardian_started", "task_process_admission_rejected",
			"task_process_admission_send", "task_protocol_admission_rejected", "task_start_frame_invalid", "task_start_frame_send",
			"runtime_control_read", "runtime_control_ready", "runtime_control_start", "runtime_control_start_validation",
			"runtime_handshake_response", "runtime_handshake_timeout", "runtime_handshake_write", "runtime_process_pipes",
			"runtime_supervisor_start", "runtime_protocol_mismatch", "stale_runtime_recovery", "container_attach", "container_create",
			"container_preflight", "container_preflight_cleanup", "container_start", "container_started_inspect",
			"guardian_arm", "guardian_arm_cleanup", "guardian_started", "image_validation", "launch_identity",
			"script_path", "startup_expired", "workspace_mount":
		default:
			value.FailureStage = ""
		}
	default:
		return AgentRecoveryDiagnostic{}
	}
	return value
}

// IsCloudDSHFreshStartupFailure is the closed set of failures that the Worker
// may report only after proving that the fresh Task did not dispatch work.
func IsCloudDSHFreshStartupFailure(reason string) bool {
	switch reason {
	case AgentRecoveryReasonFreshWebModelToolsUnsupported, AgentRecoveryReasonFreshWebToolsDisabled,
		AgentRecoveryReasonFreshWebToolsUnavailable, AgentRecoveryReasonFreshWebCapabilityUnavailable, AgentRecoveryReasonFreshSelectedMCPToolCapacity,
		AgentRecoveryReasonFreshRuntimeStartFailed, AgentRecoveryReasonFreshRuntimeStartInvalid, AgentRecoveryReasonFreshRuntimeProtocolMismatch:
		return true
	default:
		return false
	}
}

func freshCloudDSHStartupFenceMatches(claimed, current task.Task) bool {
	if current.CheckpointThroughSequence != -1 || len(current.CheckpointDigest) != 0 ||
		claimed.AgentGeneration < 0 || claimed.AgentGeneration > 1 || current.AgentGeneration != claimed.AgentGeneration ||
		current.AgentInstanceID != claimed.AgentInstanceID || current.AgentSessionID != claimed.AgentSessionID ||
		current.Authorization.Version < 1 || current.Authorization.Version != claimed.Authorization.Version ||
		current.CurrentRevision == nil || claimed.CurrentRevision == nil || current.DesiredRevision == nil ||
		*current.CurrentRevision != *claimed.CurrentRevision || *current.DesiredRevision != *current.CurrentRevision {
		return false
	}
	return current.AgentGeneration == 0 && current.AgentInstanceID == "" && current.AgentSessionID == "" ||
		current.AgentGeneration == 1 && current.AgentInstanceID != "" && current.AgentSessionID != ""
}

func safeAgentModelFailureDiagnostic(value AgentModelFailureDiagnostic) AgentModelFailureDiagnostic {
	switch value.Stage {
	case "model_response_validation", "model_call_reservation":
	case "model_gateway":
		if value.ReasonCode != TaskModelRetryAfterHorizonReason && value.ReasonCode != TaskModelRecoveryAttemptsExhaustedReason {
			value.Stage = ""
		}
	default:
		value.Stage = ""
	}
	switch value.Category {
	case "authentication_rejected", "access_rejected", "rate_limited", "quota_exhausted", "invalid_request",
		"unavailable", "timeout", "transport", "invalid_response", "empty_response", "truncated_response", "upstream_error", "usage_unknown", "unsupported",
		"client_request_invalid", "context_length_exceeded", "provider_invalid_request", "provider_unsupported_parameter", "provider_context_length_exceeded",
		"provider_model_not_found", "provider_permission_denied", "provider_invalid_api_key", "provider_rate_limited",
		"provider_quota_exhausted", "provider_server_error", "provider_request_rejected", "attachment_reader_unavailable", "stream_result_mismatch", "unauthorized_tool",
		"model_retry_ladder_exhausted", "task_budget_exhausted":
	default:
		value.Category = "unknown"
	}
	if _, ok := failoverReasonStrategies[value.Reason]; !ok {
		value.Reason = ""
	}
	if value.Attempts < 0 {
		value.Attempts = 0
	}
	switch value.ReasonCode {
	case "response_shape_invalid", "tool_call_metadata_invalid", "task_has_no_authorized_tools", "tool_not_in_task_allowlist", "tool_arguments_not_object",
		"task_budget_reservation_exceeded", TaskModelToolBatchTruncatedReason, TaskModelOutputLimitNoVisibleResultReason:
	case TaskModelBudgetStageMinimumReason:
		if value.Stage != "model_call_reservation" || value.Category != "quota_exhausted" {
			value.ReasonCode = ""
		}
	case TaskModelRetryAfterHorizonReason:
		if value.Stage != "model_gateway" || value.Category != "rate_limited" {
			value.ReasonCode = ""
		}
	case TaskModelRecoveryAttemptsExhaustedReason:
		if value.Stage != "model_gateway" || (value.Category != "rate_limited" && value.Category != "unavailable") {
			value.ReasonCode = ""
		}
	default:
		value.ReasonCode = ""
	}
	if !agentToolNamePattern.MatchString(value.ToolName) {
		value.ToolName = ""
	}
	if !ValidDSHModelToolCallID(value.ToolCallID) {
		value.ToolCallID = ""
	}
	return value
}

func (b *CloudDSHToolBroker) pauseRecovery(ctx context.Context, claimed task.Task, diagnostic AgentModelFailureDiagnostic,
	recoveryDiagnostic AgentRecoveryDiagnostic) error {
	if ctx == nil {
		return domain.InvalidArgument("context", "recovery context is required")
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	details, err := b.store.GetTask(persistCtx, claimed.ID, claimed.OwnerID)
	if err != nil {
		return err
	}
	current := details.Task
	if current.Status != task.StatusRunning || current.Lease.Owner != claimed.Lease.Owner || current.Lease.Version != claimed.Lease.Version ||
		current.Lease.ExpiresAt == nil || !current.Lease.ExpiresAt.After(time.Now()) {
		return nil
	}
	if recoveryDiagnostic.Stage == AgentRecoveryStageCloudDSHStartup &&
		freshCloudDSHStartupFenceMatches(claimed, current) {
		summary := TaskTerminalDeliveryFailureExplanation(recoveryDiagnostic.ReasonCode)
		step, stepErr := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepFailed,
			"任务启动失败", summary)
		if stepErr != nil {
			return stepErr
		}
		metadata := map[string]any{"phase": "startup", "source": "cloud_dsh", "recovery_stage": recoveryDiagnostic.Stage,
			"recovery_reason": recoveryDiagnostic.ReasonCode}
		if recoveryDiagnostic.FailureStage != "" {
			metadata["startup_stage"] = recoveryDiagnostic.FailureStage
		}
		payload, payloadErr := agentStepEvent(step, current.Usage, metadata)
		if payloadErr != nil {
			return payloadErr
		}
		_, commitErr := b.store.CommitTaskProgress(persistCtx, TaskProgress{
			TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			Status: task.StatusFailed, CurrentStep: step.ID, Result: current.Result, Usage: current.Usage,
			Steps: []task.Step{step}, Event: task.Event{TaskID: current.ID, Type: "task.result", Payload: payload},
			FreshStartupFence: &TaskFreshStartupFence{AgentInstanceID: current.AgentInstanceID,
				AgentGeneration: current.AgentGeneration, AgentSessionID: current.AgentSessionID,
				AuthorizationVersion: current.Authorization.Version},
		})
		return commitErr
	}
	if recoveryDiagnostic.Stage == AgentRecoveryStageCloudDSHStartup {
		// A stale or restored Task cannot inherit the fresh attempt's no-dispatch proof.
		recoveryDiagnostic = AgentRecoveryDiagnostic{Stage: AgentRecoveryStageCloudDSHRun, ReasonCode: AgentRecoveryReasonUnclassifiedRuntime}
	}
	title := "Review cloud task recovery"
	summary := "The recovered cloud task could not be safely resumed; it has been paused for review."
	waitingReason := "dsh_recovery_unresolved"
	if recoveryDiagnostic.Stage == AgentRecoveryStageCloudDSHRun && recoveryDiagnostic.ReasonCode == AgentRecoveryReasonRuntimeStartInvalid {
		title = "任务恢复失败"
		summary = "任务恢复时，执行环境未接受启动信息；先前操作是否完成仍需核对。请联系管理员检查服务和执行环境版本。"
	}
	if diagnostic.Category != "" {
		summary = "The model request could not be verified (category: " + diagnostic.Category + "); retry after checking the model connection."
		if diagnostic.Stage != "" {
			summary += " failure_stage: " + diagnostic.Stage + "."
		}
		if diagnostic.ReasonCode != "" {
			summary += " diagnostic_reason: " + diagnostic.ReasonCode + "."
		}
		if diagnostic.ToolName != "" {
			summary += " tool_name: " + diagnostic.ToolName + "."
		}
		if diagnostic.ToolCallID != "" {
			summary += " tool_call_id: " + diagnostic.ToolCallID + "."
		}
		if modelFailureToolNotDispatched(diagnostic) {
			summary += " tool_dispatched: false."
		}
	}
	if diagnostic.Category == "context_length_exceeded" || diagnostic.Category == "provider_context_length_exceeded" {
		title = "消息超过模型输入上限"
		summary = "消息及上下文超过当前模型输入上限，原文已保留；请缩短后重新发送。"
		waitingReason = "model_context_limit"
	}
	if diagnostic.Category == "usage_unknown" {
		title = "模型调用结果待核对"
		summary = "模型调用的结果或用量尚未确认，任务已暂停；请先核对后再决定是否恢复。"
	}
	if diagnostic.Category == "authentication_rejected" || diagnostic.Category == "access_rejected" ||
		diagnostic.Category == "provider_invalid_api_key" || diagnostic.Category == "provider_permission_denied" {
		title = "模型服务认证未通过"
		summary = "模型服务的认证或授权未通过，任务已暂停；请检查模型连接及授权。"
	}
	if diagnostic.Category == "rate_limited" || diagnostic.Category == "provider_rate_limited" {
		title = "模型服务暂时限流"
		summary = "模型服务暂时限流，任务已暂停；本次调用结果和用量如尚未确认，需先核对后再恢复。"
		if diagnostic.ReasonCode == TaskModelRetryAfterHorizonReason {
			summary = "模型服务要求等待超过 24 小时，任务已暂停。已完成的操作和结果仍保留在当前任务中。"
		}
	}
	if diagnostic.ReasonCode == TaskModelRecoveryAttemptsExhaustedReason {
		title = "模型重试已耗尽"
		summary = "两次重试均被模型服务拒绝，任务已暂停。已完成的操作和结果仍保留在当前任务中。"
	}
	if diagnostic.Category == "attachment_reader_unavailable" {
		title = "当前模型无法读取附件"
		summary = "当前模型无法读取附件，请切换到支持工具的模型，或将附件内容粘贴到对话中。"
		waitingReason = "model_attachment_unavailable"
	}
	if diagnostic.Category == "stream_result_mismatch" {
		title = "回复已中断"
		summary = "已显示的部分回复与模型最终结果不一致，回复已中断；请重新发送消息。"
		waitingReason = "model_stream_interrupted"
	}
	if diagnostic.LadderExhausted {
		// Terminal state: the retry ladder spent its budget. The user
		// text comes from the ladder message builder (reason case and
		// attempt count only), never from provider text or a stack trace,
		// and only names where it got stuck, what was tried, and what is
		// needed. It is shown only when the failure maps to a §4.3 case;
		// other exhausted ladders keep the generic pause text.
		title = "模型重试已耗尽"
		waitingReason = "model_retry_ladder_exhausted"
		attempts := diagnostic.Attempts
		if attempts < 0 {
			attempts = 0
		}
		classification := ErrorClassification{Reason: diagnostic.Reason, Strategy: FailoverStrategyFor(diagnostic.Reason)}
		if message, ok := LadderExhaustedUserMessage(classification, attempts); ok {
			summary = message
		} else {
			summary = "模型服务暂时无法恢复，任务已暂停；请稍后再试。"
		}
	}
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepUnknown,
		title, summary)
	if err != nil {
		return err
	}
	step.ToolName = diagnostic.ToolName
	metadata := map[string]any{"phase": "recovery", "source": "cloud_dsh"}
	if diagnostic.Stage != "" {
		metadata["failure_stage"] = diagnostic.Stage
	}
	if diagnostic.Category != "" {
		metadata["failure_category"] = diagnostic.Category
	}
	if diagnostic.ReasonCode != "" {
		metadata["failure_reason"] = diagnostic.ReasonCode
	}
	if diagnostic.ToolName != "" {
		metadata["tool_name"] = diagnostic.ToolName
	}
	if diagnostic.ToolCallID != "" {
		metadata["tool_call_id"] = diagnostic.ToolCallID
	}
	if modelFailureToolNotDispatched(diagnostic) {
		metadata["tool_dispatched"] = false
	}
	if diagnostic.LadderExhausted {
		metadata["ladder_exhausted"] = true
		metadata["retry_attempts"] = max(diagnostic.Attempts, 0)
		if _, ok := failoverReasonStrategies[diagnostic.Reason]; ok {
			metadata["failover_reason"] = string(diagnostic.Reason)
		}
	}
	if recoveryDiagnostic.Stage != "" {
		metadata["recovery_stage"] = recoveryDiagnostic.Stage
	}
	if recoveryDiagnostic.ReasonCode != "" {
		metadata["recovery_reason"] = recoveryDiagnostic.ReasonCode
	}
	return b.commitProgress(persistCtx, current, step, current.Usage, task.StatusWaitingUser, waitingReason, "task.waiting_user", metadata)
}

func modelFailureToolNotDispatched(diagnostic AgentModelFailureDiagnostic) bool {
	return diagnostic.Category == "unauthorized_tool" || diagnostic.ReasonCode == "tool_call_metadata_invalid" ||
		diagnostic.ReasonCode == "tool_arguments_not_object"
}

func (b *CloudDSHToolBroker) commitResult(ctx context.Context, current task.Task, step task.Step, usage task.Usage, name string, result AgentToolResult) (AgentToolResult, error) {
	ctx = withReconciledTaskToolActivity(ctx)
	capture := taskStepOutputCaptureExecutionFromContext(ctx)
	ctx = withTaskToolShellExecutionEvidence(ctx, name, result)
	if result.Status == AgentToolFailed {
		result = safeCloudDSHToolFailureResult(name, result)
	}
	step.Status, step.Summary = task.StepSucceeded, "The cloud dsh tool completed and its result was saved."
	eventDetail := map[string]any{"tool": name, "operation_status": result.Status, "reused": true}
	if result.Status == AgentToolFailed {
		step.Status, step.Summary = task.StepFailed, "The Host runtime reported a definitive tool failure."
		ctx = withTaskToolResultEvidence(ctx, "execute", taskToolExecutionFailureReason)
		eventDetail["failure_reason"] = taskToolExecutionFailureReason
	}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", eventDetail); err != nil {
		return AgentToolResult{}, err
	}
	if capture != nil {
		b.persistTaskStepOutputCapture(ctx, capture)
	}
	result.Output = boundedToolOutput(result.Output)
	return result, nil
}

const safeCloudDSHToolFailureOutput = `{"error":"tool_execution_failed"}`

var safeRuntimeToolFailureCodes = map[string]struct{}{
	"desktop_geometry_changed":    {},
	"invalid_browser_handoff":     {},
	"invalid_browser_observation": {},
	"invalid_browser_result":      {},
	"invalid_browser_screenshot":  {},
	"invalid_browser_snapshot":    {},
	"invalid_desktop_screenshot":  {},
	"invalid_runtime_result":      {},
	"invalid_shell_result":        {},
	"invalid_window_list":         {},
	"project_gate_unavailable":    {},
	"runtime_operation_failed":    {},
}

func safeCloudDSHToolFailureResult(name string, result AgentToolResult) AgentToolResult {
	if result.Status != AgentToolFailed {
		return result
	}
	if name == runtimeToolShellExec {
		var shell taskStepShellOutput
		if decodeStrictRuntimeResult([]byte(result.Output), &shell) == nil && shell.ExitCode >= 0 && shell.ExitCode <= 255 {
			var snapshotBefore, snapshotAfter string
			if validSyncDigest(shell.WorkspaceSnapshotSHA256Before) && validSyncDigest(shell.WorkspaceSnapshotSHA256After) {
				snapshotBefore, snapshotAfter = shell.WorkspaceSnapshotSHA256Before, shell.WorkspaceSnapshotSHA256After
			}
			canonical, err := json.Marshal(taskStepShellOutput{
				ExitCode: shell.ExitCode, TimedOut: shell.TimedOut,
				StdoutTruncated: shell.StdoutTruncated || shell.Stdout != "",
				StderrTruncated: shell.StderrTruncated || shell.Stderr != "",
				TaskID:          shell.TaskID, WorkspaceID: shell.WorkspaceID, BindingVersion: shell.BindingVersion,
				WorkspaceViewID: shell.WorkspaceViewID, WorkspaceCheckpointRevision: shell.WorkspaceCheckpointRevision,
				WorkspaceManifestSHA256Before: shell.WorkspaceManifestSHA256Before,
				WorkspaceManifestSHA256After:  shell.WorkspaceManifestSHA256After, VerificationCheck: shell.VerificationCheck,
				WorkspaceSnapshotSHA256Before: snapshotBefore, WorkspaceSnapshotSHA256After: snapshotAfter,
			})
			if err == nil {
				result.Output = string(canonical)
				return result
			}
		}
	}

	var failure struct {
		Error   string `json:"error"`
		Message string `json:"message,omitempty"`
	}
	if validCloudDSHMCPJSON([]byte(result.Output)) && decodeStrictRuntimeResult([]byte(result.Output), &failure) == nil {
		if _, okay := safeRuntimeToolFailureCodes[failure.Error]; okay {
			if failure.Error != "desktop_geometry_changed" || failure.Message == "The screen size changed. Take a new screenshot before clicking." {
				if failure.Error == "desktop_geometry_changed" || failure.Message == "" {
					canonical, err := json.Marshal(failure)
					if err == nil {
						result.Output = string(canonical)
						return result
					}
				}
			}
		}
	}
	result.Output = safeCloudDSHToolFailureOutput
	return result
}

func (b *CloudDSHToolBroker) reconcile(ctx context.Context, request AgentToolRequest, operation task.Operation, step task.Step, usage task.Usage) (task.Operation, AgentToolResult, bool, error) {
	if operation.Status == task.OperationDispatched {
		var err error
		operation, err = b.store.UpdateOperation(ctx, OperationUpdate{
			TaskID: request.Task.ID, OperationKey: request.OperationKey, LeaseOwner: request.Task.Lease.Owner,
			LeaseVersion: request.Task.Lease.Version, Status: task.OperationUnknown,
		})
		if err != nil {
			return task.Operation{}, AgentToolResult{}, false, err
		}
	}
	if operation.Status == task.OperationUnknown || operation.Status == task.OperationSucceeded || operation.Status == task.OperationFailed {
		result, err := b.runtime.ReconcileOperation(ctx, request, operation)
		if err != nil || result.Status == AgentToolUnknown {
			paused, pauseErr := b.pauseUnknown(ctx, request.Task, step, usage, request.OperationKey, "The prior operation could not be safely reconciled.")
			return operation, paused, true, errors.Join(err, pauseErr)
		}
		// Reconciliation may be the first point at which the broker receives a
		// definitive Runtime result after a crash between dispatch and ledger
		// settlement. Bind the same typed check receipt before persisting that
		// recovered result. Already-terminal ledger results retain their stored
		// receipt and are not rewritten here.
		if operation.Status != task.OperationSucceeded && operation.Status != task.OperationFailed {
			result = attestReconciledTaskValidationShellResult(ctx, request, operation, result)
		}
		if result.Status == AgentToolNotFound {
			if operation.Status != task.OperationUnknown {
				paused, pauseErr := b.pauseUnknown(ctx, request.Task, step, usage, request.OperationKey, "The terminal operation no longer matches the authenticated Host runtime.")
				return operation, paused, true, pauseErr
			}
			operation, err = b.store.UpdateOperation(ctx, OperationUpdate{
				TaskID: request.Task.ID, OperationKey: request.OperationKey, LeaseOwner: request.Task.Lease.Owner,
				LeaseVersion: request.Task.Lease.Version, RuntimeGeneration: operation.RuntimeGeneration,
				RuntimeInstanceID: operation.RuntimeInstanceID, ControlVersion: operation.ControlVersion,
				RuntimeLeaseVersion: request.Task.Lease.Version, RearmAfterNotFound: true, Status: task.OperationPrepared,
			})
			if err != nil {
				paused, pauseErr := b.pauseUnknown(ctx, request.Task, step, usage, request.OperationKey, "The confirmed absent operation could not be safely rearmed.")
				return task.Operation{}, paused, true, errors.Join(err, pauseErr)
			}
			return operation, AgentToolResult{}, false, nil
		}
		if operation.Status == task.OperationSucceeded || operation.Status == task.OperationFailed {
			wantStatus := AgentToolSucceeded
			if operation.Status == task.OperationFailed {
				wantStatus = AgentToolFailed
			}
			if (result.Status != wantStatus && result.Status != AgentToolNeedsUser) ||
				!validCloudDSHToolImages(request.Call.Name, result) {
				paused, pauseErr := b.pauseUnknown(ctx, request.Task, step, usage, request.OperationKey, "The terminal ledger result changed during recovery.")
				return operation, paused, true, pauseErr
			}
			if result.Status == AgentToolFailed {
				result = safeCloudDSHToolFailureResult(request.Call.Name, result)
			}
			return operation, result, true, nil
		}
		operationStatus := task.OperationSucceeded
		if result.Status == AgentToolFailed {
			operationStatus = task.OperationFailed
		} else if result.Status != AgentToolSucceeded || len(result.Output) > maxAgentToolOutputBytes ||
			!validCloudDSHToolImages(request.Call.Name, result) {
			paused, pauseErr := b.pauseUnknown(ctx, request.Task, step, usage, request.OperationKey, "The reconciled operation result is unsupported.")
			return task.Operation{}, paused, true, pauseErr
		}
		if result.Status == AgentToolFailed {
			result = safeCloudDSHToolFailureResult(request.Call.Name, result)
		}
		operation, err = b.store.UpdateOperation(ctx, OperationUpdate{
			TaskID: request.Task.ID, OperationKey: request.OperationKey, LeaseOwner: request.Task.Lease.Owner,
			LeaseVersion: request.Task.Lease.Version, Status: operationStatus,
			ExternalID: boundedExternalID(result.ExternalID), Result: boundedToolOutput(result.Output),
		})
		if err != nil {
			return task.Operation{}, AgentToolResult{}, false, err
		}
		result.Output = boundedToolOutput(result.Output)
		return operation, result, true, nil
	}
	return operation, AgentToolResult{}, false, nil
}

func (b *CloudDSHToolBroker) failBeforeDispatch(ctx context.Context, current task.Task, step task.Step, usage task.Usage, name string, cause error) (AgentToolResult, error) {
	summary := "The Host tool request could not be prepared."
	output := "The Host tool request was not executed because authorization or Host readiness could not be confirmed."
	detail := map[string]any{"tool": name, "phase": "prepare", "failed": true}
	var argumentError *runtimeToolArgumentValidationPreDispatchError
	if errors.As(cause, &argumentError) {
		summary = "The tool arguments were invalid; the action was not executed."
		output = invalidRuntimeToolArgumentsResult
		detail["failure_reason"] = taskToolInvalidArgumentsFailureReason
		ctx = withTaskToolResultEvidence(ctx, "prepare", taskToolInvalidArgumentsFailureReason)
	}
	step.Status, step.Summary = task.StepFailed, summary
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", detail); err != nil {
		return AgentToolResult{}, errors.Join(cause, err)
	}
	return AgentToolResult{Status: AgentToolFailed, Output: output}, nil
}

const invalidRuntimeToolArgumentsResult = "The tool call was not executed because its arguments do not match the declared input format. Correct the arguments and try again."

// returnInvalidRuntimeToolArguments returns a deterministic, sanitized
// pre-dispatch result to the same DSH session only when the exact runtime tool
// and scope are currently declared, the DSH call fence is valid, and the
// operation journal proves that no operation exists. Any ambiguity follows
// the unknown/error path rather than inviting the Agent to retry a possibly
// dispatched side effect.
func (b *CloudDSHToolBroker) returnInvalidRuntimeToolArguments(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, bool, error) {
	mapping, known := runtimeToolMappingByName(call.Name)
	if !known || mapping.internal || len(call.Arguments) > maxAgentToolArgsBytes || !utf8.ValidString(call.Arguments) {
		return AgentToolResult{}, false, nil
	}
	details, err := b.currentTaskDetails(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	current := details.Task
	if current.Status != task.StatusRunning {
		return AgentToolResult{}, true, domain.NewError(domain.CodeInvalidState, "Task is not running")
	}
	definitions, err := b.Definitions(ctx, current)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	declared := false
	for _, definition := range definitions {
		if definition.Name != call.Name {
			continue
		}
		if definition.RequiredScope != mapping.scope {
			return AgentToolResult{}, true, domain.NewError(domain.CodeForbidden, "dsh tool scope is not available for this Host")
		}
		declared = true
		break
	}
	if !declared {
		return AgentToolResult{}, true, domain.NewError(domain.CodeForbidden, "dsh tool is not available for this Host")
	}

	activityContext := withInvalidRuntimeToolArgumentActivity(ctx, current, call, b.stepDetailSealer)
	activity, ok := cloudDSHToolActivityFromContext(activityContext)
	if !ok {
		// Without the exact live Task/Agent fence, do not turn argument failures
		// into Agent-visible tool results.
		return AgentToolResult{}, false, nil
	}

	operationKey := agentOperationKey(call.CallID)
	operation, lookupErr := b.store.GetOperation(ctx, current.OwnerID, current.ID, operationKey)
	if lookupErr != nil && domain.CodeOf(lookupErr) != domain.CodeNotFound {
		return b.invalidRuntimeToolArgumentsUnknown(activityContext, current, details.Steps, operationKey,
			"The prior tool operation could not be checked safely.")
	}
	if lookupErr == nil {
		summary := "A prior tool operation exists for this call, so its result cannot be retried safely."
		if operation.ID == "" {
			summary = "The prior tool operation record is incomplete, so its result cannot be retried safely."
		}
		return b.invalidRuntimeToolArgumentsUnknown(activityContext, current, details.Steps, operationKey,
			summary)
	}

	prior, found, err := matchingInvalidRuntimeArgumentStep(details.Steps, current, activity)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	if checkpointOutput != nil && (!recovering || !found || prior.Status != task.StepFailed || prior.Phase != "prepare" ||
		prior.FailureReason != "" || prior.Retryable || prior.Summary != "The tool arguments were invalid; the action was not executed." ||
		*checkpointOutput != dshToolResultText(AgentToolResult{
			Status: AgentToolFailed, Output: invalidRuntimeToolArgumentsResult,
		})) {
		return b.invalidRuntimeToolArgumentsUnknown(activityContext, current, details.Steps, operationKey,
			"The checkpointed tool result does not match a recorded pre-dispatch argument failure.")
	}
	if found && prior.Status == task.StepFailed {
		if prior.Phase == "prepare" && prior.FailureReason == "" && !prior.Retryable &&
			prior.Summary == "The tool arguments were invalid; the action was not executed." {
			return AgentToolResult{Status: AgentToolFailed, Output: invalidRuntimeToolArgumentsResult}, true, nil
		}
		return b.invalidRuntimeToolArgumentsUnknown(activityContext, current, details.Steps, operationKey,
			"The recorded Task step is not the expected pre-dispatch argument failure.")
	}
	if found && (prior.Phase != "prepare" || (prior.Status != task.StepQueued && prior.Status != task.StepRunning)) {
		return b.invalidRuntimeToolArgumentsUnknown(activityContext, current, details.Steps, operationKey,
			"The recorded Task step is not in a safe pre-dispatch state.")
	}

	usage := cloneTaskUsage(current.Usage)
	step := prior
	if !found {
		step, err = newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", task.StepRunning,
			"Run cloud dsh tool: "+call.Name, "Checking current authorization and validating tool arguments.")
		if err != nil {
			return AgentToolResult{}, true, err
		}
		if usage.ToolCalls >= current.Budget.ToolCalls {
			step.Status, step.Summary = task.StepWaitingUser, "The task tool call budget is exhausted."
			if err := b.commitProgress(activityContext, current, step, usage, task.StatusWaitingUser, "tool_call_budget", "task.waiting_user", nil); err != nil {
				return AgentToolResult{}, true, err
			}
			return AgentToolResult{Status: AgentToolNeedsUser}, true, nil
		}
		usage.ToolCalls++
		if err := b.commitProgress(activityContext, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
			"tool": call.Name, "operation_key": operationKey, "phase": "prepare",
		}); err != nil {
			return AgentToolResult{}, true, err
		}
	}
	result, err := b.failBeforeDispatch(activityContext, current, step, usage, call.Name,
		&runtimeToolArgumentValidationPreDispatchError{cause: domain.NewError(domain.CodeInvalidArgument, "runtime tool arguments are invalid")})
	if err != nil {
		return AgentToolResult{}, true, err
	}
	return result, true, nil
}

func matchingInvalidRuntimeArgumentStep(steps []task.Step, current task.Task, activity cloudDSHToolActivity) (task.Step, bool, error) {
	fence := activity.call.TaskFence
	if fence == nil || current.CurrentRevision == nil {
		return task.Step{}, false, domain.NewError(domain.CodeInvalidState, "tool call fence is unavailable")
	}
	var match task.Step
	for _, step := range steps {
		if step.AgentSessionID != fence.AgentSessionID || step.ToolCallKey != activity.call.CallID {
			continue
		}
		if match.ID != "" || step.ToolName != activity.call.Name || step.TaskRevision == nil ||
			*step.TaskRevision != *current.CurrentRevision || !bytes.Equal(step.RequestDigest, activity.digest) {
			return task.Step{}, false, domain.NewError(domain.CodeIdempotencyConflict, "tool call identity was reused with different inputs")
		}
		match = step
	}
	return match, match.ID != "", nil
}

func (b *CloudDSHToolBroker) invalidRuntimeToolArgumentsUnknown(ctx context.Context, current task.Task, steps []task.Step,
	operationKey, summary string) (AgentToolResult, bool, error) {
	activity, ok := cloudDSHToolActivityFromContext(ctx)
	if !ok {
		return AgentToolResult{Status: AgentToolUnknown}, true, nil
	}
	step, found, err := matchingInvalidRuntimeArgumentStep(steps, current, activity)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	if !found {
		step, err = newAgentStep(current.ID, maxStepSequence(steps)+1, "tool", task.StepUnknown,
			"Tool result needs reconciliation", summary)
		if err != nil {
			return AgentToolResult{}, true, err
		}
	}
	result, err := b.pauseUnknown(ctx, current, step, cloneTaskUsage(current.Usage), operationKey, summary)
	return result, true, err
}

func (b *CloudDSHToolBroker) pauseForApproval(ctx context.Context, current task.Task, step task.Step, usage task.Usage, request AgentToolRequest, hash []byte, preparation AgentToolPreparation, previous *task.PendingRequest, totalCostMicros *int64) (AgentToolResult, error) {
	if current.CurrentRevision == nil || *current.CurrentRevision < 0 {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "Task revision is unavailable for Host approval binding")
	}
	version := int64(1)
	if previous != nil {
		version = previous.Version + 1
	}
	pending, err := newPendingApproval(current, request.Call, hash, preparation, version)
	if err != nil {
		return AgentToolResult{}, err
	}
	// A retry may already own a durable step. Resolve that identity before the
	// approval card records which step it blocks.
	step, _, err = b.prepareTaskToolStep(ctx, current, step)
	if err != nil {
		return AgentToolResult{}, err
	}
	// EvidencePointer anchors the card to the step whose command and output
	// justify the action; TotalCostMicros is the billing snapshot at card
	// creation. Both are set here because only this pause owns the step and
	// the caller owns the billing snapshot.
	pointer, ok := task.EvidencePointerForStep(step.ID)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "approval evidence step ID is invalid")
	}
	pending.EvidencePointer = pointer
	pending.TotalCostMicros = totalCostMicros
	revision := *current.CurrentRevision
	pending.TaskRevision = &revision
	pending.WaitScope = "step"
	pending.BlockedStepID = step.ID
	pending.OperationKey = request.OperationKey
	pending.OperationID = request.OperationID
	deferredToolName, deferredHash := request.Call.Name, hash
	if preparation.TriggerRule == task.ApprovalTriggerExternalMCPTool {
		activity, ok := cloudDSHToolActivityFromContext(ctx)
		if ok && (activity.call.CallID != request.Call.CallID || len(activity.digest) != sha256.Size) {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "external MCP approval has no exact model call")
		}
		if ok {
			deferredToolName, deferredHash = activity.call.Name, activity.digest
		}
	} else if strings.HasPrefix(request.Call.Name, "morde_hub_command_") {
		activity, ok := cloudDSHToolActivityFromContext(ctx)
		if !ok || activity.call.CallID != request.Call.CallID || activity.call.Name != request.Call.Name || len(activity.digest) != sha256.Size {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "Hub command approval has no exact DSH tool call")
		}
		deferredToolName, deferredHash = activity.call.Name, activity.digest
	}
	step.Status, step.Summary = task.StepWaitingUser, preparation.Approval.Content
	if !strings.HasPrefix(step.Title, "Run cloud dsh MCP tool: ") {
		step.Title = "Approval required: " + request.Call.Name
	}
	approvalDetail := map[string]any{
		"pending_request_id": pending.ID, "pending_request_version": pending.Version,
		"pending_request_kind": "approval", "approval": preparation.Approval,
	}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step_waiting_user", approvalDetail, pending); err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolNeedsUser,
		Output: "This exact operation is waiting for approval and has not been dispatched. Continue only with independent authorized work.",
		DeferredGate: &AgentToolDeferredGate{RequestID: pending.ID, RequestVersion: pending.Version, RequestKind: "approval",
			TaskRevision: revision, StepID: step.ID, CallID: request.Call.CallID, ToolName: deferredToolName,
			RequestHash: append([]byte(nil), deferredHash...), OperationKey: request.OperationKey, OperationID: request.OperationID}}, nil
}

func (b *CloudDSHToolBroker) commitApprovalMismatch(ctx context.Context, current task.Task, name string, steps []task.Step) (AgentToolResult, error) {
	step, err := newAgentStep(current.ID, maxStepSequence(steps)+1, "tool", task.StepFailed,
		"Approval no longer matches tool request", "The approved Host action changed; no action was executed.")
	if err != nil {
		return AgentToolResult{}, err
	}
	result := AgentToolResult{Status: AgentToolFailed, Output: "The saved approval no longer matches this exact action. It was not executed."}
	if err := b.commitProgress(ctx, current, step, current.Usage, task.StatusRunning, "", "task.step", map[string]any{
		"tool": name, "operation_status": result.Status, "approval_decision": "mismatch",
	}); err != nil {
		return AgentToolResult{}, err
	}
	return result, nil
}

func (b *CloudDSHToolBroker) rejectApprovedToolCall(ctx context.Context, current task.Task, step task.Step, usage task.Usage, request AgentToolRequest) (AgentToolResult, error) {
	step.Status, step.Summary = task.StepFailed, "The user rejected this exact action; it was not dispatched."
	result := AgentToolResult{Status: AgentToolFailed, Output: "The user rejected this exact action. It was not executed."}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
		"tool": request.Call.Name, "operation_key": request.OperationKey, "operation_status": result.Status, "approval_decision": "reject",
	}); err != nil {
		return AgentToolResult{}, err
	}
	return result, nil
}

func (b *CloudDSHToolBroker) expireApprovedToolCall(ctx context.Context, current task.Task, step task.Step, usage task.Usage, request AgentToolRequest) (AgentToolResult, error) {
	step.Status, step.Summary = task.StepFailed, "The approval expired; this exact action was not dispatched."
	result := AgentToolResult{Status: AgentToolFailed, Output: "The approval expired. This exact action was not executed."}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
		"tool": request.Call.Name, "operation_key": request.OperationKey, "operation_status": result.Status, "approval_decision": "expired",
	}); err != nil {
		return AgentToolResult{}, err
	}
	return result, nil
}

func (b *CloudDSHToolBroker) pauseUnknown(ctx context.Context, current task.Task, step task.Step, usage task.Usage, operationKey, summary string) (AgentToolResult, error) {
	step.Status, step.Summary = task.StepUnknown, summary
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	err := b.commitProgress(persistCtx, current, step, usage, task.StatusWaitingUser, "tool_result_unknown", "task.waiting_user", map[string]any{
		"operation_key": operationKey, "operation_status": task.OperationUnknown,
	})
	return AgentToolResult{Status: AgentToolUnknown}, err
}

func (b *CloudDSHToolBroker) markUnknown(ctx context.Context, current task.Task, operationKey string) error {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	_, err := b.store.UpdateOperation(persistCtx, OperationUpdate{
		TaskID: current.ID, OperationKey: operationKey, LeaseOwner: current.Lease.Owner,
		LeaseVersion: current.Lease.Version, Status: task.OperationUnknown,
	})
	return err
}

func isOptionalTaskValidationEvidenceError(err error) bool {
	var domainErr *domain.Error
	return errors.As(err, &domainErr) && domainErr.Code == domain.CodeInvalidArgument && domainErr.Details["field"] == "validation_evidence"
}

func (b *CloudDSHToolBroker) prepareTaskToolStep(ctx context.Context, current task.Task, step task.Step) (task.Step, *TaskToolCallProgress, error) {
	activity, ok := cloudDSHToolActivityFromContext(ctx)
	if !ok {
		return step, nil, nil
	}
	if step.Status == task.StepWaitingUser {
		step.Summary = "The task is waiting for your response before continuing."
	}
	details, err := b.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil {
		return task.Step{}, nil, err
	}
	for _, existing := range details.Steps {
		if existing.AgentSessionID != activity.call.TaskFence.AgentSessionID || existing.ToolCallKey != activity.call.CallID {
			continue
		}
		if existing.ToolName != activity.call.Name || existing.TaskRevision == nil ||
			*existing.TaskRevision != *activity.current.CurrentRevision || !bytes.Equal(existing.RequestDigest, activity.digest) {
			return task.Step{}, nil, domain.NewError(domain.CodeIdempotencyConflict, "tool call identity was reused with different inputs")
		}
		step.ID, step.Sequence = existing.ID, existing.Sequence
		if activity.call.TaskModelEvidence == nil && (existing.DetailState == "available" || existing.DetailState == "expired") {
			activity.call.TaskModelEvidence = b.priorTaskStepModelReference(ctx, current, existing)
		}
		break
	}
	call, err := taskToolCallProgress(activity, step)
	if err != nil || call == nil {
		return step, call, err
	}
	if call.FailureReason == taskToolTestFailureReason || call.FailureReason == taskToolTestPassedReason ||
		call.FailureReason == taskToolTestSuitePassedReason {
		step.Summary = directTestEvidenceSummary
	}
	step.AgentSessionID, step.TaskRevision = call.AgentSessionID, &call.TaskRevision
	step.ToolCallKey, step.ToolName = call.CallKey, call.ToolName
	step.RequestDigest, step.Phase, step.DetailState = append([]byte(nil), call.RequestDigest...), call.Phase, call.DetailState
	return step, call, nil
}

func (b *CloudDSHToolBroker) commitProgress(ctx context.Context, current task.Task, step task.Step, usage task.Usage, status task.Status, waitingReason, eventType string, detail any, pending ...*task.PendingRequest) error {
	return b.commitProgressWithPersonalHistoryReadFence(ctx, current, step, usage, status, waitingReason, eventType, detail, nil, 0, pending...)
}

func (b *CloudDSHToolBroker) commitPersonalHistoryReadProgress(ctx context.Context, current task.Task, step task.Step,
	usage task.Usage, eventType string, detail any, settingRevision, personalChangeWatermark int64) error {
	return b.commitProgressWithPersonalHistoryReadFence(ctx, current, step, usage, task.StatusRunning, "", eventType,
		detail, &settingRevision, personalChangeWatermark)
}

func (b *CloudDSHToolBroker) commitProgressWithPersonalHistoryReadFence(ctx context.Context, current task.Task, step task.Step,
	usage task.Usage, status task.Status, waitingReason, eventType string, detail any,
	settingRevision *int64, personalChangeWatermark int64, pending ...*task.PendingRequest) error {
	if fields, ok := detail.(map[string]any); ok && fields["phase"] == "prepare" {
		step.Phase = "prepare"
	}
	step, toolCall, err := b.prepareTaskToolStep(ctx, current, step)
	if err != nil {
		return err
	}
	payload, err := agentStepEvent(step, usage, detail)
	if err != nil {
		return err
	}
	if eventType == "task.waiting_user" && (waitingReason == "dsh_recovery_unresolved" || waitingReason == task.WaitingReasonLegacyRequirementsUnresolved) {
		var event map[string]any
		if err := json.Unmarshal(payload, &event); err != nil {
			return err
		}
		event["reason"] = waitingReason
		payload, err = json.Marshal(event)
		if err != nil {
			return err
		}
	}
	progress := TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: status, CurrentStep: step.ID, Result: current.Result, WaitingReason: waitingReason,
		Usage: usage, Steps: []task.Step{step}, Event: task.Event{TaskID: current.ID, Type: eventType, Payload: payload},
		ToolCall: toolCall,
	}
	if settingRevision != nil {
		if toolCall == nil {
			return domain.NewError(domain.CodeInvalidState, "personal history read has no durable tool call")
		}
		progress.CloudDSHPersonalHistoryRead = &CloudDSHPersonalHistoryReadCommit{
			SettingRevision: *settingRevision, PersonalChangeWatermark: personalChangeWatermark,
			CallID: toolCall.CallKey, ToolName: toolCall.ToolName,
			AgentSessionID: toolCall.AgentSessionID, AuthorizationVersion: toolCall.AuthorizationVersion,
			TaskRevision: toolCall.TaskRevision,
		}
	}
	if len(pending) > 1 {
		return domain.InvalidArgument("pending_request", "at most one pending request may be committed")
	}
	if len(pending) == 1 {
		progress.PendingRequest = pending[0]
	}
	_, err = b.store.CommitTaskProgress(ctx, progress)
	return err
}
