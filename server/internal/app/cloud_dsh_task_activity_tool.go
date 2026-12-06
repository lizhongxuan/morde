package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	cloudDSHTaskActivityToolName       = "morde_task_activity"
	cloudDSHTaskActivityCursorAAD      = "morde/cloud-dsh-task-activity-tool-cursor/v1"
	cloudDSHTaskActivityMaxKeyword     = 160
	cloudDSHTaskActivityCandidateLimit = 6
	cloudDSHTaskActivityAgentLimit     = 16
)

const cloudDSHTaskActivityToolParameters = `{
	"type":"object",
	"properties":{
		"action":{"type":"string","enum":["candidates","activities","content"]},
		"task_id":{"type":"string","minLength":8,"maxLength":8,"pattern":"^q[a-z0-9]{7}$"},
		"task_revision":{"type":"integer","minimum":0},
		"scope":{"type":"string","enum":["agent","unassigned","not_applicable"]},
		"agent_id":{"type":"string","minLength":1,"maxLength":128},
		"keyword":{"type":"string","minLength":1,"maxLength":160},
		"activity_cursor":{"type":"string","maxLength":16384},
		"candidate_cursor":{"type":"string","maxLength":16384},
		"record_id":{"type":"string","minLength":1,"maxLength":2048},
		"content_cursor":{"type":"string","maxLength":16384}
	},
	"required":["action","scope"],
	"additionalProperties":false
}`

// CloudDSHTaskActivityReader keeps the DSH tool on the existing authorized
// TaskService projection and content-page APIs.
type CloudDSHTaskActivityReader interface {
	Get(context.Context, identity.Principal, string) (TaskDetails, error)
	ListConversationTasks(context.Context, identity.Principal, string, string, ConversationTaskView, PageRequest) (TaskPage, error)
	GetTaskActivityPage(context.Context, identity.Principal, string, TaskActivityRequest) (TaskActivityPage, error)
	GetTaskActivityContentPage(context.Context, identity.Principal, string, string, string) (TaskActivityContentPage, error)
}

type cloudDSHTaskActivityToolRequest struct {
	Action          string `json:"action"`
	TaskID          string `json:"task_id,omitempty"`
	TaskRevision    *int64 `json:"task_revision,omitempty"`
	Scope           string `json:"scope,omitempty"`
	AgentID         string `json:"agent_id,omitempty"`
	Keyword         string `json:"keyword,omitempty"`
	ActivityCursor  string `json:"activity_cursor,omitempty"`
	CandidateCursor string `json:"candidate_cursor,omitempty"`
	RecordID        string `json:"record_id,omitempty"`
	ContentCursor   string `json:"content_cursor,omitempty"`
}

type cloudDSHTaskActivityCandidate struct {
	TaskID          string                             `json:"task_id"`
	Objective       string                             `json:"objective"`
	Status          string                             `json:"status"`
	CurrentRevision *int64                             `json:"current_revision,omitempty"`
	UpdatedAt       string                             `json:"updated_at,omitempty"`
	AgentLocators   []cloudDSHTaskActivityAgentLocator `json:"agent_locators,omitempty"`
}

type cloudDSHTaskActivityAgentLocator struct {
	AgentID     string `json:"agent_id"`
	Role        string `json:"role"`
	DisplayName string `json:"display_name,omitempty"`
	Status      string `json:"status"`
}

type cloudDSHTaskActivityToolResponse struct {
	Status            string                          `json:"status"`
	Reason            string                          `json:"reason,omitempty"`
	TaskID            string                          `json:"task_id,omitempty"`
	TaskRevision      *int64                          `json:"task_revision,omitempty"`
	Scope             string                          `json:"scope,omitempty"`
	SelectionRequired bool                            `json:"selection_required,omitempty"`
	Candidates        []cloudDSHTaskActivityCandidate `json:"candidates,omitempty"`
	Activities        []TaskActivityRecord            `json:"activities,omitempty"`
	Content           *TaskActivityContentPage        `json:"content,omitempty"`
	Incomplete        bool                            `json:"incomplete"`
	Gaps              []string                        `json:"gaps,omitempty"`
	NextCursor        string                          `json:"next_cursor,omitempty"`
	CandidateCursor   string                          `json:"candidate_cursor,omitempty"`
}

type cloudDSHTaskActivityToolCursor struct {
	Version             int    `json:"v"`
	Mode                string `json:"mode"`
	RequesterTaskID     string `json:"requester_task_id"`
	RequesterRevision   int64  `json:"requester_revision"`
	RequesterAgentID    string `json:"requester_agent_id,omitempty"`
	RequesterGeneration int64  `json:"requester_generation,omitempty"`
	RequesterSessionID  string `json:"requester_session_id,omitempty"`
	OwnerID             string `json:"owner_id"`
	ConversationID      string `json:"conversation_id"`
	ProjectID           string `json:"project_id,omitempty"`
	TargetTaskID        string `json:"target_task_id,omitempty"`
	TargetRevision      int64  `json:"target_revision,omitempty"`
	TargetAuthorization int64  `json:"target_authorization,omitempty"`
	Scope               string `json:"scope,omitempty"`
	AgentID             string `json:"agent_id,omitempty"`
	Keyword             string `json:"keyword,omitempty"`
	RecordID            string `json:"record_id,omitempty"`
	InnerCursor         string `json:"inner_cursor"`
}

