package app

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const cloudDSHReportProgressToolName = "morde_report_progress"

const cloudDSHReportProgressToolParameters = `{
	"type":"object",
	"properties":{
		"summary":{"type":"string","minLength":1,"maxLength":200},
		"fact_refs":{"type":"array","minItems":1,"maxItems":3,"items":{"type":"string","minLength":1,"maxLength":2048}}
	},
	"required":["summary","fact_refs"],
	"additionalProperties":false
}`

type cloudDSHReportProgressToolRequest struct {
	Summary  string   `json:"summary"`
	FactRefs []string `json:"fact_refs"`
}

type cloudDSHProgressFactContent struct {
	TaskID        string `json:"task_id"`
	TaskRevision  int64  `json:"task_revision"`
	AgentID       string `json:"agent_id"`
	StepID        string `json:"step_id"`
	CallID        string `json:"call_id"`
	Status        string `json:"status"`
	EvidenceState string `json:"evidence_state"`
}

func cloudDSHReportProgressToolDefinition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{
		Name:        cloudDSHReportProgressToolName,
		Description: "Share a short, useful update only when you have a new finding or partial result. Cite 1–3 complete activity records from this Task's current revision in fact_refs. Do not report plans, heartbeats, guesses, private reasoning, credentials, or every tool call. This update is not the final result.",
		Parameters:  json.RawMessage(cloudDSHReportProgressToolParameters), Strict: true,
	}, RequiredScope: identity.ScopeTaskRead}
}

func (b *CloudDSHToolBroker) taskProgressMessageToolDefinition(ctx context.Context, claimed task.Task) (AgentToolDefinition, bool) {
	if b == nil || b.taskActivityReader == nil || b.stepDetailSealer == nil || claimed.ToolsDisabled ||
		claimed.ExecutionLocation != "server" || cloudDSHGoalFollowupReadOnlyTask(claimed) {
		return AgentToolDefinition{}, false
	}
	if _, ok := b.store.(TaskProgressMessageStore); !ok {
		return AgentToolDefinition{}, false
	}
	principal, ok := cloudDSHTaskActivityPrincipal(claimed)
	if !ok {
		return AgentToolDefinition{}, false
	}
	details, err := b.taskActivityReader.Get(ctx, principal, claimed.ID)
	if err != nil || details.ReadRestricted || details.Task.CurrentRevision == nil ||
		!cloudDSHTaskActivitySameTask(details.Task, claimed) ||
		!sameCloudDSHAuthorization(details.Task.Authorization, claimed.Authorization) ||
		!sameTaskActivityRevision(details.Task.CurrentRevision, claimed.CurrentRevision) {
		return AgentToolDefinition{}, false
	}
	return cloudDSHReportProgressToolDefinition(), true
}

func validCloudDSHProgressSummary(summary string) bool {
	if !utf8.ValidString(summary) || strings.TrimSpace(summary) != summary ||
		utf8.RuneCountInString(summary) < 1 || utf8.RuneCountInString(summary) > 200 ||
		cloudDSHHistoryCredentialPattern.MatchString(summary) ||
		strings.Contains(summary, TaskAgentActivityReasoningSummaryMarker) {
		return false
	}
	return !strings.ContainsFunc(summary, func(r rune) bool { return unicode.IsControl(r) })
}

