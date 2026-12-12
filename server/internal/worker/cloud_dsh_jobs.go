package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"go.opentelemetry.io/otel/trace"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

const cloudDSHJobOutputMaxBytes = 32 << 10
const cloudDSHChildResultMaxBytes = 24 << 10
const cloudDSHConsultModeMarker = "morde_consult_readonly_v1"

const cloudDSHChildResultContract = `For each delegated child, ask it to finish with one compact JSON object: {"version":1,"outcome":"complete|partial|failed|cancelled|unknown","conclusion":"...","artifacts":[{"id":"a...","label":"..."}],"verification_evidence":[{"id":"...","label":"..."}],"gaps":[],"truncated":false,"sources_complete":true}. Within authorized scope, diagnose failing checks, repair, and re-run required verification before returning; never mutate the task plan or send routine progress, and wake the parent only on completion, unrecoverable failure, or a needed decision. Keep long content out of the result; cite artifact/evidence IDs only. Use partial plus explicit gaps when any required source or check is missing. The sources_complete field is the child's coverage claim, not proof that a reference exists or the conclusion is correct; the parent must verify references and business claims before relying on them. The server adds the authorized Task, revision, child, parent, Step, and checkpoint identity. Do not include progress or reasoning in this final object.`

type cloudDSHPlanChildResultRecorder interface {
	NeedsVerifiedTaskPlanChildResult(context.Context, app.AgentInstanceFence, app.AgentChildSession) (bool, error)
	RecordVerifiedTaskPlanChildResult(context.Context, app.AgentInstanceFence, app.AgentChildSession, string) (bool, error)
}

func (e *CloudDSHExecutor) recordCloudDSHPlanChildResult(ctx context.Context, fence app.AgentInstanceFence,
	child app.AgentChildSession) (bool, error) {
	recorder, ok := e.options.Children.(cloudDSHPlanChildResultRecorder)
	if !ok || child.Step.Status != task.StepSucceeded || child.ParentSessionID != fence.AgentSessionID {
		return false, nil
	}
	needed, err := recorder.NeedsVerifiedTaskPlanChildResult(ctx, fence, child)
	if err != nil || !needed {
		return false, err
	}
	// Always reread the persisted encrypted checkpoint. In-memory history alone
	// is not evidence that the complete result can be recovered after restart.
	output, err := e.cloudDSHJobCompleteOutput(ctx, fence, child, nil)
	if err != nil {
		return false, err
	}
	recorded, err := recorder.RecordVerifiedTaskPlanChildResult(ctx, fence, child, output)
	if err != nil {
		return false, err
	}
	if !recorded {
		return false, errors.New("bound child result receipt was not recorded")
	}
	return true, nil
}

type cloudDSHJobCancelPending struct {
	session   *cloudDSHSessionState
	fence     app.AgentInstanceFence
	frame     cloudDSHFrame
	arguments []byte
	identity  cloudDSHIdentity
	jobID     string
	traceSpan trace.Span

	modelEvidence *app.TaskToolModelReference
}

type cloudDSHChildMessagePending struct {
	session       *cloudDSHSessionState
	fence         app.AgentInstanceFence
	frame         cloudDSHFrame
	identity      cloudDSHIdentity
	request       cloudDSHAgentRequest
	call          app.ModelToolCall
	messageID     string
	operationKey  string
	contentSHA256 []byte
	traceSpan     trace.Span
}

type cloudDSHChildMessageReceipt struct {
	Sequence int64
	From     int64
	Through  int64
	Digest   []byte
}

type cloudDSHChildMessageArguments struct {
	JobID   string `json:"job_id"`
	Message string `json:"message"`
}

type cloudDSHJobView struct {
	JobID        string `json:"job_id"`
	Status       string `json:"status"`
	Title        string `json:"title"`
	Summary      string `json:"summary"`
	OutputCursor int64  `json:"output_cursor"`
}

