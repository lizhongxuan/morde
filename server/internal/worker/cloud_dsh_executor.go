package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const cloudDSHMaxFrame = 4 << 20
const cloudDSHMaxText = app.MaxDSHModelResponseTextBytes
const cloudDSHMaxModelResponseContentBytes = 2 << 20
const cloudDSHMaxModelResponseBlockBytes = 256 << 10

// This is the persisted Morde checkpoint/protocol compatibility identifier, not the upstream DSH package release.
// Changing it requires migrating existing durable Task agent instances and checkpoints.
const cloudDSHEngineVersion = "0.2.0-rc.2"
const cloudDSHProfileVersion = "v1"
const cloudDSHDelegateToolName = "dsh_delegate"
const cloudDSHJobListToolName = "dsh_job_list"
const cloudDSHJobGetToolName = "dsh_job_get"
const cloudDSHJobOutputToolName = "dsh_job_output"
const cloudDSHJobCancelToolName = "dsh_job_cancel"
const cloudDSHJobMessageToolName = "dsh_job_message"
const cloudDSHResultEvidenceToolName = "morde_task_result_evidence"

// ErrCloudDSHCompletionPending means dsh finished, but output and Task completion
// have not been independently verified and committed.
var ErrCloudDSHCompletionPending = errors.New("dsh completion requires output verification")

// ErrCloudDSHWaitingForUser means the broker durably paused or scheduled the
// Task before returning a tool result, so the DSH process must stop cleanly.
var ErrCloudDSHWaitingForUser = errors.New("dsh task is waiting for user input")
var errCloudDSHModelBudgetCapacityWaiting = errors.New("dsh task is waiting for model capacity")
var errCloudDSHGateRecoveryPending = errors.New("dsh user gate resolution requires checkpoint recovery")

func cloudDSHModelBudgetPlanDenialError(planErr, denialWriteErr error) error {
	if errors.Is(planErr, app.ErrTaskModelBudgetCapacityWaiting) {
		// The wait row and Task state are already durable. A broken runtime pipe
		// must not turn this safe wait into a generic recovery failure.
		return errCloudDSHModelBudgetCapacityWaiting
	}
	if denialWriteErr != nil {
		return denialWriteErr
	}
	if reason := cloudDSHModelBudgetPlanDenialReason(planErr); reason == "context_window_below_stage_minimum" ||
		reason == app.TaskModelBudgetStageMinimumReason || reason == app.TaskModelBudgetDecisionRequiredReason {
		// The runtime can reduce its DSH context and prepare a fresh request. Keep
		// the session loop alive so it can consume the typed denial frame. This
		// covers both provider context pressure and task-token reservation pressure.
		return nil
	}
	return errors.New("dsh model budget plan was denied")
}

func cloudDSHModelBudgetPlanDenialReason(planErr error) string {
	var modelErr *domain.Error
	if errors.As(planErr, &modelErr) && modelErr != nil && modelErr.Code == domain.CodeQuotaExceeded {
		if reason, ok := modelErr.Details["reason"].(string); ok &&
			(reason == "context_window_below_stage_minimum" || reason == app.TaskModelBudgetStageMinimumReason ||
				reason == app.TaskModelBudgetDecisionRequiredReason) {
			return reason
		}
	}
	return ""
}

var errCloudDSHModelResultUnavailable = errors.New("dsh model result is unavailable or contains an unauthorized tool")

var errCloudDSHConnectionInterrupted = errors.New("dsh connection ended before a verified result")
var errCloudDSHStartBeforeDispatch = errors.New("dsh Task start was not confirmed before dispatch")
var errCloudDSHInitialSourceInvalid = errors.New("initial conversation source reference is invalid")
var errCloudDSHLongInitialSourceUnavailable = errors.New("long initial Task message source reference is unavailable")

// cloudDSHFreshStartupError records a bounded failure only when the caller
// has confirmed that this fresh Task attempt did not dispatch model or tool
// work. Its cause is retained for errors.Is/As, but never rendered in logs.
type cloudDSHFreshStartupError struct {
	diagnostic app.AgentRecoveryDiagnostic
	cause      error
}

func (e cloudDSHFreshStartupError) Error() string {
	switch {
	case errors.Is(e.cause, errCloudDSHInitialSourceInvalid):
		return errCloudDSHInitialSourceInvalid.Error()
	case errors.Is(e.cause, errCloudDSHLongInitialSourceUnavailable):
		return errCloudDSHLongInitialSourceUnavailable.Error()
	default:
		return "dsh task startup failed before dispatch"
	}
}
func (e cloudDSHFreshStartupError) Unwrap() error { return e.cause }
func (e cloudDSHFreshStartupError) RecoveryDiagnostic() app.AgentRecoveryDiagnostic {
	return e.diagnostic
}

func newCloudDSHFreshStartupError(reason, stage string, cause error) error {
	return cloudDSHFreshStartupError{diagnostic: app.AgentRecoveryDiagnostic{
		Stage: app.AgentRecoveryStageCloudDSHStartup, ReasonCode: reason, FailureStage: stage,
	}, cause: cause}
}

func cloudDSHSafeRuntimeStartupStage(cause error) string {
	var startup *cloudDSHRuntimeStartupError
	if errors.As(cause, &startup) && cloudDSHValidRuntimeStartupStage(startup.RuntimeStartupStage()) {
		return startup.RuntimeStartupStage()
	}
	return ""
}

// errCloudDSHBackgroundResultPending asks the task worker to reclaim the Task
// after its lease expires so a completed parent checkpoint can resume with a
// server-authored prompt to read a bounded durable background-job result.
// errCloudDSHNextActionPending asks the task worker to reclaim the Task
// after its lease expires so the same DSH session can resume with the
// specific gap that is still unverified, instead of delivering a candidate
// that leaves a requirement without evidence.
var errCloudDSHNextActionPending = errors.New("dsh proposed completion with unmet harness requirements")

var errCloudDSHBackgroundResultPending = errors.New("dsh background job result has not been consumed")

type cloudDSHModelFailureCategory interface {
	ModelFailureCategory() string
}

type cloudDSHToolExecutionDiagnostic struct {
	Stage      string
	ReasonCode string
	ToolName   string
	CallID     string
	Dispatch   string
	ErrorType  string
}

type cloudDSHToolExecutionFailure struct {
	diagnostic cloudDSHToolExecutionDiagnostic
	cause      error
}

func (e cloudDSHToolExecutionFailure) Error() string {
	return "dsh tool execution could not be confirmed"
}

func (e cloudDSHToolExecutionFailure) Unwrap() error { return e.cause }

func (e cloudDSHToolExecutionFailure) ToolExecutionDiagnostic() cloudDSHToolExecutionDiagnostic {
	return e.diagnostic
}

func cloudDSHToolExecutionFailureFor(frame cloudDSHFrame, reasonCode string, cause error) error {
	errorType := ""
	if cause != nil {
		errorType = fmt.Sprintf("%T", cause)
	}
	dispatch := "result_received"
	if reasonCode == "tool_executor_error" || reasonCode == "operation_outcome_unknown" {
		dispatch = "unknown"
	}
	return cloudDSHToolExecutionFailure{diagnostic: cloudDSHToolExecutionDiagnostic{
		Stage: "tool_execution", ReasonCode: reasonCode, ToolName: cloudDSHSafeDiagnosticToolName(frame.Name),
		CallID: safeCloudDSHDiagnosticCallID(frame.CallID), Dispatch: dispatch, ErrorType: errorType,
	}, cause: cause}
}

type cloudDSHModelResultError struct {
	stage              string
	category           string
	reasonCode         string
	toolName           string
	toolCallID         string
	cause              error
	noDispatch         *app.TaskModelNoDispatchEvidence
	recoveryFailure    *app.TaskModelRecoveryFailureEvidence
	recoveryFailureErr app.TaskModelRecoveryFailure
	recoveryCheckpoint *cloudDSHReadOnlyRecoveryCheckpoint
}

func (e cloudDSHModelResultError) Error() string { return errCloudDSHModelResultUnavailable.Error() }

func (e cloudDSHModelResultError) Unwrap() error { return e.cause }

func (e cloudDSHModelResultError) Is(target error) bool {
	return target == errCloudDSHModelResultUnavailable
}

func (e cloudDSHModelResultError) ModelFailureCategory() string { return e.category }

func (e cloudDSHModelResultError) ModelFailureDiagnostic() app.AgentModelFailureDiagnostic {
	return app.AgentModelFailureDiagnostic{Stage: e.stage, Category: e.category, ReasonCode: e.reasonCode,
		ToolName: e.toolName, ToolCallID: e.toolCallID}
}

func (e cloudDSHModelResultError) TaskModelNoDispatchEvidence() (app.TaskModelNoDispatchEvidence, bool) {
	if e.noDispatch == nil {
		return app.TaskModelNoDispatchEvidence{}, false
	}
	return *e.noDispatch, true
}

func (e cloudDSHModelResultError) taskModelRecoveryProof() (app.TaskModelRecoveryFailure, *cloudDSHReadOnlyRecoveryCheckpoint) {
	return e.recoveryFailureErr, e.recoveryCheckpoint
}

func cloudDSHModelErrorCategory(err error) string {
	if err == nil {
		return "invalid_response"
	}
	var category cloudDSHModelFailureCategory
	if errors.As(err, &category) {
		return category.ModelFailureCategory()
	}
	var domainErr *domain.Error
	if errors.As(err, &domainErr) {
		providerStatusWithoutCode := false
		if domainErr.Details["reason"] == "task_model_budget_exhausted" {
			return "task_budget_exhausted"
		}
		if domainErr.Code == domain.CodeQuotaExceeded && domainErr.Details["reason"] == "context_window_below_stage_minimum" {
			return "context_length_exceeded"
		}
		if stage, ok := domainErr.Details["stage"].(string); ok {
			switch stage {
			case "client_validation":
				return "client_request_invalid"
			case "provider_status":
				switch domainErr.Details["provider_code"] {
				case "invalid_request_error":
					return "provider_invalid_request"
				case "unsupported_parameter":
					return "provider_unsupported_parameter"
				case "context_length_exceeded":
					return "provider_context_length_exceeded"
				case "model_not_found":
					return "provider_model_not_found"
				case "permission_denied":
					return "provider_permission_denied"
				case "invalid_api_key":
					return "provider_invalid_api_key"
				case "rate_limit_exceeded":
					return "provider_rate_limited"
				case "insufficient_quota", "billing_hard_limit_reached":
					return "provider_quota_exhausted"
				case "server_error":
					return "provider_server_error"
				default:
					providerStatusWithoutCode = true
				}
			}
		}
		if reason, ok := domainErr.Details["reason"].(string); ok {
			switch app.ModelClientErrorKind(reason) {
			case app.ModelErrorAuthentication, app.ModelErrorAccess, app.ModelErrorRateLimited, app.ModelErrorQuota,
				app.ModelErrorInvalidRequest, app.ModelErrorUnavailable, app.ModelErrorTimeout, app.ModelErrorTransport,
				app.ModelErrorInvalidResponse, app.ModelErrorContentFiltered:
				return reason
			}
		}
		// Providers need not return a structured error code. Preserve the
		// gateway's allowlisted failure kind before falling back to a generic
		// rejected request, otherwise authentication is retried as a 5xx.
		if providerStatusWithoutCode {
			return "provider_request_rejected"
		}
		switch domainErr.Code {
		case domain.CodeResultTooLarge:
			return "context_length_exceeded"
		case domain.CodeInvalidArgument:
			return "invalid_request"
		case domain.CodeQuotaExceeded:
			return "quota_exhausted"
		case domain.CodeRateLimited:
			return "rate_limited"
		case domain.CodeUpstreamTimeout:
			return "timeout"
		case domain.CodeUpstreamError:
			if reason, ok := domainErr.Details["reason"].(string); ok {
				switch reason {
				case "empty_response", "truncated_response":
					return reason
				}
			}
			return "upstream_error"
		case domain.CodeInvalidState:
			return "usage_unknown"
		case domain.CodeUnsupported:
			return "unsupported"
		}
	}
	return "unknown"
}

func cloudDSHModelRootCheckpointAdvanced(err error) bool {
	var modelErr *domain.Error
	return errors.As(err, &modelErr) && modelErr.Code == domain.CodeInvalidState &&
		modelErr.Details["reason"] == "task_checkpoint_advanced"
}

func cloudDSHModelResultErrorFor(err error) error {
	return cloudDSHModelResultErrorForCall(err, app.ModelCall{})
}

type cloudDSHModelRecoveryFailureSource interface {
	TaskModelRecoveryFailureEvidence() app.TaskModelRecoveryFailureEvidence
}