func cloudDSHTaskActivityToolDefinition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{Name: cloudDSHTaskActivityToolName,
		Description: "Use only when the user asks for progress details or supporting work records. Always set scope: use not_applicable for action=candidates and action=content. First use action=candidates when a referenced Task is ambiguous; it returns a bounded same-conversation list and never chooses a prior Task. Each candidate may include bounded internal agent_locators with agent_id, role, display_name, and status; these locators are tool data, not user-facing identifiers. For action=activities, scope is required: always set scope=agent with the exact candidate agent_id when reading an Agent's activity, or set scope=unassigned only when reading activity not assigned to an Agent. Never omit scope for action=activities. Use action=content with a returned record_id to page its authorized detail; do not set agent_id for content. Results state gaps and continuation cursors. This tool never exposes private reasoning or raw tool arguments.",
		Parameters:  json.RawMessage(cloudDSHTaskActivityToolParameters), Strict: true}, RequiredScope: identity.ScopeTaskRead}
}

func (b *CloudDSHToolBroker) taskActivityToolDefinition(ctx context.Context, claimed task.Task) (AgentToolDefinition, bool) {
	if b == nil || b.taskActivityReader == nil || b.stepDetailSealer == nil || claimed.ToolsDisabled || claimed.ExecutionLocation != "server" {
		return AgentToolDefinition{}, false
	}
	principal, ok := cloudDSHTaskActivityPrincipal(claimed)
	if !ok {
		return AgentToolDefinition{}, false
	}
	details, err := b.taskActivityReader.Get(ctx, principal, claimed.ID)
	if err != nil || details.ReadRestricted || details.Task.CurrentRevision == nil || !cloudDSHTaskActivitySameTask(details.Task, claimed) ||
		!sameCloudDSHAuthorization(details.Task.Authorization, claimed.Authorization) ||
		!sameTaskActivityRevision(details.Task.CurrentRevision, claimed.CurrentRevision) {
		return AgentToolDefinition{}, false
	}
	return cloudDSHTaskActivityToolDefinition(), true
}

func cloudDSHTaskActivityPrincipal(value task.Task) (identity.Principal, bool) {
	kind := identity.Kind(value.Authorization.Kind)
	if value.OwnerID == "" || value.InitiatorID != value.OwnerID || !domain.ValidTokenID(value.Authorization.TokenID) || len(value.Authorization.Scopes) != 0 {
		return identity.Principal{}, false
	}
	principal := identity.Principal{UserID: value.OwnerID, Role: identity.RoleUser, Kind: kind, TokenID: value.Authorization.TokenID}
	switch kind {
	case identity.KindSession:
		if value.Authorization.ClientInstallationID != "" {
			return identity.Principal{}, false
		}
	case identity.KindClient:
		if !domain.ValidClientInstallationID(value.Authorization.ClientInstallationID) {
			return identity.Principal{}, false
		}
		principal.ClientInstallationID = value.Authorization.ClientInstallationID
	default:
		return identity.Principal{}, false
	}
	return principal, principal.HasScope(identity.ScopeTaskRead)
}

func cloudDSHTaskActivitySameTask(actual, expected task.Task) bool {
	return actual.ID == expected.ID && actual.OwnerID == expected.OwnerID && actual.InitiatorID == expected.InitiatorID &&
		actual.ConversationID == expected.ConversationID && actual.ProjectID == expected.ProjectID && actual.ExecutionLocation == "server"
}

func sameTaskActivityRevision(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (b *CloudDSHToolBroker) executeTaskActivityTool(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	if ctx == nil || b == nil || b.taskActivityReader == nil || b.stepDetailSealer == nil ||
		call.Name != cloudDSHTaskActivityToolName || claimed.ToolsDisabled {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "Task activity reader is unavailable")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	if !sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) || !sameTaskActivityRevision(current.CurrentRevision, claimed.CurrentRevision) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "Task activity authorization or revision changed")
	}
	principal, ok := cloudDSHTaskActivityPrincipal(current)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "Task activity is unavailable for this Task identity")
	}
	arguments, err := validateAgentToolArguments(call.Arguments)
	if err != nil {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "Task activity arguments are invalid")
	}
	var request cloudDSHTaskActivityToolRequest
	if decodeStrictRuntimeResult(arguments, &request) != nil || !validCloudDSHTaskActivityRequest(request) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "Task activity arguments are invalid")
	}
	if !recovering && (current.Usage.ToolCalls == int64(^uint64(0)>>1) || current.Usage.ToolCalls >= current.Budget.ToolCalls) {
		return AgentToolResult{}, domain.NewError(domain.CodeQuotaExceeded, "task tool call budget is exhausted")
	}
	response, err := b.readCloudDSHTaskActivity(ctx, principal, current, request)
	if err != nil {
		return AgentToolResult{}, err
	}
	freshCurrent, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	if !sameCloudDSHAuthorization(freshCurrent.Task.Authorization, current.Authorization) ||
		!sameTaskActivityRevision(freshCurrent.Task.CurrentRevision, current.CurrentRevision) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "requesting Task authorization changed while reading activity")
	}
	output, err := marshalBoundedCloudDSHTaskActivityResponse(&response)
	if err != nil {
		return AgentToolResult{}, err
	}
	if recovering && checkpointOutput != nil {
		if !sameCloudDSHTaskActivityCheckpoint(*checkpointOutput, output) {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "checkpointed Task activity read changed")
		}
		return AgentToolResult{Status: AgentToolSucceeded, Output: *checkpointOutput}, nil
	}
	usage := cloneTaskUsage(current.Usage)
	usage.ToolCalls++
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", task.StepSucceeded,
		"Review Task activity", taskActivityToolStepSummary(response))
	if err != nil {
		return AgentToolResult{}, err
	}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
		"tool": call.Name, "call_id": call.CallID, "task_id": response.TaskID, "task_revision": response.TaskRevision,
		"activity_scope": response.Scope, "activity_count": len(response.Activities), "incomplete": response.Incomplete,
	}); err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: output}, nil
}

