package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

type TaskService interface {
	Submit(context.Context, identity.Principal, app.SubmitTaskCommand) (app.TaskSubmissionResult, error)
	AcceptConversationMessage(context.Context, identity.Principal, string, app.AcceptConversationMessageCommand) (conversation.Message, bool, error)
	InitializeConversationMessageUpload(context.Context, identity.Principal, string, app.InitializeConversationMessageUploadCommand) (app.ConversationMessageUpload, error)
	PutConversationMessageChunk(context.Context, identity.Principal, string, string, string, string, int, []byte, string) error
	GetConversationMessageUpload(context.Context, identity.Principal, string, string, string, string) (app.ConversationMessageUpload, error)
	CommitConversationMessageUpload(context.Context, identity.Principal, string, string, string, string, string) (conversation.Message, error)
	AssociateConversationMessageAttachment(context.Context, identity.Principal, string, string, string, string, string) error
	RetryConversationMessageProcessing(context.Context, identity.Principal, string, string, string, string, string) error
	GetConversationMessageRetryEligibility(context.Context, identity.Principal, string, string, string, string) (app.ConversationMessageRetryEligibility, error)
	List(context.Context, identity.Principal, app.TaskListRequest) (app.TaskPage, error)
	ListConversationActiveTasks(context.Context, identity.Principal, string, string, app.PageRequest) (app.TaskPage, error)
	ListConversationTasks(context.Context, identity.Principal, string, string, app.ConversationTaskView, app.PageRequest) (app.TaskPage, error)
	Get(context.Context, identity.Principal, string) (app.TaskDetails, error)
	RequestAction(context.Context, identity.Principal, string, task.Action, task.Status, string) (app.TaskActionResult, error)
	RetryBatchItem(context.Context, identity.Principal, string, string, string) error
	RespondToPendingRequest(context.Context, identity.Principal, string, string, int64, task.PendingDecision, string) error
	AnswerClarificationRequest(context.Context, identity.Principal, string, string, int64, string, task.FileDeliveryIntent, string) error
	ListEvents(context.Context, identity.Principal, string, int64, int32) (app.TaskEventPage, error)
}

// StructuredTaskClarificationService adds the versioned multi-answer contract
// without changing the legacy TaskService free-text input method.
type StructuredTaskClarificationService interface {
	AnswerStructuredClarificationRequest(context.Context, identity.Principal, string, string, int64, []task.ClarificationAnswer, string) error
}

type TaskApprovalQueryService interface {
	ListTaskApprovals(context.Context, identity.Principal, string, app.PageRequest) (app.TaskApprovalPage, error)
}

type TaskRequirementConfirmationService interface {
	ConfirmTaskRequirementManifest(context.Context, identity.Principal, string, app.TaskRequirementManifestConfirmationInput) (app.TaskRequirementManifestConfirmation, error)
}

type TaskRequirementRebaseConfirmationService interface {
	ConfirmTaskRequirementRebaseDisposition(context.Context, identity.Principal, string, app.TaskRequirementRebaseConfirmationInput) (app.TaskRequirementRebaseConfirmation, error)
}

type TaskFileFetchQueryService interface {
	GetTaskFileFetch(context.Context, identity.Principal, string, string) (app.TaskFileFetch, error)
}

type TaskStepDetailService interface {
	GetStepDetail(context.Context, identity.Principal, string, string) (app.TaskStepDetail, error)
}

type TaskStepOutputCaptureService interface {
	GetStepOutputCapturePage(context.Context, identity.Principal, string, string, string, int) (app.TaskStepOutputCapturePage, error)
}

type TaskStepRetryService interface {
	RetryStep(context.Context, identity.Principal, string, string, int64, int64, string) (app.TaskStepRetryResult, error)
}

type TaskModelRecoveryRetryService interface {
	RetryTaskModelRecovery(context.Context, identity.Principal, string, int64, int64, string) (app.TaskDetails, error)
}

type TaskRevisionFencedActionService interface {
	RequestActionWithRevisionFence(context.Context, identity.Principal, string, task.Action, task.Status, *app.TaskActionRevisionFence, string) (app.TaskActionResult, error)
}

type TaskPriorityService interface {
	SetPriority(context.Context, identity.Principal, string, task.QueuePriority, int64, string) (task.Task, error)
}

type TaskWorkbenchObservationTicketService interface {
	IssueWorkbenchObservationTicket(context.Context, identity.Principal, string) (app.TaskWorkbenchObservationTicket, error)
}

type TaskWorkspaceViewDeletionService interface {
	RequestWorkspaceViewDeletion(context.Context, identity.Principal, string, bool, string) (app.TaskWorkspaceViewDeletion, error)
	GetWorkspaceViewDeletion(context.Context, identity.Principal, string) (app.TaskWorkspaceViewDeletion, error)
}

type TaskMCPConnectorGrantService interface {
	RevokeMCPConnectorGrant(context.Context, identity.Principal, string, string, int64) (app.TaskMCPConnectorGrant, error)
}

type taskPageResponse struct {
	Items      []taskSummaryResponse `json:"items"`
	NextCursor *string               `json:"next_cursor"`
}

type taskApprovalPageResponse struct {
	Items        []taskApprovalResponse `json:"items"`
	NextCursor   *string                `json:"next_cursor"`
	PendingCount int64                  `json:"pending_count"`
}

type taskApprovalResponse struct {
	TaskID            string                       `json:"task_id"`
	ConversationID    string                       `json:"conversation_id"`
	ProjectID         *string                      `json:"project_id"`
	HostID            *string                      `json:"host_id"`
	TaskStatus        task.Status                  `json:"task_status"`
	TaskEventSequence int64                        `json:"task_event_sequence"`
	TaskUpdatedAt     time.Time                    `json:"task_updated_at"`
	Approval          taskApprovalSnapshotResponse `json:"approval"`
}

type taskStepOutputCapturePageResponse struct {
	Stream      string                         `json:"stream"`
	State       app.TaskStepOutputCaptureState `json:"state"`
	Offset      int                            `json:"offset"`
	NextOffset  int                            `json:"next_offset"`
	TotalBytes  int                            `json:"total_bytes"`
	SourceBytes int                            `json:"source_bytes"`
	Data        string                         `json:"data"`
	EOF         bool                           `json:"eof"`
	Complete    bool                           `json:"complete"`
}

type taskStepOutputCaptureStatusResponse struct {
	Stream   string                         `json:"stream"`
	State    app.TaskStepOutputCaptureState `json:"state"`
	Complete bool                           `json:"complete"`
}

type taskApprovalSnapshotResponse struct {
	ID                      string                          `json:"id"`
	Version                 int64                           `json:"version"`
	Status                  string                          `json:"status"`
	Decision                task.PendingDecision            `json:"decision"`
	Kind                    string                          `json:"kind"`
	Title                   string                          `json:"title"`
	Object                  string                          `json:"object"`
	Content                 string                          `json:"content"`
	Impact                  string                          `json:"impact"`
	Disclosures             taskApprovalDisclosuresResponse `json:"disclosures"`
	ExpiresAt               *time.Time                      `json:"expires_at"`
	RespondedAt             *time.Time                      `json:"responded_at"`
	CreatedAt               time.Time                       `json:"created_at"`
	MediaPreviewOperationID string                          `json:"media_preview_operation_id,omitempty"`
	// E05 evidence fields; cost pointers are null when unknown, never 0.
	EvidencePointer      string `json:"evidence_pointer,omitempty"`
	ThisCostMicros       *int64 `json:"this_cost_micros"`
	TotalCostMicros      *int64 `json:"total_cost_micros"`
	TriggerRule          string `json:"trigger_rule,omitempty"`
	RejectionConsequence string `json:"rejection_consequence,omitempty"`
}

type taskSummaryResponse struct {
	ID                          string                    `json:"id"`
	OwnerID                     string                    `json:"owner_id"`
	InitiatorID                 string                    `json:"initiator_id"`
	HostID                      string                    `json:"host_id,omitempty"`
	ExecutionLocation           string                    `json:"execution_location"`
	WorkspaceID                 string                    `json:"workspace_id,omitempty"`
	InputRevision               *int64                    `json:"input_revision,omitempty"`
	CurrentRevision             *int64                    `json:"current_revision,omitempty"`
	DesiredRevision             *int64                    `json:"desired_revision,omitempty"`
	WorkspaceCheckpointRevision *int64                    `json:"workspace_checkpoint_revision,omitempty"`
	ApplicationID               string                    `json:"application_id,omitempty"`
	ConversationID              string                    `json:"conversation_id"`
	ModelID                     string                    `json:"model_id"`
	Objective                   string                    `json:"objective"`
	DisplayTitle                string                    `json:"display_title,omitempty"`
	Status                      task.Status               `json:"status"`
	WaitingReason               *string                   `json:"waiting_reason"`
	QueuePriority               task.QueuePriority        `json:"queue_priority"`
	CurrentStep                 *string                   `json:"current_step"`
	StepCount                   int64                     `json:"step_count"`
	CompletedStepCount          int64                     `json:"completed_step_count"`
	Budget                      taskBudgetResponse        `json:"budget"`
	Usage                       taskUsageResponse         `json:"usage"`
	Dependencies                []taskDependencyResponse  `json:"dependencies"`
	ChildJobs                   []taskChildJobResponse    `json:"child_jobs"`
	ResultReview                *taskResultReviewResponse `json:"result_review"`
	Validation                  taskValidationResponse    `json:"validation"`
	CreatedAt                   time.Time                 `json:"created_at"`
	UpdatedAt                   time.Time                 `json:"updated_at"`

	ConversationDeliveryBlockedReason *string `json:"conversation_delivery_blocked_reason,omitempty"`
}

type taskDependencyResponse struct {
	TaskID           string      `json:"task_id"`
	RequiredRevision int64       `json:"required_revision"`
	TaskStatus       task.Status `json:"task_status"`
	Satisfied        bool        `json:"satisfied"`
}

type taskChildJobResponse struct {
	JobID        string          `json:"job_id"`
	TaskStepID   string          `json:"task_step_id"`
	Title        string          `json:"title"`
	TaskRevision int64           `json:"task_revision"`
	Status       task.StepStatus `json:"status"`
}

type taskResultReviewResponse struct {
	State               string  `json:"state"`
	SourceTaskID        string  `json:"source_task_id"`
	SourceTaskRevision  int64   `json:"source_task_revision"`
	SourceEventSequence int64   `json:"source_event_sequence"`
	TriggerMessageID    *string `json:"trigger_message_id"`
	ReplyMessageID      *string `json:"reply_message_id"`
}

type taskValidationResponse struct {
	State app.TaskValidationState `json:"state"`
}

type taskOutcomeResponse struct {
	Version      int                              `json:"version"`
	State        string                           `json:"state"`
	TaskRevision int64                            `json:"task_revision"`
	Kind         string                           `json:"kind"`
	MessageID    string                           `json:"message_id"`
	Confirmation *taskOutcomeConfirmationResponse `json:"confirmation,omitempty"`
}

type taskOutcomeConfirmationResponse struct {
	State       string     `json:"state"`
	ConfirmedAt *time.Time `json:"confirmed_at"`
}

type taskConversationTargetResponse struct {
	Kind           string `json:"kind"`
	ConversationID string `json:"conversation_id"`
	ProjectID      string `json:"project_id,omitempty"`
}

type taskResponse struct {
	taskSummaryResponse
	ConversationTarget              *taskConversationTargetResponse        `json:"conversation_target,omitempty"`
	EventSequence                   int64                                  `json:"event_sequence"`
	Attention                       *app.TaskAttention                     `json:"attention"`
	Result                          *string                                `json:"result"`
	ValidationDetail                *app.TaskValidationEvidenceRecord      `json:"validation_detail,omitempty"`
	CurrentRevisionStarted          *bool                                  `json:"current_revision_started,omitempty"`
	ResultMessagePending            bool                                   `json:"result_message_pending,omitempty"`
	ResultMessagePublished          bool                                   `json:"result_message_published,omitempty"`
	Outcome                         *taskOutcomeResponse                   `json:"outcome,omitempty"`
	WaitingReason                   *string                                `json:"waiting_reason"`
	Steps                           []taskStepResponse                     `json:"steps"`
	Agents                          []taskAgentResponse                    `json:"agents,omitempty"`
	BatchItems                      []taskBatchItemResponse                `json:"batch_items"`
	Artifacts                       []taskArtifactResponse                 `json:"artifacts"`
	PendingRequest                  *taskPendingRequestResponse            `json:"pending_request"`
	HarnessWait                     *taskHarnessWaitResponse               `json:"harness_wait,omitempty"`
	ClarificationRequest            *taskClarificationRequestResponse      `json:"clarification_request"`
	StopRequest                     *taskStopRequestResponse               `json:"stop_request"`
	ExternalWait                    *taskExternalWaitOutcomeResponse       `json:"external_wait,omitempty"`
	AssistantMessage                *taskAssistantMessageResponse          `json:"assistant_message"`
	FinishedAt                      *time.Time                             `json:"finished_at"`
	Plan                            *task.Plan                             `json:"plan,omitempty"`
	PlanEventSequence               *int64                                 `json:"plan_event_sequence,omitempty"`
	RequirementManifestConfirmation *taskRequirementManifestStatusResponse `json:"requirement_manifest_confirmation,omitempty"`
	RequirementRebaseReview         *taskRequirementRebaseReviewResponse   `json:"requirement_rebase_review,omitempty"`
	Billing                         *taskBillingResponse                   `json:"billing,omitempty"`
}

type taskHarnessWaitResponse struct {
	TaskRevision int64      `json:"task_revision"`
	WaitSeq      int64      `json:"wait_seq"`
	Reason       string     `json:"reason"`
	ExternalRef  string     `json:"external_ref,omitempty"`
	NextCheckAt  time.Time  `json:"next_check_at"`
	DeadlineAt   *time.Time `json:"deadline_at,omitempty"`
	OnExpiry     string     `json:"on_expiry"`
	State        string     `json:"state"`
}

type taskRequirementManifestStatusResponse struct {
	ManifestDigest               string     `json:"manifest_digest"`
	RequirementsCompleteAttested bool       `json:"requirements_complete_attested"`
	AttestedAt                   *time.Time `json:"attested_at,omitempty"`
}

type taskRequirementRebaseTargetReviewResponse struct {
	ID        task.PlanVerificationRequirementID `json:"id"`
	Statement string                             `json:"statement"`
}