func cloudDSHModelResultErrorForCall(err error, call app.ModelCall, checkpoints ...cloudDSHReadOnlyRecoveryCheckpoint) error {
	var preclassified cloudDSHModelResultError
	if errors.As(err, &preclassified) && preclassified.stage != "" {
		return preclassified
	}
	failure := cloudDSHModelResultError{category: cloudDSHModelErrorCategory(err), cause: err}
	var modelErr *domain.Error
	if failure.category == "truncated_response" && errors.As(err, &modelErr) && modelErr.Code == domain.CodeUpstreamError {
		if fact, ok := modelErr.Details["diagnostic_reason"].(string); ok {
			switch fact {
			case app.TaskModelToolBatchTruncatedReason, app.TaskModelOutputLimitNoVisibleResultReason:
				failure.stage = "model_response_validation"
				failure.reasonCode = fact
			}
		}
	}
	if errors.As(err, &modelErr) && modelErr.Code == domain.CodeQuotaExceeded &&
		modelErr.Details["reason"] == app.TaskModelBudgetStageMinimumReason {
		failure.stage = "model_call_reservation"
		failure.reasonCode = app.TaskModelBudgetStageMinimumReason
	}
	if failure.category == "task_budget_exhausted" {
		// The PostgreSQL reservation guard rejected this call before the
		// provider was dispatched. Preserve that allowlisted fact so the
		// terminal explanation model can tell the user what actually happened.
		failure.stage = "model_call_reservation"
		failure.reasonCode = "task_budget_reservation_exceeded"
	}
	var source cloudDSHModelRecoveryFailureSource
	if !errors.As(err, &source) || call.Source != app.ModelCallTask || call.Task == nil {
		return failure
	}
	evidence := source.TaskModelRecoveryFailureEvidence()
	wantCallID, callIDErr := app.DSHModelCallID(call.Task.TaskID, call.Task.AgentSessionID, call.Task.ThroughSequence)
	wantLedgerCallID := call.LedgerCallID
	if wantLedgerCallID == "" {
		wantLedgerCallID = wantCallID
	}
	attempt := 0
	if call.Task.RecoveryCallID != "" || call.Task.RecoveryDSHCallID != "" {
		attempt = app.TaskModelRecoveryAttemptForFence(*call.Task)
		if attempt == 0 || evidence.Kind != app.TaskModelRecoveryFailureProviderReject || evidence.LedgerCallID != call.Task.RecoveryCallID {
			return failure
		}
		wantCallID, wantLedgerCallID = call.Task.RecoveryDSHCallID, call.Task.RecoveryCallID
	}
	if callIDErr != nil || evidence.TaskFence != *call.Task || evidence.CallID != call.CallID || evidence.CallID != wantCallID ||
		evidence.LedgerCallID != "" && evidence.LedgerCallID != wantLedgerCallID ||
		!evidence.UsageKnown || evidence.InputTokens != 0 || evidence.OutputTokens != 0 || evidence.ModelID != call.ModelID ||
		len(evidence.RequestDigest) != 32 {
		return failure
	}
	switch evidence.Kind {
	case app.TaskModelRecoveryFailureNoDispatch:
		if evidence.ProviderErrorKind != "" {
			return failure
		}
		noDispatch := app.TaskModelNoDispatchEvidence{TaskFence: evidence.TaskFence, CallID: evidence.CallID, LedgerCallID: evidence.LedgerCallID,
			ModelID: evidence.ModelID, RequestDigest: append([]byte(nil), evidence.RequestDigest...), UsageKnown: evidence.UsageKnown,
			InputTokens: evidence.InputTokens, OutputTokens: evidence.OutputTokens}
		failure.noDispatch = &noDispatch
	case app.TaskModelRecoveryFailureProviderReject:
		if evidence.ProviderErrorKind != app.ModelErrorRateLimited && evidence.ProviderErrorKind != app.ModelErrorUnavailable {
			return failure
		}
		if evidence.RetryAfterExceedsDurableHorizon {
			failure.stage, failure.reasonCode = "model_gateway", app.TaskModelRetryAfterHorizonReason
			return failure
		}
		if attempt == app.TaskModelRecoveryMaxAttempts {
			failure.stage, failure.reasonCode = "model_gateway", app.TaskModelRecoveryAttemptsExhaustedReason
			return failure
		}
	default:
		return failure
	}
	recoveryEvidence := evidence
	recoveryEvidence.RequestDigest = append([]byte(nil), evidence.RequestDigest...)
	failure.recoveryFailure = &recoveryEvidence
	failure.recoveryFailureErr = source
	if len(checkpoints) == 1 {
		checkpoint := checkpoints[0]
		failure.recoveryCheckpoint = &checkpoint
	}
	return failure
}

func cloudDSHChildModelFailureCode(err error) (string, bool) {
	switch cloudDSHModelErrorCategory(err) {
	case "provider_context_length_exceeded", "context_length_exceeded":
		return "CONTEXT_WINDOW_EXCEEDED", true
	case "provider_rate_limited", "rate_limited":
		return "MODEL_PROVIDER_RATE_LIMITED", true
	case "provider_quota_exhausted":
		return "MODEL_PROVIDER_QUOTA_EXHAUSTED", true
	case "quota_exhausted":
		return "MODEL_BUDGET_EXHAUSTED", true
	case "task_budget_exhausted":
		return "MODEL_TASK_BUDGET_EXHAUSTED", true
	case "provider_invalid_request", "provider_unsupported_parameter", "provider_request_rejected", "invalid_request", "client_request_invalid":
		return "MODEL_PROVIDER_REJECTED", true
	case "provider_model_not_found", "unsupported":
		return "MODEL_UNAVAILABLE", true
	case "provider_permission_denied", "provider_invalid_api_key", "authentication_rejected", "access_rejected":
		return "MODEL_AUTHORIZATION_FAILED", true
	case "provider_server_error", "upstream_error":
		return "MODEL_PROVIDER_ERROR", true
	case "unavailable":
		return "MODEL_PROVIDER_UNAVAILABLE", true
	case "timeout":
		return "MODEL_REQUEST_TIMEOUT", true
	case "transport":
		return "MODEL_TRANSPORT_FAILURE", true
	case "invalid_response", "empty_response", "truncated_response":
		return "MODEL_INVALID_RESPONSE", true
	case "usage_unknown":
		return "MODEL_USAGE_UNKNOWN", true
	default:
		return "", false
	}
}

func cloudDSHModelFailureSummary(code string) string {
	switch code {
	case "CONTEXT_WINDOW_EXCEEDED":
		return "Worker model context limit was reached."
	case "MODEL_PROVIDER_RATE_LIMITED":
		return "Worker model provider rate limited the request."
	case "MODEL_PROVIDER_QUOTA_EXHAUSTED":
		return "Worker model provider reported its quota is exhausted."
	case "MODEL_BUDGET_EXHAUSTED":
		return "The account model budget is exhausted."
	case "MODEL_TASK_BUDGET_EXHAUSTED":
		return "The shared Task model budget is exhausted."
	case "MODEL_PROVIDER_REJECTED":
		return "Worker model provider rejected the request."
	case "MODEL_UNAVAILABLE":
		return "The selected worker model is unavailable."
	case "MODEL_AUTHORIZATION_FAILED":
		return "Worker model authorization failed."
	case "MODEL_PROVIDER_ERROR":
		return "Worker model provider returned an error."
	case "MODEL_PROVIDER_UNAVAILABLE":
		return "Worker model provider is unavailable."
	case "MODEL_REQUEST_TIMEOUT":
		return "Worker model request timed out."
	case "MODEL_TRANSPORT_FAILURE":
		return "Worker model connection failed."
	case "MODEL_INVALID_RESPONSE":
		return "Worker model response was invalid or incomplete."
	case "MODEL_USAGE_UNKNOWN":
		return "Worker model usage could not be reconciled."
	default:
		return "Worker model request failed."
	}
}

var cloudDSHID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var cloudDSHOperationKey = regexp.MustCompile(`^agent:[a-f0-9]{64}$`)

type CloudDSHInstances interface {
	Start(context.Context, app.AgentInstanceStart) (app.AgentInstanceLease, bool, error)
	Renew(context.Context, app.AgentInstanceFence, time.Duration) (app.AgentInstanceLease, error)
}

type CloudDSHCheckpoints interface {
	Save(context.Context, app.AgentCheckpointCommand) (bool, error)
	ReadPage(context.Context, app.AgentCheckpointPageRequest) (app.AgentCheckpointPage, error)
	PendingMessages(context.Context, app.AgentCheckpointFence) ([]app.AgentConversationMessage, error)
}

type CloudDSHModels interface {
	Complete(context.Context, app.ModelCall) (app.ModelResponse, error)
}

// CloudDSHModelBudgetPlanRequest is the validated provider-bound input and
// DSH-local context used by the opt-in P0 budget-plan probe. Request excludes
// max_tokens; Config and ToolHistory are available to planning but excluded
// from RequestDigest, which covers only provider/model/messages/tools.
type CloudDSHModelBudgetPlanRequest struct {
	Fence             app.AgentInstanceFence
	TaskRevision      int64
	SessionID         string
	ModelID           string
	ThroughSeq        int64
	Turn              int64
	Step              int64
	CallID            string
	DSHCallID         string
	DecisionTriggerID string
	RecoveryCallID    string
	RecoveryDSHCallID string
	RequestDigest     string
	Request           json.RawMessage
	Config            json.RawMessage
	ToolHistory       json.RawMessage
}

// CloudDSHModelBudgetPlan is an opaque, one-call plan returned to the DSH
// runtime. It does not represent an account or Task budget reservation.
type CloudDSHModelBudgetPlan struct {
	PlanID            string
	MaxTokens         int
	DecisionTriggerID string
}

// CloudDSHModelBudgetPlanner enables the P0 opt-in worker/runtime probe when
// supplied. Production budget admission and ledger settlement are separate
// contracts and are not implemented by this interface.
type CloudDSHModelBudgetPlanner interface {
	SupportsTaskModelBudgetAdmission(context.Context, task.Task) (bool, error)
	PrepareModelBudget(context.Context, CloudDSHModelBudgetPlanRequest) (CloudDSHModelBudgetPlan, error)
}

type CloudDSHModelBudgetPreparationService interface {
	SupportsTaskModelBudgetAdmission(context.Context, task.Task) (bool, error)
	PrepareTaskModelBudget(context.Context, app.TaskModelBudgetPrepareRequest) (app.TaskModelBudgetPlan, error)
}

type cloudDSHModelBudgetPlannerAdapter struct {
	service CloudDSHModelBudgetPreparationService
}

func cloudDSHModelBudgetPreparePurpose(config json.RawMessage) (string, error) {
	var fields map[string]json.RawMessage
	if len(config) == 0 || !uniqueCloudDSHJSON(config) || json.Unmarshal(config, &fields) != nil || fields == nil {
		return "", errors.New("dsh model budget config is invalid")
	}
	rawPurpose, exists := fields["purpose"]
	if !exists {
		return "", nil
	}
	var purpose *string
	if json.Unmarshal(rawPurpose, &purpose) != nil || purpose == nil || *purpose != app.TaskModelBudgetPurposeCompaction {
		return "", errors.New("dsh model budget purpose is invalid")
	}
	return *purpose, nil
}

func NewCloudDSHModelBudgetPlanner(service CloudDSHModelBudgetPreparationService) (CloudDSHModelBudgetPlanner, error) {
	if service == nil {
		return nil, errors.New("adaptive model budget preparation service is required")
	}
	return &cloudDSHModelBudgetPlannerAdapter{service: service}, nil
}

func (adapter *cloudDSHModelBudgetPlannerAdapter) PrepareModelBudget(ctx context.Context, request CloudDSHModelBudgetPlanRequest) (CloudDSHModelBudgetPlan, error) {
	if adapter == nil || adapter.service == nil {
		return CloudDSHModelBudgetPlan{}, errors.New("adaptive model budget preparation service is unavailable")
	}
	purpose, err := cloudDSHModelBudgetPreparePurpose(request.Config)
	if err != nil {
		return CloudDSHModelBudgetPlan{}, err
	}
	plan, err := adapter.service.PrepareTaskModelBudget(ctx, app.TaskModelBudgetPrepareRequest{
		Fence: func() app.ModelTaskFence {
			fence := cloudDSHModelFence(request.Fence, request.SessionID, request.ThroughSeq, request.TaskRevision)
			fence.RecoveryCallID, fence.RecoveryDSHCallID = request.RecoveryCallID, request.RecoveryDSHCallID
			return fence
		}(), DSHCallID: request.DSHCallID, ModelID: request.ModelID, Purpose: purpose, ThroughSequence: request.ThroughSeq,
		Turn: request.Turn, Step: request.Step, BudgetCallID: request.CallID, DecisionTriggerID: request.DecisionTriggerID,
		RequestDigest: request.RequestDigest, ProviderRequest: append(json.RawMessage(nil), request.Request...),
	})
	if err != nil {
		return CloudDSHModelBudgetPlan{}, err
	}
	return CloudDSHModelBudgetPlan{PlanID: plan.PlanID, MaxTokens: plan.MaxTokens,
		DecisionTriggerID: plan.DecisionTriggerID}, nil
}

func (adapter *cloudDSHModelBudgetPlannerAdapter) SupportsTaskModelBudgetAdmission(ctx context.Context, value task.Task) (bool, error) {
	if adapter == nil || adapter.service == nil {
		return false, errors.New("adaptive model budget preparation service is unavailable")
	}
	return adapter.service.SupportsTaskModelBudgetAdmission(ctx, value)
}

func configureCloudDSHModelBudgetAdmission(start map[string]any, planner CloudDSHModelBudgetPlanner,
	enabledForTask bool, legacyMaxTokens int64) {
	if planner == nil || !enabledForTask {
		start["max_tokens"] = legacyMaxTokens
		return
	}
	start["model_budget_admission"] = true
}

type CloudDSHTaskContextWindowResolver interface {
	ResolveTaskContextWindow(context.Context, task.Task) (*int, error)
}

// CloudDSHRevisionStopWitness proves that a lease was fenced specifically by
// a persisted, currently authorized revision stop request.
type CloudDSHRevisionStopWitness interface {
	RevisionStopProven(context.Context, task.Task) (bool, error)
}

// CloudDSHModelToolCapability checks the selected model using the task initiator's scope.
type CloudDSHModelToolCapability interface {
	TaskToolCapability(context.Context, task.Task) (bool, error)
}

// CloudDSHProjectContexts restores the original authorized project snapshot
// before a recovered Agent may start a Runtime.
type CloudDSHProjectContexts interface {
	LoadProjectTaskContext(context.Context, task.Task) (*task.ConversationContext, error)
	PauseProjectTaskRecovery(context.Context, task.Task) error
}

type CloudDSHTools interface {
	Definitions(context.Context, task.Task) ([]app.AgentToolDefinition, error)
	Execute(context.Context, task.Task, app.ModelToolCall) (app.AgentToolResult, error)
	app.CloudDSHToolCallAdmitter
	Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error)
}

type CloudDSHChildSessions interface {
	Create(context.Context, app.AgentChildSessionCommand) (app.AgentChildSession, bool, error)
	List(context.Context, app.AgentInstanceFence, string) ([]app.AgentChildSession, error)
	Get(context.Context, app.AgentInstanceFence, string, string) (app.AgentChildSession, error)
	RequestCancel(context.Context, app.AgentChildSessionCancelCommand) (app.AgentChildSession, bool, error)
	Settle(context.Context, app.AgentChildSessionSettleCommand) (app.AgentChildSession, bool, error)
}

type CloudDSHChildMessages interface {
	SetMessageSealer(*app.Sealer) error
	CreateMessage(context.Context, app.AgentChildSessionMessageCommand) (app.AgentChildSessionMessage, bool, error)
	ListMessages(context.Context, app.AgentInstanceFence, string) ([]app.AgentChildSessionMessage, error)
	ClaimMessage(context.Context, app.AgentInstanceFence, string, string, string) (app.AgentChildSessionMessage, bool, error)
	SettleMessage(context.Context, app.AgentChildSessionMessageSettlement) (app.AgentChildSessionMessage, bool, error)
}