func cloudDSHChildToolDefinitions(parent []app.AgentToolDefinition, names []string) ([]app.AgentToolDefinition, error) {
	if !validCloudDSHStoredToolNames(names) {
		return nil, errors.New("stored child tool names are invalid")
	}
	byName := make(map[string]app.AgentToolDefinition, len(parent))
	for _, definition := range parent {
		if definition.Name == cloudDSHDelegateToolName || definition.Name == cloudDSHConsultModeMarker || cloudDSHJobTool(definition.Name) ||
			definition.Name == cloudDSHResultEvidenceToolName || definition.Name == "ask_user" ||
			definition.Name == app.CloudDSHPlanVerificationToolName || cloudDSHPlanMutationTool(definition.Name) {
			continue
		}
		byName[definition.Name] = definition
	}
	definitions := make([]app.AgentToolDefinition, 0, len(names))
	for _, name := range names {
		definition, ok := byName[name]
		if !ok {
			return nil, errors.New("stored child tool exceeds the parent allowlist")
		}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

// cloudDSHStoredChildAllowedTools keeps consult mode durable without changing
// the child-session Store contract. The marker is private metadata in the
// persisted allowlist and must be removed before rebuilding child tools.
func cloudDSHStoredChildAllowedTools(names []string, consult bool) []string {
	stored := append([]string(nil), names...)
	if consult {
		stored = append(stored, cloudDSHConsultModeMarker)
	}
	sort.Strings(stored)
	return stored
}

func cloudDSHChildToolSelectionFromStored(names []string) ([]string, bool, error) {
	if !validCloudDSHStoredToolNames(names) {
		return nil, false, errors.New("stored child tool names are invalid")
	}
	selected := make([]string, 0, len(names))
	consult := false
	for _, name := range names {
		if name == cloudDSHConsultModeMarker {
			consult = true
			continue
		}
		selected = append(selected, name)
	}
	return selected, consult, nil
}

func cloudDSHRestoreChildSessionTools(parent []app.AgentToolDefinition, storedNames []string, canDelegate bool) ([]app.AgentToolDefinition, bool, error) {
	toolNames, consult, err := cloudDSHChildToolSelectionFromStored(storedNames)
	if err != nil {
		return nil, false, err
	}
	definitions, err := cloudDSHChildToolDefinitions(parent, toolNames)
	if err != nil {
		return nil, false, err
	}
	if consult {
		for _, definition := range definitions {
			if !cloudDSHConsultToolAllowed(definition) {
				return nil, false, errors.New("stored consult child exceeds the read-only allowlist")
			}
		}
	}
	canDelegate = !consult && canDelegate && len(definitions) > 0
	definitions, err = cloudDSHChildDelegationTools(definitions, canDelegate)
	if err != nil {
		return nil, false, err
	}
	return cloudDSHAddPlanSelectorsToDelegate(definitions), canDelegate, nil
}

func cloudDSHChildDelegationTools(definitions []app.AgentToolDefinition, canDelegate bool) ([]app.AgentToolDefinition, error) {
	tools := append([]app.AgentToolDefinition(nil), definitions...)
	if canDelegate {
		tools = append(tools, cloudDSHJobTools()...)
		delegate := cloudDSHDelegateTool(definitions)
		delegate.Description += " " + cloudDSHChildResultContract
		tools = append(tools, delegate)
	}
	if !validCloudDSHToolDefinitions(tools) {
		return nil, errors.New("dsh child delegation tools exceed the allowed limit")
	}
	return tools, nil
}

func validCloudDSHStoredToolNames(names []string) bool {
	if len(names) > 64 {
		return false
	}
	previous := ""
	for _, name := range names {
		if !cloudDSHID.MatchString(name) || name <= previous {
			return false
		}
		previous = name
	}
	return true
}

func (e *CloudDSHExecutor) cloudDSHJobCancelRequested(ctx context.Context, fence app.AgentInstanceFence, state *cloudDSHSessionState) (bool, error) {
	if state == nil || !state.background {
		return false, nil
	}
	child, err := e.options.Children.Get(ctx, fence, state.parentSessionID, state.identity.SessionID)
	if err != nil || !child.Background || child.ParentSessionID != state.parentSessionID || child.SessionID != state.identity.SessionID {
		return false, errors.New("background job authorization changed")
	}
	return child.CancelRequested, nil
}

func cloudDSHJobStatus(child app.AgentChildSession) string {
	switch child.Step.Status {
	case task.StepRunning:
		if child.CancelRequested {
			return "cancelling"
		}
		return "running"
	case task.StepSucceeded:
		return "succeeded"
	case task.StepFailed:
		if child.CancelRequested {
			return "cancelled"
		}
		return "failed"
	case task.StepUnknown:
		return "unknown"
	case task.StepQueued:
		return "queued"
	case task.StepWaitingUser:
		return "waiting_user"
	default:
		return "unknown"
	}
}

func cloudDSHJobResult(child app.AgentChildSession) string {
	result, _ := json.Marshal(cloudDSHJobResultEnvelope{JobID: child.SessionID, Status: cloudDSHJobStatus(child),
		TaskID: child.TaskID, TaskRevision: child.TaskRevision, ParentSessionID: child.ParentSessionID, StepID: child.Step.ID,
		CheckpointThrough: child.CheckpointThrough, SourceIdentityBound: false, ResultAvailable: false,
		Gaps: []string{"committed_result_not_loaded"}})
	return string(result)
}

func cloudDSHJobStatusResult(child app.AgentChildSession, revisionCurrent bool) string {
	gap := "committed_result_not_loaded"
	if !revisionCurrent {
		gap = "child_task_revision_mismatch"
	}
	view := cloudDSHJobResultEnvelope{JobID: child.SessionID, Status: cloudDSHJobStatus(child),
		TaskID: child.TaskID, TaskRevision: child.TaskRevision, ParentSessionID: child.ParentSessionID, SessionID: child.SessionID,
		StepID: child.Step.ID, CheckpointThrough: child.CheckpointThrough, ResultBytes: child.ResultBytes,
		ResultAvailable: false, ResultSchemaValid: false, SourceIdentityBound: false,
		ChildReportedSourcesComplete: false, SourceReferencesResolved: false, NeedsParentVerification: revisionCurrent,
		TaskRevisionCurrent: &revisionCurrent, Gaps: []string{gap}}
	if len(child.CheckpointDigest) == sha256.Size {
		view.CheckpointSHA256 = hex.EncodeToString(child.CheckpointDigest)
	}
	if len(child.ResultSHA256) == sha256.Size {
		view.ResultSHA256 = hex.EncodeToString(child.ResultSHA256)
	}
	return marshalCloudDSHJobResult(view)
}

func cloudDSHJobChildMatchesIdentity(child app.AgentChildSession, fence app.AgentInstanceFence,
	actorSessionID, jobID string) bool {
	return child.TaskID == fence.TaskID && child.SessionID == jobID && child.ParentSessionID == actorSessionID
}

func cloudDSHJobTaskRevisionMatches(child app.AgentChildSession, currentTask task.Task) bool {
	return child.TaskRevision >= 0 && currentTask.CurrentRevision != nil && child.TaskRevision == *currentTask.CurrentRevision
}

type cloudDSHChildResultReference struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type cloudDSHChildResultDocument struct {
	Version              int                            `json:"version"`
	Outcome              string                         `json:"outcome"`
	Conclusion           string                         `json:"conclusion"`
	Artifacts            []cloudDSHChildResultReference `json:"artifacts"`
	VerificationEvidence []cloudDSHChildResultReference `json:"verification_evidence"`
	Gaps                 []string                       `json:"gaps"`
	Truncated            bool                           `json:"truncated"`
	SourcesComplete      bool                           `json:"sources_complete"`
}

type cloudDSHChildResultProjection struct {
	Outcome                      string                         `json:"outcome"`
	Conclusion                   string                         `json:"conclusion"`
	Artifacts                    []cloudDSHChildResultReference `json:"artifacts"`
	VerificationEvidence         []cloudDSHChildResultReference `json:"verification_evidence"`
	Gaps                         []string                       `json:"gaps"`
	ChildReportedSourcesComplete bool                           `json:"child_reported_sources_complete"`
}

type cloudDSHJobResultEnvelope struct {
	JobID                        string                         `json:"job_id"`
	Status                       string                         `json:"status"`
	FailureSummary               string                         `json:"failure_summary,omitempty"`
	TaskID                       string                         `json:"task_id"`
	TaskRevision                 int64                          `json:"task_revision"`
	ParentSessionID              string                         `json:"parent_session_id"`
	SessionID                    string                         `json:"session_id"`
	StepID                       string                         `json:"step_id"`
	CheckpointThrough            int64                          `json:"checkpoint_through"`
	CheckpointSHA256             string                         `json:"checkpoint_sha256,omitempty"`
	TaskRevisionCurrent          *bool                          `json:"task_revision_current,omitempty"`
	ResultBytes                  int64                          `json:"result_bytes"`
	ResultSHA256                 string                         `json:"result_sha256,omitempty"`
	ResultAvailable              bool                           `json:"result_available"`
	ResultSchemaValid            bool                           `json:"result_schema_valid"`
	BusinessClaimsVerified       bool                           `json:"business_claims_verified"`
	SourceIdentityBound          bool                           `json:"source_identity_bound"`
	ChildReportedSourcesComplete bool                           `json:"child_reported_sources_complete"`
	SourceReferencesResolved     bool                           `json:"source_references_resolved"`
	NeedsParentVerification      bool                           `json:"needs_parent_verification"`
	Truncated                    bool                           `json:"truncated"`
	Result                       *cloudDSHChildResultProjection `json:"result,omitempty"`
	Gaps                         []string                       `json:"gaps"`
}

func cloudDSHJobResultWithOutput(child app.AgentChildSession, completeOutput string, outputErr error, revisionCurrent bool) string {
	view := cloudDSHJobResultEnvelope{JobID: child.SessionID, Status: cloudDSHJobStatus(child), TaskID: child.TaskID,
		TaskRevision: child.TaskRevision, ParentSessionID: child.ParentSessionID, SessionID: child.SessionID,
		StepID: child.Step.ID, CheckpointThrough: child.CheckpointThrough, ResultBytes: child.ResultBytes,
		SourceIdentityBound: false, ChildReportedSourcesComplete: false, SourceReferencesResolved: false, NeedsParentVerification: true}
	view.TaskRevisionCurrent = &revisionCurrent
	if !revisionCurrent {
		view.Gaps = []string{"child_task_revision_mismatch"}
		return marshalCloudDSHJobResult(view)
	}
	if len(child.CheckpointDigest) == sha256.Size {
		view.CheckpointSHA256 = hex.EncodeToString(child.CheckpointDigest)
	}
	if len(child.ResultSHA256) == sha256.Size {
		view.ResultSHA256 = hex.EncodeToString(child.ResultSHA256)
	}
	if !cloudDSHID.MatchString(child.TaskID) || child.TaskRevision < 0 || !cloudDSHID.MatchString(child.SessionID) ||
		!cloudDSHID.MatchString(child.ParentSessionID) || !cloudDSHID.MatchString(child.Step.ID) ||
		child.CheckpointThrough < 0 || len(child.CheckpointDigest) != sha256.Size {
		view.Gaps = []string{"child_identity_or_checkpoint_unavailable"}
		return marshalCloudDSHJobResult(view)
	}
	view.FailureSummary = cloudDSHJobFailureSummary(child)
	if child.ResultBytes < 1 || child.ResultBytes > 1<<20 || len(child.ResultSHA256) != sha256.Size {
		view.Gaps = []string{"committed_result_reference_unavailable"}
		return marshalCloudDSHJobResult(view)
	}
	if outputErr != nil {
		view.Gaps = []string{"committed_checkpoint_unavailable_or_mismatched"}
		return marshalCloudDSHJobResult(view)
	}
	if int64(len(completeOutput)) != child.ResultBytes || !utf8.ValidString(completeOutput) {
		view.Truncated = len(completeOutput) > cloudDSHChildResultMaxBytes
		view.Gaps = []string{"committed_result_length_or_encoding_mismatch"}
		return marshalCloudDSHJobResult(view)
	}
	resultDigest := sha256.Sum256([]byte(completeOutput))
	if !bytes.Equal(resultDigest[:], child.ResultSHA256) ||
		!cloudDSHChildSummaryMatchesResult(completeOutput, child.Step.Summary, child.Step.SummaryTruncated) {
		view.Gaps = []string{"committed_result_digest_or_summary_mismatch"}
		return marshalCloudDSHJobResult(view)
	}
	view.SourceIdentityBound = true
	if len(completeOutput) > cloudDSHChildResultMaxBytes {
		view.Truncated = true
		view.Gaps = []string{"structured_result_exceeds_limit"}
		return marshalCloudDSHJobResult(view)
	}
	document, err := decodeCloudDSHChildResult(completeOutput)
	if err != nil {
		view.Truncated = err.Error() == "structured_result_over_limit"
		view.Gaps = []string{cloudDSHChildResultGap(err)}
		return marshalCloudDSHJobResult(view)
	}
	if err := validateCloudDSHChildResult(document, child); err != nil {
		view.Truncated = err.Error() == "structured_result_truncated" || err.Error() == "structured_result_over_limit"
		view.Gaps = []string{cloudDSHChildResultGap(err)}
		return marshalCloudDSHJobResult(view)
	}
	view.ResultAvailable = true
	view.ResultSchemaValid = true
	view.ChildReportedSourcesComplete = document.SourcesComplete
	view.SourceReferencesResolved = false
	view.NeedsParentVerification = true
	view.Truncated = document.Truncated
	view.Result = &cloudDSHChildResultProjection{Outcome: document.Outcome, Conclusion: document.Conclusion,
		Artifacts: document.Artifacts, VerificationEvidence: document.VerificationEvidence, Gaps: append([]string{}, document.Gaps...),
		ChildReportedSourcesComplete: document.SourcesComplete}
	view.Gaps = append([]string{}, document.Gaps...)
	return marshalCloudDSHJobResult(view)
}

// cloudDSHJobFailureSummary exposes only a bounded, server-approved failure
// category. The child may have failed before it could commit a structured
// result, so this lets its parent report the failure without treating it as a
// verified result or reading the child's process transcript.
func cloudDSHJobFailureSummary(child app.AgentChildSession) string {
	if child.Step.Status != task.StepFailed || child.CancelRequested || child.Step.SummaryTruncated ||
		!app.ValidAgentChildSummary(child.Step.Summary) {
		return ""
	}
	for _, code := range []string{"CONTEXT_WINDOW_EXCEEDED", "MODEL_PROVIDER_RATE_LIMITED", "MODEL_PROVIDER_QUOTA_EXHAUSTED",
		"MODEL_BUDGET_EXHAUSTED", "MODEL_TASK_BUDGET_EXHAUSTED", "MODEL_PROVIDER_REJECTED", "MODEL_UNAVAILABLE",
		"MODEL_AUTHORIZATION_FAILED", "MODEL_PROVIDER_UNAVAILABLE", "MODEL_REQUEST_TIMEOUT", "MODEL_TRANSPORT_FAILURE",
		"MODEL_INVALID_RESPONSE", "MODEL_USAGE_UNKNOWN", "MODEL_PROVIDER_ERROR", "MODEL_REQUEST_FAILED"} {
		summary := cloudDSHModelFailureSummary(code)
		if strings.Contains(child.Step.Summary, code) || strings.Contains(child.Step.Summary, summary) {
			return summary
		}
	}
	return ""
}

func marshalCloudDSHJobResult(view cloudDSHJobResultEnvelope) string {
	encoded, err := json.Marshal(view)
	if err != nil || len(encoded) > cloudDSHMaxText {
		view.Result = nil
		view.ResultAvailable = false
		view.ResultSchemaValid = false
		view.ChildReportedSourcesComplete = false
		view.SourceReferencesResolved = false
		view.NeedsParentVerification = true
		view.Truncated = true
		view.Gaps = []string{"structured_result_exceeds_return_limit"}
		encoded, _ = json.Marshal(view)
	}
	return string(encoded)
}

func decodeCloudDSHChildResult(raw string) (cloudDSHChildResultDocument, error) {
	var document cloudDSHChildResultDocument
	var fields map[string]json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > cloudDSHChildResultMaxBytes {
		return cloudDSHChildResultDocument{}, errors.New("structured_result_over_limit")
	}
	if len(raw) == 0 || !uniqueCloudDSHJSON([]byte(raw)) || json.Unmarshal([]byte(raw), &fields) != nil ||
		decoder.Decode(&document) != nil || decoder.Decode(new(any)) != io.EOF {
		return cloudDSHChildResultDocument{}, errors.New("structured_result_invalid")
	}
	for _, required := range []string{"version", "outcome",
		"conclusion", "artifacts", "verification_evidence", "gaps", "truncated", "sources_complete"} {
		value, ok := fields[required]
		if !ok || len(value) == 0 || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return cloudDSHChildResultDocument{}, errors.New("structured_result_invalid")
		}
	}
	return document, nil
}

func validateCloudDSHChildResult(document cloudDSHChildResultDocument, child app.AgentChildSession) error {
	if document.Version != 1 {
		return errors.New("structured_result_invalid")
	}
	if document.Truncated {
		return errors.New("structured_result_truncated")
	}
	if len(document.Conclusion) > 4096 || len(document.Artifacts) > 32 || len(document.VerificationEvidence) > 32 || len(document.Gaps) > 32 {
		return errors.New("structured_result_over_limit")
	}
	if !utf8.ValidString(document.Conclusion) || strings.TrimSpace(document.Conclusion) == "" {
		return errors.New("structured_result_invalid")
	}
	for _, reference := range document.Artifacts {
		if !validCloudDSHChildResultReference(reference) || !domain.ValidArtifactID(reference.ID) {
			return errors.New("structured_result_reference_invalid")
		}
	}
	for _, reference := range document.VerificationEvidence {
		if !validCloudDSHChildResultReference(reference) {
			return errors.New("structured_result_reference_invalid")
		}
	}
	for _, gap := range document.Gaps {
		if !utf8.ValidString(gap) || strings.TrimSpace(gap) == "" || len(gap) > 512 {
			return errors.New("structured_result_gap_invalid")
		}
	}
	if !cloudDSHChildResultOutcomeMatchesStatus(document.Outcome, child) ||
		(document.Outcome == "complete" && (!document.SourcesComplete || len(document.Gaps) != 0)) ||
		(document.Outcome != "complete" && len(document.Gaps) == 0) {
		return errors.New("structured_result_outcome_or_completeness_mismatch")
	}
	return nil
}

func validCloudDSHChildResultReference(reference cloudDSHChildResultReference) bool {
	return cloudDSHID.MatchString(reference.ID) && utf8.ValidString(reference.Label) &&
		strings.TrimSpace(reference.Label) == reference.Label && len(reference.Label) <= 256
}

func cloudDSHChildResultOutcomeMatchesStatus(outcome string, child app.AgentChildSession) bool {
	switch cloudDSHJobStatus(child) {
	case "succeeded":
		return outcome == "complete" || outcome == "partial"
	case "failed":
		return outcome == "failed" || outcome == "partial"
	case "cancelled":
		return outcome == "cancelled" || outcome == "partial"
	case "unknown":
		return outcome == "unknown" || outcome == "partial"
	default:
		return false
	}
}

func cloudDSHChildResultGap(err error) string {
	if err == nil {
		return "structured_result_unavailable"
	}
	switch err.Error() {
	case "structured_result_invalid":
		return "structured_result_invalid"
	case "structured_result_over_limit":
		return "structured_result_over_limit"
	case "structured_result_truncated":
		return "structured_result_truncated_or_over_limit"
	case "structured_result_reference_invalid":
		return "structured_result_reference_invalid"
	case "structured_result_gap_invalid":
		return "structured_result_gap_invalid"
	case "structured_result_outcome_or_completeness_mismatch":
		return "structured_result_outcome_or_completeness_mismatch"
	default:
		return "structured_result_unavailable"
	}
}

func (e *CloudDSHExecutor) executeCloudDSHJobRead(ctx context.Context, currentTask task.Task, fence app.AgentInstanceFence,
	frame cloudDSHFrame, states map[string]*cloudDSHSessionState) (app.AgentToolResult, error) {
	if frame.Name == cloudDSHJobListToolName {
		var arguments struct{}
		if err := decodeCloudDSHJobArguments(frame.Arguments, &arguments); err != nil {
			return app.AgentToolResult{}, err
		}
		children, err := e.options.Children.List(ctx, fence, frame.SessionID)
		if err != nil {
			return app.AgentToolResult{}, err
		}
		jobs := make([]cloudDSHJobView, 0, len(children))
		for _, child := range children {
			if child.Background {
				jobs = append(jobs, cloudDSHJobView{JobID: child.SessionID, Status: cloudDSHJobStatus(child),
					Title: child.Step.Title, Summary: child.Step.Summary, OutputCursor: child.CheckpointThrough})
			}
		}
		output, err := json.Marshal(jobs)
		if err != nil || len(output) > cloudDSHMaxText {
			return app.AgentToolResult{}, errors.New("background job list exceeds the result limit")
		}
		return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: string(output)}, nil
	}
	if frame.Name == cloudDSHJobGetToolName {
		var arguments struct {
			JobID string `json:"job_id"`
		}
		if err := decodeCloudDSHJobArguments(frame.Arguments, &arguments); err != nil || !cloudDSHID.MatchString(arguments.JobID) {
			return app.AgentToolResult{}, errors.New("background job identity is invalid")
		}
		child, err := e.options.Children.Get(ctx, fence, frame.SessionID, arguments.JobID)
		if err != nil || !child.Background || !cloudDSHJobChildMatchesIdentity(child, fence, frame.SessionID, arguments.JobID) {
			return app.AgentToolResult{}, errors.New("background job is unavailable")
		}
		revisionCurrent := cloudDSHJobTaskRevisionMatches(child, currentTask)
		if !revisionCurrent {
			return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: cloudDSHJobStatusResult(child, false)}, nil
		}
		if child.Step.Status != task.StepSucceeded && child.Step.Status != task.StepFailed && child.Step.Status != task.StepUnknown {
			return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: cloudDSHJobStatusResult(child, true)}, nil
		}
		completeOutput, outputErr := e.cloudDSHJobCompleteOutput(ctx, fence, child, states[child.SessionID])
		if outputErr == nil && child.Step.Status == task.StepSucceeded {
			if _, err := e.recordCloudDSHPlanChildResult(ctx, fence, child); err != nil {
				return app.AgentToolResult{}, errors.New("background job result could not be durably verified")
			}
		}
		return app.AgentToolResult{Status: app.AgentToolSucceeded,
			Output: cloudDSHJobResultWithOutput(child, completeOutput, outputErr, true)}, nil
	}
	if frame.Name != cloudDSHJobOutputToolName {
		return app.AgentToolResult{}, errors.New("unsupported background job read tool")
	}
	var arguments struct {
		JobID       string `json:"job_id"`
		AfterSeq    int64  `json:"after_seq"`
		AfterOffset int64  `json:"after_offset,omitempty"`
	}
	if err := decodeCloudDSHJobArguments(frame.Arguments, &arguments); err != nil || !cloudDSHID.MatchString(arguments.JobID) ||
		arguments.AfterSeq < -1 || arguments.AfterOffset < 0 || arguments.AfterOffset > cloudDSHJobOutputMaxBytes {
		return app.AgentToolResult{}, errors.New("background job output cursor is invalid")
	}
	child, err := e.options.Children.Get(ctx, fence, frame.SessionID, arguments.JobID)
	if err != nil || !cloudDSHJobChildMatchesIdentity(child, fence, frame.SessionID, arguments.JobID) ||
		(!child.Background && child.Step.Status == task.StepRunning) ||
		!cloudDSHJobTaskRevisionMatches(child, currentTask) || arguments.AfterSeq > child.CheckpointThrough {
		return app.AgentToolResult{}, errors.New("background job is unavailable")
	}
	state := states[child.SessionID]
	output, cursor, nextOffset, err := e.cloudDSHJobOutput(ctx, fence, child, state, arguments.AfterSeq, int(arguments.AfterOffset))
	if err != nil {
		return app.AgentToolResult{}, err
	}
	result, err := json.Marshal(struct {
		JobID      string `json:"job_id"`
		Status     string `json:"status"`
		NextCursor int64  `json:"next_cursor"`
		NextOffset int    `json:"next_offset"`
		Output     string `json:"output"`
	}{JobID: child.SessionID, Status: cloudDSHJobStatus(child), NextCursor: cursor, NextOffset: nextOffset, Output: output})
	if err != nil || len(result) > cloudDSHMaxText {
		return app.AgentToolResult{}, errors.New("background job output exceeds the result limit")
	}
	return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: string(result)}, nil
}