func validCloudDSHTaskActivityRequest(value cloudDSHTaskActivityToolRequest) bool {
	if value.TaskID != "" && !domain.ValidTaskID(value.TaskID) || value.TaskRevision != nil && *value.TaskRevision < 0 ||
		len(value.Keyword) > cloudDSHTaskActivityMaxKeyword || !utf8.ValidString(value.Keyword) ||
		len(value.ActivityCursor) > 16<<10 || len(value.CandidateCursor) > 16<<10 || len(value.ContentCursor) > 16<<10 ||
		len(value.RecordID) > 2048 {
		return false
	}
	switch value.Action {
	case "candidates":
		return value.TaskID == "" && value.TaskRevision == nil && (value.Scope == "" || value.Scope == "not_applicable") && value.AgentID == "" &&
			value.Keyword == "" && value.ActivityCursor == "" && value.RecordID == "" && value.ContentCursor == ""
	case "activities":
		if value.CandidateCursor != "" || value.RecordID != "" || value.ContentCursor != "" ||
			(value.Scope != "agent" && value.Scope != "unassigned") {
			return false
		}
		if value.Scope == "agent" {
			return value.AgentID != "" && len(value.AgentID) <= 128
		}
		return value.AgentID == ""
	case "content":
		return (value.Scope == "" || value.Scope == "not_applicable") && value.AgentID == "" && value.Keyword == "" && value.ActivityCursor == "" &&
			value.CandidateCursor == "" && value.RecordID != ""
	default:
		return false
	}
}

func (b *CloudDSHToolBroker) readCloudDSHTaskActivity(ctx context.Context, principal identity.Principal, requester task.Task,
	request cloudDSHTaskActivityToolRequest) (cloudDSHTaskActivityToolResponse, error) {
	requesterDetails, err := b.taskActivityReader.Get(ctx, principal, requester.ID)
	if err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if requesterDetails.ReadRestricted || !cloudDSHTaskActivitySameTask(requesterDetails.Task, requester) ||
		!sameCloudDSHAuthorization(requesterDetails.Task.Authorization, requester.Authorization) ||
		!sameTaskActivityRevision(requesterDetails.Task.CurrentRevision, requester.CurrentRevision) {
		return cloudDSHTaskActivityToolResponse{}, domain.NewError(domain.CodeForbidden, "requesting Task activity authorization changed")
	}
	if request.Action == "candidates" {
		return b.readCloudDSHTaskActivityCandidates(ctx, principal, requesterDetails.Task, request)
	}
	targetID := request.TaskID
	if targetID == "" {
		targetID = requester.ID
	}
	targetDetails, err := b.authorizeCloudDSHTaskActivityTarget(ctx, principal, requester, targetID)
	if err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if targetDetails.Task.CurrentRevision == nil || *targetDetails.Task.CurrentRevision < 0 {
		return rejectedCloudDSHTaskActivity(targetID, "task_revision_unavailable", "task_revision_unavailable"), nil
	}
	revision := *targetDetails.Task.CurrentRevision
	if request.TaskRevision != nil && *request.TaskRevision != revision {
		return rejectedCloudDSHTaskActivity(targetID, "historical_revision_filter_unavailable", "historical_revision_filter_unavailable"), nil
	}
	response := cloudDSHTaskActivityToolResponse{Status: "ok", TaskID: targetID, TaskRevision: &revision}
	if request.Action == "activities" {
		return b.readCloudDSHTaskActivityPage(ctx, principal, requester, targetDetails.Task, request, revision, response)
	}
	return b.readCloudDSHTaskActivityContent(ctx, principal, requester, targetDetails.Task, request, revision, response)
}