type CloudDSHRecoveryTools interface {
	Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error)
	PauseRecovery(context.Context, task.Task) error
}

type cloudDSHDetailedRecoveryTools interface {
	PauseRecoveryDiagnostic(context.Context, task.Task, app.AgentRecoveryDiagnostic) error
}

// The implementation must atomically verify the current Task lease and the
// exact previous Agent's stop proof before persisting an unknown recovery wait.
type cloudDSHStoppedRecoveryTools interface {
	PauseStoppedRecoveryDiagnostic(context.Context, task.Task, app.AgentRecoveryDiagnostic) error
}

type cloudDSHModelRecoveryTools interface {
	PauseModelRecovery(context.Context, task.Task, string) error
}

type cloudDSHDetailedModelRecoveryTools interface {
	PauseModelRecoveryDiagnostic(context.Context, task.Task, app.AgentModelFailureDiagnostic) error
}

type cloudDSHTaskModelRecoveryScheduler interface {
	ScheduleTaskModelRecovery(context.Context, task.Task, app.TaskModelRecoveryFailure, int64, []byte, []byte) (bool, error)
}

type cloudDSHTaskModelRecoveryAttemptStarter interface {
	BeginTaskModelRecoveryAttempt(context.Context, task.ModelRecoveryIntent, app.AgentInstanceFence) error
}

type cloudDSHModelFailureDiagnosticSource interface {
	ModelFailureDiagnostic() app.AgentModelFailureDiagnostic
}

func pauseCloudDSHModelRecovery(ctx context.Context, tools CloudDSHRecoveryTools, value task.Task, cause error) error {
	var proofSource interface {
		taskModelRecoveryProof() (app.TaskModelRecoveryFailure, *cloudDSHReadOnlyRecoveryCheckpoint)
	}
	if errors.As(cause, &proofSource) {
		failure, checkpoint := proofSource.taskModelRecoveryProof()
		if failure != nil && checkpoint != nil {
			if scheduler, ok := tools.(cloudDSHTaskModelRecoveryScheduler); ok {
				checkpointTask := value
				checkpointTask.CheckpointThroughSequence = checkpoint.ResumeThrough
				checkpointTask.CheckpointDigest = append([]byte(nil), checkpoint.ResumeDigest...)
				scheduled, err := scheduler.ScheduleTaskModelRecovery(ctx, checkpointTask, failure, checkpoint.ThroughSequence,
					checkpoint.Digest, checkpoint.ToolsetDigest)
				if scheduled || err != nil {
					return err
				}
			}
		}
	}
	var source cloudDSHModelFailureDiagnosticSource
	if errors.As(cause, &source) {
		if detailed, ok := tools.(cloudDSHDetailedModelRecoveryTools); ok {
			return detailed.PauseModelRecoveryDiagnostic(ctx, value, source.ModelFailureDiagnostic())
		}
	}
	var failure cloudDSHModelFailureCategory
	if errors.As(cause, &failure) {
		if detailed, ok := tools.(cloudDSHModelRecoveryTools); ok {
			return detailed.PauseModelRecovery(ctx, value, failure.ModelFailureCategory())
		}
	}
	return tools.PauseRecovery(ctx, value)
}

func pauseCloudDSHRecovery(ctx context.Context, tools CloudDSHRecoveryTools, value task.Task, cause error) error {
	if detailed, ok := tools.(cloudDSHDetailedRecoveryTools); ok {
		reason := app.AgentRecoveryReasonUnclassifiedRuntime
		if errors.Is(cause, errCloudDSHStartBeforeDispatch) {
			reason = app.AgentRecoveryReasonRuntimeStartFailedBeforeDispatch
			if cloudDSHSafeRuntimeStartupStage(cause) == "task_protocol_start_invalid" {
				reason = app.AgentRecoveryReasonRuntimeStartInvalid
			}
		}
		return detailed.PauseRecoveryDiagnostic(ctx, value, app.AgentRecoveryDiagnostic{
			Stage: app.AgentRecoveryStageCloudDSHRun, ReasonCode: reason,
		})
	}
	return tools.PauseRecovery(ctx, value)
}

// reportCloudDSHFreshStartupFailure is only called for the original claimed
// Task with no prior Agent or checkpoint, after any started process has a
// confirmed stop. The original error remains visible to the worker logger.
func (e *CloudDSHExecutor) reportCloudDSHFreshStartupFailure(ctx context.Context, value task.Task, cause error) error {
	var failure cloudDSHFreshStartupError
	if !errors.As(cause, &failure) || ctx.Err() != nil {
		return cause
	}
	tools, ok := e.options.Tools.(cloudDSHDetailedRecoveryTools)
	if !ok {
		return cause
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(cause, tools.PauseRecoveryDiagnostic(persistCtx, value, failure.diagnostic))
}

type CloudDSHCompleter interface {
	Complete(context.Context, task.Task, app.CloudDSHTaskCompletion) error
}

type CloudDSHExecutorOptions struct {
	SupervisorID         string
	Logger               *zap.Logger
	TracerProvider       trace.TracerProvider
	ObservabilityContext app.TaskObservabilityContextReader
	AttemptTraceLinker   app.TaskAttemptTraceLinker
	SummarySealer        *app.Sealer
	AccountRuntimes      *CloudDSHAccountRuntimeManager
	Instances            CloudDSHInstances
	Checkpoints          CloudDSHCheckpoints
	Models               CloudDSHModels
	ModelBudgetPlanner   CloudDSHModelBudgetPlanner
	TaskBudgetDecisions  *app.TaskBudgetDecisionService
	ToolCapabilities     CloudDSHModelToolCapability
	ProjectContexts      CloudDSHProjectContexts
	StreamCapability     CloudDSHTextStreamingCapability
	TextStreams          CloudDSHTextStreamStore
	AgentActivity        app.TaskAgentActivityRecorder
	RevisionStops        CloudDSHRevisionStopWitness
	Tools                CloudDSHTools
	Children             CloudDSHChildSessions
	Completion           CloudDSHCompleter
	// MaxSubagentDepth bounds delegation hops from the root session (0
	// keeps the app.DefaultMaxSubagentDepth of 2). It is the single
	// configurable for the E12 subagent depth limit.
	MaxSubagentDepth int
}

type CloudDSHExecutor struct {
	options CloudDSHExecutorOptions
	tracer  trace.Tracer
}

func NewCloudDSHExecutor(options CloudDSHExecutorOptions) (*CloudDSHExecutor, error) {
	if !cloudDSHID.MatchString(options.SupervisorID) || options.AccountRuntimes == nil ||
		options.Instances == nil || options.Checkpoints == nil || options.Models == nil {
		return nil, errors.New("dsh requires a conversation runtime and all trusted service dependencies")
	}
	if options.Tools != nil && reflect.ValueOf(options.Tools).Kind() == reflect.Pointer && reflect.ValueOf(options.Tools).IsNil() {
		return nil, errors.New("configured dsh tool broker is nil")
	}
	if messages, ok := options.Children.(CloudDSHChildMessages); ok {
		if options.SummarySealer == nil {
			return nil, errors.New("dsh child message sealing is unavailable")
		}
		if err := messages.SetMessageSealer(options.SummarySealer); err != nil {
			return nil, errors.New("dsh child message sealing could not be configured")
		}
	}
	if options.ToolCapabilities == nil {
		options.ToolCapabilities, _ = options.Models.(CloudDSHModelToolCapability)
	}
	if options.StreamCapability == nil {
		options.StreamCapability, _ = options.Models.(CloudDSHTextStreamingCapability)
	}
	if options.Logger == nil {
		options.Logger = zap.NewNop()
	}
	provider := options.TracerProvider
	if provider == nil {
		provider = noop.NewTracerProvider()
	}
	return &CloudDSHExecutor{options: options, tracer: provider.Tracer("morde/server/internal/worker")}, nil
}

// maxSubagentDepth is the configured E12 delegation limit (0 keeps the
// app.DefaultMaxSubagentDepth of two delegation hops).
func (e *CloudDSHExecutor) maxSubagentDepth() int {
	if e != nil && e.options.MaxSubagentDepth > 0 {
		return e.options.MaxSubagentDepth
	}
	return app.DefaultMaxSubagentDepth
}

func openCloudDSHTaskSummary(value task.Task, contextValue *task.ConversationContext, sealer *app.Sealer) error {
	if contextValue == nil || contextValue.Summary == nil {
		return nil
	}
	summary := contextValue.Summary
	expectedScope, expectedScopeID := app.ConversationSummaryPersonalScope, ""
	if value.ProjectID != "" {
		expectedScope, expectedScopeID = app.ConversationSummaryProjectScope, value.ProjectID
	}
	if summary.OwnerID != value.OwnerID || summary.ActorID != value.InitiatorID || summary.ConversationID != value.ConversationID ||
		summary.ScopeKind != expectedScope || summary.ScopeID != expectedScopeID ||
		summary.AuthorizationVersion != value.Authorization.Version {
		return errors.New("dsh conversation summary identity is invalid")
	}
	sources := make([]app.ConversationSummarySource, 0, len(summary.Sources))
	for _, source := range summary.Sources {
		sources = append(sources, app.ConversationSummarySource{Kind: source.Kind, ID: source.ID, ObjectType: source.ObjectType,
			Version: source.Version, Sequence: source.Sequence, SHA256: append([]byte(nil), source.SHA256...)})
	}
	document, err := app.OpenConversationSummary(sealer, app.StoredConversationSummary{
		Identity: app.ConversationSummaryIdentity{ServiceInstanceID: summary.ServiceInstanceID, OwnerID: summary.OwnerID,
			ActorID: summary.ActorID, ConversationID: summary.ConversationID, ScopeKind: summary.ScopeKind, ScopeID: summary.ScopeID,
			AuthorizationVersion: summary.AuthorizationVersion, ScopeVersion: summary.ScopeVersion},
		Version: summary.Version, OperationID: summary.OperationID, SummarySHA256: summary.SummarySHA256,
		SourcesSHA256: summary.SourcesSHA256, Ciphertext: summary.Ciphertext, Sources: sources,
	})
	if err != nil {
		return errors.New("dsh conversation summary could not be verified")
	}
	summary.Text = document.Text
	return nil
}

func cloudDSHDelegateTool(available []app.AgentToolDefinition) app.AgentToolDefinition {
	return cloudDSHDelegateToolDefinition(available, true)
}

// cloudDSHDelegateToolWithChildWait is selected only after the Worker has the
// durable child-wait lifecycle. The Broker catalog must contain the v1 plan
// completion capability; the Store still enforces each individual admission.
func cloudDSHDelegateToolWithChildWait(available []app.AgentToolDefinition) app.AgentToolDefinition {
	return cloudDSHDelegateToolDefinition(available, true, true)
}

// cloudDSHLegacyDelegateTool reconstructs the pre-consult schema so sessions
// whose DSH checkpoints pin that definition can still be restored safely.
func cloudDSHLegacyDelegateTool(available []app.AgentToolDefinition) app.AgentToolDefinition {
	return cloudDSHDelegateToolDefinition(available, false)
}

func cloudDSHDelegateToolDefinition(available []app.AgentToolDefinition, includeConsultDescription bool, enableChildWait ...bool) app.AgentToolDefinition {
	allowWait := len(enableChildWait) == 1 && enableChildWait[0]
	if allowWait {
		strictPlan, hasWait := false, false
		for _, tool := range available {
			strictPlan = strictPlan || tool.Name == cloudDSHTaskPlanStepCompleteToolName
			hasWait = hasWait || tool.Name == app.CloudDSHTaskWaitToolName && tool.WaitCapable
		}
		allowWait = strictPlan && hasWait
	}
	toolNames := make([]string, 0, len(available))
	for _, tool := range available {
		childWait := allowWait && tool.Name == app.CloudDSHTaskWaitToolName && tool.WaitCapable
		if tool.Name != cloudDSHDelegateToolName && tool.Name != cloudDSHConsultModeMarker && tool.Name != "ask_user" && (!tool.WaitCapable || childWait) &&
			tool.Name != app.CloudDSHPlanVerificationToolName && !cloudDSHPlanMutationTool(tool.Name) {
			toolNames = append(toolNames, tool.Name)
		}
	}
	sort.Strings(toolNames)
	parameters, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"title":             map[string]any{"type": "string", "minLength": 1, "maxLength": 120},
			"objective":         map[string]any{"type": "string", "minLength": 1, "maxLength": 32768},
			"run_in_background": map[string]any{"type": "boolean"},
			"tool_names": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": toolNames},
				"maxItems": 64, "uniqueItems": true},
		},
		"required":             []string{"title", "objective", "tool_names"},
		"additionalProperties": false,
	})
	description := "Delegate a bounded task to a resumable child Agent with a selected subset of the current Task tools. Children diagnose failing checks in scope, repair, and re-run required verification before returning, waking the parent only on completion, unrecoverable failure, or a needed decision—never for routine progress."
	if includeConsultDescription {
		description += " For a read-only consultation, prefix title with the exact marker [consult] followed by a space (for example, [consult] Review API design). The server checks the selected tools against a read-only allowlist and makes the consult Agent a leaf without delegation or job controls. Titles without that marker retain normal work behavior."
	}
	if allowWait {
		description += " A child using morde_task_wait must be a background work delegation bound to one current plan step."
	}
	return app.AgentToolDefinition{ModelTool: app.ModelTool{Name: cloudDSHDelegateToolName, Description: description,
		Parameters: parameters}}
}