func (e *CloudDSHExecutor) deliverCloudDSHJobMessage(ctx context.Context, currentTask task.Task, fence app.AgentInstanceFence,
	frame cloudDSHFrame, state *cloudDSHSessionState, call app.ModelToolCall, request cloudDSHAgentRequest,
	states map[string]*cloudDSHSessionState, input io.WriteCloser,
	pending map[string]cloudDSHChildMessagePending, traceSpan trace.Span) (app.AgentToolResult, bool, error) {
	var arguments cloudDSHChildMessageArguments
	if err := decodeCloudDSHJobMessageArguments(frame.Arguments, &arguments); err != nil || !cloudDSHID.MatchString(arguments.JobID) ||
		!utf8.ValidString(arguments.Message) || strings.TrimSpace(arguments.Message) == "" || strings.ContainsRune(arguments.Message, '\x00') ||
		len(arguments.Message) > app.AgentChildSessionMessageMaxBytes {
		return app.AgentToolResult{}, false, errors.New("child message arguments are invalid")
	}
	service, ok := e.options.Children.(CloudDSHChildMessages)
	if !ok {
		return app.AgentToolResult{Status: app.AgentToolFailed, Output: "Durable child message delivery is unavailable."}, false, nil
	}
	child, err := e.options.Children.Get(ctx, fence, state.identity.SessionID, arguments.JobID)
	if err != nil || !child.Background || !cloudDSHJobChildMatchesIdentity(child, fence, state.identity.SessionID, arguments.JobID) ||
		child.Step.Status != task.StepRunning || child.CancelRequested || !cloudDSHJobTaskRevisionMatches(child, currentTask) {
		return cloudDSHChildMessageUnknownResult(), false, nil
	}
	message, _, err := service.CreateMessage(ctx, app.AgentChildSessionMessageCommand{Fence: fence,
		TaskRevision: cloudDSHTaskRevision(currentTask), ConversationID: currentTask.ConversationID,
		ParentSessionID: state.identity.SessionID, ChildSessionID: child.SessionID,
		CallID: frame.CallID, Content: arguments.Message})
	if err != nil {
		if domain.CodeOf(err) == domain.CodeConflict || domain.CodeOf(err) == domain.CodeInvalidState || domain.CodeOf(err) == domain.CodeUnauthenticated {
			return cloudDSHChildMessageUnknownResult(), false, nil
		}
		return app.AgentToolResult{}, false, err
	}
	if message.TaskID != currentTask.ID || message.TaskRevision != cloudDSHTaskRevision(currentTask) ||
		message.OwnerID != currentTask.OwnerID || message.ConversationID != currentTask.ConversationID ||
		message.ParentSessionID != state.identity.SessionID || message.ChildSessionID != child.SessionID ||
		message.OperationKey == "" || !domain.ValidMessageID(message.MessageID) || len(message.ContentSHA256) != sha256.Size {
		return app.AgentToolResult{}, false, errors.New("durable child message identity could not be confirmed")
	}
	if message.Status == app.AgentChildSessionMessageApplied {
		return cloudDSHChildMessageAppliedResult(), false, nil
	}
	if message.Status == app.AgentChildSessionMessageUnknown {
		return cloudDSHChildMessageUnknownResult(), false, nil
	}
	claimed, replayed, err := service.ClaimMessage(ctx, fence, state.identity.SessionID, child.SessionID, message.OperationKey)
	if err != nil || claimed.MessageID != message.MessageID || claimed.OperationKey != message.OperationKey ||
		!bytes.Equal(claimed.ContentSHA256, message.ContentSHA256) {
		return app.AgentToolResult{}, false, errors.New("durable child message claim could not be confirmed")
	}
	if claimed.Status == app.AgentChildSessionMessageApplied {
		return cloudDSHChildMessageAppliedResult(), false, nil
	}
	if claimed.Status == app.AgentChildSessionMessageUnknown {
		return cloudDSHChildMessageUnknownResult(), false, nil
	}
	if claimed.Status != app.AgentChildSessionMessageDelivering {
		return app.AgentToolResult{}, false, errors.New("durable child message entered an unsupported state")
	}
	if replayed {
		// A prior delivery may have reached the Runtime before the worker stopped.
		// Reconcile its checkpoint once and never resend an uncertain message.
		latest, readErr := e.options.Children.Get(ctx, fence, state.identity.SessionID, child.SessionID)
		var receipt *cloudDSHChildMessageReceipt
		if readErr == nil {
			receipt, _, readErr = e.readCloudDSHChildMessageCheckpoint(ctx, fence, latest, claimed)
		}
		if readErr == nil && receipt != nil {
			settled, _, settleErr := service.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fence,
				ParentSessionID: state.identity.SessionID, ChildSessionID: child.SessionID,
				OperationKey: claimed.OperationKey, MessageID: claimed.MessageID, ContentSHA256: claimed.ContentSHA256,
				Status: app.AgentChildSessionMessageApplied, CheckpointSequence: receipt.Sequence,
				CheckpointThrough: receipt.Through, CheckpointDigest: receipt.Digest})
			if settleErr == nil && settled.Status == app.AgentChildSessionMessageApplied {
				return cloudDSHChildMessageAppliedResult(), false, nil
			}
		}
		if _, _, settleErr := service.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fence,
			ParentSessionID: state.identity.SessionID, ChildSessionID: child.SessionID,
			OperationKey: claimed.OperationKey, MessageID: claimed.MessageID, ContentSHA256: claimed.ContentSHA256,
			Status: app.AgentChildSessionMessageUnknown, CheckpointSequence: -1, CheckpointThrough: -1}); settleErr != nil {
			return app.AgentToolResult{}, false, errors.New("uncertain child message could not be fenced as unknown")
		}
		return cloudDSHChildMessageUnknownResult(), false, nil
	}
	target := states[child.SessionID]
	if target == nil || !target.background || target.settled || target.parentSessionID != state.identity.SessionID ||
		target.identity.SessionID != child.SessionID {
		if _, _, err := service.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fence,
			ParentSessionID: state.identity.SessionID, ChildSessionID: child.SessionID,
			OperationKey: claimed.OperationKey, MessageID: claimed.MessageID, ContentSHA256: claimed.ContentSHA256,
			Status: app.AgentChildSessionMessageUnknown, CheckpointSequence: -1, CheckpointThrough: -1}); err != nil {
			return app.AgentToolResult{}, false, errors.New("inactive child message target could not be fenced as unknown")
		}
		return cloudDSHChildMessageUnknownResult(), false, nil
	}
	if _, exists := pending[frame.ID]; exists {
		return app.AgentToolResult{}, false, errors.New("child message correlation identity is already active")
	}
	identity := target.identity
	pending[frame.ID] = cloudDSHChildMessagePending{session: state, fence: fence, frame: frame, identity: identity,
		request: request, call: call, messageID: claimed.MessageID, operationKey: claimed.OperationKey,
		contentSHA256: append([]byte(nil), claimed.ContentSHA256...), traceSpan: traceSpan}
	if err := writeCloudDSHChildMessageDelivery(ctx, input, state.identity, frame.ID, frame.CallID, cloudDSHTaskRevision(currentTask),
		child.SessionID, claimed); err != nil {
		delete(pending, frame.ID)
		if _, _, settleErr := service.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fence,
			ParentSessionID: state.identity.SessionID, ChildSessionID: child.SessionID,
			OperationKey: claimed.OperationKey, MessageID: claimed.MessageID, ContentSHA256: claimed.ContentSHA256,
			Status: app.AgentChildSessionMessageUnknown, CheckpointSequence: -1, CheckpointThrough: -1}); settleErr != nil {
			return app.AgentToolResult{}, false, errors.New("failed child message dispatch could not be fenced as unknown")
		}
		return cloudDSHChildMessageUnknownResult(), false, nil
	}
	return app.AgentToolResult{}, true, nil
}