type taskRequirementRebaseDispositionReviewResponse struct {
	PriorRequirementID   task.PlanVerificationRequirementID          `json:"prior_requirement_id"`
	PriorStatement       string                                      `json:"prior_statement"`
	Action               task.PlanRequirementRebaseAction            `json:"action"`
	CurrentRequirements  []taskRequirementRebaseTargetReviewResponse `json:"current_requirements"`
	RequiresConfirmation bool                                        `json:"requires_confirmation"`
	Confirmed            bool                                        `json:"confirmed"`
	ConfirmedAt          *time.Time                                  `json:"confirmed_at,omitempty"`
	DispositionDigest    string                                      `json:"disposition_digest,omitempty"`
}

type taskRequirementRebaseReviewResponse struct {
	Version               int                                              `json:"version"`
	CurrentTaskRevision   int64                                            `json:"current_task_revision"`
	CurrentPlanRevision   int64                                            `json:"current_plan_revision"`
	PlanEventSequence     int64                                            `json:"plan_event_sequence"`
	PriorTaskRevision     int64                                            `json:"prior_task_revision"`
	PriorPlanRevision     int64                                            `json:"prior_plan_revision"`
	PriorManifestDigest   string                                           `json:"prior_manifest_digest"`
	CurrentManifestDigest string                                           `json:"current_manifest_digest"`
	Dispositions          []taskRequirementRebaseDispositionReviewResponse `json:"dispositions"`
}

type taskExternalWaitOutcomeResponse struct {
	TaskRevision   int64                 `json:"task_revision"`
	WaitSequence   int64                 `json:"wait_sequence"`
	State          task.WaitState        `json:"state"`
	Requirements   []string              `json:"requirements"`
	WakeEventTypes []string              `json:"wake_event_types"`
	RecheckAt      *time.Time            `json:"recheck_at"`
	ExpiresAt      time.Time             `json:"expires_at"`
	ExpiryAction   task.WaitExpiryAction `json:"expiry_action"`
}

type taskFileFetchResponse struct {
	FetchID              string                     `json:"fetch_id"`
	TaskID               string                     `json:"task_id"`
	SourceInstallationID string                     `json:"source_installation_id"`
	SourceDeviceName     string                     `json:"source_device_name"`
	SourceDirectoryName  *string                    `json:"source_directory_name"`
	RelativePath         string                     `json:"relative_path"`
	TaskRevision         int64                      `json:"task_revision"`
	SourceVersion        *string                    `json:"source_version"`
	SourceSHA256         *string                    `json:"source_sha256"`
	MediaType            *string                    `json:"media_type"`
	SizeBytes            *int64                     `json:"size_bytes"`
	ConfirmedBytes       int64                      `json:"confirmed_bytes"`
	Status               task.FileFetchStatus       `json:"status"`
	WaitingReason        *string                    `json:"waiting_reason"`
	FailureReason        *string                    `json:"failure_reason"`
	ContentID            *string                    `json:"content_id"`
	ExpiresAt            *time.Time                 `json:"expires_at"`
	ContentState         task.FileFetchContentState `json:"content_state"`
	ParseStatus          task.FileFetchParseStatus  `json:"parse_status"`
	ParseError           *string                    `json:"parse_error"`
	DeletedAt            *time.Time                 `json:"deleted_at"`
}

type taskFileFetchListResponse struct {
	Items []taskFileFetchResponse `json:"items"`
}

type taskStopRequestResponse struct {
	ID                    string                 `json:"id"`
	Action                task.Action            `json:"action"`
	Status                task.StopRequestStatus `json:"status"`
	SafeAfter             time.Time              `json:"safe_after"`
	UnsettledOperationIDs []string               `json:"unsettled_operation_ids"`
}

type taskAssistantMessageResponse struct {
	ID                  string            `json:"id"`
	ConversationID      string            `json:"conversation_id"`
	Sequence            *int64            `json:"sequence,omitempty"`
	TaskID              string            `json:"task_id"`
	TaskRevision        *int64            `json:"task_revision,omitempty"`
	ResultEventSequence *int64            `json:"result_event_sequence,omitempty"`
	Role                conversation.Role `json:"role"`
	Content             string            `json:"content"`
	Status              string            `json:"status"`
	CreatedAt           time.Time         `json:"created_at"`
}

type taskActionResponse struct {
	TaskID                string             `json:"task_id"`
	Action                string             `json:"action"`
	Status                task.Status        `json:"status"`
	UnsettledOperationIDs []string           `json:"unsettled_operation_ids"`
	QueuePriority         task.QueuePriority `json:"queue_priority,omitempty"`
	EventSequence         *int64             `json:"event_sequence,omitempty"`
}

type taskWorkspaceViewDeletionRequest struct {
	ConfirmDelete bool `json:"confirm_delete"`
}

type taskWorkspaceViewDeletionResponse struct {
	RequestID string `json:"request_id"`
	TaskID    string `json:"task_id"`
	Status    string `json:"status"`
}

type taskPendingRequestResponse struct {
	ID                      string                          `json:"id"`
	Version                 int64                           `json:"version"`
	Status                  string                          `json:"status"`
	WaitScope               string                          `json:"wait_scope,omitempty"`
	BlockedStepID           string                          `json:"blocked_step_id,omitempty"`
	TaskRevision            *int64                          `json:"task_revision,omitempty"`
	Kind                    string                          `json:"kind"`
	Title                   string                          `json:"title"`
	Object                  string                          `json:"object"`
	Content                 string                          `json:"content"`
	Impact                  string                          `json:"impact"`
	Disclosures             taskApprovalDisclosuresResponse `json:"disclosures"`
	ExpiresAt               *time.Time                      `json:"expires_at"`
	MediaPreviewOperationID string                          `json:"media_preview_operation_id,omitempty"`
	// E05 evidence fields. EvidencePointer is "step:<step-id>"; cost
	// pointers are null when no trusted source exists (unknown, never 0).
	EvidencePointer      string `json:"evidence_pointer,omitempty"`
	ThisCostMicros       *int64 `json:"this_cost_micros"`
	TotalCostMicros      *int64 `json:"total_cost_micros"`
	TriggerRule          string `json:"trigger_rule,omitempty"`
	RejectionConsequence string `json:"rejection_consequence,omitempty"`
}

type taskApprovalDisclosureResponse struct {
	State   string  `json:"state"`
	Summary *string `json:"summary"`
}

type taskApprovalCostDisclosureResponse struct {
	State        string  `json:"state"`
	Basis        *string `json:"basis"`
	AmountMicros *int64  `json:"amount_micros"`
	Currency     *string `json:"currency"`
}

type taskApprovalAlternativesDisclosureResponse struct {
	State   string   `json:"state"`
	Options []string `json:"options"`
}

type taskApprovalDisclosuresResponse struct {
	Risk           taskApprovalDisclosureResponse             `json:"risk"`
	ThisCost       taskApprovalCostDisclosureResponse         `json:"this_cost"`
	CumulativeCost taskApprovalCostDisclosureResponse         `json:"cumulative_cost"`
	Alternatives   taskApprovalAlternativesDisclosureResponse `json:"alternatives"`
	Revocation     taskApprovalDisclosureResponse             `json:"revocation"`
}

func unknownTaskApprovalDisclosure() taskApprovalDisclosureResponse {
	return taskApprovalDisclosureResponse{State: "unknown"}
}

func unknownTaskApprovalCostDisclosure() taskApprovalCostDisclosureResponse {
	return taskApprovalCostDisclosureResponse{State: "unknown"}
}

func unknownTaskApprovalDisclosures() taskApprovalDisclosuresResponse {
	return taskApprovalDisclosuresResponse{
		Risk: unknownTaskApprovalDisclosure(), ThisCost: unknownTaskApprovalCostDisclosure(),
		CumulativeCost: unknownTaskApprovalCostDisclosure(),
		Alternatives:   taskApprovalAlternativesDisclosureResponse{State: "unknown", Options: []string{}},
		Revocation:     unknownTaskApprovalDisclosure(),
	}
}

func validTaskApprovalDisclosures(value taskApprovalDisclosuresResponse) bool {
	return validTaskApprovalTextDisclosure(value.Risk) && validTaskApprovalCostDisclosure(value.ThisCost) &&
		validTaskApprovalCostDisclosure(value.CumulativeCost) && validTaskApprovalAlternativesDisclosure(value.Alternatives) &&
		validTaskApprovalTextDisclosure(value.Revocation)
}

func validTaskApprovalTextDisclosure(value taskApprovalDisclosureResponse) bool {
	switch value.State {
	case "known":
		return value.Summary != nil && validTaskText(*value.Summary, 512) && !strings.ContainsRune(*value.Summary, '\x00')
	case "unknown", "not_applicable":
		return value.Summary == nil
	default:
		return false
	}
}

func validTaskApprovalCostDisclosure(value taskApprovalCostDisclosureResponse) bool {
	switch value.State {
	case "known":
		return value.Basis != nil && (*value.Basis == "estimate" || *value.Basis == "settled") &&
			value.AmountMicros != nil && *value.AmountMicros >= 0 && value.Currency != nil && validTaskCurrency(*value.Currency)
	case "unknown", "not_applicable":
		return value.Basis == nil && value.AmountMicros == nil && value.Currency == nil
	default:
		return false
	}
}

func validTaskApprovalAlternativesDisclosure(value taskApprovalAlternativesDisclosureResponse) bool {
	switch value.State {
	case "known":
		if value.Options == nil || len(value.Options) > 8 {
			return false
		}
		for _, option := range value.Options {
			if !validTaskText(option, 512) || strings.ContainsRune(option, '\x00') {
				return false
			}
		}
		return true
	case "unknown", "not_applicable":
		return len(value.Options) == 0
	default:
		return false
	}
}

func validTaskCurrency(value string) bool {
	if len(value) != 3 {
		return false
	}
	for _, character := range value {
		if character < 'A' || character > 'Z' {
			return false
		}
	}
	return true
}

type taskClarificationRequestResponse struct {
	ID            string                                  `json:"id"`
	Version       int64                                   `json:"version"`
	Question      string                                  `json:"question"`
	CallID        string                                  `json:"call_id"`
	WaitScope     string                                  `json:"wait_scope,omitempty"`
	BlockedStepID string                                  `json:"blocked_step_id,omitempty"`
	TaskRevision  *int64                                  `json:"task_revision,omitempty"`
	QuestionGroup *taskClarificationQuestionGroupResponse `json:"question_group,omitempty"`
}

type taskClarificationQuestionGroupResponse struct {
	ID        string                              `json:"id"`
	Version   int64                               `json:"version"`
	Questions []taskClarificationQuestionResponse `json:"questions"`
}

type taskClarificationQuestionResponse struct {
	ID        string                                    `json:"id"`
	Prompt    string                                    `json:"prompt"`
	Type      string                                    `json:"type"`
	Required  bool                                      `json:"required"`
	AllowSkip bool                                      `json:"allow_skip"`
	Options   []taskClarificationQuestionOptionResponse `json:"options"`
}

type taskClarificationQuestionOptionResponse struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func validTaskText(value string, maxRunes int) bool {
	return utf8.ValidString(value) && utf8.RuneCountInString(value) > 0 && utf8.RuneCountInString(value) <= maxRunes
}

func optionalTaskText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func pendingRequestResponseStatus(pending *task.PendingRequest) string {
	if pending == nil {
		return ""
	}
	if pending.Status == task.PendingRequestPending {
		return "pending"
	}
	if pending.Status == task.PendingRequestExpired && pending.Decision == task.PendingDecisionReject &&
		pending.ExpiresAt != nil && pending.RespondedAt != nil && !pending.RespondedAt.Before(*pending.ExpiresAt) {
		return "expired"
	}
	return ""
}

func validTaskApprovalEvidenceFields(pending *task.PendingRequest) bool {
	if pending.EvidencePointer != "" {
		stepID, ok := strings.CutPrefix(pending.EvidencePointer, "step:")
		if !ok || !domain.ValidStepID(stepID) {
			return false
		}
	}
	if !task.ValidApprovalTriggerRule(pending.TriggerRule) {
		return false
	}
	if pending.RejectionConsequence != "" && !validTaskText(pending.RejectionConsequence, 512) {
		return false
	}
	if (pending.ThisCostMicros != nil && *pending.ThisCostMicros < 0) ||
		(pending.TotalCostMicros != nil && *pending.TotalCostMicros < 0) {
		return false
	}
	return true
}

func validTaskAgentID(value string) bool {
	return validTaskText(value, 128) && !strings.ContainsRune(value, '\x00')
}

func validTaskDisplayName(value string) bool {
	if value == "MAIN" {
		return true
	}
	if !strings.HasPrefix(value, "SUBAGENT ") || len(value) != len("SUBAGENT 00") {
		return false
	}
	order, err := strconv.Atoi(value[len("SUBAGENT "):])
	return err == nil && order >= 1 && order <= 16 && value == fmt.Sprintf("SUBAGENT %02d", order)
}

func validTaskActionExpectedStatus(action task.Action, status task.Status) bool {
	switch action {
	case task.ActionPause:
		return status == task.StatusQueued || status == task.StatusRunning
	case task.ActionResume:
		return status == task.StatusPaused
	case task.ActionCancel:
		return status == task.StatusQueued || status == task.StatusRunning || status == task.StatusWaitingUser || status == task.StatusPaused
	default:
		return false
	}
}

type taskBudgetResponse struct {
	ActiveSeconds int64 `json:"active_seconds"`
	ToolCalls     int64 `json:"tool_calls"`
	ModelTokens   int64 `json:"model_tokens"`
}

type taskUsageResponse struct {
	ActiveSeconds int64  `json:"active_seconds"`
	ToolCalls     int64  `json:"tool_calls"`
	ModelTokens   *int64 `json:"model_tokens"`
}

type taskBillingResponse struct {
	ModelCalls int64                     `json:"model_calls"`
	Costs      []taskCostSummaryResponse `json:"costs"`
}

type taskCostSummaryResponse struct {
	State          string  `json:"state"`
	Currency       string  `json:"currency,omitempty"`
	Calls          int64   `json:"calls"`
	RateVersions   []int64 `json:"rate_versions"`
	ReservedMicros int64   `json:"reserved_micros"`
	ActualMicros   *int64  `json:"actual_micros"`
}