func cloudDSHJobTools() []app.AgentToolDefinition {
	list, _ := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}, "additionalProperties": false})
	output, _ := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{
		"job_id":       map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
		"after_seq":    map[string]any{"type": "integer", "minimum": -1},
		"after_offset": map[string]any{"type": "integer", "minimum": 0, "maximum": cloudDSHJobOutputMaxBytes},
	}, "required": []string{"job_id", "after_seq"}, "additionalProperties": false})
	job, _ := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{
		"job_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
	}, "required": []string{"job_id"}, "additionalProperties": false})
	message, _ := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{
		"job_id":  map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
		"message": map[string]any{"type": "string", "minLength": 1, "maxLength": app.AgentChildSessionMessageMaxBytes},
	}, "required": []string{"job_id", "message"}, "additionalProperties": false})
	cancel := job
	return []app.AgentToolDefinition{
		{ModelTool: app.ModelTool{Name: cloudDSHJobListToolName, Description: "List this task's delegated background jobs and their status.", Parameters: list}},
		{ModelTool: app.ModelTool{Name: cloudDSHJobGetToolName, Description: "Get one delegated job's status and bounded, structured final result. A known failure may include a bounded failure_summary as the worker's reported reason; it is not a verified result. An unavailable result includes explicit gaps and is not a conclusion.", Parameters: job}},
		{ModelTool: app.ModelTool{Name: cloudDSHJobOutputToolName, Description: "On demand, inspect committed delegated Agent process output after after_seq and optional after_offset. This paged output is for investigating a specific detail; it is not the default final result.", Parameters: output}},
		{ModelTool: app.ModelTool{Name: cloudDSHJobCancelToolName, Description: "Cancel one delegated background job and wait for safe stop confirmation.", Parameters: cancel}},
		{ModelTool: app.ModelTool{Name: cloudDSHJobMessageToolName, Description: "Send a focused correction to one named running background child. Delivery is reported applied only after the exact child checkpoint stores it; an unknown result is not retried automatically.", Parameters: message}},
	}
}

func cloudDSHResultEvidenceTool() app.AgentToolDefinition {
	parameters, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"claims": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 64,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"claim_id":   map[string]any{"type": "string", "minLength": 1, "maxLength": 64},
						"start_byte": map[string]any{"type": "integer", "minimum": 0},
						"end_byte":   map[string]any{"type": "integer", "minimum": 1},
						"performance_comparison": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"metric":           map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
								"unit":             map[string]any{"type": "string", "minLength": 1, "maxLength": 32},
								"before":           map[string]any{"type": "number"},
								"after":            map[string]any{"type": "number"},
								"environment":      map[string]any{"type": "string", "minLength": 1, "maxLength": 512},
								"baseline_call_id": map[string]any{"type": "string", "maxLength": 128, "description": "Root-session tool call whose reconciled output is a morde.performance_measurement.v1 JSON object."},
								"after_call_id":    map[string]any{"type": "string", "maxLength": 128, "description": "Root-session tool call whose reconciled output is a morde.performance_measurement.v1 JSON object."},
							},
							"required":             []string{"metric", "unit", "before", "after", "environment", "baseline_call_id", "after_call_id"},
							"additionalProperties": false,
						},
						"evidence_refs": map[string]any{
							"type": "array", "minItems": 1, "maxItems": 64,
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"kind":    map[string]any{"type": "string", "enum": []string{"source", "baseline", "action", "result", "side_effect", "before_after"}},
									"id":      map[string]any{"type": "string", "maxLength": 128, "description": "Use current for the user request (source) or this Task's final result Step (result); other IDs are not exposed to the model."},
									"call_id": map[string]any{"type": "string", "maxLength": 128, "description": "Use a model-visible root or child action call ID, or a verified file-write call ID for its side-effect Artifact."},
								},
								"required": []string{"kind"}, "additionalProperties": false,
							},
						},
					},
					"required": []string{"claim_id", "start_byte", "end_byte", "evidence_refs"}, "additionalProperties": false,
				},
			},
		},
		"required": []string{"claims"}, "additionalProperties": false,
	})
	return app.AgentToolDefinition{ModelTool: app.ModelTool{
		Name:        cloudDSHResultEvidenceToolName,
		Description: "When finishing a Task answer, attach untrusted evidence references to factual claims in the exact final answer text emitted in this same assistant message. Use UTF-8 byte offsets. Cite the current user request with source id=current, the final result Step with result id=current, root-session tool actions by call_id, child actions by call_id listed in a delegated child result's action_refs, and a verified file-write side effect by its write call_id. For a performance claim, provide same-metric before/after values, unit, environment, and root-session baseline/after tool calls. Both successful, reconciled outputs must be one morde.performance_measurement.v1 JSON object with matching metric, unit, environment, and value; the server computes the delta and binds both to same-revision Task Steps. These remain untrusted claims until independent review. A dsh_delegate call resolves to its linked child Agent Step when present. Invalid, unresolved, or mismatched mappings are discarded; this tool does not verify claims or grant a PASS verdict.",
		Parameters:  parameters,
	}}
}

const (
	cloudDSHTaskPlanUpdateToolName       = "morde_task_plan_update"
	cloudDSHTaskPlanStepCompleteToolName = "morde_task_plan_step_complete"
)

func cloudDSHPlanMutationTool(name string) bool {
	return name == cloudDSHTaskPlanUpdateToolName || name == cloudDSHTaskPlanStepCompleteToolName
}

func cloudDSHJobTool(name string) bool {
	return name == cloudDSHJobListToolName || name == cloudDSHJobGetToolName || name == cloudDSHJobOutputToolName ||
		name == cloudDSHJobCancelToolName || name == cloudDSHJobMessageToolName
}

type cloudDSHDelegateArguments struct {
	Mode            string   `json:"-"`
	Title           string   `json:"title"`
	Objective       string   `json:"objective"`
	ToolNames       []string `json:"tool_names"`
	RunInBackground bool     `json:"run_in_background"`
}

func validateCloudDSHDelegateArguments(raw []byte, parentDefinitions []app.AgentToolDefinition) (cloudDSHDelegateArguments, []app.AgentToolDefinition, error) {
	var arguments cloudDSHDelegateArguments
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) == 0 || len(raw) > 64<<10 || !uniqueCloudDSHJSON(raw) || decoder.Decode(&arguments) != nil || decoder.Decode(new(any)) != io.EOF ||
		strings.TrimSpace(arguments.Title) == "" || len(arguments.Title) > 120 || !utf8.ValidString(arguments.Title) ||
		strings.TrimSpace(arguments.Objective) == "" || len(arguments.Objective) > 32<<10 || !utf8.ValidString(arguments.Objective) ||
		arguments.ToolNames == nil || len(arguments.ToolNames) > 64 {
		return cloudDSHDelegateArguments{}, nil, errors.New("child Agent request is invalid")
	}
	mode, title, validTitle := cloudDSHDelegateTitleMode(arguments.Title)
	if !validTitle {
		return cloudDSHDelegateArguments{}, nil, errors.New("child Agent title mode is invalid")
	}
	arguments.Mode, arguments.Title = mode, title
	selected := make(map[string]struct{}, len(arguments.ToolNames))
	for _, name := range arguments.ToolNames {
		if !cloudDSHID.MatchString(name) || name == cloudDSHDelegateToolName || name == cloudDSHConsultModeMarker || cloudDSHJobTool(name) ||
			name == cloudDSHResultEvidenceToolName || name == "ask_user" || name == app.CloudDSHPlanVerificationToolName ||
			cloudDSHPlanMutationTool(name) {
			return cloudDSHDelegateArguments{}, nil, errors.New("child Agent tool selection is invalid")
		}
		if _, exists := selected[name]; exists {
			return cloudDSHDelegateArguments{}, nil, errors.New("child Agent tool selection is duplicated")
		}
		selected[name] = struct{}{}
	}
	definitions := make([]app.AgentToolDefinition, 0, len(selected))
	for _, definition := range parentDefinitions {
		if _, allowed := selected[definition.Name]; allowed {
			definitions = append(definitions, definition)
			delete(selected, definition.Name)
		}
	}
	if len(selected) != 0 {
		return cloudDSHDelegateArguments{}, nil, errors.New("child Agent requested a tool outside the parent authorization")
	}
	if arguments.Mode == "consult" {
		for _, definition := range definitions {
			if !cloudDSHConsultToolAllowed(definition) {
				return cloudDSHDelegateArguments{}, nil, errors.New("consult child Agent requested a tool outside the read-only allowlist")
			}
		}
	}
	for _, definition := range definitions {
		if definition.WaitCapable && definition.Name != app.CloudDSHTaskWaitToolName {
			return cloudDSHDelegateArguments{}, nil, errors.New("child Agent requested an unsupported wait-capable tool")
		}
		if definition.Name != app.CloudDSHTaskWaitToolName {
			continue
		}
		strictPlan := false
		for _, parent := range parentDefinitions {
			strictPlan = strictPlan || parent.Name == "morde_task_plan_step_complete"
		}
		if !strictPlan || !definition.WaitCapable || arguments.Mode != "work" || !arguments.RunInBackground {
			return cloudDSHDelegateArguments{}, nil, errors.New("child wait requires a background delegated plan step")
		}
	}
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].Name < definitions[j].Name })
	return arguments, definitions, nil
}

func cloudDSHDelegateTitleMode(title string) (string, string, bool) {
	title = strings.TrimSpace(title)
	if strings.HasPrefix(title, "[consult]") {
		if !strings.HasPrefix(title, "[consult] ") {
			return "", "", false
		}
		title = strings.TrimSpace(strings.TrimPrefix(title, "[consult] "))
		if title == "" {
			return "", "", false
		}
		return "consult", title, true
	}
	return "work", title, title != ""
}

func cloudDSHConsultToolAllowed(definition app.AgentToolDefinition) bool {
	if definition.WaitCapable || definition.MCPConnectorID != "" || definition.MCPRemoteToolName != "" {
		return false
	}
	switch definition.Name {
	case "morde_web_search", "morde_web_read":
		return definition.RequiredScope == identity.ScopeTaskSubmit
	case "morde_read_task_attachment", "morde_workspace_list", "morde_workspace_read",
		"morde_workspace_search", "morde_workspace_read_range", "morde_impact_map", "morde_task_activity":
		return definition.RequiredScope == identity.ScopeTaskRead
	default:
		return false
	}
}