func writeCloudDSHChildMessageDelivery(ctx context.Context, input io.WriteCloser, actor cloudDSHIdentity, id string,
	callID string, taskRevision int64, childSessionID string, message app.AgentChildSessionMessage) error {
	if !cloudDSHID.MatchString(id) || !cloudDSHID.MatchString(actor.SessionID) || !cloudDSHID.MatchString(childSessionID) ||
		!cloudDSHID.MatchString(callID) || actor.SessionID == childSessionID || !cloudDSHOperationKey.MatchString(message.OperationKey) ||
		!domain.ValidMessageID(message.MessageID) || taskRevision < 0 || len(message.ContentSHA256) != sha256.Size ||
		!utf8.ValidString(message.Content) || strings.TrimSpace(message.Content) == "" || strings.ContainsRune(message.Content, '\x00') ||
		len(message.Content) > app.AgentChildSessionMessageMaxBytes {
		return errors.New("child message delivery identity is invalid")
	}
	return writeCloudDSHFrame(ctx, input, map[string]any{"type": "child_message_delivery", "id": id,
		"task_id": actor.TaskID, "owner_id": actor.OwnerID, "agent_id": actor.AgentID,
		"generation": actor.Generation, "authorization_version": actor.AuthorizationVersion,
		"session_id": actor.SessionID, "task_revision": taskRevision, "child_session_id": childSessionID,
		"call_id": callID, "operation_key": message.OperationKey,
		"message_id": message.MessageID, "content_sha256": hex.EncodeToString(message.ContentSHA256), "content": message.Content})
}