func (b *CloudDSHToolBroker) readCloudDSHTaskActivityCandidates(ctx context.Context, principal identity.Principal,
	requester task.Task, request cloudDSHTaskActivityToolRequest) (cloudDSHTaskActivityToolResponse, error) {
	innerCursor := ""
	if request.CandidateCursor != "" {
		value, ok := b.openTaskActivityToolCursor(request.CandidateCursor, requester, requester, []string{"candidates"}, "", "", "", "")
		if !ok || value.InnerCursor == "" {
			return incompleteCloudDSHTaskActivity(requester.ID, requester.CurrentRevision, "invalid_candidate_cursor"), nil
		}
		innerCursor = value.InnerCursor
	}
	page, err := b.taskActivityReader.ListConversationTasks(ctx, principal, requester.ProjectID, requester.ConversationID,
		ConversationTaskViewPanel, PageRequest{Limit: cloudDSHTaskActivityCandidateLimit, Cursor: innerCursor})
	if err != nil {
		if request.CandidateCursor != "" && domain.CodeOf(err) == domain.CodeInvalidArgument {
			return incompleteCloudDSHTaskActivity(requester.ID, requester.CurrentRevision, "invalid_candidate_cursor"), nil
		}
		return cloudDSHTaskActivityToolResponse{}, err
	}
	response := cloudDSHTaskActivityToolResponse{Status: "ok", TaskID: requester.ID,
		TaskRevision: cloneTaskRevision(requester.CurrentRevision), SelectionRequired: true,
		Candidates: make([]cloudDSHTaskActivityCandidate, 0, min(len(page.Items)+1, cloudDSHTaskActivityCandidateLimit+1))}
	seen := make(map[string]struct{}, cloudDSHTaskActivityCandidateLimit+1)
	appendCandidate := func(value task.Task) error {
		if _, exists := seen[value.ID]; exists {
			return nil
		}
		if value.OwnerID != requester.OwnerID || value.ConversationID != requester.ConversationID || value.ProjectID != requester.ProjectID {
			return nil
		}
		fresh, err := b.taskActivityReader.Get(ctx, principal, value.ID)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeForbidden {
				response.Incomplete = true
				appendTaskActivityGap(&response, "candidate_authorization_changed")
				return nil
			}
			return err
		}
		if fresh.ReadRestricted || !cloudDSHTaskActivitySameTask(fresh.Task, value) ||
			fresh.Task.OwnerID != requester.OwnerID || fresh.Task.ConversationID != requester.ConversationID || fresh.Task.ProjectID != requester.ProjectID {
			response.Incomplete = true
			appendTaskActivityGap(&response, "candidate_unavailable")
			return nil
		}
		seen[value.ID] = struct{}{}
		candidate := cloudDSHTaskActivityCandidate{TaskID: fresh.Task.ID, Objective: clipTaskActivityText(fresh.Task.Objective, 512),
			Status: string(fresh.Task.Status), CurrentRevision: cloneTaskRevision(fresh.Task.CurrentRevision)}
		var agentLocatorsOverflow, agentLocatorsInvalid bool
		candidate.AgentLocators, agentLocatorsOverflow, agentLocatorsInvalid =
			cloudDSHTaskActivityAgentLocators(fresh.Agents, fresh.Task.CurrentRevision)
		if agentLocatorsOverflow {
			response.Incomplete = true
			appendTaskActivityGap(&response, "candidate_agent_locator_limit")
		}
		if agentLocatorsInvalid {
			response.Incomplete = true
			appendTaskActivityGap(&response, "candidate_agent_locator_unavailable")
		}
		if !fresh.Task.UpdatedAt.IsZero() {
			candidate.UpdatedAt = fresh.Task.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		response.Candidates = append(response.Candidates, candidate)
		return nil
	}
	if err := appendCandidate(requester); err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	for _, candidate := range page.Items {
		if len(response.Candidates) >= cloudDSHTaskActivityCandidateLimit+1 {
			response.Incomplete = true
			appendTaskActivityGap(&response, "candidate_page_limit")
			break
		}
		if err := appendCandidate(candidate); err != nil {
			return cloudDSHTaskActivityToolResponse{}, err
		}
	}
	if page.NextCursor != "" {
		response.Incomplete = true
		appendTaskActivityGap(&response, "more_candidates_available")
		response.CandidateCursor, err = b.sealTaskActivityToolCursor(requester, requester, cloudDSHTaskActivityToolCursor{
			Mode: "candidates", InnerCursor: page.NextCursor})
		if err != nil {
			return cloudDSHTaskActivityToolResponse{}, err
		}
	}
	if err := b.reauthorizeTaskActivityRequester(ctx, principal, requester); err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	return response, nil
}