type taskStepResponse struct {
	ID               string          `json:"id"`
	Sequence         int64           `json:"sequence"`
	Attempt          int64           `json:"attempt"`
	RetryOfStepID    *string         `json:"retry_of_step_id,omitempty"`
	Kind             string          `json:"kind"`
	Status           task.StepStatus `json:"status"`
	Title            string          `json:"title"`
	Summary          string          `json:"summary"`
	SummaryTruncated bool            `json:"summary_truncated"`
	FailureReason    *string         `json:"failure_reason,omitempty"`
	Retryable        bool            `json:"retryable"`
	RetryAfterAt     *time.Time      `json:"retry_after_at,omitempty"`
	AgentID          *string         `json:"agent_id,omitempty"`
	TaskRevision     *int64          `json:"task_revision,omitempty"`
	ToolName         *string         `json:"tool_name,omitempty"`
	Phase            *string         `json:"phase,omitempty"`
	DetailState      string          `json:"detail_state"`
	CreatedAt        time.Time       `json:"created_at"`
}

type taskAgentResponse struct {
	ID                   string     `json:"id"`
	DisplayName          string     `json:"display_name"`
	ParentID             *string    `json:"parent_id"`
	StepID               *string    `json:"step_id"`
	TaskRevision         int64      `json:"task_revision"`
	Role                 string     `json:"role"`
	Status               string     `json:"status"`
	ObservedAt           *time.Time `json:"observed_at"`
	ActivityProgressedAt *time.Time `json:"activity_progressed_at,omitempty"`
	ActivityPhase        *string    `json:"activity_phase,omitempty"`
	ActivityState        *string    `json:"activity_state,omitempty"`
}

type taskBatchItemResponse struct {
	ID      string               `json:"id"`
	Key     string               `json:"key"`
	Status  task.BatchItemStatus `json:"status"`
	Attempt int32                `json:"attempt"`
	Result  *string              `json:"result"`
	Error   *string              `json:"error"`
}

type taskArtifactResponse struct {
	ID                string    `json:"id"`
	TaskRevision      int64     `json:"task_revision"`
	StepID            string    `json:"step_id"`
	Label             string    `json:"label"`
	Path              string    `json:"path"`
	MediaType         string    `json:"media_type"`
	WorkspaceID       *string   `json:"workspace_id"`
	WorkspaceRevision *int64    `json:"workspace_revision"`
	SizeBytes         *int64    `json:"size_bytes"`
	SHA256            *string   `json:"sha256"`
	Verified          bool      `json:"verified"`
	BatchItemID       *string   `json:"batch_item_id"`
	BatchAttempt      int32     `json:"batch_attempt"`
	CreatedAt         time.Time `json:"created_at"`
}

type submitTaskRequest struct {
	HostID             string             `json:"host_id"`
	WorkspaceID        string             `json:"workspace_id"`
	InputRevision      *int64             `json:"input_revision"`
	MCPConnectorIDs    []string           `json:"mcp_connector_ids"`
	ApplicationID      string             `json:"application_id"`
	ModelID            string             `json:"model_id"`
	Objective          string             `json:"objective"`
	FileDeliveryIntent json.RawMessage    `json:"file_delivery_intent"`
	Budget             *taskBudgetRequest `json:"budget"`
	BatchItems         []batchItemRequest `json:"batch_items"`
}

type taskBudgetRequest struct {
	ActiveSeconds int64 `json:"active_seconds"`
	ToolCalls     int64 `json:"tool_calls"`
	ModelTokens   int64 `json:"model_tokens"`
}

type batchItemRequest struct {
	Key                string          `json:"key"`
	Input              string          `json:"input"`
	FileDeliveryIntent json.RawMessage `json:"file_delivery_intent"`
}

type taskActionRequest struct {
	Action                  string             `json:"action"`
	ExpectedStatus          task.Status        `json:"expected_status"`
	ExpectedCurrentRevision json.RawMessage    `json:"expected_current_revision"`
	ExpectedDesiredRevision json.RawMessage    `json:"expected_desired_revision"`
	ExpectedEventSequence   *int64             `json:"expected_event_sequence"`
	QueuePriority           task.QueuePriority `json:"queue_priority"`
	BatchItemID             string             `json:"batch_item_id"`
}

func parseOptionalTaskActionRevision(raw json.RawMessage) (*int64, bool) {
	if raw == nil {
		return nil, true
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || value < 0 {
		return nil, false
	}
	return &value, true
}

type taskInputRequest struct {
	ClarificationID      string          `json:"clarification_id"`
	ClarificationVersion int64           `json:"clarification_version"`
	Answer               string          `json:"answer"`
	FileDeliveryIntent   json.RawMessage `json:"file_delivery_intent"`
}

type taskStructuredInputRequest struct {
	Version int64                         `json:"version"`
	Answers []taskStructuredAnswerRequest `json:"answers"`
}

type taskStructuredAnswerRequest struct {
	QuestionID string   `json:"question_id"`
	OptionIDs  []string `json:"option_ids"`
	Text       *string  `json:"text"`
	Skipped    *bool    `json:"skipped"`
}

func parseFileDeliveryIntentRequest(raw json.RawMessage, allowUnclear bool) (task.FileDeliveryIntent, bool) {
	if raw == nil {
		return "", true
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	intent := task.FileDeliveryIntent(value)
	if !intent.Valid() || !allowUnclear && intent == task.FileDeliveryUnclear {
		return "", false
	}
	return intent, true
}

type taskApprovalResponseRequest struct {
	Version  int64                `json:"version"`
	Decision task.PendingDecision `json:"decision"`
}

type taskStepRetryRequest struct {
	ExpectedTaskRevision int64 `json:"expected_task_revision"`
	ExpectedAttempt      int64 `json:"expected_attempt"`
}

type taskRequirementManifestConfirmationRequest struct {
	TaskRevision                 int64 `json:"expected_task_revision"`
	PlanRevision                 int64 `json:"expected_plan_revision"`
	PlanEventSequence            int64 `json:"expected_plan_event_sequence"`
	RequirementsCompleteAttested bool  `json:"requirements_complete_attested"`
}

type taskRequirementManifestConfirmationResponse struct {
	TaskID                       string     `json:"task_id"`
	TaskRevision                 int64      `json:"task_revision"`
	PlanRevision                 int64      `json:"plan_revision"`
	PlanEventSequence            int64      `json:"plan_event_sequence"`
	ManifestDigest               string     `json:"manifest_digest"`
	RequirementsCompleteAttested bool       `json:"requirements_complete_attested"`
	AttestedAt                   *time.Time `json:"attested_at,omitempty"`
	ConfirmedAt                  time.Time  `json:"confirmed_at"`
}

type taskRequirementRebaseConfirmationRequest struct {
	TaskRevision       int64                              `json:"expected_task_revision"`
	PlanRevision       int64                              `json:"expected_plan_revision"`
	PlanEventSequence  int64                              `json:"expected_plan_event_sequence"`
	PriorRequirementID task.PlanVerificationRequirementID `json:"prior_requirement_id"`
}

type taskRequirementRebaseConfirmationResponse struct {
	TaskID                string                               `json:"task_id"`
	TaskRevision          int64                                `json:"task_revision"`
	PlanRevision          int64                                `json:"plan_revision"`
	PlanEventSequence     int64                                `json:"plan_event_sequence"`
	PriorTaskRevision     int64                                `json:"prior_task_revision"`
	PriorPlanRevision     int64                                `json:"prior_plan_revision"`
	PriorManifestDigest   string                               `json:"prior_manifest_digest"`
	CurrentManifestDigest string                               `json:"current_manifest_digest"`
	PriorRequirementID    task.PlanVerificationRequirementID   `json:"prior_requirement_id"`
	Action                task.PlanRequirementRebaseAction     `json:"action"`
	CurrentRequirementIDs []task.PlanVerificationRequirementID `json:"current_requirement_ids"`
	DispositionDigest     string                               `json:"disposition_digest"`
	ConfirmedAt           time.Time                            `json:"confirmed_at"`
}

func (h *api) registerTasks(group *gin.RouterGroup, service TaskService) {
	if service == nil {
		return
	}
	group.GET("/tasks", h.listTasks(service))
	if approvalService, ok := service.(TaskApprovalQueryService); ok {
		group.GET("/me/task-approvals", h.listTaskApprovals(approvalService))
	}
	group.POST("/tasks", h.submitTask(service))
	group.DELETE("/tasks/:id/mcp-connectors/:connector_id", h.revokeTaskMCPConnectorGrant(service))
	group.GET("/tasks/:id", h.getTask(service))
	if confirmationService, ok := service.(TaskRequirementConfirmationService); ok {
		group.POST("/tasks/:id/requirement-manifest/confirm", h.confirmTaskRequirementManifest(confirmationService))
	}
	if rebaseConfirmationService, ok := service.(TaskRequirementRebaseConfirmationService); ok {
		group.POST("/tasks/:id/requirement-rebase/confirm", h.confirmTaskRequirementRebaseDisposition(rebaseConfirmationService))
	}
	if detailService, ok := service.(TaskStepDetailService); ok {
		group.GET("/tasks/:id/steps/:step_id", h.getTaskStepDetail(detailService))
	}
	if outputService, ok := service.(TaskStepOutputCaptureService); ok {
		group.GET("/tasks/:id/steps/:step_id/output", h.getTaskStepOutputCapturePage(outputService))
	}
	if retryService, ok := service.(TaskStepRetryService); ok {
		group.POST("/tasks/:id/steps/:step_id/retries", h.retryTaskStep(retryService))
	}
	if recoveryService, ok := service.(TaskModelRecoveryRetryService); ok {
		group.POST("/tasks/:id/model-recovery-retries", h.retryTaskModelRecovery(recoveryService))
	}
	if fetchService, ok := service.(TaskFileFetchQueryService); ok {
		group.GET("/tasks/:id/file-fetches/:fetch_id", h.getTaskFileFetch(fetchService))
	}
	group.GET("/tasks/:id/workspace-view-deletions", h.getTaskWorkspaceViewDeletion(service))
	group.POST("/tasks/:id/workspace-view-deletions", h.requestTaskWorkspaceViewDeletion(service))
	group.POST("/tasks/:id/actions", h.taskAction(service))
	group.POST("/tasks/:id/inputs", h.addTaskInput(service))
	if structuredService, ok := service.(StructuredTaskClarificationService); ok {
		group.POST("/v2/tasks/:id/clarifications/:clarification_id/responses", h.addStructuredTaskInput(structuredService))
	}
	group.POST("/tasks/:id/approvals/:approval_id/responses", h.respondToTaskApproval(service))
	group.GET("/tasks/:id/events", h.streamTaskEvents(service))
	group.GET("/tasks/events/stream", h.streamTaskEventsMultiplex(service))
}

type taskModelRecoveryRetryRequest struct {
	ExpectedRevision      int64 `json:"expected_revision"`
	ExpectedEventSequence int64 `json:"expected_event_sequence"`
}

func (h *api) retryTaskModelRecovery(service TaskModelRecoveryRetryService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		var request taskModelRecoveryRetryRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		if request.ExpectedRevision < 0 || request.ExpectedEventSequence < 0 {
			writeError(c, domain.InvalidArgument("task_model_recovery", "retry request is invalid"))
			return
		}
		details, err := service.RetryTaskModelRecovery(c.Request.Context(), principal, taskID,
			request.ExpectedRevision, request.ExpectedEventSequence, c.GetHeader("Idempotency-Key"))
		if err != nil {
			writeError(c, err)
			return
		}
		response, err := toTaskResponse(details)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, response)
	}
}