func (e *CloudDSHExecutor) readCloudDSHChildMessageCheckpoint(ctx context.Context, fence app.AgentInstanceFence,
	child app.AgentChildSession, message app.AgentChildSessionMessage) (*cloudDSHChildMessageReceipt, bool, error) {
	if child.SessionID != message.ChildSessionID || child.TaskID != message.TaskID || child.TaskRevision != message.TaskRevision ||
		child.ParentSessionID != message.ParentSessionID || child.CheckpointThrough < 0 || len(child.CheckpointDigest) != sha256.Size {
		return nil, false, nil
	}
	from := int64(0)
	totalBytes := 0
	var found *cloudDSHChildMessageReceipt
	for from <= child.CheckpointThrough {
		page, err := e.options.Checkpoints.ReadPage(ctx, app.AgentCheckpointPageRequest{Fence: fence, SessionID: child.SessionID,
			From: from, Through: child.CheckpointThrough, ThroughDigest: append([]byte(nil), child.CheckpointDigest...)})
		if err != nil || page.From != from || page.Through < from || page.Through > child.CheckpointThrough ||
			len(page.Payload) == 0 || len(page.Payload) > 1<<20 || len(page.Digest) != sha256.Size ||
			!cloudDSHDigest(page.Payload, hex.EncodeToString(page.Digest)) || !uniqueCloudDSHJSON(page.Payload) {
			return nil, false, errors.New("child checkpoint could not be read for message reconciliation")
		}
		totalBytes += len(page.Payload)
		if totalBytes > 8<<20 {
			return nil, false, errors.New("child checkpoint exceeds message reconciliation limit")
		}
		var payload struct {
			Header struct {
				ID string `json:"id"`
			} `json:"header"`
			From   *int64 `json:"from_seq"`
			Events []struct {
				Sequence *int64          `json:"seq"`
				Type     string          `json:"type"`
				Data     json.RawMessage `json:"data"`
			} `json:"events"`
		}
		if json.Unmarshal(page.Payload, &payload) != nil || payload.Header.ID != child.SessionID || payload.From == nil || *payload.From != from ||
			len(payload.Events) == 0 || page.Through-from != int64(len(payload.Events))-1 {
			return nil, false, errors.New("child checkpoint page range is invalid")
		}
		for index, event := range payload.Events {
			if event.Sequence == nil || *event.Sequence != from+int64(index) {
				return nil, false, errors.New("child checkpoint event sequence is invalid")
			}
			messages, err := cloudDSHChildMessageEventData(event.Type, event.Data)
			if err != nil {
				return nil, false, err
			}
			for _, rawMessage := range messages {
				matched, err := cloudDSHCheckpointMessageMatches(rawMessage, message)
				if err != nil {
					return nil, false, err
				}
				if !matched {
					continue
				}
				if found != nil {
					return nil, false, errors.New("child checkpoint repeats the directed message")
				}
				found = &cloudDSHChildMessageReceipt{Sequence: *event.Sequence, From: page.From,
					Through: page.Through, Digest: append([]byte(nil), page.Digest...)}
			}
		}
		if page.Through == child.CheckpointThrough {
			if !bytes.Equal(page.Digest, child.CheckpointDigest) {
				return nil, false, errors.New("child checkpoint head changed during message reconciliation")
			}
			break
		}
		from = page.Through + 1
	}
	if found == nil {
		return nil, false, nil
	}
	return found, true, nil
}