func cloudDSHTaskActivityAgentLocators(agents []TaskAgentExecution,
	taskRevision *int64) ([]cloudDSHTaskActivityAgentLocator, bool, bool) {
	locators := make([]cloudDSHTaskActivityAgentLocator, 0, min(len(agents), cloudDSHTaskActivityAgentLimit))
	seen := make(map[string]struct{}, min(len(agents), cloudDSHTaskActivityAgentLimit+1))
	overflow, invalid := false, false
	for _, agent := range agents {
		if !adminAgentCheckpointSessionID.MatchString(agent.ID) || (agent.Role != "main" && agent.Role != "subagent") {
			invalid = true
			continue
		}
		if taskRevision == nil || agent.TaskRevision != *taskRevision {
			invalid = true
			continue
		}
		if _, exists := seen[agent.ID]; exists {
			invalid = true
			continue
		}
		seen[agent.ID] = struct{}{}
		if len(locators) >= cloudDSHTaskActivityAgentLimit {
			overflow = true
			break
		}
		status := safeTaskActivityState(agent.Status)
		if status == "unavailable" {
			invalid = true
		}
		locators = append(locators, cloudDSHTaskActivityAgentLocator{
			AgentID: agent.ID, Role: agent.Role, DisplayName: clipTaskActivityText(agent.DisplayName, 96), Status: status,
		})
	}
	return locators, overflow, invalid
}

func (b *CloudDSHToolBroker) authorizeCloudDSHTaskActivityTarget(ctx context.Context, principal identity.Principal,
	requester task.Task, targetID string) (TaskDetails, error) {
	details, err := b.taskActivityReader.Get(ctx, principal, targetID)
	if err != nil {
		return TaskDetails{}, err
	}
	target := details.Task
	if details.ReadRestricted || target.ID != targetID || target.OwnerID != requester.OwnerID ||
		target.ConversationID != requester.ConversationID || target.ProjectID != requester.ProjectID || target.ExecutionLocation != "server" {
		return TaskDetails{}, domain.NewError(domain.CodeForbidden, "Task activity target is outside the authorized conversation")
	}
	return details, nil
}