// ExecuteTask leaves completion pending unless the stop receipt and the
// separately injected completion service both confirm the result.
func (e *CloudDSHExecutor) ExecuteTask(ctx context.Context, value task.Task) (retErr error) {
	freshAgent := value.AgentInstanceID == "" && value.AgentGeneration == 0 && value.AgentSessionID == "" &&
		value.AgentEngineVersion == "" && value.AgentProfileVersion == "" && value.CheckpointThroughSequence == -1 && len(value.CheckpointDigest) == 0
	recoveringAgent := cloudDSHID.MatchString(value.AgentInstanceID) && value.AgentGeneration >= 1 &&
		cloudDSHID.MatchString(value.AgentSessionID) && value.AgentEngineVersion == cloudDSHEngineVersion &&
		value.AgentProfileVersion == cloudDSHProfileVersion &&
		((value.CheckpointThroughSequence == -1 && len(value.CheckpointDigest) == 0) ||
			(value.CheckpointThroughSequence >= 0 && value.CheckpointThroughSequence <= 1<<53-1 && len(value.CheckpointDigest) == sha256.Size))
	if ctx == nil || !domain.ValidTaskID(value.ID) || !domain.ValidUserID(value.OwnerID) || !domain.ValidUserID(value.InitiatorID) ||
		!domain.ValidModelConnectionID(value.ModelID) || value.Status != task.StatusRunning || value.ExecutionLocation != "server" ||
		value.Lease.Owner == "" || value.Lease.Version < 1 || value.Lease.ExpiresAt == nil || !value.Lease.ExpiresAt.After(time.Now()) ||
		value.Authorization.Version < 1 || value.Budget.Validate() != nil || (!freshAgent && !recoveringAgent) ||
		!utf8.ValidString(value.Objective) || strings.TrimSpace(value.Objective) == "" || len(value.Objective) > cloudDSHMaxText {
		return errors.New("dsh task is invalid or requires unsupported recovery")
	}
	if value.StepRetry != nil && !validCloudDSHStepRetryForTask(value, time.Now()) {
		return errors.New("dsh task step retry is expired or outside its immutable execution fence")
	}
	if value.StepRetry != nil {
		if _, ok := e.options.Checkpoints.(app.TaskStepRetryIntentConsumer); !ok || e.options.Tools == nil ||
			!app.SupportsSafeTaskStepRetryTool(value.StepRetry.ToolName) {
			return errors.New("dsh task step retry admission is unavailable")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	remainingActiveSeconds := app.TaskAttemptActiveSeconds(value)
	if remainingActiveSeconds == 0 {
		return errors.New("dsh task active-time budget is exhausted")
	}
	ctx, attemptSpan := e.startTaskAttemptTrace(ctx, value)
	defer func() {
		if recovered := recover(); recovered != nil {
			cloudDSHEndSpan(attemptSpan, "failed", errors.New("task attempt panicked"))
			panic(recovered)
		}
		cloudDSHEndSpan(attemptSpan, cloudDSHAttemptSpanStatus(retErr), retErr)
	}()
	projectRecovery := recoveringAgent && value.ProjectID != "" && value.CheckpointThroughSequence >= 0
	if projectRecovery {
		if e.options.ProjectContexts == nil {
			return errors.New("project task context verification is unavailable")
		}
		original, err := e.options.ProjectContexts.LoadProjectTaskContext(ctx, value)
		if err != nil || original == nil || original.Scope != "project" || original.OwnerID != value.OwnerID ||
			original.InitiatorID != value.InitiatorID || original.ProjectID != value.ProjectID || original.ConversationID != value.ConversationID {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return errors.Join(errors.New("project task context could not be verified"),
				e.options.ProjectContexts.PauseProjectTaskRecovery(pauseCtx, value))
		}
		if err := openCloudDSHTaskSummary(value, original, e.options.SummarySealer); err != nil {
			pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return errors.Join(errors.New("project task summary could not be verified"),
				e.options.ProjectContexts.PauseProjectTaskRecovery(pauseCtx, value))
		}
		value.ConversationContext = original
	} else if err := openCloudDSHTaskSummary(value, value.ConversationContext, e.options.SummarySealer); err != nil {
		if freshAgent {
			return e.reportCloudDSHFreshStartupFailure(ctx, value,
				newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, "", err))
		}
		return err
	}
	webResearch := cloudDSHWebResearchProfileActive(value)
	if freshAgent && webResearch && value.ToolsDisabled {
		return e.reportCloudDSHFreshStartupFailure(ctx, value,
			newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshWebToolsDisabled, "", nil))
	}
	if freshAgent && webResearch && e.options.ToolCapabilities == nil {
		return e.reportCloudDSHFreshStartupFailure(ctx, value,
			newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshWebCapabilityUnavailable, "", nil))
	}
	toolsAllowed := false
	if e.options.ToolCapabilities != nil {
		allowed, err := e.options.ToolCapabilities.TaskToolCapability(ctx, value)
		if err != nil {
			if freshAgent && webResearch {
				return e.reportCloudDSHFreshStartupFailure(ctx, value,
					newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshWebCapabilityUnavailable, "", err))
			}
			if freshAgent {
				return e.reportCloudDSHFreshStartupFailure(ctx, value,
					newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, "", err))
			}
			return fmt.Errorf("dsh model tool capability is unavailable: %w", err)
		}
		toolsAllowed = allowed
	} else if e.options.Tools != nil || e.options.Children != nil {
		if freshAgent {
			return e.reportCloudDSHFreshStartupFailure(ctx, value,
				newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, "", nil))
		}
		return errors.New("dsh model tool capability is unavailable")
	}
	if value.ToolsDisabled {
		toolsAllowed = false
	}
	if freshAgent && webResearch && !toolsAllowed {
		return e.reportCloudDSHFreshStartupFailure(ctx, value,
			newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshWebModelToolsUnsupported, "", nil))
	}
	if freshAgent && webResearch && e.options.Tools == nil {
		return e.reportCloudDSHFreshStartupFailure(ctx, value,
			newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshWebToolsUnavailable, "", nil))
	}
	streamAllowed := false
	if !toolsAllowed && e.options.TextStreams != nil && e.options.StreamCapability != nil {
		// An unavailable optional display capability must never prevent the
		// same authorized model from serving an ordinary non-streamed reply.
		allowed, err := e.options.StreamCapability.TaskTextStreamingCapability(ctx, value)
		streamAllowed = err == nil && allowed
	}
	instanceID, err := randomCloudDSHID("agent_")
	if err != nil {
		if freshAgent {
			return e.reportCloudDSHFreshStartupFailure(ctx, value,
				newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, "", err))
		}
		return err
	}
	sessionID := value.AgentSessionID
	if freshAgent {
		sessionID, err = randomCloudDSHID("session_")
		if err != nil {
			return e.reportCloudDSHFreshStartupFailure(ctx, value,
				newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, "", err))
		}
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		if freshAgent {
			return e.reportCloudDSHFreshStartupFailure(ctx, value,
				newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, "", err))
		}
		return err
	}
	accountRuntime, err := e.options.AccountRuntimes.Acquire(ctx, value.OwnerID, value.ConversationID)
	if err != nil {
		if freshAgent {
			stage := cloudDSHSafeRuntimeStartupStage(err)
			reason := app.AgentRecoveryReasonFreshRuntimeStartFailed
			if stage == "runtime_protocol_mismatch" {
				reason = app.AgentRecoveryReasonFreshRuntimeProtocolMismatch
			}
			return e.reportCloudDSHFreshStartupFailure(ctx, value,
				newCloudDSHFreshStartupError(reason, stage, err))
		}
		if recoveringAgent && ctx.Err() == nil && cloudDSHSafeRuntimeStartupStage(err) == "runtime_protocol_mismatch" {
			if tools, ok := e.options.Tools.(cloudDSHStoppedRecoveryTools); ok {
				persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				return errors.Join(err, tools.PauseStoppedRecoveryDiagnostic(persistCtx, value, app.AgentRecoveryDiagnostic{
					Stage: app.AgentRecoveryStageCloudDSHRun, ReasonCode: app.AgentRecoveryReasonRuntimeProtocolMismatch,
				}))
			}
		}
		return err
	}
	runtimeFence := accountRuntime.runtime.Fence
	fence := app.AgentInstanceFence{TaskID: value.ID, OwnerID: value.OwnerID, InitiatorID: value.InitiatorID, AgentInstanceID: instanceID,
		AgentSessionID: sessionID, SupervisorID: e.options.SupervisorID, LeaseOwner: value.Lease.Owner,
		LeaseVersion: value.Lease.Version, AuthorizationVersion: value.Authorization.Version,
		EngineVersion: cloudDSHEngineVersion, ProfileVersion: cloudDSHProfileVersion}
	accountRuntime.startMu.Lock()
	unlockRuntimeTaskStart := accountRuntime.startMu.Unlock
	defer func() {
		if unlockRuntimeTaskStart != nil {
			unlockRuntimeTaskStart()
		}
	}()
	lease, replayed, err := e.options.Instances.Start(ctx, app.AgentInstanceStart{Fence: fence, RuntimeFence: &runtimeFence,
		SupervisorNonce: nonce, LeaseDuration: app.MaxAgentLease})
	if err != nil {
		return err
	}
	fence.AgentGeneration = lease.Fence.AgentGeneration
	if replayed || fence.AgentGeneration < 1 || lease.Fence != fence || !validCloudDSHLease(lease.ExpiresAt) ||
		lease.RuntimeFence == nil || *lease.RuntimeFence != accountRuntime.runtime.Fence || lease.RuntimeSequence < 1 {
		return errors.New("dsh instance lease was not confirmed")
	}
	// Tools receive the identity just granted by the instance service, rather
	// than the empty or previous-generation identity from the claimed Task.
	value.AgentInstanceID = fence.AgentInstanceID
	value.AgentGeneration = fence.AgentGeneration
	value.AgentSessionID = fence.AgentSessionID
	value.AgentEngineVersion = fence.EngineVersion
	value.AgentProfileVersion = fence.ProfileVersion
	var completion app.CloudDSHTaskCompletion
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		stopErr := e.options.AccountRuntimes.StopTask(stopCtx, accountRuntime, fence)
		if stopErr != nil {
			if errors.Is(retErr, ErrCloudDSHCompletionPending) {
				retErr = nil
			}
			retErr = errors.Join(retErr, errors.New("dsh process-tree stop is unconfirmed"))
			return
		}
		var waitPending cloudDSHPlanStepWaitReleasePending
		if errors.As(retErr, &waitPending) {
			retErr = releaseCloudDSHPlanStepWaitsAfterStop(ctx, e.options.Children, waitPending)
			return
		}
		if freshAgent {
			retErr = e.reportCloudDSHFreshStartupFailure(ctx, value, retErr)
		}
		if errors.Is(retErr, errCloudDSHPersonalMemoryChanged) && ctx.Err() == nil {
			if pauser, ok := e.options.Tools.(interface {
				PausePersonalMemoryRecovery(context.Context, task.Task) error
			}); ok {
				pauseCtx, cancelPause := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				retErr = errors.Join(retErr, pauser.PausePersonalMemoryRecovery(pauseCtx, value))
				cancelPause()
			}
		}
		if errors.Is(retErr, errCloudDSHModelResultUnavailable) && ctx.Err() == nil {
			// shortcut: Task model calls lack a durable, ledger-bound retry
			// schedule; pause until a safe new attempt can be admitted.
			if recoveryTools, ok := e.options.Tools.(CloudDSHRecoveryTools); ok {
				pauseCtx, cancelPause := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				retErr = errors.Join(retErr, pauseCloudDSHModelRecovery(pauseCtx, recoveryTools, value, retErr))
				cancelPause()
			}
		}
		if errors.Is(retErr, ErrCloudDSHCompletionPending) && e.options.Completion != nil {
			if ctx.Err() != nil {
				retErr = ctx.Err()
				return
			}
			completeCtx, cancelComplete := context.WithTimeout(ctx, 30*time.Second)
			defer cancelComplete()
			if err := e.options.Completion.Complete(completeCtx, value, completion); err != nil {
				if errors.Is(err, app.ErrTaskUserGateParked) {
					retErr = nil
					return
				}
				if errors.Is(err, app.ErrTaskInputPending) || errors.Is(err, app.ErrTaskCompletionPending) {
					// A finalization gate found accepted input or an unresolved
					// requirement review. Keep the Task running so lease recovery can
					// resume this same session instead of publishing a stale result.
					retErr = ErrCloudDSHCompletionPending
					return
				}
				retErr = err
				return
			}
			retErr = nil
		}
	}()
	// ClaimNextTask settles an expired lease's reserved interval into Usage
	// before a recovery attempt reaches the executor. This deadline therefore
	// uses only the remaining budget and cannot reset on lease reclaim.
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(remainingActiveSeconds)*time.Second)
	defer cancel()
	runCtx, cancelCause := context.WithCancelCause(runCtx)
	defer cancelCause(nil)
	input, output, err := accountRuntime.StartTask(runCtx, fence, nonce, lease)
	if err != nil {
		if freshAgent {
			return newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, cloudDSHSafeRuntimeStartupStage(err), err)
		}
		return errors.New("dsh supervisor could not start the process")
	}
	if input != nil {
		defer func() { _ = input.Close() }()
	}
	if output != nil {
		defer func() { _ = output.Close() }()
	}
	if input == nil || output == nil {
		if freshAgent {
			return newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshRuntimeStartFailed, "", nil)
		}
		return errors.New("dsh supervisor did not provide private pipes")
	}
	if !lease.ExpiresAt.After(time.Now()) {
		return errors.New("dsh instance lease expired before process startup")
	}
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		e.renewCloudDSHLease(runCtx, cancelCause, value, fence, lease.ExpiresAt, accountRuntime)
	}()
	releaseRuntimeTaskStart := func() {
		if unlockRuntimeTaskStart != nil {
			unlockRuntimeTaskStart()
			unlockRuntimeTaskStart = nil
		}
	}
	err = e.runCloudDSH(runCtx, value, fence, input, output,
		recoveringAgent && value.CheckpointThroughSequence >= 0, freshAgent, toolsAllowed, streamAllowed, &completion, releaseRuntimeTaskStart)
	releaseRuntimeTaskStart()
	cancelCause(context.Canceled)
	<-renewDone
	if errors.Is(err, errCloudDSHGateRecoveryPending) {
		// Leave the Task available for lease recovery while the decision is still unacknowledged.
		return nil
	}
	// A disconnected child is reclaimed from its durable checkpoint; the operation ledger decides whether a tool can be replayed.
	if err != nil && !errors.Is(err, errCloudDSHConnectionInterrupted) && !errors.Is(err, errCloudDSHBackgroundResultPending) &&
		!errors.Is(err, errCloudDSHNextActionPending) &&
		!errors.Is(err, ErrCloudDSHCompletionPending) && !errors.Is(err, ErrCloudDSHWaitingForUser) &&
		!errors.Is(err, errCloudDSHModelResultUnavailable) &&
		!errors.Is(err, errCloudDSHPersonalMemoryChanged) &&
		!errors.Is(err, errCloudDSHModelBudgetCapacityWaiting) && recoveringAgent && ctx.Err() == nil {
		if recoveryTools, ok := e.options.Tools.(CloudDSHRecoveryTools); ok {
			pauseCtx, cancelPause := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err = errors.Join(err, pauseCloudDSHRecovery(pauseCtx, recoveryTools, value, err))
			cancelPause()
		}
	}
	if errors.Is(err, ErrCloudDSHCompletionPending) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if cause := context.Cause(runCtx); cause != nil && !errors.Is(cause, context.Canceled) {
			return cause
		}
	}
	if errors.Is(err, ErrCloudDSHWaitingForUser) || errors.Is(err, errCloudDSHModelBudgetCapacityWaiting) {
		return nil
	}
	return err
}

// Call only after the Account Runtime confirmed the exact Task process stopped.
// The Store repeats the active fence and all-waits/no-independent-work checks.
func releaseCloudDSHPlanStepWaitsAfterStop(ctx context.Context, children any, pending cloudDSHPlanStepWaitReleasePending) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	releaser, ok := children.(interface {
		ReleasePlanChildWaits(context.Context, app.TaskPlanStepWaitRelease) error
	})
	if !ok {
		return errors.Join(errCloudDSHBackgroundResultPending, errors.New("plan step wait release is unavailable"))
	}
	releaseCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := releaser.ReleasePlanChildWaits(releaseCtx, pending.release); err != nil {
		return errors.Join(errCloudDSHBackgroundResultPending, err)
	}
	return nil
}

func validCloudDSHStepRetryForTask(value task.Task, now time.Time) bool {
	intent := value.StepRetry
	if intent == nil || !intent.ExpiresAt.After(now) || !domain.ValidTaskID(intent.TaskID) ||
		!domain.ValidUserID(intent.OwnerID) || !domain.ValidStepID(intent.SourceStepID) || !domain.ValidStepID(intent.AttemptStepID) ||
		intent.TaskID != value.ID || intent.OwnerID != value.OwnerID || intent.Attempt < 2 ||
		intent.RetryCallID != "morde_step_retry_"+intent.AttemptStepID || intent.SourceCallID == "" || len(intent.SourceCallID) > 256 ||
		intent.AgentSessionID != value.AgentSessionID || intent.TaskRevision < 0 || value.CurrentRevision == nil ||
		*value.CurrentRevision != intent.TaskRevision || value.DesiredRevision == nil || *value.DesiredRevision != intent.TaskRevision ||
		intent.AuthorizationVersion != value.Authorization.Version || intent.AuthorizationVersion < 1 || intent.HostID != value.HostID ||
		intent.HostRuntimeGeneration < 1 || intent.ToolName == "" || !app.SupportsSafeTaskStepRetryTool(intent.ToolName) ||
		len(intent.RequestDigest) != sha256.Size || intent.CheckpointThroughSequence != value.CheckpointThroughSequence ||
		len(intent.CheckpointDigest) != sha256.Size || !bytes.Equal(intent.CheckpointDigest, value.CheckpointDigest) ||
		(intent.WorkspaceID == "" && (value.WorkspaceID != "" || intent.InputRevision != nil || intent.WorkspaceCheckpointRevision != nil ||
			intent.WorkspaceBindingVersion != 0 || intent.WorkspaceRevision != nil)) ||
		(intent.WorkspaceID != "" && (intent.WorkspaceID != value.WorkspaceID || !sameCloudDSHInt64(intent.InputRevision, value.InputRevision) ||
			!sameCloudDSHInt64(intent.WorkspaceCheckpointRevision, value.WorkspaceCheckpointRevision) ||
			intent.WorkspaceBindingVersion < 1 || intent.WorkspaceRevision == nil)) {
		return false
	}
	return true
}