func cloudDSHChildMessageEventData(eventType string, data json.RawMessage) ([]json.RawMessage, error) {
	if eventType == "user/message" {
		var wrapper struct {
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(data, &wrapper) != nil {
			return nil, errors.New("child message checkpoint event is invalid")
		}
		if len(wrapper.Message) != 0 && string(wrapper.Message) != "null" {
			return []json.RawMessage{wrapper.Message}, nil
		}
		return []json.RawMessage{data}, nil
	}
	if eventType != "agent/inbox/spliced" {
		return nil, nil
	}
	var splice struct {
		Inserted []json.RawMessage `json:"inserted"`
	}
	if json.Unmarshal(data, &splice) != nil {
		return nil, errors.New("child message inbox splice is invalid")
	}
	return splice.Inserted, nil
}

func cloudDSHCheckpointMessageMatches(raw json.RawMessage, expected app.AgentChildSessionMessage) (bool, error) {
	var message struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Source struct {
			Kind         string `json:"kind"`
			Plugin       string `json:"plugin"`
			OperationKey string `json:"operation_key"`
			ContentSHA   string `json:"content_sha256"`
			TaskRevision *int64 `json:"task_revision"`
		} `json:"source"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return false, errors.New("child checkpoint message is invalid")
	}
	if message.ID != expected.MessageID {
		return false, nil
	}
	if message.Role != "user" || len(message.Content) != 1 || message.Content[0].Type != "text" ||
		!utf8.ValidString(message.Content[0].Text) || strings.ContainsRune(message.Content[0].Text, '\x00') ||
		message.Source.Kind != "plugin" || message.Source.Plugin != "morde-child-message" ||
		message.Source.OperationKey != expected.OperationKey || message.Source.ContentSHA != hex.EncodeToString(expected.ContentSHA256) ||
		message.Source.TaskRevision == nil || *message.Source.TaskRevision != expected.TaskRevision {
		return false, errors.New("child checkpoint message identity does not match the durable delivery")
	}
	digest := sha256.Sum256([]byte(message.Content[0].Text))
	if !bytes.Equal(digest[:], expected.ContentSHA256) {
		return false, errors.New("child checkpoint message content digest does not match the durable delivery")
	}
	return true, nil
}

func cloudDSHChildMessageAppliedResult() app.AgentToolResult {
	return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: `{"delivery_status":"applied","checkpointed":true}`}
}

func cloudDSHChildMessageUnknownResult() app.AgentToolResult {
	return app.AgentToolResult{Status: app.AgentToolSucceeded,
		Output: `{"delivery_status":"unknown","checkpointed":false,"instruction":"Do not claim this correction was applied; it was not automatically retried."}`}
}

func (e *CloudDSHExecutor) cloudDSHJobOutput(ctx context.Context, fence app.AgentInstanceFence, child app.AgentChildSession,
	state *cloudDSHSessionState, after int64, offset int) (string, int64, int, error) {
	if after >= child.CheckpointThrough && (child.CheckpointThrough < 0 || child.Step.Status != task.StepSucceeded) {
		if offset != 0 {
			return "", after, 0, errors.New("background job output byte offset is invalid")
		}
		return "", after, 0, nil
	}
	history, err := e.cloudDSHJobHistory(ctx, fence, child, state)
	if err != nil {
		return "", after, 0, err
	}
	return cloudDSHVerifiedChildOutputPage(history, child, after, offset)
}

func (e *CloudDSHExecutor) cloudDSHJobCompleteOutput(ctx context.Context, fence app.AgentInstanceFence,
	child app.AgentChildSession, state *cloudDSHSessionState) (string, error) {
	history, err := e.cloudDSHJobHistory(ctx, fence, child, state)
	if err != nil {
		return "", err
	}
	return cloudDSHVerifiedCompleteChildOutput(history, child)
}

func (e *CloudDSHExecutor) cloudDSHJobHistory(ctx context.Context, fence app.AgentInstanceFence, child app.AgentChildSession,
	state *cloudDSHSessionState) (*cloudDSHCheckpointHistory, error) {
	if !cloudDSHID.MatchString(child.SessionID) || child.CheckpointThrough < 0 || child.CheckpointThrough > 1<<53-1 ||
		len(child.CheckpointDigest) != sha256.Size {
		return nil, errors.New("background job checkpoint identity is unavailable")
	}
	if state != nil && state.history != nil && !state.history.restoring && state.history.nextSeq == child.CheckpointThrough+1 &&
		state.through == child.CheckpointThrough && bytes.Equal(state.checkpointDigest, child.CheckpointDigest) {
		return state.history, nil
	}
	history := newCloudDSHCheckpointHistory(child.SessionID)
	history.beginRestore()
	from := int64(0)
	var totalBytes int
	for from <= child.CheckpointThrough {
		page, err := e.options.Checkpoints.ReadPage(ctx, app.AgentCheckpointPageRequest{Fence: fence,
			SessionID: child.SessionID, From: from, Through: child.CheckpointThrough, ThroughDigest: append([]byte(nil), child.CheckpointDigest...)})
		if err != nil || page.From != from || page.Through < from || page.Through > child.CheckpointThrough ||
			len(page.Payload) == 0 || len(page.Payload) > 1<<20 || len(page.Digest) != sha256.Size ||
			!cloudDSHDigest(page.Payload, hex.EncodeToString(page.Digest)) {
			return nil, errors.New("background job checkpoint is unavailable")
		}
		totalBytes += len(page.Payload)
		if totalBytes > 8<<20 {
			return nil, errors.New("background job history exceeds the output limit")
		}
		if err := history.append(page.Payload, page.From, page.Through); err != nil {
			return nil, err
		}
		if page.Through == child.CheckpointThrough {
			if !bytes.Equal(page.Digest, child.CheckpointDigest) {
				return nil, errors.New("background job checkpoint head does not match the child reference")
			}
			break
		}
		from = page.Through + 1
	}
	if history.nextSeq != child.CheckpointThrough+1 {
		return nil, errors.New("background job checkpoint history is incomplete")
	}
	return history, nil
}

func cloudDSHVerifiedCompleteChildOutput(history *cloudDSHCheckpointHistory, child app.AgentChildSession) (string, error) {
	if child.Step.Status != task.StepSucceeded && child.Step.Status != task.StepFailed && child.Step.Status != task.StepUnknown {
		return "", errors.New("background job result is not terminal")
	}
	if child.ResultBytes < 1 || child.ResultBytes > 1<<20 || len(child.ResultSHA256) != sha256.Size {
		return "", errors.New("background job result reference is unavailable")
	}
	completeOutput, err := history.completeAssistantOutput()
	if err != nil {
		return "", err
	}
	resultDigest := sha256.Sum256([]byte(completeOutput))
	if int64(len(completeOutput)) != child.ResultBytes || !bytes.Equal(resultDigest[:], child.ResultSHA256) ||
		!cloudDSHChildSummaryMatchesResult(completeOutput, child.Step.Summary, child.Step.SummaryTruncated) {
		return "", errors.New("background job result does not match its committed checkpoint")
	}
	if !utf8.ValidString(completeOutput) {
		return "", errors.New("background job output is invalid UTF-8")
	}
	return completeOutput, nil
}

func cloudDSHVerifiedChildOutputPage(history *cloudDSHCheckpointHistory, child app.AgentChildSession, after int64, offset int) (string, int64, int, error) {
	completeOutput, err := history.completeAssistantOutput()
	if err != nil {
		return "", after, 0, err
	}
	if child.Step.Status == task.StepSucceeded {
		verified, err := cloudDSHVerifiedCompleteChildOutput(history, child)
		if err != nil || verified != completeOutput {
			return "", after, 0, errors.New("background job result reference does not match its committed checkpoint")
		}
	}
	if !utf8.ValidString(completeOutput) {
		return "", after, 0, errors.New("background job output is invalid UTF-8")
	}
	return history.outputAfter(after, offset, cloudDSHJobOutputMaxBytes)
}

func (e *CloudDSHExecutor) cancelCloudDSHJob(ctx context.Context, fence app.AgentInstanceFence, actorSessionID, callID string,
	raw json.RawMessage) (app.AgentToolResult, bool, string, error) {
	var arguments struct {
		JobID string `json:"job_id"`
	}
	if err := decodeCloudDSHJobArguments(raw, &arguments); err != nil || !cloudDSHID.MatchString(arguments.JobID) {
		return app.AgentToolResult{}, false, "", errors.New("background job identity is invalid")
	}
	child, err := e.options.Children.Get(ctx, fence, actorSessionID, arguments.JobID)
	if err != nil || !child.Background {
		return app.AgentToolResult{}, false, "", errors.New("background job is unavailable")
	}
	if child.Step.Status != task.StepRunning {
		return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: cloudDSHJobResult(child)}, false, child.SessionID, nil
	}
	updated, _, err := e.options.Children.RequestCancel(ctx, app.AgentChildSessionCancelCommand{Fence: fence,
		ActorSessionID: actorSessionID, SessionID: child.SessionID, CallID: callID})
	if err != nil || updated.Step.Status != task.StepRunning || !updated.Background || !updated.CancelRequested {
		return app.AgentToolResult{}, false, "", errors.New("background job cancel request was not durably saved")
	}
	return app.AgentToolResult{}, true, child.SessionID, nil
}

func (e *CloudDSHExecutor) writeCloudDSHJobCancel(ctx context.Context, identity cloudDSHIdentity, id, jobID string, input io.WriteCloser) error {
	if !cloudDSHID.MatchString(id) || !cloudDSHID.MatchString(jobID) {
		return errors.New("background job cancellation identity is invalid")
	}
	return writeCloudDSHFrame(ctx, input, map[string]any{"type": "job_cancel", "id": id,
		"task_id": identity.TaskID, "owner_id": identity.OwnerID, "agent_id": identity.AgentID,
		"generation": identity.Generation, "authorization_version": identity.AuthorizationVersion,
		"session_id": identity.SessionID, "job_id": jobID})
}

func decodeCloudDSHJobArguments(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) == 0 || len(raw) > 4096 || !uniqueCloudDSHJSON(raw) || decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("background job tool arguments are invalid")
	}
	return nil
}

func decodeCloudDSHJobMessageArguments(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) == 0 || len(raw) > app.AgentChildSessionMessageMaxBytes+4096 || !uniqueCloudDSHJSON(raw) ||
		decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("child message tool arguments are invalid")
	}
	return nil
}