func (b *CloudDSHToolBroker) readCloudDSHTaskActivityPage(ctx context.Context, principal identity.Principal,
	requester, target task.Task, request cloudDSHTaskActivityToolRequest, revision int64,
	response cloudDSHTaskActivityToolResponse) (cloudDSHTaskActivityToolResponse, error) {
	innerCursor, afterCursor := "", ""
	if request.ActivityCursor != "" {
		value, ok := b.openTaskActivityToolCursor(request.ActivityCursor, requester, target,
			[]string{"activity_history", "activity_after"}, request.Scope, request.AgentID, request.Keyword, "")
		if !ok || value.InnerCursor == "" {
			return incompleteCloudDSHTaskActivity(target.ID, &revision, "invalid_activity_cursor"), nil
		}
		if value.Mode == "activity_after" {
			afterCursor = value.InnerCursor
		} else {
			innerCursor = value.InnerCursor
		}
	}
	page, err := b.taskActivityReader.GetTaskActivityPage(ctx, principal, target.ID, TaskActivityRequest{
		AgentID: request.AgentID, Scope: request.Scope, Cursor: innerCursor, AfterCursor: afterCursor})
	if err != nil {
		if domain.CodeOf(err) == domain.CodeInvalidArgument && request.ActivityCursor != "" {
			return incompleteCloudDSHTaskActivity(target.ID, &revision, "invalid_activity_cursor"), nil
		}
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if page.TaskID != target.ID || page.Scope != request.Scope ||
		(request.Scope == "agent" && (page.AgentID == nil || *page.AgentID != request.AgentID)) ||
		(request.Scope == "unassigned" && page.AgentID != nil) {
		return cloudDSHTaskActivityToolResponse{}, domain.NewError(domain.CodeInvalidState, "Task activity projection identity changed")
	}
	response.Scope = page.Scope
	response.Activities = make([]TaskActivityRecord, 0, len(page.Items))
	for _, record := range page.Items {
		identityValue, identityOK := decodeTaskActivityRecordID(record.ID)
		if !identityOK || identityValue.TaskID != target.ID ||
			(request.Scope == "unassigned" && identityValue.AgentID != "") ||
			(request.Scope == "agent" && identityValue.AgentID != request.AgentID) ||
			!cloudDSHTaskActivityRecordMatchesIdentity(record, identityValue, target.ID) {
			response.Incomplete = true
			appendTaskActivityGap(&response, "activity_record_identity_mismatch")
			continue
		}
		if !cloudDSHTaskActivityRecordRevisionMatches(record, identityValue, revision) {
			response.Incomplete = true
			appendTaskActivityGap(&response, "activity_revision_unavailable_or_mismatched")
			continue
		}
		if !cloudDSHTaskActivityKeywordMatches(record, request.Keyword) {
			continue
		}
		if record.ContentState != "available" {
			response.Incomplete = true
			appendTaskActivityGap(&response, "activity_content_"+safeTaskActivityState(record.ContentState))
		}
		response.Activities = append(response.Activities, record)
	}
	if page.NextCursor != nil {
		response.Incomplete = true
		response.NextCursor, err = b.sealTaskActivityToolCursor(requester, target, cloudDSHTaskActivityToolCursor{
			Mode: "activity_history", InnerCursor: *page.NextCursor, Scope: request.Scope, AgentID: request.AgentID, Keyword: request.Keyword})
	} else if page.NextAfterCursor != nil {
		response.Incomplete = true
		response.NextCursor, err = b.sealTaskActivityToolCursor(requester, target, cloudDSHTaskActivityToolCursor{
			Mode: "activity_after", InnerCursor: *page.NextAfterCursor, Scope: request.Scope, AgentID: request.AgentID, Keyword: request.Keyword})
	}
	if err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if page.HasMoreAfter {
		response.Incomplete = true
		appendTaskActivityGap(&response, "activity_page_incomplete")
	}
	if err := b.reauthorizeCloudDSHTaskActivityTarget(ctx, principal, requester, target, revision); err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if err := b.reauthorizeTaskActivityRequester(ctx, principal, requester); err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	return response, nil
}

func cloudDSHTaskActivityRecordMatchesIdentity(record TaskActivityRecord, identityValue taskActivityRecordIdentity,
	taskID string) bool {
	if identityValue.TaskID != taskID || identityValue.Type != record.Type {
		return false
	}
	if identityValue.AgentID == "" {
		return record.AgentID == nil
	}
	return record.AgentID != nil && *record.AgentID == identityValue.AgentID
}

func cloudDSHTaskActivityRecordRevisionMatches(record TaskActivityRecord, identityValue taskActivityRecordIdentity, revision int64) bool {
	return record.TaskVersion != nil && *record.TaskVersion == revision &&
		(identityValue.TaskRevision == nil || *identityValue.TaskRevision == revision)
}

func (b *CloudDSHToolBroker) readCloudDSHTaskActivityContent(ctx context.Context, principal identity.Principal,
	requester, target task.Task, request cloudDSHTaskActivityToolRequest, revision int64,
	response cloudDSHTaskActivityToolResponse) (cloudDSHTaskActivityToolResponse, error) {
	identityValue, ok := decodeTaskActivityRecordID(request.RecordID)
	if !ok || identityValue.TaskID != target.ID || identityValue.TaskRevision != nil && *identityValue.TaskRevision != revision {
		return rejectedCloudDSHTaskActivity(target.ID, "record_revision_mismatch_or_unverifiable", "record_revision_mismatch_or_unverifiable"), nil
	}
	scope, agentID := activityScopeForIdentity(identityValue), identityValue.AgentID
	versionMatches, recordFound, err := b.verifyCloudDSHTaskActivityRecordRevision(ctx, principal, target, request.RecordID, identityValue, revision)
	if err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if !recordFound || !versionMatches {
		return incompleteCloudDSHTaskActivity(target.ID, &revision, "record_task_version_unverified_or_mismatched"), nil
	}
	innerCursor := ""
	if request.ContentCursor != "" {
		value, valid := b.openTaskActivityToolCursor(request.ContentCursor, requester, target,
			[]string{"content"}, scope, agentID, "", request.RecordID)
		if !valid || value.InnerCursor == "" {
			return incompleteCloudDSHTaskActivity(target.ID, &revision, "invalid_content_cursor"), nil
		}
		innerCursor = value.InnerCursor
	}
	page, err := b.taskActivityReader.GetTaskActivityContentPage(ctx, principal, target.ID, request.RecordID, innerCursor)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeInvalidArgument && request.ContentCursor != "" {
			return incompleteCloudDSHTaskActivity(target.ID, &revision, "invalid_content_cursor"), nil
		}
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if page.ID != request.RecordID {
		return cloudDSHTaskActivityToolResponse{}, domain.NewError(domain.CodeInvalidState, "Task activity content identity changed")
	}
	if page.NextCursor != nil {
		response.NextCursor, err = b.sealTaskActivityToolCursor(requester, target, cloudDSHTaskActivityToolCursor{
			Mode: "content", InnerCursor: *page.NextCursor, Scope: scope, AgentID: agentID, RecordID: request.RecordID})
		if err != nil {
			return cloudDSHTaskActivityToolResponse{}, err
		}
		page.NextCursor = nil
	}
	response.Content, response.Scope = &page, scope
	if page.Completeness != "complete" || response.NextCursor != "" || page.Content == nil {
		response.Incomplete = true
		appendTaskActivityGap(&response, "activity_content_"+safeTaskActivityState(page.Completeness))
	}
	if err := b.reauthorizeCloudDSHTaskActivityTarget(ctx, principal, requester, target, revision); err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	if err := b.reauthorizeTaskActivityRequester(ctx, principal, requester); err != nil {
		return cloudDSHTaskActivityToolResponse{}, err
	}
	return response, nil
}

func (b *CloudDSHToolBroker) verifyCloudDSHTaskActivityRecordRevision(ctx context.Context, principal identity.Principal,
	target task.Task, recordID string, identityValue taskActivityRecordIdentity, revision int64) (bool, bool, error) {
	scope := activityScopeForIdentity(identityValue)
	request := TaskActivityRequest{Scope: scope, AgentID: identityValue.AgentID}
	for pageIndex := 0; pageIndex < 8; pageIndex++ {
		page, err := b.taskActivityReader.GetTaskActivityPage(ctx, principal, target.ID, request)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeInvalidArgument && (request.Cursor != "" || request.AfterCursor != "") {
				return false, false, nil
			}
			return false, false, err
		}
		if page.TaskID != target.ID || page.Scope != scope ||
			(scope == "agent" && (page.AgentID == nil || *page.AgentID != identityValue.AgentID)) ||
			(scope == "unassigned" && page.AgentID != nil) {
			return false, false, domain.NewError(domain.CodeInvalidState, "Task activity revision projection identity changed")
		}
		for _, record := range page.Items {
			if record.ID != recordID {
				continue
			}
			return cloudDSHTaskActivityRecordMatchesIdentity(record, identityValue, target.ID) &&
				cloudDSHTaskActivityRecordRevisionMatches(record, identityValue, revision), true, nil
		}
		if page.NextCursor != nil {
			request.Cursor, request.AfterCursor = *page.NextCursor, ""
			continue
		}
		if page.NextAfterCursor != nil {
			request.Cursor, request.AfterCursor = "", *page.NextAfterCursor
			continue
		}
		return false, false, nil
	}
	return false, false, nil
}