func sameCloudDSHInt64(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (e *CloudDSHExecutor) renewCloudDSHLease(ctx context.Context, cancel context.CancelCauseFunc, value task.Task, fence app.AgentInstanceFence, expires time.Time,
	accountRuntime *cloudDSHAccountRuntimeSession) {
	for {
		delay := time.Until(expires) / 3
		if delay <= 0 {
			cancel(errors.New("dsh instance lease expired"))
			return
		}
		if delay > 5*time.Second {
			delay = 5 * time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		renewCtx, cancelRenew := context.WithTimeout(ctx, 5*time.Second)
		lease, err := e.options.Instances.Renew(renewCtx, fence, app.MaxAgentLease)
		if err == nil && (lease.Fence != fence || !validCloudDSHLease(lease.ExpiresAt)) {
			err = errors.New("invalid dsh instance renewal")
		}
		if err == nil {
			err = e.options.AccountRuntimes.RenewTask(renewCtx, accountRuntime, fence, lease.ExpiresAt)
		}
		cancelRenew()
		if err != nil {
			cause := error(errors.New("dsh instance lease renewal failed"))
			lifecycle := app.ModelTaskLifecycle(ctx)
			if e.options.RevisionStops != nil && ctx.Err() == nil && lifecycle != nil && lifecycle.Err() == nil {
				checkCtx, cancelCheck := context.WithTimeout(lifecycle, time.Second)
				proven, checkErr := e.options.RevisionStops.RevisionStopProven(checkCtx, value)
				cancelCheck()
				if checkErr == nil && proven && ctx.Err() == nil && lifecycle.Err() == nil {
					cause = app.ErrTaskRevisionInterrupted
				}
			}
			cancel(cause)
			return
		}
		expires = lease.ExpiresAt
	}
}

func validCloudDSHLease(expires time.Time) bool {
	remaining := time.Until(expires)
	return remaining > 0 && remaining <= app.MaxAgentLease
}

func randomCloudDSHID(prefix string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw), nil
}

type cloudDSHIdentity struct {
	TaskID               string `json:"task_id"`
	OwnerID              string `json:"owner_id"`
	AgentID              string `json:"agent_id"`
	SessionID            string `json:"session_id"`
	Generation           int64  `json:"generation"`
	AuthorizationVersion int64  `json:"authorization_version"`
}

type cloudDSHFrame struct {
	Type string `json:"type"`
	cloudDSHIdentity
	Version                  int             `json:"version,omitempty"`
	Engine                   string          `json:"engine,omitempty"`
	EngineVer                string          `json:"engine_version,omitempty"`
	ID                       string          `json:"id,omitempty"`
	From                     *int64          `json:"from_seq,omitempty"`
	Through                  *int64          `json:"through_seq,omitempty"`
	ObservationSequence      *int64          `json:"observation_sequence,omitempty"`
	TaskRevision             *int64          `json:"task_revision,omitempty"`
	Payload                  string          `json:"payload,omitempty"`
	SHA256                   string          `json:"sha256,omitempty"`
	Request                  json.RawMessage `json:"request,omitempty"`
	Config                   json.RawMessage `json:"config,omitempty"`
	ToolHistory              json.RawMessage `json:"tool_history,omitempty"`
	CallID                   string          `json:"call_id,omitempty"`
	DSHCallID                string          `json:"dsh_call_id,omitempty"`
	BudgetDecisionTriggerID  string          `json:"budget_decision_trigger_id,omitempty"`
	BudgetCallID             string          `json:"budget_call_id,omitempty"`
	Turn                     *int64          `json:"turn,omitempty"`
	Step                     *int64          `json:"step,omitempty"`
	BudgetPlanID             string          `json:"budget_plan_id,omitempty"`
	CurrentTaskTurnMessageID string          `json:"current_task_turn_message_id,omitempty"`
	RequestKind              string          `json:"request_kind,omitempty"`
	RequestID                string          `json:"request_id,omitempty"`
	RequestVersion           int64           `json:"request_version,omitempty"`
	RequestHash              string          `json:"request_hash,omitempty"`
	OperationKey             string          `json:"operation_key,omitempty"`
	OperationID              string          `json:"operation_id,omitempty"`
	ParentSessionID          string          `json:"parent_session_id,omitempty"`
	ChildSessionID           string          `json:"child_session_id,omitempty"`
	MessageID                string          `json:"message_id,omitempty"`
	ContentSHA256            string          `json:"content_sha256,omitempty"`
	MessageSequence          *int64          `json:"message_seq,omitempty"`
	Content                  string          `json:"content,omitempty"`
	StepID                   string          `json:"step_id,omitempty"`
	ToolName                 string          `json:"tool_name,omitempty"`
	Decision                 string          `json:"decision,omitempty"`
	ResultStatus             string          `json:"result_status,omitempty"`
	Output                   string          `json:"output,omitempty"`
	StateVersion             int64           `json:"state_version,omitempty"`
	CheckpointDigest         string          `json:"checkpoint_digest,omitempty"`
	RequestDigest            string          `json:"request_digest,omitempty"`
	Name                     string          `json:"name,omitempty"`
	Arguments                json.RawMessage `json:"arguments,omitempty"`
	State                    string          `json:"state,omitempty"`
	Status                   string          `json:"status,omitempty"`
	Phase                    string          `json:"phase,omitempty"`
	ActivityID               string          `json:"activity_id,omitempty"`
	Code                     string          `json:"code,omitempty"`
	Reason                   string          `json:"reason,omitempty"`
	Summary                  string          `json:"summary,omitempty"`
	SummaryTruncated         bool            `json:"summary_truncated,omitempty"`
	JobID                    string          `json:"job_id,omitempty"`
	HarnessBindingDigest     string          `json:"harness_binding_digest,omitempty"`
}

type cloudDSHRead struct {
	frame []byte
	err   error
}

func checkpointFence(fence app.AgentInstanceFence) app.AgentCheckpointFence {
	return app.AgentCheckpointFence{TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID, AgentInstanceID: fence.AgentInstanceID,
		AgentGeneration: fence.AgentGeneration, AgentSessionID: fence.AgentSessionID, AgentRootSessionID: fence.AgentSessionID,
		AuthorizationVersion: fence.AuthorizationVersion,
		LeaseOwner:           fence.LeaseOwner, LeaseVersion: fence.LeaseVersion, EngineVersion: fence.EngineVersion, ProfileVersion: fence.ProfileVersion}
}

func readCloudDSHFrames(ctx context.Context, source io.Reader, out chan<- cloudDSHRead) {
	reader := bufio.NewReader(source)
	for {
		var line []byte
		for {
			part, err := reader.ReadSlice('\n')
			if len(line)+len(part) > cloudDSHMaxFrame {
				select {
				case out <- cloudDSHRead{err: errors.New("frame too large")}:
				case <-ctx.Done():
				}
				return
			}
			line = append(line, part...)
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if err != nil {
				select {
				case out <- cloudDSHRead{err: err}:
				case <-ctx.Done():
				}
				return
			}
			break
		}
		select {
		case out <- cloudDSHRead{frame: line[:len(line)-1]}:
		case <-ctx.Done():
			return
		}
	}
}

// cloudDSHFrameOptionalFields lists frame keys that may appear in addition to
// the required keys for a frame type. The task runtime reports a failure
// reason on "failed" frames; older runtimes omit it.
var cloudDSHFrameOptionalFields = map[string][]string{
	"failed":               {"reason"},
	"settled":              {"harness_binding_digest"},
	"tool_call":            {"current_task_turn_message_id"},
	"model":                {"budget_plan_id", "budget_call_id", "request_digest"},
	"model_budget_prepare": {"budget_decision_trigger_id"},
	"child_settle":         {"summary_truncated"},
}

func decodeCloudDSHFrame(raw []byte) (cloudDSHFrame, error) {
	var frame cloudDSHFrame
	if !utf8.Valid(raw) || !uniqueCloudDSHJSON(raw) {
		return frame, errors.New("invalid dsh JSON frame")
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) != nil || keys == nil {
		return frame, errors.New("invalid dsh JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&frame) != nil || decoder.Decode(new(any)) != io.EOF {
		return cloudDSHFrame{}, errors.New("invalid dsh frame fields")
	}
	fields := map[string][]string{
		"ready":                    {"type", "version", "engine", "engine_version"},
		"agent_status":             {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "task_revision", "status", "observation_sequence"},
		"agent_activity":           {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "task_revision", "observation_sequence", "phase", "state", "activity_id"},
		"agent_heartbeat":          {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "task_revision", "observation_sequence", "phase", "activity_id"},
		"agent_request_timeout":    {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "task_revision", "observation_sequence", "phase", "request_kind", "activity_id", "request_digest"},
		"checkpoint":               {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "from_seq", "through_seq", "payload", "sha256"},
		"checkpoint_read":          {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "from_seq"},
		"model":                    {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "through_seq", "request", "sha256"},
		"model_budget_prepare":     {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "through_seq", "call_id", "dsh_call_id", "turn", "step", "request_digest", "request", "config", "tool_history"},
		"tool_call":                {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "through_seq", "call_id", "name", "arguments"},
		"child_create":             {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "through_seq", "call_id", "arguments"},
		"child_settle":             {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "through_seq", "call_id", "status", "sha256", "summary"},
		"child_message_ack":        {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "parent_session_id", "task_revision", "call_id", "message_id", "operation_key", "content_sha256", "message_seq", "from_seq", "through_seq", "checkpoint_digest"},
		"job_cancel_result":        {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "job_id", "status"},
		"model_cancel":             {"type", "id", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id"},
		"settled":                  {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "state", "through_seq"},
		"tool_gate_resolution_ack": {"type", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id", "request_id", "state_version", "through_seq", "checkpoint_digest"},
		"failed":                   {"type", "code", "task_id", "owner_id", "agent_id", "generation", "authorization_version", "session_id"},
	}
	required, ok := fields[frame.Type]
	if !ok {
		keyNames := make([]string, 0, len(keys))
		for key := range keys {
			keyNames = append(keyNames, key)
		}
		sort.Strings(keyNames)
		return cloudDSHFrame{}, fmt.Errorf("unsupported dsh frame fields: type=%q keys=%v", frame.Type, keyNames)
	}
	for key := range keys {
		allowed := false
		for _, name := range required {
			if key == name {
				allowed = true
				break
			}
		}
		if !allowed {
			for _, name := range cloudDSHFrameOptionalFields[frame.Type] {
				if key == name {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			keyNames := make([]string, 0, len(keys))
			for key := range keys {
				keyNames = append(keyNames, key)
			}
			sort.Strings(keyNames)
			return cloudDSHFrame{}, fmt.Errorf("unsupported dsh frame fields: type=%q keys=%v", frame.Type, keyNames)
		}
	}
	for _, name := range required {
		if _, ok := keys[name]; !ok {
			return cloudDSHFrame{}, errors.New("missing dsh frame field")
		}
	}
	if frame.Type == "tool_call" {
		if _, exists := keys["current_task_turn_message_id"]; exists &&
			(!validCloudDSHJSONStringField(keys, "current_task_turn_message_id") || !domain.ValidMessageID(frame.CurrentTaskTurnMessageID)) {
			return cloudDSHFrame{}, errors.New("invalid dsh current Task turn message identity")
		}
	}
	if frame.Type == "model_budget_prepare" {
		if _, exists := keys["budget_decision_trigger_id"]; exists &&
			(!validCloudDSHJSONStringField(keys, "budget_decision_trigger_id") || !cloudDSHID.MatchString(frame.BudgetDecisionTriggerID)) {
			return cloudDSHFrame{}, errors.New("invalid dsh budget decision trigger identity")
		}
	}
	if frame.Type == "tool_gate_resolution_ack" {
		if !domain.ValidPendingRequestID(frame.RequestID) || frame.StateVersion < 1 || frame.Through == nil || *frame.Through < 0 ||
			len(frame.CheckpointDigest) != sha256.Size*2 || frame.CheckpointDigest != strings.ToLower(frame.CheckpointDigest) {
			return cloudDSHFrame{}, errors.New("invalid dsh gate resolution acknowledgment")
		}
		if _, err := hex.DecodeString(frame.CheckpointDigest); err != nil {
			return cloudDSHFrame{}, errors.New("invalid dsh gate resolution checkpoint digest")
		}
	}
	if frame.Type == "child_message_ack" {
		if !cloudDSHID.MatchString(frame.ID) || !cloudDSHID.MatchString(frame.ParentSessionID) ||
			!cloudDSHID.MatchString(frame.CallID) || frame.ParentSessionID == frame.SessionID || frame.TaskRevision == nil || *frame.TaskRevision < 0 ||
			!domain.ValidMessageID(frame.MessageID) || !cloudDSHOperationKey.MatchString(frame.OperationKey) ||
			len(frame.ContentSHA256) != sha256.Size*2 || frame.ContentSHA256 != strings.ToLower(frame.ContentSHA256) ||
			frame.MessageSequence == nil || *frame.MessageSequence < 0 || frame.From == nil || *frame.From < 0 ||
			frame.Through == nil || *frame.Through < *frame.From || *frame.MessageSequence < *frame.From || *frame.MessageSequence > *frame.Through ||
			len(frame.CheckpointDigest) != sha256.Size*2 || frame.CheckpointDigest != strings.ToLower(frame.CheckpointDigest) {
			return cloudDSHFrame{}, errors.New("invalid dsh child message acknowledgment")
		}
		if _, err := hex.DecodeString(frame.ContentSHA256); err != nil {
			return cloudDSHFrame{}, errors.New("invalid dsh child message content digest")
		}
		if _, err := hex.DecodeString(frame.CheckpointDigest); err != nil {
			return cloudDSHFrame{}, errors.New("invalid dsh child message checkpoint digest")
		}
	}
	if frame.Type == "model" {
		_, hasPlan := keys["budget_plan_id"]
		_, hasCall := keys["budget_call_id"]
		_, hasDigest := keys["request_digest"]
		if hasPlan || hasCall || hasDigest {
			if _, ok := cloudDSHDigestBytes(frame.RequestDigest); !hasPlan || !hasCall || !hasDigest ||
				!cloudDSHID.MatchString(frame.BudgetPlanID) || !cloudDSHID.MatchString(frame.BudgetCallID) ||
				!validCloudDSHJSONStringField(keys, "request_digest") || !ok {
				return cloudDSHFrame{}, errors.New("invalid dsh model budget identity")
			}
		}
	}
	if !validCloudDSHObservationFrame(frame, keys) {
		return cloudDSHFrame{}, errors.New("invalid dsh agent observation frame")
	}
	return frame, nil
}

func validCloudDSHObservationFrame(frame cloudDSHFrame, fields map[string]json.RawMessage) bool {
	if frame.Type != "agent_status" && frame.Type != "agent_activity" && frame.Type != "agent_heartbeat" && frame.Type != "agent_request_timeout" {
		return true
	}
	if frame.TaskRevision == nil || *frame.TaskRevision < 0 || *frame.TaskRevision > 1<<53-1 ||
		frame.ObservationSequence == nil || *frame.ObservationSequence < 1 || *frame.ObservationSequence > 1<<53-1 {
		return false
	}
	switch frame.Type {
	case "agent_status":
		return validCloudDSHJSONStringField(fields, "status") && (frame.Status == "idle" || frame.Status == "running")
	case "agent_activity":
		return validCloudDSHJSONStringField(fields, "phase") && validCloudDSHActivityPhase(frame.Phase) &&
			validCloudDSHJSONStringField(fields, "state") && validCloudDSHActivityState(frame.State) &&
			validCloudDSHJSONStringField(fields, "activity_id") && cloudDSHID.MatchString(frame.ActivityID)
	case "agent_heartbeat":
		if !validCloudDSHJSONStringField(fields, "phase") || !validCloudDSHJSONStringField(fields, "activity_id") {
			return false
		}
		return frame.Phase == "" && frame.ActivityID == "" ||
			validCloudDSHActivityPhase(frame.Phase) && cloudDSHID.MatchString(frame.ActivityID)
	case "agent_request_timeout":
		return validCloudDSHAgentRequestTimeoutFrame(frame, fields)
	default:
		return false
	}
}

func validCloudDSHAgentRequestTimeoutFrame(frame cloudDSHFrame, fields map[string]json.RawMessage) bool {
	if !validCloudDSHJSONStringField(fields, "phase") || !validCloudDSHJSONStringField(fields, "request_kind") ||
		!validCloudDSHJSONStringField(fields, "activity_id") || !validCloudDSHJSONStringField(fields, "request_digest") ||
		!cloudDSHID.MatchString(frame.ActivityID) {
		return false
	}
	if _, ok := cloudDSHDigestBytes(frame.RequestDigest); !ok {
		return false
	}
	switch frame.RequestKind {
	case "tool_call":
		return frame.Phase == "tool"
	case "child_create", "child_settle":
		return frame.Phase == "subagent"
	case "checkpoint_write", "checkpoint_read":
		return frame.Phase == "checkpoint"
	default:
		return false
	}
}

func validCloudDSHJSONStringField(fields map[string]json.RawMessage, name string) bool {
	raw, exists := fields[name]
	if !exists {
		return false
	}
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '"'
}

func validCloudDSHActivityPhase(phase string) bool {
	return phase == "model" || phase == "tool" || phase == "subagent" || phase == "checkpoint"
}

func validCloudDSHActivityState(state string) bool {
	return state == "started" || state == "waiting" || state == "completed" || state == "failed" || state == "cancelled"
}

// Reject duplicate keys at every depth before either side interprets a frame.
func uniqueCloudDSHJSON(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var walk func(int) bool
	walk = func(depth int) bool {
		if depth > 64 {
			return false
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delimiter, ok := token.(json.Delim)
		if !ok {
			return true
		}
		switch delimiter {
		case '{':
			seen := make(map[string]struct{})
			for decoder.More() {
				key, err := decoder.Token()
				name, ok := key.(string)
				if err != nil || !ok {
					return false
				}
				if _, exists := seen[name]; exists {
					return false
				}
				seen[name] = struct{}{}
				if !walk(depth + 1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			for decoder.More() {
				if !walk(depth + 1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim(']')
		default:
			return false
		}
	}
	return walk(0) && decoder.Decode(new(any)) == io.EOF
}

func cloudDSHDigest(data []byte, encoded string) bool {
	want, ok := cloudDSHDigestBytes(encoded)
	if !ok {
		return false
	}
	sum := sha256.Sum256(data)
	return subtle.ConstantTimeCompare(sum[:], want) == 1
}

func cloudDSHDigestBytes(encoded string) ([]byte, bool) {
	want, err := hex.DecodeString(encoded)
	return want, err == nil && len(encoded) == 64 && len(want) == sha256.Size && encoded == strings.ToLower(encoded)
}

func cloudDSHModelBudgetRequestDigest(raw []byte) (string, bool) {
	if len(raw) == 0 || len(raw) > cloudDSHMaxFrame || !utf8.Valid(raw) || !uniqueCloudDSHJSON(raw) {
		return "", false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return "", false
	}
	subset := make(map[string]json.RawMessage, 4)
	for _, key := range []string{"provider", "model", "messages", "tools"} {
		value, ok := fields[key]
		if !ok {
			return "", false
		}
		subset[key] = value
	}
	encoded, err := json.Marshal(subset)
	if err != nil {
		return "", false
	}
	canonical, ok := cloudDSHCanonicalJSONStringify(encoded)
	if !ok {
		return "", false
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), true
}

func cloudDSHCanonicalJSONStringify(raw []byte) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, false
	}
	var output bytes.Buffer
	if !appendCloudDSHCanonicalJSON(&output, value) {
		return nil, false
	}
	return output.Bytes(), true
}

func appendCloudDSHCanonicalJSON(output *bytes.Buffer, value any) bool {
	switch typed := value.(type) {
	case nil:
		output.WriteString("null")
	case bool:
		output.WriteString(strconv.FormatBool(typed))
	case string:
		appendCloudDSHJSONString(output, typed)
	case json.Number:
		encoded, ok := cloudDSHCanonicalJSNumber(typed)
		if !ok {
			return false
		}
		output.WriteString(encoded)
	case []any:
		output.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				output.WriteByte(',')
			}
			if !appendCloudDSHCanonicalJSON(output, item) {
				return false
			}
		}
		output.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(left, right int) bool {
			return cloudDSHJSONStringifyKeyLess(keys[left], keys[right])
		})
		output.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				output.WriteByte(',')
			}
			appendCloudDSHJSONString(output, key)
			output.WriteByte(':')
			if !appendCloudDSHCanonicalJSON(output, typed[key]) {
				return false
			}
		}
		output.WriteByte('}')
	default:
		return false
	}
	return true
}

func cloudDSHJSONStringifyKeyLess(left, right string) bool {
	leftUnits, rightUnits := utf16.Encode([]rune(left)), utf16.Encode([]rune(right))
	for index := 0; index < len(leftUnits) && index < len(rightUnits); index++ {
		if leftUnits[index] != rightUnits[index] {
			return leftUnits[index] < rightUnits[index]
		}
	}
	return len(leftUnits) < len(rightUnits)
}

func appendCloudDSHJSONString(output *bytes.Buffer, value string) {
	const hex = "0123456789abcdef"
	output.WriteByte('"')
	for _, char := range value {
		switch char {
		case '"', '\\':
			output.WriteByte('\\')
			output.WriteRune(char)
		case '\b':
			output.WriteString("\\b")
		case '\f':
			output.WriteString("\\f")
		case '\n':
			output.WriteString("\\n")
		case '\r':
			output.WriteString("\\r")
		case '\t':
			output.WriteString("\\t")
		default:
			if char < 0x20 {
				output.WriteString("\\u00")
				output.WriteByte(hex[byte(char)>>4])
				output.WriteByte(hex[byte(char)&0x0f])
			} else {
				output.WriteRune(char)
			}
		}
	}
	output.WriteByte('"')
}

func cloudDSHCanonicalJSNumber(value json.Number) (string, bool) {
	number, err := strconv.ParseFloat(value.String(), 64)
	if err != nil || math.IsInf(number, 0) || math.IsNaN(number) {
		return "", false
	}
	if number == 0 {
		return "0", true
	}
	sign := ""
	if number < 0 {
		sign = "-"
		number = -number
	}
	scientific := strconv.FormatFloat(number, 'e', -1, 64)
	parts := strings.SplitN(scientific, "e", 2)
	if len(parts) != 2 {
		return "", false
	}
	exponent, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", false
	}
	digits := strings.ReplaceAll(parts[0], ".", "")
	if number >= 1e-6 && number < 1e21 {
		decimal := exponent + 1
		if decimal >= len(digits) {
			return sign + digits + strings.Repeat("0", decimal-len(digits)), true
		}
		if decimal > 0 {
			return sign + digits[:decimal] + "." + digits[decimal:], true
		}
		return sign + "0." + strings.Repeat("0", -decimal) + digits, true
	}
	coefficient := parts[0]
	if exponent >= 0 {
		return sign + coefficient + "e+" + strconv.Itoa(exponent), true
	}
	return sign + coefficient + "e" + strconv.Itoa(exponent), true
}

func cloudDSHToolPayload(definitions []app.AgentToolDefinition) []map[string]any {
	tools := make([]map[string]any, 0, len(definitions))
	for _, definition := range definitions {
		tool := map[string]any{
			"name": definition.Name, "description": definition.Description, "parameters": definition.Parameters,
		}
		if definition.WaitCapable {
			tool["wait_capable"] = true
		}
		tools = append(tools, tool)
	}
	return tools
}

func validCloudDSHToolDefinitions(definitions []app.AgentToolDefinition) bool {
	if len(definitions) > 64 {
		return false
	}
	seen := make(map[string]struct{}, len(definitions))
	for _, definition := range definitions {
		if !cloudDSHID.MatchString(definition.Name) || !utf8.ValidString(definition.Description) ||
			strings.TrimSpace(definition.Description) == "" || len(definition.Description) > 2048 ||
			len(definition.Parameters) == 0 || len(definition.Parameters) > 64<<10 || !uniqueCloudDSHJSON(definition.Parameters) {
			return false
		}
		if definition.WaitCapable != (definition.Name == app.CloudDSHTaskWaitToolName) {
			return false
		}
		var schema struct {
			Type                 string                     `json:"type"`
			Properties           map[string]json.RawMessage `json:"properties"`
			AdditionalProperties *bool                      `json:"additionalProperties"`
		}
		if json.Unmarshal(definition.Parameters, &schema) != nil || schema.Type != "object" ||
			schema.Properties == nil ||
			schema.AdditionalProperties == nil || *schema.AdditionalProperties {
			return false
		}
		if _, exists := seen[definition.Name]; exists {
			return false
		}
		seen[definition.Name] = struct{}{}
	}
	return true
}

func validCloudDSHModelRequest(raw []byte, modelID string, definitions []app.AgentToolDefinition) bool {
	return cloudDSHModelRequestInvalidReason(raw, modelID, definitions) == ""
}

// cloudDSHModelRequestInvalidReason reports why a runtime model request fails
// validation, or "" when it is valid. The reason names only the structural
// check that failed; it never carries request content, tool arguments, or
// message text.
func cloudDSHModelRequestInvalidReason(raw []byte, modelID string, definitions []app.AgentToolDefinition) string {
	type modelTool struct {
		Name         string          `json:"name"`
		Description  string          `json:"description"`
		Parameters   json.RawMessage `json:"parameters"`
		DeferLoading bool            `json:"deferLoading"`
	}
	type modelBlock struct {
		Type       string          `json:"type"`
		Text       string          `json:"text"`
		ID         string          `json:"id"`
		Name       string          `json:"name"`
		Arguments  string          `json:"arguments"`
		Attachment json.RawMessage `json:"attachment"`
	}
	type modelMessage struct {
		ID         string          `json:"id"`
		Role       string          `json:"role"`
		Source     json.RawMessage `json:"source"`
		Content    []modelBlock    `json:"content"`
		ToolCallID string          `json:"toolCallId"`
		IsError    bool            `json:"isError"`
	}
	var request struct {
		Provider    string            `json:"provider"`
		Model       string            `json:"model"`
		Tools       []json.RawMessage `json:"tools"`
		Messages    []modelMessage    `json:"messages"`
		MaxTokens   *int              `json:"max_tokens"`
		Temperature *float64          `json:"temperature"`
	}
	if !validCloudDSHToolDefinitions(definitions) {
		return "definitions"
	}
	if !uniqueCloudDSHJSON(raw) {
		return "duplicate-json-keys"
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
		return "shape"
	}
	if request.Provider != "morde" || request.Model != modelID {
		return "provider-or-model"
	}
	if request.Tools == nil || len(request.Tools) != len(definitions) {
		return "tool-count"
	}
	if len(request.Messages) == 0 {
		return "messages"
	}
	expectedTools := make(map[string]app.AgentToolDefinition, len(definitions))
	for _, definition := range definitions {
		expectedTools[definition.Name] = definition
	}
	allowed := make(map[string]struct{}, len(definitions))
	imageCount, imageBytes := 0, 0
	for _, rawTool := range request.Tools {
		var fields map[string]json.RawMessage
		if json.Unmarshal(rawTool, &fields) != nil || (len(fields) != 3 && len(fields) != 4) {
			return "tool-fields"
		}
		for key := range fields {
			if key != "name" && key != "description" && key != "parameters" && key != "deferLoading" {
				return "tool-field"
			}
		}
		for _, key := range []string{"name", "description", "parameters"} {
			if _, ok := fields[key]; !ok {
				return "tool-missing-field"
			}
		}
		if _, ok := fields["deferLoading"]; ok {
			var deferred bool
			if json.Unmarshal(fields["deferLoading"], &deferred) != nil || deferred {
				return "tool-deferred"
			}
		}
		var offered modelTool
		if json.Unmarshal(rawTool, &offered) != nil || offered.DeferLoading {
			return "tool-shape"
		}
		definition, ok := expectedTools[offered.Name]
		if !ok {
			return "tool-unknown"
		}
		if offered.Description != definition.Description {
			return "tool-description"
		}
		if _, duplicate := allowed[offered.Name]; duplicate {
			return "tool-duplicate"
		}
		parameters, ok := canonicalCloudDSHJSON(offered.Parameters)
		if !ok {
			return "tool-parameters"
		}
		want, ok := canonicalCloudDSHJSON(definition.Parameters)
		if !ok || !bytes.Equal(parameters, want) {
			return "tool-parameters-mismatch"
		}
		allowed[offered.Name] = struct{}{}
	}
	for _, message := range request.Messages {
		if message.Role != "system" && message.Role != "developer" && message.Role != "user" && message.Role != "assistant" && message.Role != "tool" {
			return "message-role"
		}
		if message.Role == "tool" {
			if message.ToolCallID == "" || !cloudDSHID.MatchString(message.ToolCallID) {
				return "message-tool-call-id"
			}
		} else if message.ToolCallID != "" || message.IsError {
			return "message-tool-call"
		}
		for _, block := range message.Content {
			switch block.Type {
			case "text":
			case "reasoning":
				if message.Role != "assistant" || !utf8.ValidString(block.Text) || len(block.Text) > cloudDSHMaxText {
					return "reasoning-block"
				}
			case "tool-call":
				if message.Role != "assistant" || !cloudDSHID.MatchString(block.ID) {
					return "tool-call-block"
				}
				if _, ok := allowed[block.Name]; !ok || !validCloudDSHJSONObject([]byte(block.Arguments)) {
					return "tool-call-block"
				}
			case "image":
				if message.Role != "tool" || message.ToolCallID == "" || len(block.Attachment) == 0 {
					return "image-block"
				}
				_, data, err := decodeCloudDSHImageAttachment(block.Attachment)
				if err != nil {
					return "image-attachment"
				}
				imageCount++
				imageBytes += len(data)
				if imageCount > cloudDSHMaxModelImageCount || imageBytes > cloudDSHMaxModelImageBytes {
					return "image-limit"
				}
			default:
				return "block-type"
			}
		}
	}
	return ""
}

func canonicalCloudDSHJSON(raw []byte) ([]byte, bool) {
	if !uniqueCloudDSHJSON(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, false
	}
	encoded, err := json.Marshal(value)
	return encoded, err == nil
}

func validCloudDSHJSONObject(raw []byte) bool {
	if len(raw) == 0 || len(raw) > 64<<10 || !uniqueCloudDSHJSON(raw) {
		return false
	}
	var value map[string]json.RawMessage
	return json.Unmarshal(raw, &value) == nil && value != nil
}

func cloudDSHModelResponseFailureDiagnostic(response app.ModelResponse, definitions []app.AgentToolDefinition) app.AgentModelFailureDiagnostic {
	if !app.ValidDSHModelResponse(response) && !app.ValidTaskModelTextTruncation(response) && !app.ValidTaskModelOutputLimitContinuation(response) {
		reasonCode := "response_shape_invalid"
		toolName := ""
		toolCallID := ""
		if len(response.ToolCalls) > 0 {
			reasonCode = "tool_call_metadata_invalid"
			toolName = cloudDSHSafeDiagnosticToolName(response.ToolCalls[0].Name)
			toolCallID = safeCloudDSHDiagnosticCallID(response.ToolCalls[0].CallID)
		}
		return app.AgentModelFailureDiagnostic{Stage: "model_response_validation", Category: "invalid_response", ReasonCode: reasonCode,
			ToolName: toolName, ToolCallID: toolCallID}
	}
	if len(response.ToolCalls) == 0 {
		return app.AgentModelFailureDiagnostic{}
	}
	if len(definitions) == 0 {
		return app.AgentModelFailureDiagnostic{Stage: "model_response_validation", Category: "unauthorized_tool", ReasonCode: "task_has_no_authorized_tools",
			ToolName: cloudDSHSafeDiagnosticToolName(response.ToolCalls[0].Name), ToolCallID: safeCloudDSHDiagnosticCallID(response.ToolCalls[0].CallID)}
	}
	for _, call := range response.ToolCalls {
		if !cloudDSHToolAllowed(definitions, call.Name) {
			return app.AgentModelFailureDiagnostic{Stage: "model_response_validation", Category: "unauthorized_tool", ReasonCode: "tool_not_in_task_allowlist",
				ToolName: cloudDSHSafeDiagnosticToolName(call.Name), ToolCallID: safeCloudDSHDiagnosticCallID(call.CallID)}
		}
		if !validCloudDSHJSONObject([]byte(call.Arguments)) {
			return app.AgentModelFailureDiagnostic{Stage: "model_response_validation", Category: "invalid_response", ReasonCode: "tool_arguments_not_object",
				ToolName: cloudDSHSafeDiagnosticToolName(call.Name), ToolCallID: safeCloudDSHDiagnosticCallID(call.CallID)}
		}
	}
	return app.AgentModelFailureDiagnostic{}
}

func cloudDSHSafeDiagnosticToolName(value string) string {
	if len(value) <= 64 && cloudDSHID.MatchString(value) {
		return value
	}
	return ""
}

func safeCloudDSHDiagnosticCallID(value string) string {
	if app.ValidDSHModelToolCallID(value) {
		return value
	}
	return ""
}

func cloudDSHToolAllowed(definitions []app.AgentToolDefinition, name string) bool {
	for _, definition := range definitions {
		if definition.Name == name {
			return true
		}
	}
	return false
}

func writeCloudDSHFrame(ctx context.Context, target io.WriteCloser, frame any) error {
	if writer, ok := target.(interface {
		writeFrame(context.Context, any) error
	}); ok {
		return writer.writeFrame(ctx, frame)
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(frame); err != nil || buffer.Len() > cloudDSHMaxFrame {
		return errors.New("dsh output frame is invalid")
	}
	encoded := buffer.Bytes()
	done := make(chan error, 1)
	go func() {
		for len(encoded) > 0 {
			n, err := target.Write(encoded)
			if err != nil {
				done <- err
				return
			}
			if n < 1 || n > len(encoded) {
				done <- io.ErrShortWrite
				return
			}
			encoded = encoded[n:]
		}
		done <- nil
	}()
	select {
	case <-ctx.Done():
		_ = target.Close()
		return context.Cause(ctx)
	case err := <-done:
		if err != nil {
			return fmt.Errorf("dsh output connection failed: %w", err)
		}
		return nil
	}
}

func writeCloudDSHToolResult(ctx context.Context, target io.WriteCloser, result map[string]any) error {
	err := writeCloudDSHFrame(ctx, target, result)
	if errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed) {
		return fmt.Errorf("%w: %w", errCloudDSHConnectionInterrupted, err)
	}
	return err
}

func writeCloudDSHModel(ctx context.Context, target io.WriteCloser, id string, identity cloudDSHIdentity, response app.ModelResponse) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	knownTextTruncation := app.ValidTaskModelTextTruncation(response)
	knownOutputLimit := app.ValidTaskModelOutputLimitContinuation(response)
	if response.Usage.InputTokens < 0 || response.Usage.OutputTokens < 0 ||
		response.Usage.InputTokens > 1<<53-1 || response.Usage.OutputTokens > 1<<53-1 ||
		(len(response.ToolCalls) == 0 && response.StopReason != "stop" && !knownTextTruncation && !knownOutputLimit) ||
		(len(response.ToolCalls) > 0 && response.StopReason != "tool_calls") ||
		(knownTextTruncation || knownOutputLimit) && (len(response.ToolCalls) != 0 || response.Reasoning != "" || !cloudDSHID.MatchString(id)) {
		return errors.New("dsh model usage is invalid")
	}
	chunks := make([]any, 0, 7+len(response.ToolCalls))
	blockIndex := 0
	var err error
	chunks, blockIndex, err = appendCloudDSHModelContent(chunks, blockIndex, "reasoning", response.Reasoning)
	if err != nil {
		return err
	}
	if response.ReasoningSummary != "" {
		chunks, blockIndex, err = appendCloudDSHModelContent(chunks, blockIndex, "reasoning",
			app.TaskAgentActivityReasoningSummaryMarker+response.ReasoningSummary)
		if err != nil {
			return err
		}
	}
	chunks, blockIndex, err = appendCloudDSHModelContent(chunks, blockIndex, "text", response.Text)
	if err != nil {
		return err
	}
	for index, call := range response.ToolCalls {
		chunks = append(chunks, map[string]any{"type": "tool-call-delta", "index": blockIndex + index,
			"id": call.CallID, "name": call.Name, "argumentsDelta": call.Arguments})
	}
	finishReason := "stop"
	if knownTextTruncation || knownOutputLimit {
		finishReason = "max-tokens"
	} else if len(response.ToolCalls) > 0 {
		finishReason = "tool-calls"
	}
	finishChunk := map[string]any{"type": "finish", "reason": map[string]any{"kind": finishReason}}
	if knownTextTruncation {
		finishChunk["replayState"] = map[string]any{"response": map[string]any{
			"morde_task_text_truncated": true, "morde_task_call_id": id,
		}}
	}
	if knownOutputLimit {
		kind := "morde_task_empty_output_limit"
		if response.TruncatedToolCall {
			kind = "morde_task_tool_truncated"
		}
		finishChunk["replayState"] = map[string]any{"response": map[string]any{kind: true, "morde_task_call_id": id}}
	}
	if len(response.ToolCalls) > 0 {
		messageID := response.ToolCalls[0].CurrentTaskTurnMessageID
		if messageID != "" {
			if !domain.ValidMessageID(messageID) {
				return errors.New("dsh model response source identity is invalid")
			}
			for _, call := range response.ToolCalls[1:] {
				if call.CurrentTaskTurnMessageID != messageID {
					return errors.New("dsh model response source identities do not match")
				}
			}
			finishChunk["replayState"] = map[string]any{"response": map[string]any{"morde_task_turn_message_id": messageID}}
		}
	}
	chunks = append(chunks,
		map[string]any{"type": "usage", "usage": map[string]any{"inputTokens": response.Usage.InputTokens, "outputTokens": response.Usage.OutputTokens}},
		finishChunk,
	)
	frame := func(kind string) map[string]any {
		return map[string]any{"type": kind, "task_id": identity.TaskID, "owner_id": identity.OwnerID,
			"agent_id": identity.AgentID, "session_id": identity.SessionID, "generation": identity.Generation,
			"authorization_version": identity.AuthorizationVersion, "id": id}
	}
	// Validate every encoded frame before writing any of them. In particular,
	// block-end repeats the final block contents, so checking only delta sizes
	// would allow JSON escaping to produce an oversized IPC line after a visible
	// prefix had already been delivered.
	for index, chunk := range chunks {
		message := frame("model_chunk")
		message["index"] = index
		message["chunk"] = chunk
		if !cloudDSHModelFrameWithinLimit(message) {
			return errors.New("dsh model response frame exceeds the size limit")
		}
	}
	message := frame("model_end")
	message["ok"] = true
	if !cloudDSHModelFrameWithinLimit(message) {
		return errors.New("dsh model response end frame exceeds the size limit")
	}
	for index, chunk := range chunks {
		message := frame("model_chunk")
		message["index"] = index
		message["chunk"] = chunk
		if err := writeCloudDSHFrame(ctx, target, message); err != nil {
			return err
		}
	}
	message = frame("model_end")
	message["ok"] = true
	return writeCloudDSHFrame(ctx, target, message)
}

func appendCloudDSHModelContent(chunks []any, firstBlockIndex int, blockType, content string) ([]any, int, error) {
	if content == "" {
		return chunks, firstBlockIndex, nil
	}
	if !utf8.ValidString(content) || len(content) > cloudDSHMaxModelResponseContentBytes {
		return nil, firstBlockIndex, errors.New("dsh model response content is invalid or too large")
	}
	blockTexts, err := splitCloudDSHUTF8(content, cloudDSHMaxModelResponseBlockBytes)
	if err != nil {
		return nil, firstBlockIndex, err
	}
	deltaType := "text-delta"
	if blockType == "reasoning" {
		deltaType = "reasoning-delta"
	}
	for _, blockText := range blockTexts {
		blockIndex := firstBlockIndex
		firstBlockIndex++
		chunks = append(chunks, map[string]any{"type": "block-start", "index": blockIndex, "blockType": blockType})
		deltas, err := splitCloudDSHUTF8(blockText, app.MaxAssistantMessageBytes)
		if err != nil {
			return nil, firstBlockIndex, err
		}
		for _, delta := range deltas {
			chunks = append(chunks, map[string]any{"type": deltaType, "index": blockIndex, "text": delta})
		}
		chunks = append(chunks, map[string]any{"type": "block-end", "index": blockIndex,
			"block": map[string]any{"type": blockType, "text": blockText}})
	}
	return chunks, firstBlockIndex, nil
}

// splitCloudDSHUTF8 splits valid UTF-8 text at rune boundaries. Each returned
// string is at most maxBytes, so byte-based protocol and persistence limits
// remain deterministic for multi-byte text.
func splitCloudDSHUTF8(content string, maxBytes int) ([]string, error) {
	if maxBytes < 1 || !utf8.ValidString(content) {
		return nil, errors.New("dsh model response text is invalid")
	}
	parts := make([]string, 0, (len(content)+maxBytes-1)/maxBytes)
	for len(content) > 0 {
		end := len(content)
		if end > maxBytes {
			end = maxBytes
			for end > 0 && !utf8.RuneStart(content[end]) {
				end--
			}
		}
		if end == 0 {
			return nil, errors.New("dsh model response text cannot be split safely")
		}
		parts = append(parts, content[:end])
		content = content[end:]
	}
	return parts, nil
}

func cloudDSHModelFrameWithinLimit(frame any) bool {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(frame) == nil && buffer.Len() <= cloudDSHMaxFrame
}

func writeCloudDSHModelFailure(ctx context.Context, target io.WriteCloser, id string, identity cloudDSHIdentity) error {
	return writeCloudDSHModelRequestFailure(ctx, target, id, identity, "CONTEXT_WINDOW_EXCEEDED")
}

func writeCloudDSHModelRequestFailure(ctx context.Context, target io.WriteCloser, id string, identity cloudDSHIdentity, failureCode string) error {
	if id == "" || !cloudDSHIdentityValid(identity) {
		return errors.New("dsh model failure identity is invalid")
	}
	validFailureCode := failureCode == "CONTEXT_WINDOW_EXCEEDED"
	for _, candidate := range []string{"MODEL_PROVIDER_RATE_LIMITED", "MODEL_PROVIDER_QUOTA_EXHAUSTED", "MODEL_BUDGET_EXHAUSTED",
		"MODEL_TASK_BUDGET_EXHAUSTED", "MODEL_PROVIDER_REJECTED", "MODEL_UNAVAILABLE", "MODEL_AUTHORIZATION_FAILED",
		"MODEL_PROVIDER_UNAVAILABLE", "MODEL_REQUEST_TIMEOUT", "MODEL_TRANSPORT_FAILURE", "MODEL_INVALID_RESPONSE",
		"MODEL_USAGE_UNKNOWN", "MODEL_PROVIDER_ERROR", "MODEL_REQUEST_FAILED"} {
		validFailureCode = validFailureCode || failureCode == candidate
	}
	if !validFailureCode {
		return errors.New("dsh model failure code is invalid")
	}
	return writeCloudDSHFrame(ctx, target, map[string]any{
		"type": "model_end", "task_id": identity.TaskID, "owner_id": identity.OwnerID,
		"agent_id": identity.AgentID, "session_id": identity.SessionID, "generation": identity.Generation,
		"authorization_version": identity.AuthorizationVersion, "id": id, "ok": false,
		"failure_code": failureCode,
	})
}

var _ TaskExecutor = (*CloudDSHExecutor)(nil)