func (h *api) confirmTaskRequirementManifest(service TaskRequirementConfirmationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" {
			writeError(c, domain.InvalidArgument("request", "task requirement confirmation does not accept a query string"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		var request taskRequirementManifestConfirmationRequest
		if !decodeStrictJSON(c, &request) {
			return
		}
		ifMatchValues := c.Request.Header.Values("If-Match")
		manifestDigest, validIfMatch := "", false
		if len(ifMatchValues) == 1 {
			manifestDigest, validIfMatch = taskSHA256IfMatch(ifMatchValues[0])
		}
		if !validIfMatch {
			writeError(c, domain.InvalidArgument("If-Match", "a strong quoted manifest SHA-256 precondition is required"))
			return
		}
		idempotencyKey := c.GetHeader("Idempotency-Key")
		if idempotencyKey == "" {
			writeError(c, domain.InvalidArgument("Idempotency-Key", "an idempotency key is required"))
			return
		}
		confirmation, err := service.ConfirmTaskRequirementManifest(c.Request.Context(), principal, taskID,
			app.TaskRequirementManifestConfirmationInput{TaskRevision: request.TaskRevision, PlanRevision: request.PlanRevision,
				PlanEventSequence: request.PlanEventSequence, ManifestDigest: manifestDigest,
				RequirementsCompleteAttested: request.RequirementsCompleteAttested, IdempotencyKey: idempotencyKey})
		if err != nil {
			writeError(c, err)
			return
		}
		if !confirmation.RequirementsCompleteAttested || confirmation.AttestedAt == nil ||
			confirmation.ManifestDigest != manifestDigest || confirmation.TaskID != taskID ||
			confirmation.TaskRevision != request.TaskRevision || confirmation.PlanRevision != request.PlanRevision ||
			confirmation.PlanEventSequence != request.PlanEventSequence {
			writeError(c, domain.NewError(domain.CodeInternal, "task requirement attestation is invalid"))
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("ETag", `"`+confirmation.ManifestDigest+`"`)
		c.JSON(http.StatusOK, taskRequirementManifestConfirmationResponse{
			TaskID: confirmation.TaskID, TaskRevision: confirmation.TaskRevision, PlanRevision: confirmation.PlanRevision,
			PlanEventSequence: confirmation.PlanEventSequence, ManifestDigest: confirmation.ManifestDigest,
			RequirementsCompleteAttested: confirmation.RequirementsCompleteAttested,
			AttestedAt:                   confirmation.AttestedAt, ConfirmedAt: confirmation.ConfirmedAt,
		})
	}
}

func (h *api) confirmTaskRequirementRebaseDisposition(service TaskRequirementRebaseConfirmationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" {
			writeError(c, domain.InvalidArgument("request", "task requirement rebase confirmation does not accept a query string"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		var request taskRequirementRebaseConfirmationRequest
		if !decodeStrictJSON(c, &request) {
			return
		}
		ifMatchValues := c.Request.Header.Values("If-Match")
		dispositionDigest, validIfMatch := "", false
		if len(ifMatchValues) == 1 {
			dispositionDigest, validIfMatch = taskSHA256IfMatch(ifMatchValues[0])
		}
		if !validIfMatch {
			writeError(c, domain.InvalidArgument("If-Match", "a strong quoted disposition SHA-256 precondition is required"))
			return
		}
		idempotencyKey := c.GetHeader("Idempotency-Key")
		if idempotencyKey == "" {
			writeError(c, domain.InvalidArgument("Idempotency-Key", "an idempotency key is required"))
			return
		}
		confirmation, err := service.ConfirmTaskRequirementRebaseDisposition(c.Request.Context(), principal, taskID,
			app.TaskRequirementRebaseConfirmationInput{TaskRevision: request.TaskRevision, PlanRevision: request.PlanRevision,
				PlanEventSequence: request.PlanEventSequence, PriorRequirementID: request.PriorRequirementID,
				DispositionDigest: dispositionDigest, IdempotencyKey: idempotencyKey})
		if err != nil {
			writeError(c, err)
			return
		}
		if confirmation.TaskID != taskID || confirmation.TaskRevision != request.TaskRevision ||
			confirmation.PlanRevision != request.PlanRevision || confirmation.PlanEventSequence != request.PlanEventSequence ||
			confirmation.PriorRequirementID != request.PriorRequirementID || confirmation.DispositionDigest != dispositionDigest ||
			(confirmation.Action != task.PlanRequirementRebaseRedo && confirmation.Action != task.PlanRequirementRebaseRemove) ||
			confirmation.ConfirmedAt.IsZero() || !validTaskRequirementRebaseResponseIDs(confirmation.CurrentRequirementIDs, confirmation.Action) {
			writeError(c, domain.NewError(domain.CodeInternal, "task requirement rebase confirmation is invalid"))
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("ETag", `"`+confirmation.DispositionDigest+`"`)
		c.JSON(http.StatusOK, taskRequirementRebaseConfirmationResponse{TaskID: confirmation.TaskID,
			TaskRevision: confirmation.TaskRevision, PlanRevision: confirmation.PlanRevision,
			PlanEventSequence: confirmation.PlanEventSequence, PriorTaskRevision: confirmation.PriorTaskRevision,
			PriorPlanRevision: confirmation.PriorPlanRevision, PriorManifestDigest: confirmation.PriorManifestDigest,
			CurrentManifestDigest: confirmation.CurrentManifestDigest, PriorRequirementID: confirmation.PriorRequirementID,
			Action: confirmation.Action, CurrentRequirementIDs: confirmation.CurrentRequirementIDs,
			DispositionDigest: confirmation.DispositionDigest, ConfirmedAt: confirmation.ConfirmedAt})
	}
}

func taskSHA256IfMatch(value string) (string, bool) {
	if len(value) != 66 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", false
	}
	digest := value[1 : len(value)-1]
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != 32 || hex.EncodeToString(decoded) != digest {
		return "", false
	}
	return digest, true
}

func validTaskRequirementRebaseResponseIDs(values []task.PlanVerificationRequirementID, action task.PlanRequirementRebaseAction) bool {
	if len(values) > task.MaxPlanRequirementRebaseItems ||
		(action == task.PlanRequirementRebaseRemove && len(values) != 0) ||
		((action == task.PlanRequirementRebasePreserve || action == task.PlanRequirementRebaseReverify || action == task.PlanRequirementRebaseRedo) && len(values) == 0) ||
		(action != task.PlanRequirementRebasePreserve && action != task.PlanRequirementRebaseReverify &&
			action != task.PlanRequirementRebaseRedo && action != task.PlanRequirementRebaseRemove) {
		return false
	}
	seen := make(map[task.PlanVerificationRequirementID]struct{}, len(values))
	for _, value := range values {
		raw := string(value)
		if len(raw) != 67 || raw[:3] != "rq_" {
			return false
		}
		if _, err := hex.DecodeString(raw[3:]); err != nil {
			return false
		}
		if _, exists := seen[value]; exists {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}

func (h *api) getTaskStepDetail(service TaskStepDetailService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" || c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) != 0 {
			writeError(c, domain.InvalidArgument("request", "task step detail does not accept a query string or body"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		stepID, ok := safeIDParam(c, "step_id", "step_id", domain.ValidStepID)
		if !ok {
			return
		}
		value, err := service.GetStepDetail(c.Request.Context(), principal, taskID, stepID)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		c.JSON(http.StatusOK, value)
	}
}

func (h *api) getTaskStepOutputCapturePage(service TaskStepOutputCaptureService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		query, err := url.ParseQuery(c.Request.URL.RawQuery)
		if err != nil || c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) != 0 {
			writeError(c, domain.InvalidArgument("request", "task output capture request is invalid"))
			return
		}
		for key := range query {
			if key != "stream" && key != "offset" {
				writeError(c, domain.InvalidArgument("query", "task output capture query is invalid"))
				return
			}
		}
		streams := query["stream"]
		if len(streams) != 1 || (streams[0] != "stdout" && streams[0] != "stderr") {
			writeError(c, domain.InvalidArgument("stream", "task output stream is invalid"))
			return
		}
		offset := 0
		if values, exists := query["offset"]; exists {
			if len(values) != 1 || values[0] == "" {
				writeError(c, domain.InvalidArgument("offset", "task output offset is invalid"))
				return
			}
			parsed, parseErr := strconv.Atoi(values[0])
			if parseErr != nil || parsed < 0 || parsed > app.TaskStepOutputCaptureMaxBytes || strconv.Itoa(parsed) != values[0] {
				writeError(c, domain.InvalidArgument("offset", "task output offset is invalid"))
				return
			}
			offset = parsed
		}
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		stepID, ok := safeIDParam(c, "step_id", "step_id", domain.ValidStepID)
		if !ok {
			return
		}
		page, err := service.GetStepOutputCapturePage(c.Request.Context(), principal, taskID, stepID, streams[0], offset)
		if err != nil {
			writeError(c, err)
			return
		}
		if page.State != app.TaskStepOutputCaptureStateComplete {
			if page.Complete || len(page.Data) != 0 || (page.State != app.TaskStepOutputCaptureStateSourceTruncated &&
				page.State != app.TaskStepOutputCaptureStateCapacityTruncated && page.State != app.TaskStepOutputCaptureStateNotRecorded &&
				page.State != app.TaskStepOutputCaptureStateFailed) {
				writeError(c, domain.NewError(domain.CodeInternal, "task output capture status is invalid"))
				return
			}
			c.JSON(http.StatusOK, taskStepOutputCaptureStatusResponse{Stream: streams[0], State: page.State, Complete: false})
			return
		}
		if !page.Complete || page.Stream != streams[0] || page.Offset != offset || page.TotalBytes < 0 ||
			page.TotalBytes > app.TaskStepOutputCaptureMaxBytes || page.SourceBytes < 0 || page.SourceBytes > app.TaskStepOutputCaptureMaxBytes ||
			len(page.Data) > app.TaskStepOutputCapturePageBytes || !utf8.Valid(page.Data) || strings.ContainsRune(string(page.Data), '\x00') ||
			page.NextOffset != page.Offset+len(page.Data) || page.NextOffset > page.TotalBytes || page.EOF != (page.NextOffset == page.TotalBytes) {
			writeError(c, domain.NewError(domain.CodeInternal, "task output capture page is invalid"))
			return
		}
		c.JSON(http.StatusOK, taskStepOutputCapturePageResponse{Stream: page.Stream, State: page.State, Offset: page.Offset,
			NextOffset: page.NextOffset, TotalBytes: page.TotalBytes, SourceBytes: page.SourceBytes, Data: string(page.Data),
			EOF: page.EOF, Complete: true})
	}
}

func (h *api) retryTaskStep(service TaskStepRetryService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" {
			writeError(c, domain.InvalidArgument("request", "task step retry does not accept a query string"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		stepID, ok := safeIDParam(c, "step_id", "step_id", domain.ValidStepID)
		if !ok {
			return
		}
		var request taskStepRetryRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		if request.ExpectedTaskRevision < 0 || request.ExpectedAttempt < 1 {
			writeError(c, domain.InvalidArgument("retry", "task revision and attempt are required"))
			return
		}
		result, err := service.RetryStep(c.Request.Context(), principal, taskID, stepID, request.ExpectedTaskRevision,
			request.ExpectedAttempt, c.GetHeader("Idempotency-Key"))
		h.workflow.observeTaskRetry("step", err)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusAccepted, result)
	}
}

func (h *api) registerTaskWorkbenchObservationTickets(group *gin.RouterGroup, service TaskWorkbenchObservationTicketService) {
	if service == nil {
		return
	}
	group.POST("/tasks/:id/workbench-observation-ticket", h.issueWorkbenchObservationTicket(service))
}

func (h *api) issueWorkbenchObservationTicket(service TaskWorkbenchObservationTicketService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" {
			writeError(c, domain.InvalidArgument("query", "unexpected query parameters"))
			return
		}
		if c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) != 0 {
			writeError(c, domain.InvalidArgument("body", "request body is not allowed"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok || principal.Kind != identity.KindSession {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		value, err := service.IssueWorkbenchObservationTicket(c.Request.Context(), principal, taskID)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		c.JSON(http.StatusCreated, value)
	}
}

func (h *api) getTaskWorkspaceViewDeletion(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		deletionService, ok := service.(TaskWorkspaceViewDeletionService)
		if !ok {
			writeError(c, domain.NewError(domain.CodeUnsupported, "task Workspace view deletion is unavailable"))
			return
		}
		deletion, err := deletionService.GetWorkspaceViewDeletion(c.Request.Context(), principal, taskID)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, taskWorkspaceViewDeletionResponse{RequestID: deletion.ID, TaskID: deletion.TaskID, Status: deletion.Status})
	}
}

func (h *api) requestTaskWorkspaceViewDeletion(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		var request taskWorkspaceViewDeletionRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		deletionService, ok := service.(TaskWorkspaceViewDeletionService)
		if !ok {
			writeError(c, domain.NewError(domain.CodeUnsupported, "task Workspace view deletion is unavailable"))
			return
		}
		deletion, err := deletionService.RequestWorkspaceViewDeletion(c.Request.Context(), principal, taskID, request.ConfirmDelete, c.GetHeader("Idempotency-Key"))
		if err != nil {
			writeError(c, err)
			return
		}
		status := http.StatusAccepted
		if deletion.Status == "applied" {
			status = http.StatusOK
		}
		c.JSON(status, taskWorkspaceViewDeletionResponse{RequestID: deletion.ID, TaskID: deletion.TaskID, Status: deletion.Status})
	}
}

func (h *api) revokeTaskMCPConnectorGrant(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		connectorID, ok := safeIDParam(c, "connector_id", "connector_id", domain.ValidMCPConnectorID)
		if !ok {
			return
		}
		versions := c.QueryArray("expected_grant_version")
		if len(versions) != 1 {
			writeError(c, domain.InvalidArgument("expected_grant_version", "a single positive grant version is required"))
			return
		}
		expectedVersion, err := strconv.ParseInt(versions[0], 10, 64)
		if err != nil || expectedVersion < 1 {
			writeError(c, domain.InvalidArgument("expected_grant_version", "a single positive grant version is required"))
			return
		}
		grantService, ok := service.(TaskMCPConnectorGrantService)
		if !ok {
			writeError(c, domain.NewError(domain.CodeUnsupported, "task MCP connector grants are unavailable"))
			return
		}
		if _, err := grantService.RevokeMCPConnectorGrant(c.Request.Context(), principal, taskID, connectorID, expectedVersion); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

func (h *api) taskAction(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		var request taskActionRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		currentRevision, validCurrentRevision := parseOptionalTaskActionRevision(request.ExpectedCurrentRevision)
		desiredRevision, validDesiredRevision := parseOptionalTaskActionRevision(request.ExpectedDesiredRevision)
		if !validCurrentRevision || !validDesiredRevision {
			writeError(c, domain.InvalidArgument("revision", "expected task revisions must be non-negative integers"))
			return
		}
		switch request.Action {
		case "retry_batch_item":
			if !domain.ValidBatchItemID(request.BatchItemID) || request.ExpectedStatus != "" ||
				request.ExpectedCurrentRevision != nil || request.ExpectedDesiredRevision != nil ||
				request.ExpectedEventSequence != nil || request.QueuePriority != "" {
				writeError(c, domain.InvalidArgument("action", "retry_batch_item requires only a valid batch_item_id"))
				return
			}
			err := service.RetryBatchItem(c.Request.Context(), principal, taskID, request.BatchItemID, c.GetHeader("Idempotency-Key"))
			h.workflow.observeTaskRetry("batch_item", err)
			if err != nil {
				writeError(c, err)
				return
			}
			c.JSON(http.StatusAccepted, taskActionResponse{TaskID: taskID, Action: request.Action, Status: task.StatusQueued, UnsettledOperationIDs: []string{}})
			return
		case "set_priority":
			if request.ExpectedStatus != "" || request.BatchItemID != "" || request.ExpectedCurrentRevision != nil ||
				request.ExpectedDesiredRevision != nil || request.ExpectedEventSequence == nil || *request.ExpectedEventSequence < 0 ||
				!request.QueuePriority.Valid() {
				writeError(c, domain.InvalidArgument("action", "set_priority requires queue_priority and expected_event_sequence only"))
				return
			}
			priorityService, ok := service.(TaskPriorityService)
			if !ok {
				writeError(c, domain.NewError(domain.CodeUnsupported, "task priority updates are unavailable"))
				return
			}
			updated, err := priorityService.SetPriority(c.Request.Context(), principal, taskID, request.QueuePriority,
				*request.ExpectedEventSequence, c.GetHeader("Idempotency-Key"))
			if err != nil {
				writeError(c, err)
				return
			}
			sequence := updated.EventSequence
			c.JSON(http.StatusAccepted, taskActionResponse{TaskID: updated.ID, Action: request.Action, Status: updated.Status,
				UnsettledOperationIDs: []string{}, QueuePriority: updated.QueuePriority, EventSequence: &sequence})
			return
		case "pause", "resume", "cancel":
			action := task.Action(request.Action)
			if request.BatchItemID != "" || !validTaskActionExpectedStatus(action, request.ExpectedStatus) ||
				(request.ExpectedCurrentRevision == nil) != (request.ExpectedDesiredRevision == nil) ||
				request.ExpectedEventSequence != nil || request.QueuePriority != "" {
				writeError(c, domain.InvalidArgument("action", "pause, resume, or cancel requires a valid expected_status and no batch_item_id"))
				return
			}
			var revisionFence *app.TaskActionRevisionFence
			if currentRevision != nil {
				revisionFence = &app.TaskActionRevisionFence{
					CurrentRevision: *currentRevision,
					DesiredRevision: *desiredRevision,
				}
			}
			var result app.TaskActionResult
			var err error
			if revisionFence == nil {
				result, err = service.RequestAction(c.Request.Context(), principal, taskID, action, request.ExpectedStatus, c.GetHeader("Idempotency-Key"))
			} else {
				fencedService, ok := service.(TaskRevisionFencedActionService)
				if !ok {
					writeError(c, domain.NewError(domain.CodeUnsupported, "revision-fenced task actions are unavailable"))
					return
				}
				result, err = fencedService.RequestActionWithRevisionFence(c.Request.Context(), principal, taskID, action, request.ExpectedStatus, revisionFence, c.GetHeader("Idempotency-Key"))
			}
			if err != nil {
				writeError(c, err)
				return
			}
			c.JSON(http.StatusAccepted, taskActionResponse{
				TaskID: result.Task.ID, Action: string(result.Action), Status: result.Task.Status,
				UnsettledOperationIDs: append([]string{}, result.UnsettledOperationIDs...),
			})
			return
		default:
			writeError(c, domain.InvalidArgument("action", "supported task actions are retry_batch_item, set_priority, pause, resume, and cancel"))
			return
		}
	}
}

func (h *api) addTaskInput(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		var request taskInputRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		if !domain.ValidPendingRequestID(request.ClarificationID) || request.ClarificationVersion < 1 || !validTaskText(request.Answer, 16384) ||
			strings.ContainsRune(request.Answer, '\x00') || strings.TrimSpace(request.Answer) == "" {
			writeError(c, domain.InvalidArgument("input", "a clarification id, positive version, and answer are required"))
			return
		}
		fileIntent, valid := parseFileDeliveryIntentRequest(request.FileDeliveryIntent, false)
		if !valid {
			writeError(c, domain.InvalidArgument("file_delivery_intent", "file delivery intent must be none or required"))
			return
		}
		if err := service.AnswerClarificationRequest(c.Request.Context(), principal, taskID, request.ClarificationID,
			request.ClarificationVersion, request.Answer, fileIntent, c.GetHeader("Idempotency-Key")); err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, taskActionResponse{TaskID: taskID, Action: "answer_clarification", Status: task.StatusQueued, UnsettledOperationIDs: []string{}})
	}
}