func (b *CloudDSHToolBroker) reauthorizeCloudDSHTaskActivityTarget(ctx context.Context, principal identity.Principal,
	requester, expected task.Task, revision int64) error {
	fresh, err := b.authorizeCloudDSHTaskActivityTarget(ctx, principal, requester, expected.ID)
	if err != nil {
		return err
	}
	if fresh.Task.CurrentRevision == nil || *fresh.Task.CurrentRevision != revision ||
		fresh.Task.Authorization.Version != expected.Authorization.Version ||
		!sameCloudDSHAuthorization(fresh.Task.Authorization, expected.Authorization) {
		return domain.NewError(domain.CodeForbidden, "Task activity revision or authorization changed while reading")
	}
	return nil
}

func (b *CloudDSHToolBroker) reauthorizeTaskActivityRequester(ctx context.Context, principal identity.Principal, expected task.Task) error {
	fresh, err := b.taskActivityReader.Get(ctx, principal, expected.ID)
	if err != nil {
		return err
	}
	if fresh.ReadRestricted || !cloudDSHTaskActivitySameTask(fresh.Task, expected) ||
		!sameCloudDSHAuthorization(fresh.Task.Authorization, expected.Authorization) ||
		!sameTaskActivityRevision(fresh.Task.CurrentRevision, expected.CurrentRevision) {
		return domain.NewError(domain.CodeForbidden, "requesting Task activity authorization changed while reading")
	}
	return nil
}

func (b *CloudDSHToolBroker) sealTaskActivityToolCursor(requester, target task.Task, value cloudDSHTaskActivityToolCursor) (string, error) {
	if b == nil || b.stepDetailSealer == nil || requester.CurrentRevision == nil {
		return "", domain.NewError(domain.CodeInvalidState, "Task activity cursor encryption is unavailable")
	}
	value.Version, value.RequesterTaskID, value.RequesterRevision = 1, requester.ID, *requester.CurrentRevision
	value.RequesterAgentID, value.RequesterGeneration, value.RequesterSessionID = requester.AgentInstanceID, requester.AgentGeneration, requester.AgentSessionID
	value.OwnerID, value.ConversationID, value.ProjectID = requester.OwnerID, requester.ConversationID, requester.ProjectID
	if target.ID != "" {
		if target.CurrentRevision == nil {
			return "", domain.NewError(domain.CodeInvalidState, "Task activity target revision is unavailable")
		}
		value.TargetTaskID, value.TargetRevision, value.TargetAuthorization = target.ID, *target.CurrentRevision, target.Authorization.Version
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode Task activity cursor: %w", err)
	}
	sealed, err := b.stepDetailSealer.SealWithAAD(encoded, []byte(cloudDSHTaskActivityCursorAAD))
	if err != nil {
		return "", domain.NewError(domain.CodeInternal, "Task activity cursor could not be sealed")
	}
	token := base64.RawURLEncoding.EncodeToString(sealed)
	if len(token) > 16<<10 {
		return "", domain.NewError(domain.CodeResultTooLarge, "Task activity cursor exceeds its limit")
	}
	return token, nil
}

func (b *CloudDSHToolBroker) openTaskActivityToolCursor(token string, requester, target task.Task,
	allowedModes []string, scope, agentID, keyword, recordID string) (cloudDSHTaskActivityToolCursor, bool) {
	if b == nil || b.stepDetailSealer == nil || len(token) == 0 || len(token) > 16<<10 || requester.CurrentRevision == nil {
		return cloudDSHTaskActivityToolCursor{}, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return cloudDSHTaskActivityToolCursor{}, false
	}
	plain, err := b.stepDetailSealer.OpenWithAAD(sealed, []byte(cloudDSHTaskActivityCursorAAD))
	if err != nil {
		return cloudDSHTaskActivityToolCursor{}, false
	}
	var value cloudDSHTaskActivityToolCursor
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&value) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return cloudDSHTaskActivityToolCursor{}, false
	}
	modeAllowed := false
	for _, mode := range allowedModes {
		modeAllowed = modeAllowed || value.Mode == mode
	}
	if !modeAllowed || value.Version != 1 || value.RequesterTaskID != requester.ID ||
		value.RequesterRevision != *requester.CurrentRevision || value.RequesterAgentID != requester.AgentInstanceID ||
		value.RequesterGeneration != requester.AgentGeneration || value.RequesterSessionID != requester.AgentSessionID ||
		value.OwnerID != requester.OwnerID || value.ConversationID != requester.ConversationID || value.ProjectID != requester.ProjectID ||
		value.TargetTaskID != target.ID || value.Scope != scope || value.AgentID != agentID || value.Keyword != keyword || value.RecordID != recordID ||
		(value.TargetTaskID != "" && (target.CurrentRevision == nil || value.TargetRevision != *target.CurrentRevision ||
			value.TargetAuthorization != target.Authorization.Version)) || len(value.InnerCursor) > 16<<10 {
		return cloudDSHTaskActivityToolCursor{}, false
	}
	return value, true
}