func (b *CloudDSHToolBroker) executeReportProgress(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	if ctx == nil || b == nil || b.taskActivityReader == nil || b.stepDetailSealer == nil || claimed.ToolsDisabled ||
		call.Name != cloudDSHReportProgressToolName || call.TaskFence == nil {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "Task progress messages are unavailable")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	fence := *call.TaskFence
	if cloudDSHGoalFollowupReadOnlyTask(current) || current.CurrentRevision == nil ||
		fence.TaskID != current.ID || fence.OwnerID != current.OwnerID || fence.InitiatorID != current.InitiatorID ||
		fence.TaskRevision != *current.CurrentRevision || fence.AgentSessionID == "" ||
		fence.AgentSessionID != fence.AgentRootSessionID || fence.AgentRootSessionID != current.AgentSessionID ||
		fence.AgentInstanceID != current.AgentInstanceID || fence.AgentGeneration != current.AgentGeneration ||
		fence.LeaseOwner != current.Lease.Owner || fence.LeaseVersion != current.Lease.Version ||
		fence.AuthorizationVersion != current.Authorization.Version || fence.EngineVersion != current.AgentEngineVersion ||
		fence.ProfileVersion != current.AgentProfileVersion || !sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) ||
		!sameTaskActivityRevision(current.CurrentRevision, claimed.CurrentRevision) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "only the current root Agent may publish progress for this Task revision")
	}
	store, ok := b.store.(TaskProgressMessageStore)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "Task progress message storage is unavailable")
	}
	principal, ok := cloudDSHTaskActivityPrincipal(current)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "Task progress is unavailable for this Task authorization")
	}
	arguments, err := validateAgentToolArguments(call.Arguments)
	if err != nil {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "Task progress arguments are invalid")
	}
	var request cloudDSHReportProgressToolRequest
	if decodeStrictRuntimeResult(arguments, &request) != nil || !validCloudDSHProgressSummary(request.Summary) || len(request.FactRefs) < 1 || len(request.FactRefs) > 3 {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "Task progress requires a short summary and one to three current facts")
	}
	refs := make([]TaskProgressMessageFactReference, 0, len(request.FactRefs))
	seen := make(map[string]struct{}, len(request.FactRefs))
	for _, recordID := range request.FactRefs {
		if _, duplicate := seen[recordID]; duplicate {
			continue
		}
		identityValue, valid := decodeTaskActivityRecordID(recordID)
		if !valid || identityValue.Source != "task-step" || identityValue.TaskID != current.ID ||
			identityValue.TaskRevision == nil || *identityValue.TaskRevision != *current.CurrentRevision {
			return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "a cited fact is not from this Task's current revision")
		}
		page, err := b.taskActivityReader.GetTaskActivityContentPage(ctx, principal, current.ID, recordID, "")
		if err != nil {
			return AgentToolResult{}, err
		}
		if page.ID != recordID || page.Source != "task_events" || page.Completeness != "complete" ||
			page.Content == nil || page.NextCursor != nil {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "a cited fact is no longer fully readable")
		}
		var content cloudDSHProgressFactContent
		if json.Unmarshal([]byte(*page.Content), &content) != nil || content.TaskID != current.ID ||
			content.TaskRevision != *current.CurrentRevision || content.AgentID != identityValue.AgentID ||
			content.StepID != identityValue.StepID || content.CallID != identityValue.CallID ||
			content.EvidenceState != "available" || (content.Status != string(task.StepSucceeded) && content.Status != string(task.StepFailed)) {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "a cited fact is not a committed current-revision result")
		}
		seen[recordID] = struct{}{}
		refs = append(refs, TaskProgressMessageFactReference{RecordID: recordID, TaskID: identityValue.TaskID,
			AgentSessionID: identityValue.AgentID, EventSequence: identityValue.Sequence, StepID: identityValue.StepID,
			CallID: identityValue.CallID, TaskRevision: *identityValue.TaskRevision})
	}
	if len(refs) == 0 {
		return AgentToolResult{}, domain.InvalidArgument("fact_refs", "at least one unique current fact is required")
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].RecordID < refs[j].RecordID })
	if !ValidDSHModelToolCallID(call.CallID) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.call_id", "Task progress tool-call identity is invalid")
	}
	if _, err := store.CommitTaskProgressMessage(ctx, TaskProgressMessageCommit{Fence: fence, CallID: call.CallID,
		Summary: request.Summary, FactRefs: refs}); err != nil {
		return AgentToolResult{}, err
	}
	const output = `{"status":"saved"}`
	if recovering && checkpointOutput != nil {
		if *checkpointOutput != output {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "checkpointed Task progress result changed")
		}
		return AgentToolResult{Status: AgentToolSucceeded, Output: *checkpointOutput}, nil
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: output}, nil
}