func (h *api) addStructuredTaskInput(service StructuredTaskClarificationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		clarificationID, ok := safeIDParam(c, "clarification_id", "clarification_id", domain.ValidPendingRequestID)
		if !ok {
			return
		}
		var request taskStructuredInputRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		if request.Version < 1 || len(request.Answers) == 0 || len(request.Answers) > 8 {
			writeError(c, domain.InvalidArgument("clarification", "a positive version and a bounded set of structured answers are required"))
			return
		}
		answers := make([]task.ClarificationAnswer, 0, len(request.Answers))
		for _, answer := range request.Answers {
			if !validTaskText(answer.QuestionID, 64) || strings.ContainsRune(answer.QuestionID, '\x00') ||
				answer.OptionIDs == nil || answer.Text == nil || answer.Skipped == nil || len(answer.OptionIDs) > 12 ||
				len(*answer.Text) > 16384 || !utf8.ValidString(*answer.Text) || strings.ContainsRune(*answer.Text, '\x00') {
				writeError(c, domain.InvalidArgument("answers", "structured clarification answer fields are invalid"))
				return
			}
			for _, optionID := range answer.OptionIDs {
				if !validTaskText(optionID, 64) || strings.ContainsRune(optionID, '\x00') {
					writeError(c, domain.InvalidArgument("answers", "structured clarification option identity is invalid"))
					return
				}
			}
			answers = append(answers, task.ClarificationAnswer{
				QuestionID: answer.QuestionID, OptionIDs: append([]string(nil), answer.OptionIDs...), Text: *answer.Text, Skipped: *answer.Skipped,
			})
		}
		if err := service.AnswerStructuredClarificationRequest(c.Request.Context(), principal, taskID, clarificationID,
			request.Version, answers, c.GetHeader("Idempotency-Key")); err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, taskActionResponse{TaskID: taskID, Action: "answer_clarification", Status: task.StatusQueued, UnsettledOperationIDs: []string{}})
	}
}

func (h *api) respondToTaskApproval(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		approvalID, ok := safeIDParam(c, "approval_id", "approval_id", domain.ValidPendingRequestID)
		if !ok {
			return
		}
		var request taskApprovalResponseRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		if request.Version < 1 || (request.Decision != task.PendingDecisionApprove && request.Decision != task.PendingDecisionReject) {
			writeError(c, domain.InvalidArgument("approval", "a positive version and approve or reject decision are required"))
			return
		}
		var approvalCreatedAt time.Time
		if details, getErr := service.Get(c.Request.Context(), principal, taskID); getErr == nil && details.PendingRequest != nil &&
			details.PendingRequest.ID == approvalID && details.PendingRequest.Version == request.Version && details.PendingRequest.Status == task.PendingRequestPending {
			approvalCreatedAt = details.PendingRequest.CreatedAt
		}
		if err := service.RespondToPendingRequest(c.Request.Context(), principal, taskID, approvalID, request.Version,
			request.Decision, c.GetHeader("Idempotency-Key")); err != nil {
			writeError(c, err)
			return
		}
		decision := "approve"
		if request.Decision == task.PendingDecisionReject {
			decision = "reject"
		}
		h.workflow.observeApprovalWait(decision, approvalCreatedAt)
		c.JSON(http.StatusAccepted, taskActionResponse{TaskID: taskID, Action: "respond", Status: task.StatusQueued, UnsettledOperationIDs: []string{}})
	}
}

func (h *api) submitTask(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request submitTaskRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		fileIntent, valid := parseFileDeliveryIntentRequest(request.FileDeliveryIntent, true)
		if !valid {
			writeError(c, domain.InvalidArgument("file_delivery_intent", "file delivery intent is invalid"))
			return
		}
		budget, ok := requestBudget(c, request.Budget)
		if !ok {
			return
		}
		batchItems := make([]app.BatchItemInput, 0, len(request.BatchItems))
		for _, item := range request.BatchItems {
			itemIntent, valid := parseFileDeliveryIntentRequest(item.FileDeliveryIntent, true)
			if !valid {
				writeError(c, domain.InvalidArgument("batch_items.file_delivery_intent", "batch item file delivery intent is invalid"))
				return
			}
			batchItems = append(batchItems, app.BatchItemInput{Key: item.Key, Input: item.Input, FileDeliveryIntent: itemIntent})
		}
		result, err := service.Submit(c.Request.Context(), principal, app.SubmitTaskCommand{
			HostID: request.HostID, WorkspaceID: request.WorkspaceID, InputRevision: request.InputRevision,
			MCPConnectorIDs: request.MCPConnectorIDs,
			ApplicationID:   request.ApplicationID, ModelID: request.ModelID,
			Objective: request.Objective, FileDeliveryIntent: fileIntent, Budget: budget, BatchItems: batchItems,
			IdempotencyKey: c.GetHeader("Idempotency-Key"),
		})
		if err != nil {
			writeError(c, err)
			return
		}
		response, err := toTaskResponse(app.TaskDetails{Task: result.Task})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, response)
	}
}

func (h *api) listTasks(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		page, ok := requestPage(c)
		if !ok {
			return
		}
		status, ok := singleQuery(c, "status")
		if !ok {
			return
		}
		result, err := service.List(c.Request.Context(), principal, app.TaskListRequest{Status: task.Status(status), Page: page})
		if err != nil {
			writeError(c, err)
			return
		}
		response := taskPageResponse{Items: make([]taskSummaryResponse, 0, len(result.Items)), NextCursor: cursorPointer(result.NextCursor)}
		for _, item := range result.Items {
			view, err := toTaskSummaryResponseWithK2(item, result.K2Projections[item.ID])
			if err != nil {
				writeError(c, err)
				return
			}
			response.Items = append(response.Items, view)
		}
		c.JSON(http.StatusOK, response)
	}
}

func (h *api) listTaskApprovals(service TaskApprovalQueryService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		conversationID, ok := singleQuery(c, "conversation_id")
		if !ok {
			return
		}
		page, ok := requestPage(c)
		if !ok {
			return
		}
		result, err := service.ListTaskApprovals(c.Request.Context(), principal, conversationID, page)
		if err != nil {
			writeError(c, err)
			return
		}
		response := taskApprovalPageResponse{Items: make([]taskApprovalResponse, 0, len(result.Items)),
			NextCursor: cursorPointer(result.NextCursor), PendingCount: result.PendingCount}
		for _, item := range result.Items {
			view, err := toTaskApprovalResponse(item)
			if err != nil {
				writeError(c, err)
				return
			}
			response.Items = append(response.Items, view)
		}
		c.Header("Cache-Control", "private, no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		c.JSON(http.StatusOK, response)
	}
}

func toTaskApprovalResponse(value app.TaskApproval) (taskApprovalResponse, error) {
	request := value.Request
	status := string(request.Status)
	if request.Status == task.PendingRequestPending && request.ExpiresAt != nil && !time.Now().Before(*request.ExpiresAt) {
		status = string(task.PendingRequestExpired)
	}
	if !domain.ValidTaskID(value.TaskID) || !domain.ValidConversationID(value.ConversationID) || value.TaskEventSeq < 0 || value.Request.CreatedAt.IsZero() ||
		value.TaskUpdatedAt.IsZero() || !domain.ValidPendingRequestID(request.ID) || request.TaskID != value.TaskID || request.Version < 1 ||
		request.Kind != "approval" || (status != "pending" && status != "approved" && status != "rejected" && status != "cancelled" && status != "expired") ||
		!validTaskText(request.Title, 512) || !validTaskText(request.Object, 512) || !validTaskText(request.Content, 512) || !validTaskText(request.Impact, 512) ||
		!validTaskApprovalEvidenceFields(&request) ||
		(request.ExpiresAt != nil && request.ExpiresAt.IsZero()) || (request.RespondedAt != nil && request.RespondedAt.IsZero()) ||
		(request.MediaPreviewOperationID != "" && !domain.ValidOperationID(request.MediaPreviewOperationID)) {
		return taskApprovalResponse{}, domain.NewError(domain.CodeInternal, "task approval query returned an invalid request")
	}
	if (value.ProjectID != "" && !project.ValidID(value.ProjectID)) || (value.HostID != "" && !domain.ValidHostID(value.HostID)) {
		return taskApprovalResponse{}, domain.NewError(domain.CodeInternal, "task approval query returned an invalid task")
	}
	if (request.Status == task.PendingRequestPending && request.Decision != "") ||
		(request.Status == task.PendingRequestApproved && request.Decision != task.PendingDecisionApprove) ||
		((request.Status == task.PendingRequestRejected || request.Status == task.PendingRequestExpired) && request.Decision != task.PendingDecisionReject) ||
		(request.Status == task.PendingRequestCancelled && request.Decision != "") {
		return taskApprovalResponse{}, domain.NewError(domain.CodeInternal, "task approval query returned an invalid decision")
	}
	return taskApprovalResponse{
		TaskID: value.TaskID, ConversationID: value.ConversationID, ProjectID: optionalTaskText(value.ProjectID), HostID: optionalTaskText(value.HostID),
		TaskStatus: value.TaskStatus, TaskEventSequence: value.TaskEventSeq, TaskUpdatedAt: value.TaskUpdatedAt,
		Approval: taskApprovalSnapshotResponse{ID: request.ID, Version: request.Version, Status: status, Decision: request.Decision,
			Kind: request.Kind, Title: request.Title, Object: request.Object, Content: request.Content, Impact: request.Impact,
			Disclosures: unknownTaskApprovalDisclosures(), ExpiresAt: request.ExpiresAt, RespondedAt: request.RespondedAt,
			CreatedAt: request.CreatedAt, MediaPreviewOperationID: request.MediaPreviewOperationID,
			EvidencePointer: request.EvidencePointer, ThisCostMicros: request.ThisCostMicros,
			TotalCostMicros: request.TotalCostMicros, TriggerRule: request.TriggerRule,
			RejectionConsequence: request.RejectionConsequence},
	}, nil
}

func (h *api) getTask(service TaskService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		id, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		value, err := service.Get(c.Request.Context(), principal, id)
		if err != nil {
			writeError(c, err)
			return
		}
		response, err := toTaskResponse(value)
		if err != nil {
			writeError(c, err)
			return
		}
		if !value.ReadRestricted && value.ConversationDeliveryBlockedReason == "" &&
			value.Task.ConversationDeliveryBlockedReason == "" && domain.ValidConversationID(value.Task.ConversationID) {
			target := &taskConversationTargetResponse{Kind: "personal", ConversationID: value.Task.ConversationID}
			if value.Task.ProjectID == "" {
				response.ConversationTarget = target
			} else if project.ValidID(value.Task.ProjectID) {
				target.Kind, target.ProjectID = "project", value.Task.ProjectID
				response.ConversationTarget = target
			}
		}
		c.Header("Cache-Control", "private, no-store")
		c.JSON(http.StatusOK, response)
	}
}