func cloudDSHTaskActivityKeywordMatches(record TaskActivityRecord, keyword string) bool {
	needle := strings.ToLower(strings.TrimSpace(keyword))
	if needle == "" {
		return true
	}
	fields := []string{record.Type, record.Title, record.Status, record.ContentState}
	if record.Preview != nil {
		fields = append(fields, *record.Preview)
	}
	if record.DisplayName != nil {
		fields = append(fields, *record.DisplayName)
	}
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), needle) {
			return true
		}
	}
	return false
}

func rejectedCloudDSHTaskActivity(taskID, reason, gap string) cloudDSHTaskActivityToolResponse {
	return cloudDSHTaskActivityToolResponse{Status: "rejected", Reason: reason, TaskID: taskID, Incomplete: true, Gaps: []string{gap}}
}

func incompleteCloudDSHTaskActivity(taskID string, revision *int64, gap string) cloudDSHTaskActivityToolResponse {
	return cloudDSHTaskActivityToolResponse{Status: "incomplete", TaskID: taskID, TaskRevision: cloneTaskRevision(revision),
		Incomplete: true, Gaps: []string{gap}}
}

func appendTaskActivityGap(response *cloudDSHTaskActivityToolResponse, gap string) {
	if response == nil || gap == "" {
		return
	}
	for _, existing := range response.Gaps {
		if existing == gap {
			return
		}
	}
	response.Gaps = append(response.Gaps, gap)
}

func safeTaskActivityState(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || len(value) > 32 {
		return "unavailable"
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return "unavailable"
		}
	}
	return value
}

func marshalBoundedCloudDSHTaskActivityResponse(response *cloudDSHTaskActivityToolResponse) (string, error) {
	if response == nil {
		return "", domain.NewError(domain.CodeInvalidState, "Task activity result is unavailable")
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return "", domain.NewError(domain.CodeInternal, "Task activity result could not be encoded")
	}
	if len(encoded) > maxAgentToolOutputBytes {
		response.Incomplete = true
		appendTaskActivityGap(response, "tool_result_truncated")
		if response.Content != nil && response.Content.Content != nil {
			content := truncateUTF8(*response.Content.Content, maxAgentToolOutputBytes/2)
			response.Content.Content = &content
		}
		encoded, err = json.Marshal(response)
	}
	if err != nil || len(encoded) > maxAgentToolOutputBytes || !utf8.Valid(encoded) {
		return "", domain.NewError(domain.CodeResultTooLarge, "Task activity result exceeds its limit")
	}
	return string(encoded), nil
}

func truncateUTF8(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	end := maximum
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

func taskActivityToolStepSummary(response cloudDSHTaskActivityToolResponse) string {
	if response.Status == "rejected" {
		return "Activity details were unavailable for the requested Task revision."
	}
	if response.Incomplete {
		return "Read an authorized Task activity page; some records or content remain unavailable or unvisited."
	}
	return "Read an authorized Task activity page."
}

func sameCloudDSHTaskActivityCheckpoint(previous, current string) bool {
	if len(previous) == 0 || len(previous) > maxAgentToolOutputBytes || !json.Valid([]byte(previous)) {
		return false
	}
	var oldResponse, newResponse cloudDSHTaskActivityToolResponse
	oldDecoder, newDecoder := json.NewDecoder(strings.NewReader(previous)), json.NewDecoder(strings.NewReader(current))
	oldDecoder.DisallowUnknownFields()
	newDecoder.DisallowUnknownFields()
	if oldDecoder.Decode(&oldResponse) != nil || newDecoder.Decode(&newResponse) != nil {
		return false
	}
	oldResponse.NextCursor, oldResponse.CandidateCursor = "", ""
	newResponse.NextCursor, newResponse.CandidateCursor = "", ""
	if oldResponse.Content != nil {
		oldResponse.Content.NextCursor = nil
	}
	if newResponse.Content != nil {
		newResponse.Content.NextCursor = nil
	}
	oldEncoded, oldErr := json.Marshal(oldResponse)
	newEncoded, newErr := json.Marshal(newResponse)
	return oldErr == nil && newErr == nil && bytes.Equal(oldEncoded, newEncoded)
}

func cloneTaskRevision(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