func (h *api) getTaskFileFetch(service TaskFileFetchQueryService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" || c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) != 0 {
			writeError(c, domain.InvalidArgument("request", "file fetch status query must not include a query string or body"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok || principal.Kind != identity.KindSession {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		fetchID, ok := safeIDParam(c, "fetch_id", "fetch_id", domain.ValidOperationID)
		if !ok {
			return
		}
		fetch, err := service.GetTaskFileFetch(c.Request.Context(), principal, taskID, fetchID)
		if err != nil {
			writeError(c, err)
			return
		}
		response, err := toTaskFileFetchResponse(fetch)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.JSON(http.StatusOK, response)
	}
}

func toTaskFileFetchResponse(value app.TaskFileFetch) (taskFileFetchResponse, error) {
	if !domain.ValidOperationID(value.ID) || !domain.ValidTaskID(value.TaskID) || !domain.ValidClientInstallationID(value.SourceInstallationID) ||
		!validTaskText(value.SourceDeviceName, 100) || (value.SourceDirectoryName != "" && !app.ValidTaskFileFetchDirectoryName(value.SourceDirectoryName)) ||
		value.TargetGrantVersion < 1 || value.TaskAuthorizationVersion < 1 ||
		value.TaskRevision < 0 || !validTaskText(value.RelativePath, 1024) || !task.ValidFileFetchStatus(value.Status) ||
		(value.FailureReason != "" && (value.Status != task.FileFetchFailed || !task.ValidFileFetchFailureReason(value.FailureReason))) ||
		!task.ValidFileFetchContentState(value.ContentState) ||
		!task.ValidFileFetchParseStatus(value.ParseStatus) || !app.ValidTaskFileFetchParseResult(value.ParseStatus, value.ParseError) ||
		(value.Status != task.FileFetchCompleted && value.ParseStatus != task.FileFetchParsePending) ||
		value.ConfirmedBytes < 0 || value.SizeBytes < 0 || value.SizeBytes > app.TaskFileFetchMaxFileBytes ||
		value.ConfirmedBytes > value.SizeBytes || (value.SourceVersion != "" && len(value.SourceVersion) != 64) ||
		(value.SourceSHA256 != "" && len(value.SourceSHA256) != 64) ||
		(value.ContentID != "" && !domain.ValidOperationID(value.ContentID)) ||
		((value.ContentState == task.FileFetchContentNone) != (value.ContentID == "")) ||
		((value.ContentState == task.FileFetchContentDeleted) != (value.DeletedAt != nil)) ||
		(value.MediaType != "" && !app.TaskFileFetchMediaTypeValid(value.MediaType)) || value.CreatedAt.IsZero() || value.UpdatedAt.IsZero() {
		return taskFileFetchResponse{}, domain.NewError(domain.CodeInternal, "Task file fetch status is invalid")
	}
	response := taskFileFetchResponse{
		FetchID: value.ID, TaskID: value.TaskID, SourceInstallationID: value.SourceInstallationID,
		SourceDeviceName: value.SourceDeviceName, SourceDirectoryName: stringPointer(value.SourceDirectoryName),
		RelativePath: value.RelativePath, TaskRevision: value.TaskRevision,
		SourceVersion: stringPointer(value.SourceVersion), SourceSHA256: stringPointer(value.SourceSHA256), MediaType: stringPointer(value.MediaType),
		ConfirmedBytes: value.ConfirmedBytes, Status: value.Status, WaitingReason: stringPointer(value.WaitingReason),
		FailureReason: stringPointer(value.FailureReason),
		ContentID:     stringPointer(value.ContentID), ExpiresAt: value.ExpiresAt, ContentState: value.ContentState, DeletedAt: value.DeletedAt,
		ParseStatus: value.ParseStatus, ParseError: stringPointer(value.ParseError),
	}
	if value.SizeBytes > 0 {
		size := value.SizeBytes
		response.SizeBytes = &size
	}
	return response, nil
}

func toTaskSummaryResponseWithK2(value task.Task, projection app.TaskK2Projection) (taskSummaryResponse, error) {
	if value.ConversationDeliveryBlockedReason != "" && value.ConversationDeliveryBlockedReason != "privacy_context_blocked" {
		return taskSummaryResponse{}, domain.NewError(domain.CodeInternal, "internal error")
	}
	if value.ConversationDeliveryBlockedReason == "privacy_context_blocked" {
		// The list endpoint must not expose child titles or historical result
		// metadata while the original conversation's context is blocked.
		value.Objective = "任务内容暂不可查看"
		value.DisplayTitle = ""
		value.CurrentStep = ""
		projection.Dependencies = nil
		projection.ChildJobs = nil
		projection.ResultReview = nil
	}
	initiatorID := value.InitiatorID
	if initiatorID == "" {
		initiatorID = value.OwnerID
	}
	if !domain.ValidTaskID(value.ID) || !domain.ValidUserID(value.OwnerID) ||
		!domain.ValidUserID(initiatorID) ||
		(value.HostID != "" && !domain.ValidHostID(value.HostID)) ||
		(value.WorkspaceID != "" && !domain.ValidWorkspaceID(value.WorkspaceID)) ||
		(value.WorkspaceID == "") != (value.InputRevision == nil) ||
		(value.WorkspaceID == "") != (value.WorkspaceCheckpointRevision == nil) ||
		(value.InputRevision != nil && *value.InputRevision < 0) ||
		(value.CurrentRevision == nil) != (value.DesiredRevision == nil) ||
		(value.CurrentRevision != nil && (*value.CurrentRevision < 0 || *value.DesiredRevision < *value.CurrentRevision)) ||
		(value.InputRevision != nil && value.WorkspaceCheckpointRevision != nil && *value.WorkspaceCheckpointRevision < *value.InputRevision) ||
		(value.ExecutionLocation != "server" && value.ExecutionLocation != "legacy") ||
		!domain.ValidConversationID(value.ConversationID) || strings.TrimSpace(value.ModelID) == "" ||
		(value.QueuePriority != "" && !value.QueuePriority.Valid()) ||
		(value.ApplicationID != "" && !app.ValidHostApplicationID(value.ApplicationID)) || !validTaskStatusResponse(value.Status) ||
		value.StepCount < 0 || value.CompletedStepCount < 0 || value.CompletedStepCount > value.StepCount ||
		value.Budget.Validate() != nil || value.Usage.ActiveSeconds < 0 || value.Usage.ToolCalls < 0 || (value.Usage.ModelTokens != nil && *value.Usage.ModelTokens < 0) ||
		value.CreatedAt.IsZero() || value.UpdatedAt.IsZero() {
		return taskSummaryResponse{}, domain.NewError(domain.CodeInternal, "internal error")
	}
	priority := value.QueuePriority
	if priority == "" {
		priority = task.QueuePriorityNormal
	}
	response := taskSummaryResponse{
		ID: value.ID, OwnerID: value.OwnerID, InitiatorID: initiatorID, HostID: value.HostID, ExecutionLocation: value.ExecutionLocation,
		WorkspaceID: value.WorkspaceID, InputRevision: value.InputRevision, CurrentRevision: value.CurrentRevision,
		DesiredRevision: value.DesiredRevision, WorkspaceCheckpointRevision: value.WorkspaceCheckpointRevision,
		ApplicationID: value.ApplicationID, ConversationID: value.ConversationID,
		ModelID: value.ModelID, Objective: value.Objective, DisplayTitle: value.DisplayTitle, Status: value.Status, WaitingReason: stringPointer(value.WaitingReason),
		QueuePriority: priority, CurrentStep: stringPointer(value.CurrentStep),
		StepCount: value.StepCount, CompletedStepCount: value.CompletedStepCount,
		Budget: taskBudgetResponse(value.Budget), Usage: taskUsageResponse{
			ActiveSeconds: value.Usage.ActiveSeconds, ToolCalls: value.Usage.ToolCalls, ModelTokens: value.Usage.ModelTokens,
		}, Dependencies: make([]taskDependencyResponse, 0), ChildJobs: make([]taskChildJobResponse, 0),
		Validation: taskValidationResponse{State: app.TaskValidationPending},
		CreatedAt:  value.CreatedAt, UpdatedAt: value.UpdatedAt,

		ConversationDeliveryBlockedReason: stringPointer(value.ConversationDeliveryBlockedReason),
	}
	for _, dependency := range projection.Dependencies {
		if !domain.ValidTaskID(dependency.TaskID) || dependency.RequiredRevision < 0 || !validTaskStatusResponse(dependency.TaskStatus) {
			return taskSummaryResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.Dependencies = append(response.Dependencies, taskDependencyResponse{
			TaskID: dependency.TaskID, RequiredRevision: dependency.RequiredRevision,
			TaskStatus: dependency.TaskStatus, Satisfied: dependency.Satisfied,
		})
	}
	for _, job := range projection.ChildJobs {
		if !utf8.ValidString(job.JobID) || utf8.RuneCountInString(job.JobID) < 1 || utf8.RuneCountInString(job.JobID) > 128 ||
			!domain.ValidStepID(job.TaskStepID) || !utf8.ValidString(job.Title) || job.TaskRevision < 0 || !validStepStatus(job.Status) {
			return taskSummaryResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.ChildJobs = append(response.ChildJobs, taskChildJobResponse{
			JobID: job.JobID, TaskStepID: job.TaskStepID, Title: job.Title, TaskRevision: job.TaskRevision, Status: job.Status,
		})
	}
	if review := projection.ResultReview; review != nil {
		if !validTaskResultReviewState(review.State) || !domain.ValidTaskID(review.SourceTaskID) || review.SourceTaskRevision < 0 ||
			review.SourceEventSequence < 1 || (review.TriggerMessageID != nil && !domain.ValidMessageID(*review.TriggerMessageID)) ||
			(review.ReplyMessageID != nil && !domain.ValidMessageID(*review.ReplyMessageID)) {
			return taskSummaryResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.ResultReview = &taskResultReviewResponse{
			State: review.State, SourceTaskID: review.SourceTaskID, SourceTaskRevision: review.SourceTaskRevision,
			SourceEventSequence: review.SourceEventSequence, TriggerMessageID: review.TriggerMessageID,
			ReplyMessageID: review.ReplyMessageID,
		}
	}
	if validation := projection.Validation; validation.State != "" {
		if !app.ValidTaskValidationState(validation.State) {
			return taskSummaryResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.Validation = taskValidationResponse{State: validation.State}
	}
	return response, nil
}

func toTaskBillingResponse(value *app.TaskBilling) (*taskBillingResponse, error) {
	if value == nil {
		return nil, nil
	}
	if value.ModelCalls < 0 {
		return nil, domain.NewError(domain.CodeInternal, "internal error")
	}
	result := &taskBillingResponse{ModelCalls: value.ModelCalls, Costs: make([]taskCostSummaryResponse, 0, len(value.Costs))}
	var calls int64
	for _, cost := range value.Costs {
		if cost.Calls < 1 || cost.Calls > value.ModelCalls-calls || cost.ReservedMicros < 0 {
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
		validCurrency := len(cost.Currency) == 3 && cost.Currency[0] >= 'A' && cost.Currency[0] <= 'Z' &&
			cost.Currency[1] >= 'A' && cost.Currency[1] <= 'Z' && cost.Currency[2] >= 'A' && cost.Currency[2] <= 'Z'
		seenVersions := make(map[int64]struct{}, len(cost.RateVersions))
		lastVersion := int64(0)
		for _, version := range cost.RateVersions {
			if version <= lastVersion {
				return nil, domain.NewError(domain.CodeInternal, "internal error")
			}
			seenVersions[version] = struct{}{}
			lastVersion = version
		}
		switch cost.State {
		case "settled":
			if !validCurrency || len(seenVersions) == 0 || cost.ActualMicros == nil || *cost.ActualMicros < 0 {
				return nil, domain.NewError(domain.CodeInternal, "internal error")
			}
		case "estimated":
			if !validCurrency || len(seenVersions) == 0 || cost.ReservedMicros < 1 || cost.ActualMicros != nil {
				return nil, domain.NewError(domain.CodeInternal, "internal error")
			}
		case "unknown":
			if cost.ActualMicros != nil || (cost.Currency != "" && (!validCurrency || len(seenVersions) == 0 || cost.ReservedMicros < 1)) ||
				(cost.Currency == "" && (len(seenVersions) != 0 || cost.ReservedMicros != 0)) {
				return nil, domain.NewError(domain.CodeInternal, "internal error")
			}
		case "byok":
			if cost.Currency != "" || len(seenVersions) != 0 || cost.ReservedMicros != 0 || cost.ActualMicros != nil {
				return nil, domain.NewError(domain.CodeInternal, "internal error")
			}
		default:
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
		calls += cost.Calls
		versions := append([]int64{}, cost.RateVersions...)
		result.Costs = append(result.Costs, taskCostSummaryResponse{State: cost.State, Currency: cost.Currency, Calls: cost.Calls,
			RateVersions: versions, ReservedMicros: cost.ReservedMicros, ActualMicros: cost.ActualMicros})
	}
	if calls != value.ModelCalls {
		return nil, domain.NewError(domain.CodeInternal, "internal error")
	}
	return result, nil
}

func toTaskRequirementRebaseReviewResponse(value app.TaskDetails) (*taskRequirementRebaseReviewResponse, error) {
	review := value.RequirementRebaseReview
	if review == nil || value.Task.CurrentRevision == nil || value.Plan == nil || value.PlanEventSequence == nil ||
		value.PreviousRevisionPlan == nil || value.PreviousRevisionPlan.RequirementManifest == nil ||
		value.Plan.RequirementManifest == nil || value.Plan.RequirementRebase == nil ||
		review.Version != 1 || review.CurrentTaskRevision != *value.Task.CurrentRevision ||
		review.CurrentPlanRevision != value.Plan.Revision || review.PlanEventSequence != *value.PlanEventSequence ||
		review.PriorTaskRevision != value.PreviousRevisionPlan.TaskRevision || review.PriorPlanRevision != value.PreviousRevisionPlan.Revision ||
		len(review.Dispositions) != len(value.Plan.RequirementRebase.Dispositions) {
		return nil, domain.NewError(domain.CodeInternal, "internal error")
	}
	priorDigest, priorErr := value.PreviousRevisionPlan.RequirementManifestDigest()
	currentDigest, currentErr := value.Plan.RequirementManifestDigest()
	if priorErr != nil || currentErr != nil || priorDigest != review.PriorManifestDigest || currentDigest != review.CurrentManifestDigest ||
		!validTaskSHA256Digest(review.PriorManifestDigest) || !validTaskSHA256Digest(review.CurrentManifestDigest) {
		return nil, domain.NewError(domain.CodeInternal, "internal error")
	}
	priorByID := make(map[task.PlanVerificationRequirementID]string, len(value.PreviousRevisionPlan.RequirementManifest.Obligations))
	currentByID := make(map[task.PlanVerificationRequirementID]string, len(value.Plan.RequirementManifest.Obligations))
	for _, item := range value.PreviousRevisionPlan.RequirementManifest.Obligations {
		priorByID[item.ID] = item.Statement
	}
	for _, item := range value.Plan.RequirementManifest.Obligations {
		currentByID[item.ID] = item.Statement
	}
	dispositionByID := make(map[task.PlanVerificationRequirementID]task.PlanRequirementRebaseDisposition, len(value.Plan.RequirementRebase.Dispositions))
	for _, disposition := range value.Plan.RequirementRebase.Dispositions {
		dispositionByID[disposition.PriorRequirementID] = disposition
	}
	result := &taskRequirementRebaseReviewResponse{Version: review.Version, CurrentTaskRevision: review.CurrentTaskRevision,
		CurrentPlanRevision: review.CurrentPlanRevision, PlanEventSequence: review.PlanEventSequence,
		PriorTaskRevision: review.PriorTaskRevision, PriorPlanRevision: review.PriorPlanRevision,
		PriorManifestDigest: review.PriorManifestDigest, CurrentManifestDigest: review.CurrentManifestDigest,
		Dispositions: make([]taskRequirementRebaseDispositionReviewResponse, 0, len(review.Dispositions))}
	for _, item := range review.Dispositions {
		disposition, exists := dispositionByID[item.PriorRequirementID]
		if !exists || item.PriorStatement != priorByID[item.PriorRequirementID] || item.Action != disposition.Action ||
			!validTaskRequirementRebaseResponseIDs(disposition.CurrentRequirementIDs, disposition.Action) ||
			len(item.CurrentRequirements) != len(disposition.CurrentRequirementIDs) {
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
		requiresConfirmation := disposition.NeedsConfirmation()
		if item.RequiresConfirmation != requiresConfirmation || item.Confirmed && (!requiresConfirmation || item.ConfirmedAt == nil || item.ConfirmedAt.IsZero()) ||
			!item.Confirmed && item.ConfirmedAt != nil || requiresConfirmation && !validTaskSHA256Digest(item.DispositionDigest) ||
			!requiresConfirmation && item.DispositionDigest != "" {
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
		entry := taskRequirementRebaseDispositionReviewResponse{PriorRequirementID: item.PriorRequirementID,
			PriorStatement: item.PriorStatement, Action: item.Action, CurrentRequirements: make([]taskRequirementRebaseTargetReviewResponse, 0, len(item.CurrentRequirements)),
			RequiresConfirmation: item.RequiresConfirmation, Confirmed: item.Confirmed, ConfirmedAt: item.ConfirmedAt,
			DispositionDigest: item.DispositionDigest}
		for index, target := range item.CurrentRequirements {
			if target.ID != disposition.CurrentRequirementIDs[index] || target.Statement != currentByID[target.ID] {
				return nil, domain.NewError(domain.CodeInternal, "internal error")
			}
			entry.CurrentRequirements = append(entry.CurrentRequirements, taskRequirementRebaseTargetReviewResponse{ID: target.ID, Statement: target.Statement})
		}
		result.Dispositions = append(result.Dispositions, entry)
	}
	return result, nil
}

func validTaskSHA256Digest(value string) bool {
	_, ok := taskSHA256IfMatch(`"` + value + `"`)
	return ok
}

func toTaskResponse(value app.TaskDetails) (taskResponse, error) {
	reason := value.ConversationDeliveryBlockedReason
	if reason == "" {
		reason = value.Task.ConversationDeliveryBlockedReason
	}
	if reason != "" && reason != "privacy_context_blocked" ||
		value.ConversationDeliveryBlockedReason != "" && value.Task.ConversationDeliveryBlockedReason != "" &&
			value.ConversationDeliveryBlockedReason != value.Task.ConversationDeliveryBlockedReason {
		return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
	}
	if reason == "privacy_context_blocked" {
		// Preserve the real Task status, but withhold result and operational
		// bodies from this conversation's public Task projection.
		value.Task.ConversationDeliveryBlockedReason = reason
		value.Task.Result, value.Task.CurrentStep = "", ""
		value.Attention, value.Outcome, value.AssistantMessage, value.ValidationEvidence = nil, nil, nil, nil
		value.Dependencies, value.ChildJobs, value.ResultReview = nil, nil, nil
		value.Steps, value.Agents, value.BatchItems, value.Artifacts = nil, nil, nil, nil
		value.PendingRequest, value.HarnessWait, value.ClarificationRequests, value.StopRequest = nil, nil, nil, nil
		value.Plan, value.RequirementManifestConfirmation, value.RequirementRebaseReview = nil, nil, nil
		value.PlanEventSequence, value.ExternalWait = nil, nil
		value.ResultMessagePending, value.ResultMessagePublished = false, false
	}
	taskSummary := value.Task
	taskSummary.StepCount, taskSummary.CompletedStepCount = task.StepCounts(value.Steps)
	summary, err := toTaskSummaryResponseWithK2(taskSummary, app.TaskK2Projection{
		Dependencies: value.Dependencies, ChildJobs: value.ChildJobs, ResultReview: value.ResultReview, Validation: value.Validation,
	})
	if err != nil {
		return taskResponse{}, err
	}
	if value.Task.EventSequence < 0 || !app.ValidTaskAttention(value.Attention, value.Task.EventSequence) ||
		(value.CurrentRevisionStarted != nil && value.Task.CurrentRevision == nil) {
		return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
	}
	if value.Plan != nil && (value.Plan.Validate() != nil || value.Task.CurrentRevision == nil || value.Plan.TaskRevision != *value.Task.CurrentRevision) {
		return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
	}
	billing, err := toTaskBillingResponse(value.Billing)
	if err != nil {
		return taskResponse{}, err
	}
	externalWait, err := toTaskExternalWaitOutcomeResponse(value.ExternalWait, value.Task)
	if err != nil {
		return taskResponse{}, err
	}
	if value.ReadRestricted {
		externalWait = nil
	}
	response := taskResponse{
		taskSummaryResponse: summary, EventSequence: value.Task.EventSequence, Attention: value.Attention,
		Result: stringPointer(value.Task.Result), CurrentRevisionStarted: value.CurrentRevisionStarted, ResultMessagePending: value.ResultMessagePending,
		ResultMessagePublished: value.ResultMessagePublished, WaitingReason: stringPointer(value.Task.WaitingReason),
		Steps: make([]taskStepResponse, 0, len(value.Steps)), Agents: make([]taskAgentResponse, 0, len(value.Agents)), BatchItems: make([]taskBatchItemResponse, 0, len(value.BatchItems)),
		Artifacts: make([]taskArtifactResponse, 0, len(value.Artifacts)), FinishedAt: value.Task.FinishedAt, Plan: value.Plan,
		PlanEventSequence: value.PlanEventSequence, Billing: billing, ExternalWait: externalWait,
	}
	if outcome := value.Outcome; outcome != nil {
		if value.Task.CurrentRevision == nil || outcome.TaskRevision != *value.Task.CurrentRevision ||
			(outcome.Kind != app.TaskOutcomeKindStage && outcome.Kind != app.TaskOutcomeKindFinal) ||
			!domain.ValidMessageID(outcome.MessageID) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.Outcome = &taskOutcomeResponse{Version: 1, State: "published", TaskRevision: outcome.TaskRevision,
			Kind: string(outcome.Kind), MessageID: outcome.MessageID}
		if outcome.Kind == app.TaskOutcomeKindFinal {
			confirmation := &taskOutcomeConfirmationResponse{State: "pending"}
			if outcome.ConfirmedAt != nil {
				if outcome.ConfirmedAt.IsZero() {
					return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
				}
				confirmation.State = "confirmed"
				confirmation.ConfirmedAt = outcome.ConfirmedAt
			}
			response.Outcome.Confirmation = confirmation
		}
	}
	if value.RequirementManifestConfirmation != nil {
		if value.Plan == nil || value.Plan.RequirementManifest == nil || !value.RequirementManifestConfirmation.RequirementsCompleteAttested ||
			value.RequirementManifestConfirmation.ManifestDigest != value.Plan.RequirementManifest.Digest || value.RequirementManifestConfirmation.AttestedAt == nil {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.RequirementManifestConfirmation = &taskRequirementManifestStatusResponse{
			ManifestDigest:               value.RequirementManifestConfirmation.ManifestDigest,
			RequirementsCompleteAttested: true, AttestedAt: value.RequirementManifestConfirmation.AttestedAt,
		}
	}
	if value.RequirementRebaseReview != nil && !value.ReadRestricted {
		review, reviewErr := toTaskRequirementRebaseReviewResponse(value)
		if reviewErr != nil {
			return taskResponse{}, reviewErr
		}
		response.RequirementRebaseReview = review
	}
	if evidence := value.ValidationEvidence; evidence != nil {
		if value.Task.CurrentRevision == nil || evidence.TaskRevision != *value.Task.CurrentRevision || evidence.EventSequence > value.Task.EventSequence ||
			value.Task.Result == "" || app.ValidateTaskValidationEvidenceRecord(value.Task.Result, *evidence) != nil {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.ValidationDetail = evidence
	}
	if assistant := value.AssistantMessage; assistant != nil {
		message := assistant.Message
		status := string(assistant.Status)
		if !domain.ValidMessageID(message.ID) || !domain.ValidConversationID(message.ConversationID) ||
			message.ConversationID != value.Task.ConversationID || message.TaskID != value.Task.ID ||
			(message.Sequence < 1 && status == "completed") || message.Sequence < 0 || message.Role != conversation.RoleAssistant || len(message.Content) == 0 ||
			len(message.Content) > app.MaxAssistantReplyBytes || !utf8.ValidString(message.Content) ||
			strings.ContainsRune(message.Content, '\x00') || message.CreatedAt.IsZero() ||
			(assistant.TaskRevision != nil && *assistant.TaskRevision < 0) ||
			(assistant.ResultEventSequence != nil && (*assistant.ResultEventSequence < 1 || assistant.TaskRevision == nil)) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		switch status {
		case "streaming", "completed", "interrupted":
		default:
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.AssistantMessage = &taskAssistantMessageResponse{
			ID: message.ID, ConversationID: message.ConversationID, Sequence: positiveInt64Pointer(message.Sequence), TaskID: message.TaskID,
			TaskRevision: assistant.TaskRevision, ResultEventSequence: assistant.ResultEventSequence,
			Role: message.Role, Content: message.Content, Status: status, CreatedAt: message.CreatedAt,
		}
	}
	if pending := value.PendingRequest; pending != nil {
		pendingStatus := pendingRequestResponseStatus(pending)
		if pendingStatus == "" {
			switch pending.Status {
			case task.PendingRequestApproved, task.PendingRequestRejected, task.PendingRequestCancelled:
				// Other terminal approvals retain their existing hidden behavior.
			default:
				return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
			}
		} else {
			active := pendingStatus == "pending"
			disclosures := unknownTaskApprovalDisclosures()
			wholeTaskGate := active && value.Task.Status == task.StatusWaitingUser && value.Task.WaitingReason == "approval_required" &&
				pending.WaitScope != task.WaitScopeStep
			stepGate := active && pending.WaitScope == task.WaitScopeStep &&
				(value.Task.Status == task.StatusRunning && currentAPIStepGate(value.Task, value.Steps, pending.BlockedStepID, pending.TaskRevision, "tool") ||
					currentAPIParkedStepGate(value.Task, value.Steps, pending.BlockedStepID, pending.TaskRevision, "approval_required", "tool"))
			if (active && !wholeTaskGate && !stepGate) ||
				!domain.ValidPendingRequestID(pending.ID) || pending.TaskID != value.Task.ID || pending.Version < 1 || pending.Kind != "approval" ||
				(pending.ExpiresAt != nil && pending.ExpiresAt.IsZero()) ||
				(stepGate && (pending.CallID == "" || pending.ToolName == "" || pending.OperationKey == "" || len(pending.RequestHash) != 32)) ||
				(pending.MediaPreviewOperationID != "" && !domain.ValidOperationID(pending.MediaPreviewOperationID)) ||
				!validTaskText(pending.Title, 512) || !validTaskText(pending.Object, 512) || !validTaskText(pending.Content, 512) || !validTaskText(pending.Impact, 512) ||
				!validTaskApprovalEvidenceFields(pending) ||
				!validTaskApprovalDisclosures(disclosures) {
				return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
			}
			response.PendingRequest = &taskPendingRequestResponse{
				ID: pending.ID, Version: pending.Version, Status: pendingStatus, WaitScope: pending.WaitScope,
				BlockedStepID: pending.BlockedStepID, TaskRevision: pending.TaskRevision, Kind: pending.Kind, Title: pending.Title,
				Object: pending.Object, Content: pending.Content, Impact: pending.Impact,
				Disclosures: disclosures, ExpiresAt: pending.ExpiresAt, MediaPreviewOperationID: pending.MediaPreviewOperationID,
				EvidencePointer: pending.EvidencePointer, ThisCostMicros: pending.ThisCostMicros,
				TotalCostMicros: pending.TotalCostMicros, TriggerRule: pending.TriggerRule,
				RejectionConsequence: pending.RejectionConsequence,
			}
		}
	}
	if wait := value.HarnessWait; wait != nil {
		if wait.TaskID != value.Task.ID || value.Task.CurrentRevision == nil || wait.TaskRevision != *value.Task.CurrentRevision ||
			wait.WaitSeq < 1 || strings.TrimSpace(wait.Reason) == "" || wait.NextCheckAt.IsZero() ||
			wait.State != app.TaskHarnessWaitStateWaiting {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		switch wait.OnExpiry {
		case app.TaskHarnessWaitOnExpiryDeliverPartial, app.TaskHarnessWaitOnExpiryKeepWaiting, app.TaskHarnessWaitOnExpiryFail:
		default:
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.HarnessWait = &taskHarnessWaitResponse{
			TaskRevision: wait.TaskRevision, WaitSeq: wait.WaitSeq, Reason: wait.Reason,
			ExternalRef: wait.ExternalRef, NextCheckAt: wait.NextCheckAt, DeadlineAt: wait.DeadlineAt,
			OnExpiry: string(wait.OnExpiry), State: string(wait.State),
		}
	}
	for _, clarification := range value.ClarificationRequests {
		if clarification.Status != task.ClarificationPending {
			continue
		}
		routeFileDeliveryClarification := clarification.CallID == task.RouteFileDeliveryIntentClarificationCallID
		waitingStatusValid := value.Task.Status == task.StatusWaitingUser && value.Task.WaitingReason == "clarification_required" &&
			clarification.WaitScope != task.WaitScopeStep
		stepStatusValid := value.Task.Status == task.StatusRunning && clarification.WaitScope == task.WaitScopeStep &&
			currentAPIStepGate(value.Task, value.Steps, clarification.BlockedStepID, clarification.TaskRevision, "clarification")
		parkedStepStatusValid := clarification.WaitScope == task.WaitScopeStep &&
			currentAPIParkedStepGate(value.Task, value.Steps, clarification.BlockedStepID, clarification.TaskRevision, "clarification_required", "clarification")
		routeStatusValid := routeFileDeliveryClarification && (value.Task.Status == task.StatusPausing || value.Task.Status == task.StatusPaused) &&
			value.Task.WaitingReason == ""
		if (!waitingStatusValid && !stepStatusValid && !parkedStepStatusValid && !routeStatusValid) ||
			!domain.ValidPendingRequestID(clarification.ID) || clarification.TaskID != value.Task.ID || clarification.Version < 1 ||
			!domain.ValidStepID(clarification.ModelStepID) || clarification.CallID == "" || len(clarification.CallID) > 256 ||
			!validTaskText(clarification.Question, 4096) || clarification.Answer != "" || clarification.RespondedAt != nil ||
			((stepStatusValid || parkedStepStatusValid) && (clarification.CallID == app.FileDeliveryIntentClarificationCallID || routeFileDeliveryClarification ||
				clarification.ToolName == "" || clarification.OperationKey == "" || len(clarification.RequestHash) != 32)) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		if len(clarification.Questions) > 0 {
			if routeFileDeliveryClarification || clarification.CallID == app.FileDeliveryIntentClarificationCallID ||
				task.ValidateClarificationQuestions(clarification.Questions) != nil {
				return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
			}
			group := &taskClarificationQuestionGroupResponse{
				ID: clarification.ID, Version: clarification.Version,
				Questions: make([]taskClarificationQuestionResponse, 0, len(clarification.Questions)),
			}
			for _, question := range clarification.Questions {
				options := make([]taskClarificationQuestionOptionResponse, 0, len(question.Options))
				for _, option := range question.Options {
					options = append(options, taskClarificationQuestionOptionResponse{ID: option.ID, Label: option.Label})
				}
				group.Questions = append(group.Questions, taskClarificationQuestionResponse{
					ID: question.ID, Prompt: question.Prompt, Type: string(question.Type), Required: question.Required,
					AllowSkip: question.AllowSkip, Options: options,
				})
			}
			response.ClarificationRequest = &taskClarificationRequestResponse{
				ID: clarification.ID, Version: clarification.Version, Question: clarification.Question,
				CallID: clarification.CallID, WaitScope: clarification.WaitScope,
				BlockedStepID: clarification.BlockedStepID, TaskRevision: clarification.TaskRevision, QuestionGroup: group,
			}
			continue
		}
		if response.ClarificationRequest != nil {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.ClarificationRequest = &taskClarificationRequestResponse{
			ID: clarification.ID, Version: clarification.Version, Question: clarification.Question, CallID: clarification.CallID,
			WaitScope: clarification.WaitScope, BlockedStepID: clarification.BlockedStepID, TaskRevision: clarification.TaskRevision,
		}
	}
	if stop := value.StopRequest; stop != nil {
		if !domain.ValidTaskActionID(stop.ID) || stop.TaskID != value.Task.ID ||
			(stop.Action != task.ActionPause && stop.Action != task.ActionCancel) ||
			(stop.Status != task.StopRequestPending && stop.Status != task.StopRequestCompleted) || stop.SafeAfter.IsZero() {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		if stop.Status == task.StopRequestPending &&
			((stop.Action == task.ActionPause && value.Task.Status != task.StatusPausing) ||
				(stop.Action == task.ActionCancel && value.Task.Status != task.StatusCancelling)) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		if stop.Status == task.StopRequestCompleted && len(value.StopOperationIDs) != 0 {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		unsettled := make([]string, 0, len(value.StopOperationIDs))
		for _, id := range value.StopOperationIDs {
			if !domain.ValidOperationID(id) {
				return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
			}
			unsettled = append(unsettled, id)
		}
		response.StopRequest = &taskStopRequestResponse{
			ID: stop.ID, Action: stop.Action, Status: stop.Status, SafeAfter: stop.SafeAfter,
			UnsettledOperationIDs: unsettled,
		}
	}
	retriedStepIDs := make(map[string]struct{}, len(value.Steps))
	for _, step := range value.Steps {
		if step.RetryOfStepID != "" {
			retriedStepIDs[step.RetryOfStepID] = struct{}{}
		}
	}
	for _, step := range value.Steps {
		if !domain.ValidStepID(step.ID) || step.TaskID != value.Task.ID || step.Sequence < 1 || !validStepStatus(step.Status) ||
			!validStepKind(step.Kind) || utf8.RuneCountInString(step.Summary) > 2000 || step.CreatedAt.IsZero() {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		detailState := step.DetailState
		if detailState == "" {
			detailState = "not_recorded"
		}
		if detailState != "not_recorded" && detailState != "available" && detailState != "expired" && detailState != "restricted" {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		attempt := step.Attempt
		if attempt < 1 {
			attempt = 1
		}
		if step.AgentSessionID != "" && !validTaskAgentID(step.AgentSessionID) ||
			(step.TaskRevision != nil && *step.TaskRevision < 0) || (step.ToolName != "" && !validTaskText(step.ToolName, 128)) ||
			(step.Phase != "" && !validTaskText(step.Phase, 64)) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		retryable := step.Retryable
		if _, retried := retriedStepIDs[step.ID]; retried {
			retryable = false
		}
		response.Steps = append(response.Steps, taskStepResponse{
			ID: step.ID, Sequence: step.Sequence, Attempt: attempt, RetryOfStepID: optionalTaskText(step.RetryOfStepID),
			Kind: step.Kind, Status: step.Status, Title: step.Title, FailureReason: optionalTaskText(step.FailureReason), Retryable: retryable,
			RetryAfterAt: step.RetryAfterAt,
			Summary:      step.Summary, SummaryTruncated: step.SummaryTruncated, CreatedAt: step.CreatedAt, AgentID: optionalTaskText(step.AgentSessionID), TaskRevision: step.TaskRevision,
			ToolName: optionalTaskText(step.ToolName), Phase: optionalTaskText(step.Phase), DetailState: detailState,
		})
	}
	for _, agent := range value.Agents {
		var activityPhase, activityState *string
		if agent.ActivityPhase != "" || agent.ActivityState != "" {
			validPhase := false
			switch agent.ActivityPhase {
			case "model", "tool", "subagent", "checkpoint":
				validPhase = true
			}
			validState := false
			switch agent.ActivityState {
			case "started", "waiting", "completed", "failed", "cancelled":
				validState = true
			}
			if validPhase && validState {
				activityPhase, activityState = stringPointer(agent.ActivityPhase), stringPointer(agent.ActivityState)
			}
		}
		if !validTaskAgentID(agent.ID) || !validTaskDisplayName(agent.DisplayName) || (agent.ParentID != "" && !validTaskAgentID(agent.ParentID)) ||
			(agent.StepID != "" && !domain.ValidStepID(agent.StepID)) || agent.TaskRevision < 0 ||
			(agent.Role != "main" && agent.Role != "subagent") ||
			(agent.Status != "running" && agent.Status != "idle" && agent.Status != "unknown") ||
			(agent.ObservedAt != nil && agent.ObservedAt.IsZero()) ||
			(agent.ActivityProgressedAt != nil && agent.ActivityProgressedAt.IsZero()) ||
			(agent.Role == "main" && (agent.ParentID != "" || agent.StepID != "")) ||
			(agent.Role == "subagent" && (agent.ParentID == "" || agent.StepID == "")) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.Agents = append(response.Agents, taskAgentResponse{ID: agent.ID, DisplayName: agent.DisplayName, ParentID: optionalTaskText(agent.ParentID),
			StepID: optionalTaskText(agent.StepID), TaskRevision: agent.TaskRevision, Role: agent.Role, Status: agent.Status, ObservedAt: agent.ObservedAt,
			ActivityProgressedAt: agent.ActivityProgressedAt, ActivityPhase: activityPhase, ActivityState: activityState})
	}
	for _, item := range value.BatchItems {
		if !domain.ValidBatchItemID(item.ID) || item.TaskID != value.Task.ID || !validBatchStatusResponse(item.Status) || item.Attempt < 1 {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		response.BatchItems = append(response.BatchItems, taskBatchItemResponse{
			ID: item.ID, Key: item.Key, Status: item.Status, Attempt: item.Attempt, Result: stringPointer(item.Result), Error: stringPointer(item.Error),
		})
	}
	batchItemIDs := make(map[string]struct{}, len(value.BatchItems))
	for _, item := range value.BatchItems {
		batchItemIDs[item.ID] = struct{}{}
	}
	for _, artifact := range value.Artifacts {
		if !domain.ValidArtifactID(artifact.ID) || artifact.TaskRevision < 0 || !domain.ValidStepID(artifact.StepID) || artifact.TaskID != value.Task.ID || artifact.Label == "" || artifact.Path == "" || artifact.MediaType == "" || artifact.CreatedAt.IsZero() ||
			(artifact.BatchItemID == "" && artifact.BatchAttempt != 0) ||
			(artifact.BatchItemID != "" && (!domain.ValidBatchItemID(artifact.BatchItemID) || artifact.BatchAttempt < 1)) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		proofPresent := artifact.WorkspaceID != "" || artifact.Revision != 0 || artifact.SizeBytes != 0 || artifact.SHA256 != ""
		if proofPresent && (!domain.ValidWorkspaceID(artifact.WorkspaceID) || artifact.WorkspaceID != value.Task.WorkspaceID ||
			artifact.Revision < 0 || artifact.SizeBytes < 0 || !validWorkspaceSyncSHA256(artifact.SHA256)) {
			return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
		}
		if artifact.BatchItemID != "" {
			if _, exists := batchItemIDs[artifact.BatchItemID]; !exists {
				return taskResponse{}, domain.NewError(domain.CodeInternal, "internal error")
			}
		}
		var workspaceRevision, sizeBytes *int64
		workspaceID, sha256 := stringPointer(artifact.WorkspaceID), stringPointer(artifact.SHA256)
		if proofPresent {
			revision, size := artifact.Revision, artifact.SizeBytes
			workspaceRevision, sizeBytes = &revision, &size
		}
		response.Artifacts = append(response.Artifacts, taskArtifactResponse{
			ID: artifact.ID, TaskRevision: artifact.TaskRevision, StepID: artifact.StepID, Label: artifact.Label, Path: artifact.Path,
			MediaType: artifact.MediaType, WorkspaceID: workspaceID, WorkspaceRevision: workspaceRevision, SizeBytes: sizeBytes,
			SHA256: sha256, Verified: proofPresent,
			BatchItemID: stringPointer(artifact.BatchItemID), BatchAttempt: artifact.BatchAttempt, CreatedAt: artifact.CreatedAt,
		})
	}
	return response, nil
}

func currentAPIStepGate(value task.Task, steps []task.Step, stepID string, revision *int64, kind string) bool {
	if stepID == "" || revision == nil || value.CurrentRevision == nil || value.DesiredRevision == nil ||
		*revision != *value.CurrentRevision || *value.CurrentRevision != *value.DesiredRevision {
		return false
	}
	for _, step := range steps {
		if step.ID == stepID && step.TaskID == value.ID && step.Kind == kind && step.Status == task.StepWaitingUser &&
			step.TaskRevision != nil && *step.TaskRevision == *revision {
			return true
		}
	}
	return false
}

func currentAPIParkedStepGate(value task.Task, steps []task.Step, stepID string, revision *int64, waitingReason, kind string) bool {
	return value.Status == task.StatusWaitingUser && value.WaitingReason == waitingReason && value.CurrentStep == stepID &&
		value.Lease.Owner == "" && value.Lease.ExpiresAt == nil && currentAPIStepGate(value, steps, stepID, revision, kind)
}

func toTaskExternalWaitOutcomeResponse(value *app.TaskExternalWaitOutcome, current task.Task) (*taskExternalWaitOutcomeResponse, error) {
	if value == nil {
		return nil, nil
	}
	if current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != *current.DesiredRevision ||
		value.TaskRevision != *current.CurrentRevision || value.WaitSequence < 1 || value.ExpiresAt.IsZero() ||
		len(value.Requirements) == 0 || len(value.Requirements) > 64 || len(value.WakeEventTypes) == 0 || len(value.WakeEventTypes) > 5 ||
		(value.RecheckAt != nil && value.RecheckAt.After(value.ExpiresAt)) {
		return nil, domain.NewError(domain.CodeInternal, "internal error")
	}
	switch current.WaitingReason {
	case task.WaitingReasonExternalConditions:
		if current.Status != task.StatusQueued || (value.State != task.WaitStateActive && value.State != task.WaitStateReady) {
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
	case task.WaitingReasonExternalConditionsExpired:
		if current.Status != task.StatusPaused || value.State != task.WaitStateExpired || value.ExpiryAction != task.WaitExpiryPause {
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
	default:
		return nil, domain.NewError(domain.CodeInternal, "internal error")
	}
	for _, requirement := range value.Requirements {
		if strings.TrimSpace(requirement) == "" || !utf8.ValidString(requirement) || utf8.RuneCountInString(requirement) > 2048 || strings.ContainsRune(requirement, '\x00') {
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
	}
	allowedEventTypes := map[string]struct{}{
		"connector_state_changed": {}, "device_online": {}, "external_confirmation": {},
		"resource_changed": {}, "workspace_changed": {},
	}
	for _, eventType := range value.WakeEventTypes {
		if _, ok := allowedEventTypes[eventType]; !ok {
			return nil, domain.NewError(domain.CodeInternal, "internal error")
		}
	}
	if value.ExpiryAction != task.WaitExpiryResume && value.ExpiryAction != task.WaitExpiryPause {
		return nil, domain.NewError(domain.CodeInternal, "internal error")
	}
	return &taskExternalWaitOutcomeResponse{
		TaskRevision: value.TaskRevision, WaitSequence: value.WaitSequence, State: value.State,
		Requirements: append([]string(nil), value.Requirements...), WakeEventTypes: append([]string(nil), value.WakeEventTypes...),
		RecheckAt: value.RecheckAt, ExpiresAt: value.ExpiresAt, ExpiryAction: value.ExpiryAction,
	}, nil
}

func requestBudget(c *gin.Context, request *taskBudgetRequest) (task.Budget, bool) {
	if request == nil {
		return task.Budget{}, true
	}
	budget := task.Budget{ActiveSeconds: request.ActiveSeconds, ToolCalls: request.ToolCalls, ModelTokens: request.ModelTokens}
	if err := budget.ValidateInitial(); err != nil {
		writeError(c, domain.InvalidArgument("budget", err.Error()))
		return task.Budget{}, false
	}
	return budget, true
}

func decodeStrictTaskJSON(c *gin.Context, target any) bool {
	return decodeStrictJSON(c, target)
}

func validTaskStatusResponse(value task.Status) bool {
	switch value {
	case task.StatusQueued, task.StatusRunning, task.StatusWaitingUser, task.StatusPausing, task.StatusPaused,
		task.StatusCancelling, task.StatusCompleted, task.StatusFailed, task.StatusCancelled:
		return true
	default:
		return false
	}
}

func validTaskResultReviewState(value string) bool {
	switch value {
	case "pending", "processing", "published", "failed":
		return true
	default:
		return false
	}
}

func validStepStatus(value task.StepStatus) bool {
	switch value {
	case task.StepQueued, task.StepRunning, task.StepWaitingUser, task.StepSucceeded, task.StepFailed, task.StepUnknown, task.StepCancelled:
		return true
	default:
		return false
	}
}

func validStepKind(value string) bool {
	switch value {
	case "plan", "model", "tool", "wait", "clarification", "budget", "verification", "verify", "batch_item", "batch_result", "subagent", "progress", "result":
		return true
	default:
		return false
	}
}

func validBatchStatusResponse(value task.BatchItemStatus) bool {
	switch value {
	case task.BatchItemQueued, task.BatchItemRunning, task.BatchItemSucceeded, task.BatchItemFailed, task.BatchItemUnknown:
		return true
	default:
		return false
	}
}
